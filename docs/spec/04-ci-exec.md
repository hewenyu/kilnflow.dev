# 04 [K-CI-EXEC] CI Job 生命周期、统一调度、Runner 执行器与协议

* **关联红线**：Git `AGENTS.md` C2、C3、C15、C19、C22；D2、D4、D5、D9、D11
* **依赖规格**：[02 [K-ARCH-01]](02-arch.md)、[03 [K-CI-WF]](03-ci-workflow.md)、[05 [K-CI-STORE]](05-ci-store.md)
* **旧章节映射**：`PLAN §6`、`§7.1/7.5–7.8`、`§8`（除 GC）、`§9`、`§14`、`§17.1`、`§32`

> **导读与核心不变量**：本页定义 CI 执行闭环：Job 状态机、租约 + epoch 围栏、Native 与托管共用的原子调度核心（C22）、多云弹性扩缩容、`kiln-runner` 执行器与源码凭据，以及 `runner.v1` 协议。
>
> 1. **每个 job 至多提交一次结果（D11）**：状态变更必带 `epoch = $2 AND state = 'running'`；过期上报一律 `STALE_EPOCH`。
> 2. **领取或预留即 `running`（C22）**：同事务选中、`epoch+1`、创建 attempt；未真正开始前 `jobs.started_at IS NULL`。
> 3. **调度与协议边界**：`jobs` 只承载 CI `normal` 与 `publish` job；CI 调度快照只读 `ci_runners`，`runner.v1` 仅服务 CI Runner。


---

## 1. CI Job 生命周期与状态机（原 §6）

### 1.1 状态与就绪判定

* **非终态**：`waiting`、`pending`、`running`；**终态**：`succeeded`、`failed`、`timed_out`、`cancelled`、`skipped`。
* **就绪判定**（上游全 `succeeded` 或无上游且 run 为 `active` 时，单事务首条命中）：
  1. 算 `action_key`（含上游 manifest digest；发布 job 跳过缓存直达第 4 步）；
  2. 可缓存（`cache: true`、非 `effects`、非 `force_execute`）且 `action_cache` 有效命中 → 直接 `succeeded`（记 `cached_from_job_id`，不占 Runner、不下发 secret）；
  3. 可缓存且存在同 `action_key`、非 `force_execute` 的 `pending`/`running` job → 保持 `waiting`、`follows_job_id` 指向之（**同 key 合并**，跨 run 并发就绪时为尽力优化、不加全局锁；被跟随者成功同事务成功，失败则清空重新判定，**不继承失败**）；
  4. 否则 → `pending`，进程内唤醒 Acquire 长轮询。
* **Run 结论**：有 `failed`/`timed_out` → `failure`；否则有 `cancel_reason != fail_fast` 的 `cancelled` → `cancelled`；否则 `success`（`skipped` 不影响）。PR run 结束同事务写 outbox `pr.verified`。

### 1.2 租约、epoch、加锁顺序与时间参数

* **加锁顺序（防死锁铁律）**：① 并发组 advisory lock（按 `(repo_id, concurrency_key)` 排序）→ ② `runs` 行锁（ID 升序）→ ③ `jobs` 行锁（ID 升序）。预留入口只锁触发方资源 → 候选 `FOR UPDATE SKIP LOCKED` → 仓库配额 advisory lock 升序；死锁/序列化重试最多 5 次。
* **核心时间参数**：心跳 `min(5s, lease_ttl/4)`、`lease_ttl = 60s`（可配）、长轮询 `25s`、`runner_max_disconnected = 10m`（`effects` job 为 `lease_ttl`）、启动顺延宽限 `2 × lease_ttl`、默认 `job_timeout = 60m`、`cancel_grace = 30s`、`infra_retry_max = 2`（最多 3 次 attempt，仅 `infra.*` 重试；`user`/`timeout` 不重试）。
* **并发组与取消**：`cancel-in-progress: true` 取消组内未结束旧 run（旧 run 仍有未退出任务时新 run 先 `queued`，待旧 run 结束激活）；默认 `false` 保留至多 1 执行 + 1 `queued`（取代旧排队）；PR 关闭或分支删除自动取消未结束 run（tag 删除不取消，由发布阶段 A 校验）。
* **重跑（4 种模式）**：仅终态 run 可重跑（`current_rerun + 1`）——重跑失败 job（成功且产物仍在 CAS 的沿用 `reused_from_job_id`）、重跑单个 job 及下游（上次成功设 `force_execute`）、全部重跑、全部重跑跳过缓存；GitHub 触发的重跑按 `(run_id, delivery_id)` 幂等；清理与重跑在 run 行锁下互斥。
* **`effects: true` 与 D11 边界**：租约 + `epoch` 只保证有效 epoch 至多提交一次，不保证断网/过期时旧进程与新 attempt 物理互斥。`effects: true` 不缓存、不合并，`current_step >= 0` 后遇 infra 错误或失联**绝不自动重试**（直接 `failed` 交人确认）；外部副作用本身仍须幂等。


---

## 2. 统一 CI 调度核心与弹性扩缩容（原 §14 + §32，C22）

`internal/server/ci/scheduler` 为协议与云 SDK 无关调度核心，Native 领取（`runnerapi`）与托管预留共享唯一原子入口 `scheduler.Reserve`（生产未注入 `ManagedSource`，但预留不变量已落库与单测守护）。

### 2.1 排队全序与无队首阻塞

* **唯一队列顺序**：`ORDER BY priority DESC, created_at, queued_at, id`（命中部分索引 `jobs_pending`）。`priority`：tag push = `3`，默认分支 push = `2`，其他 = `1`；`created_at` 取同次规划/重跑的事务时间 `now()`（同 Run 后继 job 继承之，重试/撤销预留保持不变）。
* 每页 `LIMIT 300 FOR UPDATE SKIP LOCKED` 按游标翻页，无队首阻塞；单 job 生成 `JobSpec` 失败仅置该 job `failed`，不回滚整批。

### 2.2 硬约束、择优与延迟调度

* **硬约束**：资源可用（active、未 drain；**已归档临时 Runner `ci_runners.archived_at IS NOT NULL` 退出调度快照且不可领取**）→ `pool` → 平台与 executor（`host` 仅原生平台，`oci` 仅 `linux/*`）→ 能力（`buildkit`/`signing`/`msvc`/`services`/`effects`；**Spot Runner 拒绝 `effects: true`**）→ 独占（引用 secret 的 `host` job 独占 Runner）→ 槽位（`max_jobs`/`MaxConcurrent`）→ 资源装箱（Native 按静态容量减账本，默认 1 CPU / 1GiB）→ 仓库 `max_concurrency`（默认 8，含托管预留）→ 矩阵 `max-parallel`。
* **预过滤超集不变量（I7）**：SQL 预过滤与核心判定共用 `accepts`（含 Spot 拒绝 `effects: true`），SQL 绝不排除核心可接受的 job。
* **确定性择优**：**常驻 Native > 非 Spot 临时 Native > Spot 临时 Native > 托管池** → `ready > degraded` → 常驻机按放下后剩余空闲多者均衡（先 CPU 后内存），**临时机之间按装箱优先**（在途 `Running` 更多者优先，次按剩余容量更小者，使空闲临时机尽快冷却回收），托管按剩余槽位 → ID/Key 打破并列。
* **延迟调度（`SchedDelay = 10s`）**：存在严格更优的在线空闲资源时先跳过并写 `last_skip_reason`（并列不让）；排队超 10 秒不再让位。

### 2.3 托管执行分阶段（C22）与本地判活边界

`attempts` 用 `phase ∈ {reserved, submitting, queued, running, unknown}` 区分托管阶段（Native 恒为 `running`）：`jobs.started_at` 非空当且仅当已实际开始；`lease_expires_at` 仅对 Native `running` 与托管 `reserved` 非空，启动顺延、失联扫描、超时判定共用 `locallyLeasedJobs` 且锁后复查，绝不对可能已在外部运行的托管 attempt 自动判失联或超时重排（I11）；`Release` 保留 `created_at`/`queued_at` 与 `attempt_count - 1`；`submitting`/`unknown` 遇 infra 错误转 `unknown` 等对账（I5）。

### 2.4 多云弹性自动扩缩容（`ci/autoscale` + `internal/cloud`）

`internal/server/ci/autoscale` 协同多云库 `internal/cloud`（当前驱动 `gcp`，零第三方云 SDK 依赖）按需拉起出站临时 Runner：

* **三级开关**：L0 全局开关（`kv` 表 `autoscaling.enabled`，默认关闭）→ L1 云账号 `enabled` → L2 模板 `scale_mode`（`off` / `missing_only` / `auto`），任一级关闭即停建新实例。
* **纯函数装箱规划**：先将 pending job 模拟装入常驻、在线临时与启动中（`creating`/`booting`）虚拟容量池，并扣减仓库 `max_concurrency` 与矩阵 `max-parallel` 配额；剩余 job 区分**硬缺口**（零宽限：无在线非暂停常驻机在空载下能满足平台、能力或单机资源规格）与**溢出**（仅 `auto` 模板且排队超 `queue_grace_seconds`）；多模板贪心装箱按单任务摊薄成本、剩余容量、优先级与 ID 确定性选型。
* **意图先行与防误删（C19）**：同事务写入 `cloud_instances` 与绑定名称及不短于启动超时（默认 15 分钟）有效期的一次性注册令牌，再调用云 API；多可用区库存不足自动回退，全区缺货置冷却期；删除 VM 前强制核验 `managed-by=kiln` 与 `kiln-cluster` 标签。
* **双保险回收**：`kiln-runner run-ephemeral`（强制关闭自升级）按空闲超时（默认 10m）、首次零任务空闲（默认 5m）、最大存活期排空（默认 6h）及 GCP 30s 抢占检测（上报 `infra.preempted` 立即触发重试并 drain）调用 `Retire`，退出可本地关机（`--poweroff-on-exit`）；Server 控制器负责启动超时回收、下发终止指令、销毁 VM、归档临时 Runner 及周期孤儿实例对账。


---

## 3. CI Runner 执行器、按操作源码凭据与签名（原 §8）

### 3.1 环境规范化与执行器

* 统一注入 `TZ=UTC`、`LANG=C.UTF-8`、`umask 022`、`SOURCE_DATE_EPOCH=315532800`、`KILN_WORKSPACE`；不继承 Runner 环境。
* **`host`**：Runner 用户执行，`PATH = runtime + extra_path + 系统路径`，`HOME`/`TMPDIR` 隔离在 `work/<attempt>/`；Windows 透传系统与 VS/SDK 必需目录变量（含 `CommonProgramFiles*`/`ProgramW6432`），支持 `pwsh`/`powershell`/`cmd`/`bash`/`sh`/`python`，声明 `msvc` 时经 `vswhere`/`vcvarsall.bat` 在 `runtime` 前置 `PATH` 之前注入编译环境（保证锁定 `cmake`/`ninja`/`sccache` 优先）；结束时 Unix `SIGTERM → 10s SIGKILL`、Windows 经 Job Object 清理进程树。
* **`oci`**：每 job 独立容器（digest 固定镜像），runtime 只读挂 `/opt/kiln/rt/<name>`，有 `services` 时建独立网络，结束删容器/网络/卷（15s 强停）。
* **代理与本机 runtime 下载源**：`[proxy.host]`/`[proxy.oci]`（禁 `localhost`/`127.0.0.0/8`/`::1`）仅注入 `network: true` 的 job，大小写同步、不计入 action key；`[runtime_sources]` 契约见 [05 [K-CI-STORE]](05-ci-store.md#32-挂载并发安装与复用128)，URL 凭据均脱敏。
* **失败现场**：支持重跑保留工作区 12h；心跳上报阶段与上传进度（`prepare`/`step`/`upload`/`cleanup`/`complete`）。

### 3.2 按操作签发源码凭据（原 §8.4）

短期 installation token 仅归属单次网络 git 操作（`contents: read`，单仓库，不续签，用后立即 `RevokeGitToken`，失败以 ~1h 兜底），**不落盘**：

1. 首个 RPC 为 `FetchSecrets`（兼做版本探测；旧 Server 返回 `Unimplemented` 时直接报错要求先升级 Server，绝不退化）。
2. **源码拉取**：仓库锁内 `cat-file --batch-check` 查 bare 镜像（**仅认 `missing` 为缺失**，异常/不完整输出即失败，绝不签发 token）；仅缺失时签发只读 token（与宿主 git 配置/netrc 隔离），fetch 后即吊销，检出后校验 `input_digest`。`submodules`（`true`/`recursive`）直接读 bare `.gitmodules` 做防注入与协议白名单校验（同主机 SSH 改写 HTTPS），授权仓走 `<repo_id>-sub-auth-*` 按操作签发/吊销，公开仓走 `<repo_id>-sub-pub-*` 无凭据拉取，经 `os.Root` 写入并限深度与环路。
3. **Step 内 git（本仓历史 / 私有 `repositories`）**：每 job 建临时 unix socket 通道（Unix 0700；Windows `AF_UNIX`），按规则在原 `GIT_CONFIG_COUNT` 后追加条目（非法原值不篡改；仅清空 `credential.helper` 指向 `kiln-runner git-credential`、`useHttpPath=true`、禁 askpass），并建 `GIT_EXEC_PATH` 镜像（Unix 软链、`git-remote-http(s)/ftp(s)` 替换包装；Windows 以 NTFS 硬链接镜像 `git-remote-*.exe` 免特权）。
   * **防旁路护栏**：传输包装先查三项认证冲突（URL 用户信息、`-z` 非零长度 `http.extraheader`、libcurl 各 netrc 含主机或 `default`，Windows 含 `_netrc`；非普通文件/超限/超时均拒绝）；`NETRC`、`HOME` `.netrc`/`_netrc`、`git --exec-path` 与 `PATH` 相对项按消费者原始路径分量解析（`joinRaw`），**禁止词法 `Join`/`Clean` 消掉符号链接或 `..`**；通过后经通道长连接在首次 `get` 触发 `IssueGitToken`，断开即吊销；拒发时返回 `quit=1` 防回落个人凭据；
   * `oci` 挂 socket 目录与静态 `kiln-runner`（仅 Linux 同核容器），在子 shell 按容器 `git --exec-path` 建镜像；
   * 收尾先停签发再关全部操作（最多 8 并发、总等 30s）；CI sweeper 对账 `gitcred` 与 `attempts` 补发 `AttemptEnded`。

### 3.3 macOS 代码签名与公证（`signing`）

`.p12`（含链，base64）、provisioning profile、notary 凭据均为 secret（推荐放 `refs/tags/v*` 的 environment）。Runner 在 attempt 下建临时 keychain 追加至用户搜索列表末尾（适配 `trustd` 建链，必要时等 31s 重试），暴露 `KILN_KEYCHAIN` 与 `KILN_PROVISIONING_PROFILES`，结束清理（强杀残留由空闲 GC 清理）。


---

## 4. `runner.v1` 协议、日志与认证（原 §9、§7.7–7.8）

完整定义以 `proto/kiln/runner/v1/runner.proto` 为准（`v1` 只增不改，删字段 `reserved`）：

* **认证**：一次性注册令牌（绑定 pool、`kind=ci`；弹性实例同时绑定名称与 `ephemeral`/`spot`）→ ed25519 `Enroll`（`EnrollResponse` 返回弹性标记与 `idle_timeout_seconds`/`first_idle_timeout_seconds`/`max_lifetime_seconds`）→ 签名（±60s + 10m 防重放随机数）换 15m HMAC access token；吊销立即返回 `RUNNER_REVOKED`（退出码 0）；已吊销且无在途任务才可删（`attempts.runner_name` 保留历史名）。
* **核心 RPC**：`Acquire`（`request_id` 幂等，带能力/容量/缓存/升级状态，返回任务与 `RunnerDirectives`，含指示临时 Runner 退役的 `terminate`）、`FetchSecrets`、`IssueGitToken`/`RevokeGitToken`（仅对 wire `Unavailable` 同 `op_id` 重试）、`Heartbeat`、`AppendLog`（按 offset 幂等、多形式脱敏、上限 100 MB）、`PrepareUpload`/`PrepareDownload`、`Complete`、`Retire`（临时 Runner 上报 `idle`/`first_idle`/`preempted`/`max_lifetime`，置 Runner drain、云实例推进至 `draining` 并唤醒控制器）。
* **错误码**：`STALE_EPOCH`（立即终止丢弃）、`RUNNER_REVOKED`（退出码 0）、`Unauthenticated`（仅对 Server wire 错误重新认证，网关 401/403 退避）。
* **Outbox 投递**：按 `dedupe_key` 合并，指数退避 20 次标 `dead`（可手动重试）；GitHub 限流按 installation 暂停至恢复时间、不计重试。
