# 04 [K-CI-EXEC] CI Job 生命周期、统一调度、Runner 执行器与协议

* **关联红线**：`AGENTS.md` C2、C3、C15、C19；D2、D4、D5、D9、D11
* **依赖规格**：[02 [K-ARCH-01]](02-arch.md)、[03 [K-CI-WF]](03-ci-workflow.md)、[05 [K-CI-STORE]](05-ci-store.md)
* **旧章节映射**：`PLAN §6`、`§7.1/7.5–7.8`、`§8`（除 GC）、`§9`、`§14`、`§17.1`、`§32`

> **核心不变量**：覆盖 CI 执行闭环（状态机、租约与 epoch、原子调度、弹性扩缩容与缓存盘、执行器、源码凭据、`runner.v1`）。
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
* **`effects: true` 与 D11**：租约 + `epoch` 仅保证有效 epoch 至多提交一次，不保证断网/过期时旧进程与新 attempt 物理互斥。`effects: true` 不缓存不合并，`current_step >= 0` 后遇 infra 错或失联**绝不重试**（直接 `failed` 交人确认）；外部副作用本身仍须幂等。


---

## 2. 统一 CI 调度核心与弹性扩缩容（原 §14 + §32）

`internal/server/ci/scheduler` 为协议与云 SDK 无关核心，Native Runner（含常驻与弹性临时 Runner）经唯一原子领取入口 `scheduler.Reserve` 选任务、递增 `epoch` 并签发租约。

### 2.1 排队全序与无队首阻塞

* **唯一队列序**：`ORDER BY priority DESC, created_at, queued_at, id`（命中 `jobs_pending`）。`priority`：tag = `3`、默认分支 = `2`、其他 = `1`；`created_at` 取规划/重跑事务时间 `now()`（后继 job 继承，基础设施重试不变）。
* 每页 `LIMIT 300 FOR UPDATE SKIP LOCKED` 游标翻页，无队首阻塞；单 job 生成 `JobSpec` 失败仅置该 job `failed`。

### 2.2 硬约束、择优与延迟调度

* **硬约束**：可用（active、未 drain；**归档临时机 `ci_runners.archived_at IS NOT NULL` 退出快照**）→ `pool` → 平台与 executor（`host` 仅原生，`oci` 仅 `linux/*`）→ 能力（`buildkit`/`signing`/`msvc`/`effects`；**Spot 拒 `effects: true`**）→ 独占（用 secret 或 signing 的 `host` job）→ 槽位（`max_jobs`）→ 装箱（Native 静态容量减账本，默认 1 CPU/1GiB）→ 仓库 `max_concurrency`（默认 8）→ 矩阵 `max-parallel`。
* **超集不变量（I7）**：SQL 预过滤与核心共用 `accepts`（含 Spot 拒 `effects: true`），绝不漏掉可接受 job。
* **确定性择优**：**常驻 Native > 非 Spot 临时 > Spot 临时** → 常驻按剩余空闲多均衡（先 CPU 后内存），**临时机按装箱优先**（在途 `Running` 多优先，次按剩余容量小，助空闲机回收）→ ID 破平。
* **延迟调度（`SchedDelay = 10s`）**：有严格更优在线空闲 Runner 时跳过写 `last_skip_reason`（并列不让）；超 10s 不让。

### 2.3 多云弹性扩缩容（`ci/autoscale` + `internal/cloud`）

`internal/server/ci/autoscale` 与 `internal/cloud`（驱动 `gcp`，零云 SDK）按需拉起出站临时 Runner：

* **开关与装箱规划**：L0 全局（`kv` `autoscaling.enabled`，默认关）→ L1 云账号 `enabled` → L2 模板 `scale_mode`（`off`/`missing_only`/`auto`）。纯函数规划将 pending 装入常驻、在线临时与启动中（`creating`/`booting`）容量池并扣仓库/矩阵配额；余项分**硬缺口**（零宽限：无在线未暂停常驻机空载可容）与**溢出**（`auto` 且超 `queue_grace_seconds`），按含算力、OS 授权、系统盘与公网 IP 的全成本摊薄、剩余容量、优先级与 ID 选型。
* **拆项成本与有效率**：模板配 `hourly_cost_usd`、`os_license_per_vcpu_hourly_usd`、`disk_gb_monthly_usd`、`ephemeral_ip_hourly_usd` 与 `min_billing_seconds`（默认 60s），实例与缓存盘建意图时冻结单价，终态结算拆项写入 `cloud_usage_monthly`（算力/授权/磁盘/IP 与 `exec_seconds` 有效率）。
* **意图、网络与回收（C19）**：同事务写 `cloud_instances` 与绑名一次性令牌（启动超时 `12m`，令牌 TTL `max(启动超时+3m, 15m)`）再调云 API；GCP 公网默认 `network_tier=STANDARD`（可选 `PREMIUM`）；多区缺货回退、全区冷却；删 VM 前核验 `managed-by=kiln` 与 `kiln-cluster`。`run-ephemeral`（禁自升级）按空闲（10m）、首空（5m）、最大存活（6h）及 GCP 30s 抢占（报 `infra.preempted` 重试并 drain）调 `Retire` 并可 `--poweroff-on-exit`；在线零任务且活跃 run 无匹配 `pending`/`waiting` 常规 job 时，超 `fast_idle_timeout_seconds`（默认 Linux 60s / Windows 30s，0 关闭）由控制器以 `queue_empty_idle` 主动排空并由 `Acquire` 下发 `terminate`；控制器兼管兜底回收、删 VM、归档与 5m 孤儿对账（宽限 `2m`）。
* **持久化缓存数据盘**：模板启用后挂独立 `autoDelete: false` 盘（命名 `kiln-cache-<slug>-<8hex>` ≤63 字节，三标签 `managed-by=kiln`、`kiln-cluster`、`kiln-disk-role=cache`，留空盘型继承 `disk_type`）；`cloud_cache_disks` 库层约束单实例独占与 `attached_instance_id ON DELETE RESTRICT`：
  * **同区复用与原子建盘**：扩容复用单 `cloud_instances` 意图行，优先 `FOR UPDATE SKIP LOCKED` 认领兼容 `idle` 盘并在其区建机；遇 `ErrDiskInUse` 回 `idle` 冷却 15s（不罚模板），遇 `ErrNotFound` 标 `deleted`，缺货/配额除区回退，重试切换盘/区时换 `request_id`；无可用盘写 `creating` 意图经 `initializeParams` 原子新建，并按 `ListDisks` 周期补确认。
  * **熔断与淘汰**：`Enroll` 同事务清零 `boot_failures` 并刷 `last_used_at`；`boot_failures` 仅计未上线启动失败，**`>= 2` 解绑直转 `deleting`**（运行期损坏靠启动 `e2fsck`/探写自愈、12h 闲置淘汰与手动 `kiln cloud disk delete`）。每轮依序：实例回收 → 策略淘汰（关闭/改规格/改盘型/删区，或非终态盘超 `max_instances` 按 `last_used_at ASC` 淘多余 `idle` 盘，不动挂载盘）→ 删盘 → 扩容 → 孤儿对账；闲置过期归 `retention`（见 [05 [K-CI-STORE]](05-ci-store.md#12-保留期限总表c10)）。
  * **删盘校验与守卫**：`DeleteDisk` 前 `GET` 核验三标签且 `users` 为空（非空重试）；5m 孤儿对账清非库内活跃、无 `users` 且超 `2m` 宽限盘；有非终态盘禁删模板/账号或改项目/集群标签/认证模式；删账号查远端实例与盘（瞬态阻断，鉴权跳过记审计）。
* **GCP 条件 IAM 兼容**：`DiagnoseConnection` 以只读 `ListDisks` 探测 `compute.disks.list`（不将条件磁盘写权限纳入 `testIamPermissions`）；仅账号存在启用缓存盘模板时缺失升级 `failed` 报错，否则标 `unverified` 不阻断。


---

## 3. CI Runner 执行器、按操作源码凭据与签名（原 §8）

### 3.1 环境规范化与执行器

* 统一注入 `TZ=UTC`、`LANG=C.UTF-8`、`umask 022`、`SOURCE_DATE_EPOCH=315532800`、`KILN_WORKSPACE`；不继承 Runner 环境。
* **`host`**：Runner 用户执行（与 Runner 密钥/配置/并发工作区同 UID 边界，见 C2），`PATH = runtime + extra_path + 系统路径`，`HOME`/`TMPDIR` 隔离在 `work/<attempt>/`；Windows 透传系统与 VS/SDK 必需目录变量（含 `CommonProgramFiles*`/`ProgramW6432`），支持 `pwsh`/`powershell`/`cmd`/`bash`/`sh`/`python`，声明 `msvc` 时经 `vswhere`/`vcvarsall.bat` 在 `runtime` 前置 `PATH` 前注入编译环境（锁定 `cmake`/`ninja`/`sccache` 优先）；取消时 Unix `SIGTERM → 10s SIGKILL`、Windows 经 Job Object 清理进程树。
* **`oci`**：每 job 独立容器（digest 固定），runtime 只读挂 `/opt/kiln/rt/<name>`，有 `services` 建独立网络，结束删任务容器/网络/临时卷（15s 强停）；BuildKit 持久化缓存卷见 [05 [K-CI-STORE]](05-ci-store.md#13-gc-机制与-runner-缓存布局)。
* **代理与下载源**：`[proxy.host]`/`[proxy.oci]`（禁 `localhost`/`127.0.0.0/8`/`::1`）仅注入 `network: true` job，大小写同步、不计入 action key；`[runtime_sources]` 见 [05 [K-CI-STORE]](05-ci-store.md#32-挂载并发安装与复用128)，URL 凭据脱敏。
* **失败现场**：支持重跑保留工作区 12h；心跳上报阶段与上传进度（`prepare`/`step`/`upload`/`cleanup`/`complete`）。

### 3.2 按操作签发源码凭据（原 §8.4）

短期 installation token 仅归属单次 git 操作（`contents: read`，单仓库、不续签，用后即 `RevokeGitToken`，失败 ~1h 兜底），**不落盘**：

1. 首调 `FetchSecrets` 兼做版本探测（旧 Server 返回 `Unimplemented` 直接报错要求先升级，不退化）。
2. **源码拉取**：仓库锁内 `cat-file --batch-check` 查 bare 镜像（**仅认 `missing` 为缺失**，异常/不完整即失败，不签发 token）；缺失才签只读 token（隔离宿主 git 配置/netrc），fetch 后吊销，检出校验 `input_digest`。`submodules`（`true`/`recursive`）读 bare `.gitmodules` 做防注入与协议白名单校验（同主机 SSH 转 HTTPS），授权仓 `<repo_id>-sub-auth-*` 按操作签发吊销，公开仓 `<repo_id>-sub-pub-*` 无凭据拉取，经 `os.Root` 写入并限深度与环路。
3. **Step 内 git（本仓历史 / 私有 `repositories`）**：每 job 建临时 unix socket 通道（Unix 0700；Windows `AF_UNIX`），在原 `GIT_CONFIG_COUNT` 后追加条目（非法原值不篡改；清空 `credential.helper` 指向 `kiln-runner git-credential`、`useHttpPath=true`、禁 askpass），并建 `GIT_EXEC_PATH` 镜像（Unix 软链、`git-remote-http(s)/ftp(s)` 替换包装；Windows NTFS 硬链接镜像 `git-remote-*.exe` 免特权）。
   * **防旁路**：包装先查三项认证冲突（URL 用户信息、`-z` 非零长度 `http.extraheader`、libcurl netrc 含主机或 `default`，Windows 含 `_netrc`；非普通文件/超限/超时拒发）；`NETRC`、`HOME` `.netrc`/`_netrc`、`git --exec-path` 与 `PATH` 相对项按原始路径分量解析（`joinRaw`），**禁词法 `Join`/`Clean` 消符号链接或 `..`**；通过后长连接在首次 `get` 触发 `IssueGitToken`，断开即吊销；拒发返回 `quit=1` 防回落个人凭据；
   * `oci` 挂 socket 目录与静态 `kiln-runner`（仅 Linux 同核容器），子 shell 按容器 `git --exec-path` 建镜像；
   * 收尾先停签发再关全部操作（8 并发、总等 30s）；CI sweeper 对账 `gitcred` 与 `attempts` 补发 `AttemptEnded`。

### 3.3 macOS 代码签名与公证（`signing`）

`.p12`（含链，base64）、provisioning profile、notary 凭据均为 secret（推荐放 `refs/tags/v*` environment）。attempt 下建临时 keychain 追加至用户搜索列表末尾（适配 `trustd` 建链，必要时等 31s 重试），暴露 `KILN_KEYCHAIN` 与 `KILN_PROVISIONING_PROFILES`，结束清理（强杀残留由空闲 GC 清理）。


---

## 4. `runner.v1` 协议、日志与认证（原 §9、§7.7–7.8）

完整定义见 `proto/kiln/runner/v1/runner.proto`（`v1` 只增不改，删字段 `reserved`）：

* **认证**：一次性令牌（绑定 pool、`kind=ci`；弹性实例同时绑名称与 `ephemeral`/`spot`）→ ed25519 `Enroll`（返回弹性标记与 `idle_timeout_seconds`/`first_idle_timeout_seconds`/`max_lifetime_seconds`）→ 签名（±60s + 10m 防重放）换 15m HMAC token；吊销返 `RUNNER_REVOKED`（退出码 0）；已吊销且无在途任务才可删（`attempts.runner_name` 保留历史名）。
* **核心 RPC**：`Acquire`（`request_id` 幂等，带能力/容量/缓存/升级状态，返回任务与含 `terminate` 的 `RunnerDirectives`）、`FetchSecrets`、`IssueGitToken`/`RevokeGitToken`（仅 wire `Unavailable` 同 `op_id` 重试）、`Heartbeat`、`AppendLog`（offset 幂等、多形式脱敏、上限 100 MB）、`PrepareUpload`/`PrepareDownload`、`Complete`（上报结果与三阶段耗时 `prepare_ms`/`step_ms`/`upload_ms`、内存峰值、`oom_killed`/`user.oom`、缓存命中 `cache_hits` 落库 `attempts`）、`Retire`（临时 Runner 报 `idle`/`first_idle`/`preempted`/`max_lifetime`，置 drain、实例转 `draining` 并唤醒控制器）。
* **错误码**：`STALE_EPOCH`（立即终止丢弃）、`RUNNER_REVOKED`（退出码 0）、`Unauthenticated`（仅 Server wire 错重认证，网关 401/403 退避）。
* **Outbox 投递**：按 `dedupe_key` 合并，指数退避 20 次标 `dead`（可手动重试）；GitHub 限流按 installation 暂停至恢复时间、不计重试。
