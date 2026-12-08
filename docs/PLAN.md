# Kiln 设计索引

品牌名 Kiln（窑，烧制产物的地方），仓库名 kilnflow.dev。本文件是索引：设计规格在 [spec/](spec/02-arch.md)，已确认的决定在 [decisions.md](decisions.md)，决策的原因和被否决的方案在 [.agents/notes/](../.agents/notes/README.md)。各类文档的分工见 [AGENTS.md](AGENTS.md)。

## 一、规格目录

按阅读顺序。编号和逻辑 ID（`K-*`）是稳定的引用名，代码注释和 PR 可以直接写 `K-ORCA`。

| 规格 | 范围 |
|---|---|
| [02 [K-ARCH-01]](spec/02-arch.md) | 系统架构、术语、C20 领域边界、数据归属、安全与凭据模型、测试分层 |
| [03 [K-CI-WF]](spec/03-ci-workflow.md) | Workflow 语义、Kiln 特有字段、规划时表达式、`runtimes.lock` 与 Planner |
| [04 [K-CI-EXEC]](spec/04-ci-exec.md) | CI Job 生命周期、租约与 epoch、统一调度（C22）、Runner 执行器、源码凭据与 `runner.v1` |
| [05 [K-CI-STORE]](spec/05-ci-store.md) | CAS 存储、12 小时保留与 GC、action key 缓存、Runtime 体系与 CI Runner 自升级（C10、C16） |
| [06 [K-GH-REL]](spec/06-github-release.md) | GitHub 事件与对账、Check Run、多目标发布、合并队列（C17）、自动打 tag 与自动入队（C18）、外部写操作至多一次（C19） |
| [07 [K-AI-CORE]](spec/07-ai-core.md) | AI 任务领域、仓库配置、独立审计、开发工作项状态机与返修（C21、C23） |
| [08 [K-ORCA]](spec/08-orca.md) | Orca 执行节点、`kiln-orca` 连接器、恢复与工作区回收、`airunner.v2`、受管理工具链、按操作 git 凭据（C15） |
| [10 [K-PRODUCT]](spec/10-product.md) | 产品定位、用户场景与 Dashboard 信息架构 |
| [11 [K-CI-MANAGED]](spec/11-ci-managed.md) | 托管池、Provider 契约、attempt token、提交与对账、一次性 Runner |

面向使用者的手册不在 `spec/`：workflow 语法见 [WORKFLOW.md](WORKFLOW.md)，部署与使用见 [DEPLOY.md](DEPLOY.md)，上传协议见 [UPLOAD-PROTOCOL.md](UPLOAD-PROTOCOL.md)，Dashboard 的视觉与组件契约见 [DESIGN.md](../DESIGN.md)，界面多语言见 [I18N.md](I18N.md)。

## 二、`PLAN #x.y` 映射

代码注释和提交说明中的 `PLAN #x.y`（也写作 `PLAN §x.y`）按下表找到现在的规格；各规格开头的"旧章节映射"给出更细的小节对应。新写的引用用规格的逻辑 ID。

| PLAN 章节 | 内容 | 现在的位置 |
|---|---|---|
| #0、#1.1–#1.3 | 摘要、背景、目标与范围 | [10 [K-PRODUCT]](spec/10-product.md)、[02 [K-ARCH-01]](spec/02-arch.md) |
| #1.4 | 已确认的决定 `C1–C23` | [decisions.md](decisions.md) |
| #2、#3 | 术语、总体架构（`D1–D12`） | [02 [K-ARCH-01]](spec/02-arch.md)；`D1–D12` 正文在 [decisions.md](decisions.md) |
| #4 | 构建配置规范 | [03 [K-CI-WF]](spec/03-ci-workflow.md)（语义）、[WORKFLOW.md](WORKFLOW.md)（用户语法手册） |
| #5 | 领域模型与数据库 | [02 [K-ARCH-01]](spec/02-arch.md)（归属）；表结构以 `migrations/` 为准 |
| #6 | Job 生命周期 | [04 [K-CI-EXEC]](spec/04-ci-exec.md) |
| #7 | Server 详细设计 | [06 [K-GH-REL]](spec/06-github-release.md)（#7.2–#7.3）、[03 [K-CI-WF]](spec/03-ci-workflow.md)（#7.4）、[04 [K-CI-EXEC]](spec/04-ci-exec.md)（#7.1、#7.5–#7.8） |
| #8 | Runner 详细设计 | [04 [K-CI-EXEC]](spec/04-ci-exec.md)（执行器、凭据、签名）、[05 [K-CI-STORE]](spec/05-ci-store.md)（GC）、[DEPLOY.md](DEPLOY.md)（操作） |
| #9 | 通信协议（`runner.v1`） | [04 [K-CI-EXEC]](spec/04-ci-exec.md)（语义）；字段以 `proto/kiln/runner/v1/` 为准 |
| #10、#11 | 存储与保留、缓存与 action key | [05 [K-CI-STORE]](spec/05-ci-store.md) |
| #12 | Runtime 体系与复用 | [05 [K-CI-STORE]](spec/05-ci-store.md) |
| #13.1–#13.3、#13.5 | GitHub 集成 | [06 [K-GH-REL]](spec/06-github-release.md) |
| #13.4、#13.6–#13.9 | 发布 | [06 [K-GH-REL]](spec/06-github-release.md)、[UPLOAD-PROTOCOL.md](UPLOAD-PROTOCOL.md) |
| #14、#32 | 调度算法、统一 CI 调度核心 | [04 [K-CI-EXEC]](spec/04-ci-exec.md) |
| #16 | 安全模型 | [02 [K-ARCH-01]](spec/02-arch.md) |
| #17.1 | 环境规范化与确定性打包 | [04 [K-CI-EXEC]](spec/04-ci-exec.md) |
| #18.5 | Dashboard | [10 [K-PRODUCT]](spec/10-product.md)；日志见 [05 [K-CI-STORE]](spec/05-ci-store.md) |
| #19.1 | 测试分层 | [02 [K-ARCH-01]](spec/02-arch.md) |
| #20、#21 | 部署运维、代码结构与自举 | [DEPLOY.md](DEPLOY.md)、[AGENTS.md](../AGENTS.md)；自举发布见 [06 [K-GH-REL]](spec/06-github-release.md) 和 `.kiln/workflows/` |
| #25 | v0 实现与设计的差异、代码约定 | 各领域规格；代码约定见 [AGENTS.md](../AGENTS.md) |
| #26、#31 | AI 审计与开发、自主设计 | [07 [K-AI-CORE]](spec/07-ai-core.md) |
| #27 | Runner 自升级 | [05 [K-CI-STORE]](spec/05-ci-store.md) |
| #28、#29 | 合并队列、自动打 tag 与自动入队、外部写操作至多一次 | [06 [K-GH-REL]](spec/06-github-release.md) |
| #30 | CI 与 AI 领域拆分 | [02 [K-ARCH-01]](spec/02-arch.md)（边界与表）、[07 [K-AI-CORE]](spec/07-ai-core.md)（AI 生命周期） |
| #33 | AI 执行节点（Orca、`kiln-orca`、`airunner.v2`、工具链、工作区回收、git 凭据） | [08 [K-ORCA]](spec/08-orca.md) |

没有规格的章节对应的能力没有实现：#15（Provider 与弹性伸缩）、#17 的签名、provenance、SBOM 与复现校验、#18 的指标、告警、通知与成本账本、#19 的形式化验证与确定性模拟、#12 的自研 runtime bootstrap。
