# 04 [K-CI-EXEC] CI Job 生命周期、统一调度、Runner 执行器与协议

* **关联红线**：`AGENTS.md` C2、C3、C15、C19、C24；D2、D4、D5、D9、D11
* **依赖规格**：[02 [K-ARCH-01]](02-arch.md)、[03 [K-CI-WF]](03-ci-workflow.md)、[05 [K-CI-STORE]](05-ci-store.md)、[07 [K-CI-AUTOSCALE]](07-ci-autoscale.md)
* **旧章节映射**：`PLAN §6`、`§7.1/7.5–7.8`、`§8`（除 GC）、`§9`、`§14`、`§17.1`、`§32`

> **核心不变量**：覆盖 CI 执行闭环（状态机、租约与 epoch、原子调度、执行器、源码凭据、`runner.v1`）。
>
> 1. **结果至多提交一次（D11）**：状态变更必带 `epoch = $2 AND state = 'running'`；过期一律 `STALE_EPOCH`（Server 端 `publish` job 由单 worker 租约与行锁守护，不走 `attempts`/`epoch`，见 [06 [K-GH-REL]](06-github-release.md)）。
> 2. **领取即 `running`**：Native Runner（含弹性临时 Runner）领取时同事务选中、`epoch+1`、建 attempt、写 `jobs.started_at` 并签发租约。
> 3. **边界**：`jobs` 仅含 CI `normal`/`publish`；调度快照只读 `ci_runners`，`runner.v1` 仅服务 CI Runner。


---

## 1. CI Job 生命周期与状态机（原 §6）

### 1.1 状态与就绪判定

* **非终态**：`waiting`、`pending`、`running`；**终态**：`succeeded`、`failed`、`timed_out`、`cancelled`、`skipped`。
* **就绪判定**（上游全 `succeeded` 或无上游且 run 为 `active` 时，单事务首条命中）：
  1. 算 `action_key`（含上游 manifest digest；发布 job 跳过缓存直达第 4 步）；
  2. 可缓存（`cache: true`、非 `effects`、非 `force_execute`）且 `action_cache` 有效命中 → 直接 `succeeded`（记 `cached_from_job_id`，不占 Runner、不下发 secret）；
  3. 可缓存且存在同 `action_key`、非 `force_execute` 的 `pending`/`running` job → 保持 `waiting`、`follows_job_id` 指向之（**同 key 合并**，跨 run 并发尽力优化、无全局锁；被跟随者成功同事务成功，失败清空重判，**不继承失败**）；
  4. 否则 → `pending`，进程内唤醒 Acquire 长轮询。
* **Run 结论**：有 `failed`/`timed_out` → `failure`；否则有 `cancel_reason != fail_fast` 的 `cancelled` → `cancelled`；否则 `success`（`skipped` 不影响）。PR run 结束同事务写 outbox `pr.verified`。

### 1.2 租约、epoch、加锁顺序与时间参数

* **加锁顺序**：① 并发组 advisory lock（按 `(repo_id, concurrency_key)`）→ ② `runs` 行锁 → ③ `jobs` 行锁（均 ID 升序）。领取入口锁 `runners` 行 → 候选 `FOR UPDATE SKIP LOCKED` → 仓库配额 advisory lock 升序；死锁/序列化最多重试 5 次。
* **时间参数**：心跳 `min(5s, lease_ttl/4)`、`lease_ttl = 60s`（可配）、长轮询 `25s`、`runner_max_disconnected = 10m`（`effects` 为 `lease_ttl`）、启动宽限 `2 × lease_ttl`、默认 `job_timeout = 60m`、`cancel_grace = 30s`、`infra_retry_max = 2`（最多 3 次 attempt，仅 `infra.*` 重试）。
* **并发组与取消**：`cancel-in-progress: true` 取消组内未结束旧 run（旧 run 尚有任务未退时新 run 先 `queued`，待其结束激活）；默认 `false` 保留至多 1 执行 + 1 `queued`（取代旧排队）；PR 关闭或分支删除取消未结束 run（tag 删除不取消，由发布阶段 A 校验）。
* **重跑（4 种）**：仅终态 run 可重跑（`current_rerun + 1`）——重跑失败 job（成功且产物在 CAS 沿用 `reused_from_job_id`）、重跑单 job 及下游（上次成功设 `force_execute`）、全部重跑、全部重跑跳过缓存；GitHub 重跑按 `(run_id, delivery_id)` 幂等；清理与重跑在 run 行锁下互斥。
* **`effects: true` 与 D11**：租约 + `epoch` 仅保证有效 epoch 至多提交一次，不保证断网/过期时旧进程与新 attempt 物理互斥。`effects: true` 不缓存不合并，`started_step` 置位后遇 infra 错或失联**绝不重试**（直接 `failed` 交人确认）；外部副作用本身仍须幂等。


---

## 2. 统一 CI 调度核心（原 §14 + §32）

`internal/server/ci/scheduler` 为协议与云 SDK 无关核心，Native Runner（含常驻与弹性临时 Runner）经唯一原子领取入口 `scheduler.Reserve` 选任务、递增 `epoch` 并签发租约。

### 2.1 排队全序与无队首阻塞

* **唯一队列序**：`ORDER BY priority DESC, created_at, queued_at, id`（命中 `jobs_pending`）。`priority`：tag = `3`、默认分支 = `2`、其他 = `1`；`created_at` 取规划/重跑事务时间 `now()`（后继 job 继承，基础设施重试不变）。
* 每页 `LIMIT 300 FOR UPDATE SKIP LOCKED` 游标翻页，无队首阻塞；单 job 生成 `JobSpec` 失败仅置该 job `failed`。

### 2.2 硬约束、单机准入与空闲择优

* **硬约束（单机单任务，C24）**：可用（`active`、未 drain、空闲 `Running == 0`；**归档临时机 `ci_runners.archived_at IS NOT NULL` 退出快照**）→ `pool` → 平台与 executor（`host` 仅原生，`oci` 仅 `linux/*`）→ 能力（`buildkit`/`signing`/`msvc`/`effects`；**Spot 拒 `effects: true`**）→ 整机容量准入（统一走 `store.RunnerCapacity.MatchCapacity`，默认 1 CPU/1GiB；弹性机在非 `strict` 下默认按模板标称规格匹配并校检 `Machine.CPU >= Nominal.CPU`、`Machine.Memory >= 0.75 × Nominal.Memory` 实测护栏与显式更紧的 cgroup/Docker `Limits`，常驻机与 `strict: true` 按实测 `ExecutorCapacity` 匹配）→ 仓库 `max_concurrency`（默认 `0`，不限）。
* **超集不变量（I7）**：SQL 预过滤与核心共用 `accepts`（含 Spot 拒 `effects: true`），绝不漏掉可接受 job。
* **即时领取与空闲择优**：`Acquire` 对单台 Runner 强制上限 1，在线空闲且满足硬约束即立刻领走执行；多台空闲机并存时由 `OutranksNative` 供扩容规划择优：**常驻 Native > 按需弹性 > Spot 弹性**，常驻按容量大优先（先 CPU 后内存），弹性按容量小优先以把大机留给大任务，同级按 ID 破平。

### 2.3 多云弹性扩缩容与缓存盘

多云弹性算力（`internal/server/ci/autoscale` + `internal/cloud`）、拆项成本核算、主动空闲回收、持久化缓存数据盘与 GCP 预烤镜像快启动的完整契约见 [07 [K-CI-AUTOSCALE]](07-ci-autoscale.md)。


---

## 3. CI Runner 执行器、按操作源码凭据与签名（原 §8）

### 3.1 环境规范化与执行器

* 统一注入 `TZ=UTC`、`LANG=C.UTF-8`、`umask 022`、`SOURCE_DATE_EPOCH=315532800`、`KILN_WORKSPACE`、`KILN_CPU_COUNT`（正整数可用核数：host 取可分配核数或 `runtime.NumCPU()`，oci 取生效 `--cpus` 核数）；不继承 Runner 环境。
* **`host`**：Runner 用户执行（与 Runner 密钥/配置/并发工作区同 UID 边界，见 C2），`PATH = runtime + extra_path + 系统路径`，`HOME`/`TMPDIR` 隔离在 `work/<attempt>/`；`network: false` 仅为防误联代理护栏（非内核隔离）；Windows 透传系统与 VS/SDK 必需目录变量（含 `CommonProgramFiles*`/`ProgramW6432`），支持 `pwsh`/`powershell`/`cmd`/`bash`/`sh`/`python`，声明 `msvc` 时经 `vswhere`/`vcvarsall.bat` 在 `runtime` 前置 `PATH` 前注入编译环境（锁定 `cmake`/`ninja`/`sccache` 优先）；取消时 Unix `SIGTERM → 10s SIGKILL`、Windows 经 Job Object 清理进程树。
* **`oci`**：每 job 独立容器（digest 固定），runtime 只读挂 `/opt/kiln/rt/<name>`，有 `services` 建独立网络，结束删任务容器/网络/临时卷（15s 强停）；BuildKit 持久化缓存卷见 [05 [K-CI-STORE]](05-ci-store.md#13-gc-机制与-runner-缓存布局)。每台 Runner 同一时刻仅执行 1 个 job（C24），常驻与弹性机统一将主容器 `--cpus` 放开至整机可分配核数（已扣 `reserve_cpu` 与 Docker `NCPU`），`--memory` 强制保留宿主机安全垫 `max(reserve_memory, min(1GiB, host_mem/8))` 及 `services` 预留空间（主容器上限为 `host_mem - 安全垫 - service_reserve`，`job.resources` 仅作准入与选型请求）。准备执行环境时在 Linux OCI、Linux host 与 Windows host 三条路径均日志输出实测可用容量、生效限额及原因（含安全垫、`services` 预留与 cgroup/Docker 限制）。
* **准备期四路并发**：`FetchSecrets` 串行完成（注册脱敏与版本探测）后，以 `errgroup` 并发执行四路独立 I/O：① 源码拉取检出（`fetchSource`）、② executor/镜像与 BuildKit 准备、③ runtime 下载/预装核验、④ 上游 `fetch` 的 CAS blob 预下载；全部完成后再按确定顺序挂载 runtime 并将已落盘 CAS 文件写入工作区，保持错误分类与 `prepare_ms`/`cache_hits` 准确。
* **代理与下载源**：`[proxy.host]`/`[proxy.oci]`（禁 `localhost`/`127.0.0.0/8`/`::1`）仅注入 `network: true` job，大小写同步、不计入 action key；`[runtime_sources]` 见 [05 [K-CI-STORE]](05-ci-store.md#32-挂载并发安装与复用128)，URL 凭据脱敏。
* **失败现场**：支持重跑保留工作区 12h；心跳上报阶段与上传进度（`prepare`/`step`/`upload`/`cleanup`/`complete`）；job 成功结束后若声明的 `toolcache` 目录仍为空，Runner 输出告警日志以尽早暴露未生效的缓存变量或参数。

### 3.2 源码凭据与 Step 内 Git 鉴权（D9）

短期 installation token 均为单仓库只读（`contents: read`、不续签），用完或 job 结束后调用 `RevokeGitToken` 回收（Server 侧 `AttemptEnded` 与 ~1h 自然过期兜底），并登记到 `LogShipper` 脱敏：

1. **版本探测**：首调 `FetchSecrets` 兼做版本探测（旧 Server 返回 `Unimplemented` 直接报错要求先升级，不退化）。
2. **源码与子模块拉取（操作级）**：仓库锁内 `cat-file --batch-check` 查 bare 镜像（**仅认 `missing` 为缺失**，异常/不完整即失败，不签发 token）；缺失才签发操作级只读 token（隔离宿主 git 配置/netrc），fetch 结束立刻吊销，检出校验 `input_digest`。`submodules`（`true`/`recursive`）读 bare `.gitmodules` 做防注入与协议白名单校验（同主机 SSH 转 HTTPS），授权仓 `<repo_id>-sub-auth-*` 按操作签发吊销，公开仓 `<repo_id>-sub-pub-*` 无凭据拉取，经 `os.Root` 写入并限深度与环路。
3. **Step 内 git（job 级 `git credential-store`）**：当源仓为 HTTP(S) 或 job 声明 `repositories` 时，`setupGit` 为每个授权仓库签发一枚 job 级单仓只读 token，写入 attempt 私有目录（`work/<attempt>/git/credentials`，权限 `0600`，含 `<repo>` 与 `<repo>.git` 条目）；通过标准 `GIT_CONFIG_COUNT`/`GIT_CONFIG_KEY_N`/`GIT_CONFIG_VALUE_N`（接续在 workflow 配置之后，非法原值不篡改）设置 `credential.<scheme>://<host>.useHttpPath=true`、清空宿主级 `credential.<scheme>://<host>.helper=""`、为授权仓库精确绑定只读 `git credential-store --file=<credPath> get`（仅响应 `get`，忽略 `store`/`erase` 以避免容器只读挂载锁/重命名失败与瞬时 401 误擦除）及 `core.askPass=""`，并保持 `HOME` 隔离、`GIT_CONFIG_NOSYSTEM=1`、`GIT_TERMINAL_PROMPT=0` 及清理 `GIT_ASKPASS`/`SSH_ASKPASS`。`oci` 模式将该凭据文件只读挂载到 `/kiln/git/credentials`；`cleanup` 在保留工作区之前即删除凭据文件并吊销全部 job 级 token。

### 3.3 macOS 代码签名与公证（`signing`）

`.p12`（含链，base64）、provisioning profile、notary 凭据均为 secret（推荐放 `refs/tags/v*` environment）。attempt 下建临时 keychain 追加至用户搜索列表末尾（适配 `trustd` 建链，必要时等 31s 重试），暴露 `KILN_KEYCHAIN` 与 `KILN_PROVISIONING_PROFILES`，结束清理（强杀残留由空闲 GC 清理）。Apple `notarytool --password` 传参受限于官方 CLI，公证优先推荐 API Key（`.p8`）模式。


---

## 4. `runner.v1` 协议、日志与认证（原 §9、§7.7–7.8）

完整定义见 `proto/kiln/runner/v1/runner.proto`（`v1` 只增不改，删字段 `reserved`）：

* **认证**：一次性令牌（绑定 pool、`kind=ci`；弹性实例同时绑名称与 `ephemeral`/`spot`）→ ed25519 `Enroll`（返回弹性标记与 `idle_timeout_seconds`/`first_idle_timeout_seconds`/`max_lifetime_seconds`）→ 签名（±60s + 10m 防重放）换 15m HMAC token；吊销返 `RUNNER_REVOKED`（退出码 0）；已吊销且无在途任务才可删（`attempts.runner_name` 保留历史名）。
* **核心 RPC**：`Acquire`（`request_id` 幂等，带能力/容量/缓存/升级状态，返回任务与含 `terminate` 的 `RunnerDirectives`）、`FetchSecrets`、`IssueGitToken`/`RevokeGitToken`（仅 wire `Unavailable` 同 `op_id` 重试）、`Heartbeat`、`AppendLog`（offset 幂等、多形式脱敏、上限 100 MB）、`PrepareUpload`/`PrepareDownload`、`Complete`（上报结果与三阶段耗时 `prepare_ms`/`step_ms`/`upload_ms`、内存峰值、`oom_killed`/`user.oom`、缓存命中 `cache_hits` 落库 `attempts`）、`Retire`（临时 Runner 报 `idle`/`first_idle`/`preempted`/`max_lifetime`，置 drain、实例转 `draining` 并唤醒控制器）。
* **错误码**：`STALE_EPOCH`（立即终止丢弃）、`RUNNER_REVOKED`（退出码 0）、`Unauthenticated`（仅 Server wire 错重认证，网关 401/403 退避）。
* **Outbox 投递**：按 `dedupe_key` 合并，指数退避 20 次标 `dead`（可手动重试）；GitHub 限流按 installation 暂停至恢复时间、不计重试。
