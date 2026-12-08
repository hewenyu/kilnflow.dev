# 04 [K-CI-EXEC] CI Job 生命周期、统一调度、Runner 执行器与协议

* **关联红线**：Git `AGENTS.md` C2、C3、C15、C20、C22；D2、D4、D5、D9、D11
* **依赖规格**：[02 [K-ARCH-01]](02-arch.md)、[03 [K-CI-WF]](03-ci-workflow.md)、[05 [K-CI-STORE]](05-ci-store.md)
* **旧章节映射**：`PLAN §6`、`§7.1/7.5–7.8`、`§8`（除 GC）、`§9`、`§14`、`§17.1`、`§32`

> **导读与核心不变量**： 本页定义 CI 任务的完整执行闭环：Job 状态机、租约 + epoch 围栏、Native 与托管执行共用的原子调度核心（C22）、`kiln-runner` 执行器与按操作源码凭据，以及 `runner.v1` 协议。
>
> 1. **每个 job 至多提交一次结果（D11）**：所有状态变更带 `epoch = $2 AND state = 'running'`；过期上报一律 `STALE_EPOCH`。
> 2. **领取或预留即** **`running`（C22）**：同事务选中、`epoch+1`、创建 attempt；未真正开始前 `jobs.started_at IS NULL`。
> 3. **AI 永不混入 CI**：`jobs` 只承载 CI `normal` 与 `publish` job；CI 调度快照只读 `ci_runners`，`runner.v1` 拒绝 AI 节点。


---

## 1. CI Job 生命周期与状态机（原 §6）

### 1.1 状态与就绪判定

* **非终态**：`waiting`、`pending`、`running`；**终态**：`succeeded`、`failed`、`timed_out`、`cancelled`、`skipped`。
* **就绪判定**（上游全部 `succeeded` 或无上游且 run 为 `active` 时，单事务按序首条命中）：


  1. 计算 `action_key`（含已确定的上游 manifest digest；发布 job 跳过缓存直达第 4 步）；
  2. 可缓存（`cache: true`、非 `effects`、非 `force_execute`）且 `action_cache` 命中非 suspect 条目 → 直接 `succeeded`（记 `cached_from_job_id`，不占 Runner、不下发 secret）；
  3. 可缓存且存在同 `action_key`、非 `force_execute` 的 `pending`/`running` job → 保持 `waiting`、`follows_job_id` 指向之（**同 key 合并**；被跟随者成功则同事务成功，失败则清空 `follows_job_id` 重新判定，**不继承失败**）；
  4. 否则 → `pending`，进程内唤醒 Acquire 长轮询。
* **Run 结论**：有 `failed`/`timed_out` → `failure`；否则有 `cancel_reason != fail_fast` 的 `cancelled` → `cancelled`；否则 `success`（`skipped` 不影响）。PR run 结束同事务写 outbox `pr.verified`。

### 1.2 租约、epoch、加锁顺序与时间参数

* **加锁顺序（防死锁铁律）**：


  1. 并发组 advisory lock（按 `(repo_id, concurrency_key)` 排序）；
  2. `runs` 行锁（ID 升序）；
  3. `jobs` 行锁（ID 升序）。 （预留入口单独只锁触发方资源 → 候选 `FOR UPDATE SKIP LOCKED` → 仓库配额 advisory lock 升序；死锁/序列化重试最多 5 次。）
* **核心时间参数**：心跳间隔 `min(5s, lease_ttl/4)`、`lease_ttl = 60s`（可配）、长轮询 `25s`、`runner_max_disconnected = 10m`（`effects` job 为 `lease_ttl`）、Server 启动租约顺延宽限 `2 × lease_ttl`、默认 `job_timeout = 60m`、`cancel_grace = 30s`、`infra_retry_max = 2`（最多 3 次 attempt，仅 `infra.*` 重试；`user`/`timeout` 不重试）。
* **并发组与取消**：`cancel-in-progress: true` 取消组内未结束旧 run；默认 `false` 保留最多 1 个执行 + 1 个 `queued`（取代旧排队 run）；PR 关闭或分支删除自动取消对应未结束 run（tag 删除不取消，由发布阶段 A 校验 tag）。
* **重跑（4 种模式）**：仅终态 run 可重跑（`current_rerun + 1`）——重跑失败 job（成功且产物仍在 CAS 的沿用 `reused_from_job_id`）、重跑单个 job 及下游（上次成功则设 `force_execute`）、全部重跑、全部重跑跳过缓存；GitHub 触发的重跑按 `(run_id, delivery_id)` 幂等；清理与重跑在 run 行锁下互斥。
* **`effects: true`** **副作用 job 与 D11 边界**：租约 + `epoch` 只保证**有效 epoch 的结果至多提交一次**，不保证断网或租约过期时旧进程与新 attempt 在物理执行上严格互斥。`effects: true` 永不缓存、不合并，且 `current_step >= 0`（已开始 step）后遇 infra 错误或失联**绝不自动重试**（直接 `failed` 交人确认），但这只是降低重复概率而无法提供严格一次执行，**外部副作用本身仍须幂等**。


---

## 2. 统一 CI 调度核心（原 §14 + §32，C22）

`internal/server/ci/scheduler` 为协议无关调度核心（不依赖 `gen/`/Connect/云 SDK），Native 领取（`runnerapi`）与托管执行预留共享唯一原子入口 `scheduler.Reserve`；托管池的快照、提交和对账由 `internal/server/ci/managed` 负责（#2.4）。

### 2.1 排队全序与无队首阻塞

* **唯一队列顺序**：`ORDER BY priority DESC, created_at, queued_at, id`（对应部分索引 `jobs_pending`）。
  * `priority`：tag push = `3`，默认分支 push = `2`，其他 = `1`。
  * `created_at` 为同次规划/重跑插入 job 时的数据库事务时间 `now()`（同一 Run 的后继 job 继承该时间，先开始规划的 Run 优先，不声称严格按 `COMMIT` 完成顺序排队；重跑按重跑事务时间；重试/撤销预留保留原 `created_at`）。
* 每页 `LIMIT 300 FOR UPDATE SKIP LOCKED`，按 `(priority, created_at, queued_at, id)` 游标翻页，不发生队首阻塞；单个 job 生成 `JobSpec` 失败只将该 job 置 `failed`，不回滚整批。

### 2.2 硬约束、择优与延迟调度

* **硬约束**：资源可用（active、未 drain）→ `pool` → 平台与 executor（`host` 仅原生平台，`oci` 仅 `linux/*`）→ 能力（`buildkit`/`signing`/`services`/`effects`）→ 独占（引用 secret 的 `host` job 独占 Runner）→ 槽位（`max_jobs` / `MaxConcurrent`）→ 资源装箱（Native 按静态容量减账本，默认 1 CPU / 1GiB）→ 仓库 `max_concurrency`（默认 8，含托管预留，不含 AI）→ 矩阵 `max-parallel`。
* **预过滤超集不变量（I7）**：SQL 预过滤条件与核心判定共用 `accepts`，SQL 绝不排除核心可接受的 job。
* **确定性择优**：Native 优先于托管池 → `ready` 优先于 `degraded` → 放下后剩余空闲多者优先（Native 先 CPU 后内存，托管按剩余槽位）→ ID/Key 打破并列。
* **延迟调度（`SchedDelay = 10s`）**：存在严格更优的在线空闲资源时先跳过并写 `last_skip_reason`（并列时不让）；排队超过 10 秒不再跳过。

### 2.3 托管执行分阶段（C22）与本地判活边界

`attempts` 以 `phase ∈ {reserved, submitting, queued, running, unknown}` 区分托管阶段（Native 约束恒为 `running`）：

* **`jobs.started_at`** **非空当且仅当已实际开始**（`reserved`/`submitting`/`queued` 时为空，Check Run 显示 `queued`）。
* **本地判活唯一边界（I11）**：`lease_expires_at` 仅对 Native `running` 与托管 `reserved` 非空；启动顺延租约、失联扫描、超时判定共用同一 SQL 条件 `locallyLeasedJobs` 且锁后复查，**绝不对可能已在外部运行的托管 attempt 自动判失联或超时重排**。
* `reserved` 撤销（`Release`）保持 `created_at`/`queued_at` 不变、`attempt_count - 1`；`submitting`/`unknown` 遇 infra 错误转 `unknown` 等待对账，不自动重提（I5）。

### 2.4 托管池与 Provider

托管 job 由平台起的一次性 Runner（`kiln-runner attempt`）执行，取到 `JobSpec` 之后的代码与 Native 相同。

* **attempt token**：`kiln-attempt-<attempt>-<随机串>`，Server 只存 SHA-256。只能调自己那一次 attempt 的执行接口，不能 `Enroll`、`Authenticate`、`Acquire`；`FinishObserved` 结束 attempt 时作废。`StartAttempt` 校验平台、返回 `JobSpec` 并把 attempt 置为 `running`（`unknown` 也接受）。
* **Provider 契约**：`Submit`（同一个标记 `kiln-a<attempt>-e<epoch>` 至多一次）、`Observe`（按平台标识，没有时按标记）、`Cancel`。只有 `RejectedError`（平台明确没有创建）让 job 按 infra 错误重排并暂停该池 5 分钟；其余错误转 `unknown`。
* **派发**：`Reserve` → `MarkSubmitting`（存 token 摘要、清空租约）→ `Submit` → `MarkQueued`。
* **对账**（每 15 秒，只看越过预留、未结束的 attempt）：停在 `submitting` 超过提交时限的转 `unknown`；按标记查到的补记平台标识；取消传给平台；平台上已结束而没有 `Complete` 的由 `FinishObserved` 结束。没有执行过的（提交 5 分钟后仍查不到、排队过期）可以重排；执行过的 `effects` job 不自动重试。
* **池**（表 `ci_managed_pools`）：只接 `oci` executor 的 linux job，`pool:` 可以指向它的 key。凭据信封加密，AAD 绑定 key。每月用量按执行时长估算，达到 `monthly_minutes` 后不接 job。有未结束 attempt 的池不能删除。
* **`gcp-cloudbuild`**：一次执行是一个 build、一个 step，job 容器是它的兄弟容器；只有 `linux/amd64`。


---

## 3. CI Runner 执行器、按操作源码凭据与签名（原 §8）

### 3.1 环境规范化与执行器

* 每个 job 统一注入 `TZ=UTC`、`LANG=C.UTF-8`、`umask 022`、`SOURCE_DATE_EPOCH=315532800`、`KILN_WORKSPACE`；不继承 Runner 进程环境。
* **`host`**：Runner 用户执行，`PATH = runtime + extra_path + 系统路径`，`HOME`/`TMPDIR` 隔离在 `work/<attempt>/`，结束杀进程树（SIGTERM → 10s SIGKILL）。
* **`oci`**：每 job 独立容器（digest 固定镜像），runtime 只读挂 `/opt/kiln/rt/<name>`，有 `services` 时建独立网络，结束删容器/网络/卷（15s 强制停止）。
* **代理**：`[proxy.host]` 与 `[proxy.oci]`（禁止 `localhost`/`127.0.0.0/8`/`::1`）仅注入 `network: true` 的 job，大小写同步设置，不计入 action key，代理密码按 secret 脱敏。
* **失败现场**：支持“重跑并保留现场”保留工作区 12 小时；心跳上报执行阶段与上传进度（`prepare`/`step`/`upload`/`cleanup`/`complete`）。

### 3.2 按操作签发源码凭据（原 §8.4）

每个短期 installation token 仅归属一次可观测结束的网络 git 操作（`contents: read`，单仓库，不续签，用后立即 `RevokeGitToken`，失败以 \~1h 到期兜底），**不写任何凭据文件**：

1. 执行首个 RPC 为 `FetchSecrets`（同时做版本探测，旧 Server 返回 `Unimplemented` 时明确报错要求先升级 Server，绝不退化到 job 级 token）。
2. **源码拉取**：仓库锁内用 `cat-file --batch-check` 检查 bare 镜像（**只认** **`missing`** **行为缓存缺失**，命令失败、被信号终止或输出不完整一律按本地镜像检查失败，绝不签发 token）；仅缓存缺失时签发任务仓库只读 token（环境与宿主 git 配置/netrc 彻底隔离），fetch 退出后立即吊销；检出后校验 `input_digest` 与 Planner 一致。
3. **Step 内 git（本仓历史 / 私有依赖** **`repositories`）**：每 job 建 0700 临时 unix socket 凭据通道，按 git 规则在已有 `GIT_CONFIG_COUNT` 后追加条目（非法原值不篡改、保留 git 原生拒绝；仅清空 `credential.helper` 并指向 `kiln-runner git-credential`、`useHttpPath=true`、禁用 askpass，不覆盖其余环境 git 配置），并建 `GIT_EXEC_PATH` 镜像目录（`git-remote-http(s)/ftp(s)` 替换为传输包装）。
   * **防旁路路径/配置等价护栏**：传输包装先执行三项认证冲突检查（URL 用户信息、`-z` 原始值非零长度的 `http.extraheader`——仅零长度才算清空、libcurl 读取的各 netrc 含主机名或 `default`；`netrc` 非普通文件、超大小上限或读超时一律按无法检查的冲突拒绝）；`NETRC`、`HOME`/账户主目录 `.netrc`、`git --exec-path` 助手与 `PATH` 相对项必须按实际消费者（`/bin/sh`/`git`/`libcurl`）的原始路径分量解析（`joinRaw`），**禁止提前词法** **`Join`/`Clean`** **消掉符号链接或** **`..`**；检查通过后再经通道开操作并保持长连接，首次 `get` 触发 `IssueGitToken`，连接关闭即吊销；不给凭据时回答 `quit=1` 阻止回落个人凭据；
   * `oci` 将 socket 目录与静态链接 `kiln-runner` 挂载进容器，启动脚本在子 shell 中清理可能残留的外层 `kiln-orca`/`kiln` 私有变量并按容器内 `git --exec-path` 建镜像（仅限 Linux 同核容器 + 静态 `kiln-runner`）；
   * job 收尾先停签发并关闭全部打开操作（最多 8 并发、总等 30s）；CI sweeper 周期对账 `gitcred` 登记与 `attempts`，补发漏掉的 `AttemptEnded` 失效通知。

### 3.3 macOS 代码签名与公证（`signing`）

证书 `.p12`（含链，base64）、provisioning profile、notary 凭据均为 secret（推荐放 `refs/tags/v*` 的 environment）。Runner 在 attempt 下建临时 keychain 并追加至用户搜索列表末尾（适配 `trustd` 建链，必要时等 31s 重试），装入 profile，暴露 `KILN_KEYCHAIN` 与 `KILN_PROVISIONING_PROFILES`，结束清理（强杀残留由空闲 GC 清理）。


---

## 4. `runner.v1` 协议、日志与认证（原 §9、§7.7–7.8）

完整定义以 Git `proto/kiln/runner/v1/runner.proto` 为准（同一 `v1` 只增不改，删除字段 `reserved`）：

* **认证**：一次性注册令牌（绑定 pool 与 `kind=ci`）→ Runner 生成 ed25519 密钥 `Enroll` → 签名（±60s + 10 分钟防重放随机数）换 15 分钟 HMAC access token；吊销立即生效（返回 `RUNNER_REVOKED`，Runner 以退出码 0 退出不再被服务拉起）；已吊销且无在途任务才可删除（`attempts.runner_name` 保留历史名）。
* **核心 RPC**：`Acquire`（`request_id` 幂等，带能力/容量/缓存/升级状态，返回任务与指令）、`FetchSecrets`、`IssueGitToken` / `RevokeGitToken`（仅对 Server wire `Unavailable` 同 `op_id` 重试，其余不重放且关闭原 op）、`Heartbeat`、`AppendLog`（按 offset 幂等，Runner 端多形式脱敏，单日志上限 100 MB）、`PrepareUpload` / `PrepareDownload`、`Complete`。
* **错误码**：`STALE_EPOCH`（立即终止丢弃）、`RUNNER_REVOKED`（退出码 0）、`Unauthenticated`（仅对 Server wire 错误重新认证，网关 401/403 按暂时错误退避）。
* **Outbox 投递**：按 `dedupe_key` 合并，指数退避 20 次标 `dead`（可手动重试）；GitHub 限流按 installation 暂停至恢复时间、不计重试次数。
