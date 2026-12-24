# 已确认的决定

本文件是 `C1–C23` 和 `D1–D12` 的唯一正文；[AGENTS.md](../AGENTS.md) 只保留每条一行的索引。改动不能违反这些决定。

要改某一条：先和用户确认，再在同一个 PR 中更新本文件和 `AGENTS.md` 的索引。Kiln 的 AI 开发在 PR 的决策记录中声明 `confirmed_decision` 并写明理由，这样的 PR 会暂停（`kiln:hold`）等用户确认（C21）。

## C1–C23 根本决定

| # | 决定 | 带来的简化 |
|---|---|---|
| C1 | Server 在公网小 VPS，Runner 在家里或云上 | webhook 直达，无需隧道；家里断电不影响接收和调度 |
| C2 | 只服务自有私有仓库：只接受自己账号或组织的安装，fork PR 一律丢弃 | 被构建的代码都可信：无需信任分级，`host` executor 可放心用，VM 隔离不是安全前提 |
| C3 | PR 构建 head commit，不构建 `refs/pull/N/merge` | Check Run 挂在 head sha；PR 与分支 push 可共用缓存 |
| C4 | 发布目标：GitHub Release、npm、容器镜像、HTTP 上传（`release.uploads`）；asset 由 `release.assets` 统一打包，各文件类目标共用；不用 SSH，不做 S3；Homebrew 以后再做 | 发布全部由 Server 执行 |
| C5 | Kiln 用 Kiln 构建、测试、打包和发布自己（含依赖 Postgres 的测试） | 需要 `services`；自身 workflow 见 PLAN #21.1 |
| C6 | Runner 与 Server、GitHub、存储、上游下载源的网络连通性由部署方保证；Kiln 不内置第三方镜像列表、不运营下载中转，只按部署方在本机配置的出站代理或下载源端点取包并用仓库锁定的摘要校验（2026-12-22 用户确认） | 不维护公共镜像列表、不替部署方探测选路或托管机房 |
| C7 | 主要语言 Go、TS（Node/Bun/pnpm）和 Rust；Go Windows 产物交叉编译，Rust 按宿主环境原生构建、不做交叉编译（2026-12-24 用户确认） | 内置 importer 支持 Go、Node、pnpm、Bun、Rust；Rust 仅需宿主机 5 个核心组件，无需多 target 交叉 sysroot |
| C8 | 只做 CI，不做 CD，不提供审批或人工门禁（由以后的 CD 模块负责） | environment 只有 ref 策略，满足即执行 |
| C9 | Environment、变量、secret 全在 Kiln 中配置（账号级、仓库级、environment 级），不用 GitHub Settings | 版本化、作用域、审计都在 Server |
| C10 | 日志、产物、缓存、镜像等过程数据只保存 12 小时（服务日志 7 天），只长期保留结果；产物由发布目标保存。Runner 装好的 runtime 是工具，不是过程数据：按版本复用，30 天未用或超过容量上限才删；AI 执行节点同样按仓库的 lockfile 准备任务用的内置 runtime（`requirements.tools`，Go、Node、pnpm、Bun、Rust），与 CI Runner 共用安装和回收的代码，不用宿主机上的版本（2026-11-15、2026-12-24 用户决定） | Server 和 Runner 都不需要长期存储；runtime 每次重新下载、安装浪费时间，也会让结果依赖宿主环境 |
| C11 | 管理员与其 GitHub 账号是同一人：绑定后 GitHub 登录即管理员 | 可关闭 Dashboard 的 admin token 登录 |
| C12 | 默认事件驱动，不在启动或定时全量扫描 | 漏掉的事件靠显式补对账或可选的周期对账 |
| C13 | 只写模块的功能测试和单元测试，不写端到端测试 | 外部系统用进程内替身 |
| C14 | Dashboard 用 GitHub 风格，React + `@primer/react`，内嵌在 kiln-server | 概念、位置、图标与 GitHub Actions 一致（[DESIGN.md](../DESIGN.md)） |
| C15 | AI 执行节点：`kiln-runner` 不改名（称 CI Runner）；AI 任务由常驻在执行机器上的 Orca Server 完成，Kiln 经连接器 `kiln-orca`（TypeScript，现在是常驻服务，将来作为 Orca 插件运行）把任务交给 Orca、接收结果，Orca 内部怎么分工是它自己的事；节点的角色（审计 / 开发）由注册令牌决定，可同时执行多个任务（`max_tasks`）。Agent 是 Codex 或 Claude Code（按仓库为开发、审计选择；完全权限）；独立审计按 Agent 判断：审计 AI 开发的 PR 的 Agent 不能是开发时用过的 Agent。PR 审计结果发布为 PR review。AI 开发的单次执行最长 12 小时；Server 上的过程数据 12 小时后清理；执行机器上审计和开发的 Orca 工作区（连同临时检出、分支）在结果确认、Agent 停止、终端释放之后由连接器回收，开发没有推到远端的改动不特殊处理、照样回收，日志写明（2026-11-10、2026-11-12、2026-11-16、2026-11-17 用户决定）。git 凭据由 Server 按操作签发、用后吊销（2026-11-16、2026-11-18 用户决定，设计见 [08 [K-ORCA]](spec/08-orca.md)）：每个短期 installation token 只属于一次能观察到结束的网络操作——连接器的一次准备仓库或推送，Agent 经 `kiln-orca task exec` 发起的一个 git HTTP(S) 传输（由 `GIT_EXEC_PATH` 放入的传输包装持有，包装到连接器的连接关闭即吊销）——只覆盖这次访问的那一个仓库（读：任务仓库或 `requirements.repositories` 声明、与任务仓库在同一个 installation 的依赖仓库；写：只有任务仓库、只签给开发、推完 attempt 分支即吊销），操作之间不共用、不续签；Server 内存中登记操作（`op_id` 幂等、按 `op_id` 关闭、每操作一枚、关闭和 attempt 失效是终态，交出前在数据库中做最终检查），连接器崩溃或吊销失败时以 token 到期（约 1 小时）自然失效兜底；clone 的 origin 是任务仓库的真实 HTTPS 地址（不含 token），Agent 经 `task exec` 照常 `git fetch origin`；连接器的网络 git 与机器上的 git 配置隔离，执行机器上不需要 git 凭据和身份；PR 只由 Server 创建，Server 推进正式分支、写 PR 时各自签发单仓库的窄 token（`contents: write` / `pull_requests: write`），写完吊销；AI 协议 8 升级时排空在途任务。Agent 只通过 `kiln-orca task` 与 Kiln、Orca 交互，审计和开发用法相同、只有 prompt 不同；结束通知（`worker_done`）也由 `kiln-orca task done` 校验后在 Agent 的进程中发送，连接器不冒充 Agent（2026-11-17 用户决定） | AI 有自己的数据、调度、生命周期和协议，与 CI 只共用代码层面的机制（C20）；一台装了多个 Agent 的 Orca 就能全自动运行；新机器装好 Orca 和 kiln-orca、注册后即可执行 |
| C16 | Runner 升级包发布到 npm（公开），不签名；npm 的 registry、scope、token 按账号在 Kiln 中配置，workflow 只写包的短名；Runner 自己从 npm 查询最新版本、下载核对，管理员在 Runner 详情页按台升级；Runner 本地只留两个版本，由固定的启动器切换和回滚；Server 由用户手动换镜像升级 | Server 不保存升级包、不访问 npm（C10 不变）；`release.npm` 不写凭据 |
| C17 | 合并队列由 Kiln 自己实现（不用平台的 merge queue / auto-merge），写操作由 Server 调平台 API 执行；每个仓库只有一个执行者，每次按最新状态重新判断，允许合并的目标分支由 `.kiln/merge.yml` 的 `branches` 配置、各分支独立排队；现在只接 GitHub，队列只依赖平台接口 | 不需要分支保护；没有"判断"和"执行"之间的异步间隔；以后接其他平台只需实现接口 |
| C18 | 经过 PR 合入发版分支（`tag.branch`，不写时是合并那一刻的默认分支）的 commit 由 Server 按仓库规则（`.kiln/merge.yml` 的 `tag:`）打 tag，并直接规划这个 tag 的发布；合入其他允许合并的分支的合并不打 tag，同一个 commit 随后从发版分支合入时重新裁决；开启 `auto` 的仓库（`required` 须含 `ai-review`）在验证和 AI 审计通过后自动入队 | 发版只需要合并 PR；发布仍然只由 tag 触发 |
| C19 | 需要排队、互斥或按顺序执行的场景（同一对象上的多个写操作、重试、并发事件等），按场景考虑沿用合并队列的做法自己实现：状态在 Postgres 中，每个对象只有一个执行者（advisory lock），不依赖外部平台的队列，也不拆成互相独立的异步任务。"每次按最新状态重新判断"只用于幂等或带条件的写操作（合并带期望的 head、建 tag 时名字被占用会失败）；**没有幂等键的外部写操作（评论、关闭 issue）先写意图、最多尝试一次**：调用前记下"已尝试"，结果不明时不再重试，按之后读到的状态记为完成或"结果未知"交给人（2026-11-09 用户决定）。是否采用看场景，简单的单次通知仍可直接用 outbox | 可控：顺序、重试、失败原因都在一处，可在 Dashboard 中看到；不会因为响应丢失或读到滞后的副本重复评论、重复关闭 |
| C20 | CI 与 AI 在领域上彻底分开：AI 任务不放在 `jobs` / `runs` / `attempts`，有自己的表、调度、生命周期和协议（`airunner.v2`）；Runner 分为共用身份和 CI / AI 各自的表，Dashboard 分成 CI Runner 与 AI Runner 两个入口；两边只共用代码层面的机制（认证、升级、租约工具、日志、CAS、outbox）。CI 求稳，AI 按频繁演进设计（2026-11-10 用户决定） | AI 加任务类型、Agent、改协议时不牵动 CI；CI 的调度和表结构不再有 AI 分支 |
| C21 | AI 开发的设计由开发 Agent 自己完成，不要求人先写好；默认在同一次执行中先设计再开发，一个 PR 完成；Agent 判断一个 PR 完成不了时，先交付设计 PR，审计通过并合并后，Server 自动开始实现、交付实现 PR，审计通过并合并后按完成度关闭 Issue。同一个工作项，复用现有的 PR、审计、返修和合并队列；设计 PR 不关闭 Issue。有疑问的决定不等人确认：Agent 在 PR 中记录决策过程供复盘，经独立审计后照常合并；只有影响已确认的决定（根本决策）时 PR 暂停（`kiln:hold`），由人确认（2026-11-11 用户决定） | 不要求人先写实现设计；能一个 PR 完成的不多一轮 PR，完成不了的先让设计经过独立审计；不新增审计、合并系统或通用工作流 |
| C22 | 领取（Native）或预留（托管）即 `running`：同一事务中选中、`epoch+1`、创建 attempt。Native Runner 领取时签发租约、立即开始执行；托管执行在实际开始前由 attempt 的 `phase` 区分已预留、已提交、已在外部排队，期间占用配额但 `jobs.started_at` 为空、Check Run 显示 queued；Native 与托管经同一个调度核心和原子预留入口（2026-11-11 用户确认） | 不加 job 状态，所有按 `running` 计数的规则（仓库并发、max-parallel、同 key 合并）自动计入预留；同一个 job 不会被两种触发方式各领一次 |
| C23 | AI 开发同一个仓库按完整的工作项串行、跨仓库并行：仓库中有未结束的工作项（从领取到合并或终止，包括等待 CI / 审计 / 合并、返修、受阻、设计合并后的实现）时不领取新的；等待期间不占执行槽位，独立审计照常。合并冲突与审计不通过按 PR 的归属处理：Server 记录的工作项的 PR 自动返修原 PR（解决冲突时把最新 base 合并进来，正式分支只快进），新 head 重新经过 CI 和独立审计后按既有策略入队；第三方 PR 由提交者处理，不派开发任务。归属只按 Server 记录的工作项与 PR，不看作者、分支名或正文标记（2026-11-17 用户决定；设计见 [07 [K-AI-CORE]](spec/07-ai-core.md) / [06 [K-GH-REL]](spec/06-github-release.md)） | Bot PR 之间不再互相冲突；人工或第三方合并引起的冲突不再让自动开发中断，也不需要人重新打标签或重试 |

## D1–D12 架构决策

| # | 决策 | 规格 |
|---|---|---|
| D1–D2 | Server 公网 VPS + Runner 主动出站拉任务 | [02 [K-ARCH-01]](spec/02-arch.md) |
| D3  | Postgres 为唯一状态存储（行锁、`SKIP LOCKED`、advisory lock） | [02 [K-ARCH-01]](spec/02-arch.md) |
| D4–D5 | ConnectRPC + protobuf（`runner.v1` / `airunner.v2` / `api.v1`）；ed25519 + 15 分钟短期 token | [04 [K-CI-EXEC]](spec/04-ci-exec.md)、[08 [K-ORCA]](spec/08-orca.md) |
| D6  | 产物放自有 CAS，OCI 只用于容器镜像 | [05 [K-CI-STORE]](spec/05-ci-store.md) |
| D7  | Workflow 沿用 Actions 写法，表达式只支持规划时可求值子集 | [03 [K-CI-WF]](spec/03-ci-workflow.md) |
| D8  | 业务级外部写操作（正式分支、PR、Check Run、合并/tag、发布等）统一由 Server 执行；连接器仅持窄写 token 推送任务仓库 attempt/checkpoint 分支 | [06 [K-GH-REL]](spec/06-github-release.md)、[08 [K-ORCA]](spec/08-orca.md) |
| D9  | Runner 源码凭据按操作签发只读短期 token、用后吊销 | [04 [K-CI-EXEC]](spec/04-ci-exec.md)、[08 [K-ORCA]](spec/08-orca.md) |
| D10 | Planner 用 Git Trees API 算输入摘要，命中缓存不占 Runner | [03 [K-CI-WF]](spec/03-ci-workflow.md) |
| D11 | 有效 epoch 的结果至多提交一次（租约 + epoch），不保证物理进程在断网/租约过期时严格互斥；副作用 job 须声明 `effects: true` 且本身仍须幂等 | [04 [K-CI-EXEC]](spec/04-ci-exec.md) |
| D12 | npm 与容器镜像推送全部由 Server 执行，凭据不下发 Runner | [06 [K-GH-REL]](spec/06-github-release.md) |
