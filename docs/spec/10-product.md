# 10 [K-PRODUCT] 产品定位、用户场景与 Dashboard 信息架构

* **关联红线**：Git `AGENTS.md` C2、C8、C10、C11、C14、C20
* **依赖规格**：[02 [K-ARCH-01]](02-arch.md)、[07 [K-AI-CORE]](07-ai-core.md)
* **旧章节映射**：`PRODUCT.md`、`DESIGN.md`（信息架构与领域展示部分）、`PLAN §0/§1.1–1.3/§18.5/§30.9`
* **代码级视觉契约**：配色变量、字号、圆角、组件规范、断点与无障碍细节以 Git 根目录 `DESIGN.md` 为准（随 `web/` 版本演进）。

> **导读与核心不变量**： Kiln Dashboard 的北极星是\*\*“仓库里的另一个 Actions 标签页”\*\*——完全沿用 GitHub / Primer 语义与布局，让用户零学习成本完成排查与操作。
>
> 1. **Dashboard 是唯一操作面**：所有状态与原因（缓存命中、排队原因、失败证据、升级进度、合并队列、AI 开发状态）皆可查可操作，Check Run 与 PR review 只是 GitHub 投影。
> 2. **CI 与 AI 入口清晰分离（C20）**：CI 运行/Runner 与 AI 请求/AI 开发/AI 执行节点各自成页，绝不混杂无关字段。
> 3. **不打断操作 & 操作先说后果**：5 秒自动原处更新不丢焦点/输入/弹窗；所有改变状态的操作必经确认，写清影响与恢复办法。


---

## 1. 产品定位、用户与核心原则

* **定位**：替代 GitHub Actions self-hosted runner 的自托管 CI + AI 研发执行流水线（专注 Go/TS 二进制与 runtime 构建发布、合并队列、自动打 tag、AI 独立审计与 AI 开发）；只服务自有私有仓库，只做 CI 不做 CD 审批门禁。
* **目标用户**：
  * **管理员**（仓库所有者本人，与绑定 GitHub 账号同一人）：通过桌面浏览器（偶尔手机）排查构建、管理 Runner/AI 节点、合并队列、变量/密钥/环境与运维；
  * **成员**（`KILN_USERS`）：只读查看 + 启动构建、重跑与取消。
* **五条产品原则**：


  1. **像 GitHub 一样熟悉**：相同概念用相同位置、Octicon 与中文/Actions 术语（保留 run、job、workflow、Runner、environment、secret、tag、pool、executor 等英文，Re-run 译“重跑”）。
  2. **状态可解释**：每个等待、跳过、失败、清理（12h 过程数据）都给出原因和下一步。
  3. **唯一操作面**：不必去 GitHub Settings 或登录服务器排查常规状态。
  4. **不打断操作**：列表与进行中详情每 5 秒轮询原处替换；页面在后台、输入中、选中文本或打开弹窗时自动暂停刷新，日志面板独立增量轮询。
  5. **操作先说后果**：破坏性确认按钮标红，可逆操作用常规按钮；条件不满足时不渲染按钮，灰字说明原因。


---

## 2. Dashboard 信息架构

前端为内嵌在 `kiln-server` 的 React + `@primer/react` SPA（`web/`），所有页面地址返回 `index.html`，加请求头 `X-Kiln-UI: 1` 取服务端 JSON；登录、权限、CSRF 与状态文本全部由服务端计算，前端不重复业务规则。

**顶栏主导航（8 个入口，其中“设置”仅管理员可见）**： `总览` | `运行` | `合并队列` | `AI 请求` | `AI 开发` | `Runner` | `AI Runner` | `设置`

| 模块  | 路由  | 核心内容与操作 |
|-----|-----|---------|
| **登录** | `/login` | GitHub OAuth 为主，admin token 登录可在绑定后关闭 |
| **总览** | `/` | 管理员初始设置清单、进行中/排队 run、24h 统计、最近失败、我发起的 run、Runner 概况 |
| **CI 运行** | `/runs`、`/runs/new`、`/runs/<id>`、`/jobs/<id>` | 服务端筛选与游标分页（只含 CI）；`workflow_dispatch` 启动；run 依赖图与重跑；job 实时深色日志、产物下载、发布目标结果、调度/排队解释 |
| **合并队列** | `/merge-queue` | 按仓库展示排队中 PR、最近合并/出队（标明“冲突：已交给 AI 开发 / 等待提交者解决”）与自动打 tag 记录；管理员入队、移出、重试 tag |
| **AI 请求与任务** | `/ai/requests`、`/ai/requests/<id>`、`/ai/tasks/<id>` | 按仓库/类型/状态/PR 筛选；查看多平台任务、attempt 在 Orca 中的 run/dispatch/worktree 关联、实时日志、AI 审计报告（标明“Agent 自报”）与 PR review 发布状态、开发报告；取消与审计重跑 |
| **AI 开发** | `/ai-dev`、`/ai-dev/<id>` | 工作项列表、仓库占用状态（C23）与暂停领取状态；单仓视角展示任务池（可选/已领/`kiln:skip`/等待依赖）；详情页展示 Issue 完成度、阶段（设计/实现）、审计/冲突返修轮数、报告、评论意图、与 attempt 分支；管理员同步任务池、暂停/恢复、终止、再返修一轮 |
| **CI Runner** | `/runners`、`/runners/new`、`/runners/detail/<name>`、`/runners/cache/<name>` | 仅 CI Runner：连接与接单双 Label、按台 npm 自升级、本地缓存预览与按范围清理、注册（一次性令牌仅首次展示）、drain/吊销/删除 |
| **AI 执行节点** | `/ai/runners`、`/ai/runners/<name>` | 仅 AI 节点（Orca + `kiln-orca`）：角色（审计/开发）、连接器版本、协议版本（过期提示升级）、各 Agent 可用/退避状态、并发槽位、Orca/Docker/工具链就绪、在途任务；共用暂停/吊销/删除，无按台升级 |
| **设置（管理员）** | `/settings/*` | 连接与发布凭据（Docker Hub、npm）、变量与密钥（secret 只写不读）、环境（标出仓库对账号覆盖）、仓库（刷新、补对账）、Runner 升级、运维（outbox 重试）、登录与身份、成员、审计活动日志 |


---

## 3. 已知边界与演进方向

* **保留期展示（C10）**：超过 12 小时已清理的日志与产物在深色日志框明确提示“已按保留策略清理”，不报错。
* **未实现可观测性能力**（归档至 `kilnflow.dev-workbench/Proposals`）：缓存差异解释界面、完整调度容量对比、Prometheus 指标、内建告警、飞书/Telegram/邮件通知与成本月报。
