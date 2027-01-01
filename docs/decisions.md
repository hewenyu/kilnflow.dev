# 已确认的决定

本文件是 `C1–C24` 和 `D1–D12` 的唯一正文；[AGENTS.md](../AGENTS.md) 只保留每条一行的索引。改动不能违反这些决定。

要改某一条：先和用户确认，再在同一个 PR 中更新本文件和 `AGENTS.md` 的索引，并在决策记录中声明 `confirmed_decision` 写明理由。

## C1–C24 根本决定

| # | 决定 | 带来的简化 |
|---|---|---|
| C1 | Server 在公网小 VPS，Runner 在家里或云上 | webhook 直达，无需隧道；家里断电不影响接收和调度 |
| C2 | 只服务自有私有仓库：只接受自己账号或组织的安装，fork PR 一律丢弃 | 被构建的代码都可信：无需信任分级，`host` executor 可放心用，VM 隔离不是安全前提 |
| C3 | PR 构建 head commit，不构建 `refs/pull/N/merge` | Check Run 挂在 head sha；PR 与分支 push 可共用缓存 |
| C4 | 发布目标：GitHub Release、npm、容器镜像、HTTP 上传（`release.uploads`）；asset 由 `release.assets` 统一打包，各文件类目标共用；不用 SSH，不做 S3；Homebrew 以后再做 | 发布全部由 Server 执行 |
| C5 | Kiln 用 Kiln 构建、测试、打包和发布自己（含依赖 Postgres 的测试） | 需要 `services`；自身 workflow 见 PLAN #21.1 |
| C6 | Runner 与 Server、GitHub、存储、上游下载源的网络连通性由部署方保证；Kiln 不内置第三方镜像列表、不运营下载中转，只按部署方在本机配置的出站代理或下载源端点取包并用仓库锁定的摘要校验（2026-12-22 用户确认） | 不维护公共镜像列表、不替部署方探测选路或托管机房 |
| C7 | 主要语言 Go、TS（Node/Bun/pnpm）和 C++（CMake/Ninja/sccache），Runner 原生支持 macOS、Linux 与 Windows（host executor，Windows 支持声明式 MSVC 环境激活与 Git 子模块检出），亦支持跨平台交叉编译 | importer 内置支持 Go、Node、pnpm、Bun、CMake、Ninja、sccache（覆盖 darwin/linux/windows） |
| C8 | 只做 CI，不做 CD，不提供审批或人工门禁（由以后的 CD 模块负责） | environment 只有 ref 策略，满足即执行 |
| C9 | Environment、变量、secret 全在 Kiln 中配置（账号级、仓库级、environment 级），不用 GitHub Settings | 版本化、作用域、审计都在 Server |
| C10 | 日志、产物、缓存、镜像等过程数据只保存 12 小时（服务日志 7 天），只长期保留结果；产物由发布目标保存。Runner 装好的 runtime 是工具，按版本复用，30 天未用或超过容量上限才删 | Server 和 Runner 都不需要长期存储；runtime 每次重新下载、安装浪费时间，也会让结果依赖宿主环境 |
| C11 | 管理员与其 GitHub 账号是同一人：绑定后 GitHub 登录即管理员 | 可关闭 Dashboard 的 admin token 登录 |
| C12 | 默认事件驱动，不在启动或定时全量扫描 | 漏掉的事件靠显式补对账或可选的周期对账 |
| C13 | 只写模块的功能测试和单元测试，不写端到端测试 | 外部系统用进程内替身 |
| C14 | Dashboard 用 GitHub 风格，React + `@primer/react`，内嵌在 kiln-server；面向国际开源用户保留中英双语与 `page/` 站点，`AdminService` + `cmd/kiln` CLI 作为 AI Agent 完整控制面（`CLI >= Web`） | 概念、位置、图标与 GitHub Actions 一致（[DESIGN.md](../DESIGN.md)）；CLI 覆盖全量操作 |
| C15 | Kiln（`kiln-server` 与 `kiln-runner`）专注 CI、多目标发布、合并队列与自动打 tag，不内置 AI 开发或 AI 审计（AI 与沙箱算力作为外部独立系统解耦演进） | CI 保持精简稳定；AI 算力按独立系统演进 |
| C16 | Runner 升级包发布到 npm（公开），不签名；npm 的 registry、scope、token 按账号在 Kiln 中配置，workflow 只写包的短名；Runner 自己从 npm 查询最新版本、下载核对，管理员在 Dashboard 按台升级（刚需；自动回滚非刚需，本地留两个版本兜底）；Server 由用户手动换镜像升级 | Server 不保存升级包、不访问 npm（C10 不变）；`release.npm` 不写凭据 |
| C17 | 合并队列由 Kiln 自己实现（不用平台的 merge queue / auto-merge），写操作由 Server 调平台 API 执行；每个仓库只有一个执行者，每次按最新状态重新判断，允许合并的目标分支由 `.kiln/merge.yml` 的 `branches` 配置、各分支独立排队；现在只接 GitHub，队列只依赖平台接口 | 不需要分支保护；没有"判断"和"执行"之间的异步间隔；以后接其他平台只需实现接口 |
| C18 | 经过 PR 合入发版分支（`tag.branch`，不写时是合并那一刻的默认分支）的非 fork commit（无 `release:skip`，无论合并者是人或机器人）由 Server 按仓库规则（`.kiln/merge.yml` 的 `tag:`）打 tag，并直接规划这个 tag 的发布；合入其他允许合并的分支的合并不打 tag，同一个 commit 随后从发版分支合入时重新裁决；开启 `auto: true` 的仓库须配置非空 `required`，验证通过后自动入队 | 发版只需要合并 PR；发布仍然只由 tag 触发 |
| C19 | 需要排队、互斥或按顺序执行的场景（同一对象上的多个写操作、重试、并发事件等），按场景考虑沿用合并队列的做法自己实现：状态在 Postgres 中，每个对象只有一个执行者（advisory lock），不依赖外部平台的队列，也不拆成互相独立的异步任务。"每次按最新状态重新判断"只用于幂等或带条件的写操作（合并带期望的 head、建 tag 时名字被占用会失败）；**没有幂等键的外部写操作（评论、关闭 issue）先写意图、最多尝试一次**：调用前记下"已尝试"，结果不明时不再重试，按之后读到的状态记为完成或"结果未知"交给人（2026-11-09 用户决定）。是否采用看场景，简单的单次通知仍可直接用 outbox | 可控：顺序、重试、失败原因都在一处，可在 Dashboard 中看到；不会因为响应丢失或读到滞后的副本重复评论、重复关闭 |
| C20 | （已退役）原“CI 与 AI 领域拆分”随内置 AI 卸载废止；Server 保留共用、CI、合并与组装边界，由 `internal/archtest` 强制校验 | 保留三领域与组装层边界 |
| C21 | （已退役）内置 AI 开发已卸载，并入 C15 独立解耦策略 | 不再内置 AI 开发子系统 |
| C22 | （已退役）原“托管池预留与 attempt phase 分阶段”已废止；CI 执行统一由 Native Runner（含多云弹性 Spot/按需临时 Runner）领取并立即进入 `running`，同事务完成选中、`epoch+1`、建 attempt 与签发租约（2026-12-29 用户确认） | 单一 Native 领取与判活路径，不再维护托管池抽象、分阶段状态机与未开始特判 |
| C23 | （已退役）合并队列不再保留 `DevOwner` AI 冲突接管接口，PR 合并冲突统一出队并评论请提交者处理 | 冲突处理单一路径，接口更简洁 |
| C24 | 每台 Runner（常驻、按需、Spot）同一时刻仅执行 1 个 Job，常驻与弹性机统一按同一公式向当前 Job 释放整机可分配资源（`resources` 仅作准入与选型请求，不作单机切片限额）；云模板默认按标称套餐匹配（保留实测护栏与 `strict: true` 严格模式）；已就绪任务有空闲机或配额内可扩容云机即并行执行，不设人为延迟让位、串行复用拦截或矩阵 `max-parallel` 限流（2026-12-30/31 用户确认） | 消除单机多任务记账、常驻/弹性 OCI 配额分叉、延迟让位、串行复用门槛与矩阵级并发限流，调度与扩容收口为单一并行路径 |

## D1–D12 架构决策

| # | 决策 | 规格 |
|---|---|---|
| D1–D2 | Server 公网 VPS + Runner 主动出站拉任务 | [02 [K-ARCH-01]](spec/02-arch.md) |
| D3  | Postgres 为唯一状态存储（行锁、`SKIP LOCKED`、advisory lock） | [02 [K-ARCH-01]](spec/02-arch.md) |
| D4–D5 | ConnectRPC + protobuf（`runner.v1` / `api.v1`）；ed25519 + 15 分钟短期 token | [04 [K-CI-EXEC]](spec/04-ci-exec.md) |
| D6  | 产物放自有 CAS，OCI 只用于容器镜像 | [05 [K-CI-STORE]](spec/05-ci-store.md) |
| D7  | Workflow 沿用 Actions 写法，表达式只支持规划时可求值子集 | [03 [K-CI-WF]](spec/03-ci-workflow.md) |
| D8  | 业务级外部写操作（正式分支、PR、Check Run、合并/tag、发布等）统一由 Server 执行 | [06 [K-GH-REL]](spec/06-github-release.md) |
| D9  | 拉源码保持操作级短期只读 token、用后即吊销；Step 内 Git 鉴权收口为 job 级单仓只读 token + 标准 `git credential-store`、job 结束即删文件并吊销（2026-12-31 用户确认） | [04 [K-CI-EXEC]](spec/04-ci-exec.md) |
| D10 | Planner 用 Git Trees API 算输入摘要，命中缓存不占 Runner | [03 [K-CI-WF]](spec/03-ci-workflow.md) |
| D11 | 有效 epoch 的结果至多提交一次（租约 + epoch），不保证物理进程在断网/租约过期时严格互斥；副作用 job 须声明 `effects: true` 且本身仍须幂等 | [04 [K-CI-EXEC]](spec/04-ci-exec.md) |
| D12 | npm 与容器镜像推送全部由 Server 执行，凭据不下发 Runner | [06 [K-GH-REL]](spec/06-github-release.md) |
