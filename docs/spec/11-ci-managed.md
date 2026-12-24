# 11 [K-CI-MANAGED] 托管池、Provider 契约与一次性 Runner

* **关联红线**：Git `AGENTS.md` C1、C9、C19、C20、C22
* **依赖规格**：[04 [K-CI-EXEC]](04-ci-exec.md)（托管阶段与本地判活边界见它的 #2.3）
* **代码**：`internal/server/ci/managed`、`internal/cloudbuild`、`internal/runner`（`attempt`）

> **导读与核心不变量**： 本页定义把预留到托管池的 CI job 交给外部平台执行的契约。
>
> 1. **平台只负责起一个一次性 Runner**：Server 不把 step 翻译成平台的语法，执行语义与 Native 相同。
> 2. **同一次 attempt 至多提交一次（C19）**：结果不明时不重提，只对账。
> 3. **Server 不在本地判定已提交的执行是否活着（I11）**：只按平台的观察结束它。

托管 job 由平台起的一次性 Runner（`kiln-runner attempt`）执行，取到 `JobSpec` 之后的代码与 Native 相同；它总是开启 BuildKit，接哪些 job 由池声明的能力决定。

* **attempt token**：`kiln-attempt-<attempt>-<随机串>`，Server 只存 SHA-256。只能调自己那一次 attempt 的执行接口，不能 `Enroll`、`Authenticate`、`Acquire`，也不能调旧版 Runner 的 `FetchCredentials`（源码凭据只经 `IssueGitToken` 按操作签发、随 attempt 结束吊销）；attempt 结束时作废（不论是 `Complete` 还是对账结束的）。`StartAttempt` 校验平台、在 job 行锁内检查取消（已请求取消时不标记开始、返回 `cancelled`，一次性 Runner 直接退出由对账收敛）、返回 `JobSpec` 并把 attempt 置为 `running`（`unknown` 也接受）。
* **Provider 契约**：`Platforms`（声明支持的 linux 平台）、`Account`（声明凭据对应的平台账号身份）、`MaxTimeout`（声明平台单次执行最长时限，扣除余量后纳入调度匹配，如 Cloud Build 的 24 小时对应 job 最长 1425 分钟）、`Submit`（每次提交持久化独有随机标记 `kiln-a<attempt>-e<epoch>-<随机>`，至多一次）、`Observe`（按平台标识，没有时按持久化标记；查到多个候选时返回歧义错误而非盲选旧构建）、`Cancel`。只有 `RejectedError`（平台明确没有创建）让 job 按 infra 错误重排并暂停该池 5 分钟；其余错误转 `unknown`。
* **派发**：`Reserve` → `MarkSubmitting`（存 token 摘要与提交标记、清空租约）→ `Submit` → `MarkQueued`。写提交意图的事务持有池的 advisory lock，并在锁内重新读取池的配置，`Submit` 只用这一份；保存、删除池也在这把锁之下，所以提交与之后的对账用的是同一份配置。提交前按读到的配置用调度的同一套规则复核 job，并核对池中已在途执行数未达 `MaxConcurrent`：池已停用、删除、并发已满，或者 job 的平台、能力、资源不再符合它时，撤销预留（`Release`），job 按原排队位置重新调度。已启用池的暂停到期、月预算跨 UTC 月初恢复以及候选行锁竞争跳过后，派发循环按最早重试时间自动定时唤醒。
* **对账**（每 15 秒独立循环运行，不被慢提交阻塞；只看越过预留、未结束的 attempt）：停在 `submitting` 超过提交时限的转 `unknown`；按标记查到的补记平台标识；取消传给平台（取消调用失败时不跳过 `Observe`，平台已终态时照常收敛）；平台上已结束而没有 `Complete` 的由 `FinishObserved` 结束：一次性 Runner 没取走过任务的可以重排，取走过的 `effects` job 不自动重试（在结束事务内按 `exec_started_at` 判断）。提交 5 分钟后仍查不到的按不存在处理；但一次性 Runner 已经取走任务的不因查不到而结束，从它开始执行算起（排队的时间不算）超过 job 时限加余量仍没有结果，再按丢失结束。
* **池**（表 `ci_managed_pools`）：只接 `oci` executor 的 linux job（且须在 Provider 支持的平台内），`pool:` 可以指向它的 key；托管机器结束后即回收，不具备 `keep_workspace` 能力，调度与提交前复核均不接受 `keep_on_failure=true` 的 job，重跑勾选“失败时保留工作区”时对仅匹配托管池的任务在提交前报错并提示限制。凭据信封加密，AAD 绑定 key。每月用量按执行区间与当前 UTC 自然月的交集估算，达到 `monthly_minutes` 后不接 job。有未结束 attempt 的池不能删除；有已提交未结束的，不能改 Provider、配置或换到其他账号的凭据，但允许在目标不变时轮换同一账号的新凭据以恢复失效后的对账。
* **`gcp-cloudbuild`**：一次执行是一个 build、一个 step，job 容器是它的兄弟容器；只有 `linux/amd64`。
