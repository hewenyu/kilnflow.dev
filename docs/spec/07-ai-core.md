# 07 [K-AI-CORE] AI 任务领域、独立审计、开发工作项与返修

* **关联红线**：Git `AGENTS.md` C15、C19–C21、C23
* **依赖规格**：[02 [K-ARCH-01]](02-arch.md)、[06 [K-GH-REL]](06-github-release.md)、[08 [K-ORCA]](08-orca.md)
* **旧章节映射**：`PLAN §26`、`§30.4–§30.8`、`§31`、`docs/design/ai-dev-serial-and-conflict-fix.md`

> **导读与核心不变量**： 本页定义 Server 端 AI 领域的业务规则：独立三层任务生命周期、仓库配置、PR 与手动审计、AI 开发工作项状态机、自主设计（C21）及同仓串行与冲突返修（C23）。执行节点连接器与 Orca 交互见 [08 [K-ORCA]](08-orca.md)。
>
> 1. **领取前就绪、领取后不自动重试（C20）**：基础设施（Orca/Agent/Docker/工具链）在领取前由节点上报就绪，领取后遇 infra 错误或失联直接失败，不自动重排。
> 2. **独立审计按 Agent 排除（O3）**：审计 AI 开发 PR 所用 Agent 绝不能是该工作项开发（选题/实现/返修）用过的 Agent。
> 3. **同仓按完整工作项串行（C23，I14）**：仓库存在未结束工作项时不领取新工作项，等待期间不占执行槽位。
> 4. **四类结果分离**：执行结果、Agent 自报报告、CI 真实证据与 Server 策略放行严格分开，Agent 自报不能替代 CI 与 Server 核对。


---

## 1. AI 独立三层任务模型与生命周期（原 §30.4–§30.7）

* **三层表**：`ai_requests`（请求，含 `family_id`/`rerun_of`/`group_key`/`delivery_id` 幂等）→ `ai_tasks`（单次平台执行，带 `platforms[]`/`agent`/`spec`/`epoch`/`lease_expires_at`）→ `ai_attempts`（含 `orca` 执行关联与 `result_digest` 幂等提交摘要）；扩展明细表 `ai_review_requests`、`ai_dev_requests`、`ai_reviews`、`dev_*`。
* **并发组**（advisory lock `kiln:ai-group:<repo>:<group_key>`）：
  * 审计（`review:pr:<N>`）：新 head **取代**取消同组更早的未结束审计；
  * 返修（`fix:work-item:<id>`）：**排队**执行（新请求取消同组旧排队项，当前结束后唤醒，sweeper 兜底）。
* **状态与租约**：`waiting → pending → running（同事务 epoch+1、签租约、建 attempt）→ 终态`；所有 attempt RPC 校验 epoch 与租约未过期；Complete 相同 `result_digest` 重试返回 `replayed`，不同返回 `ALREADY_EXISTS`；Server 启动顺延租约 `2 × lease_ttl`。
* **扩展机制（`ai.TaskType`）**：`review` 与 `aidev` 向 `ai.Registry` 注册，共享调度/租约/取消/超时/日志框架。
* **Agent 状态与就绪**：仅允许 `codex`、`claude-code`；节点上报 Orca、各 Agent、Docker、受管理工具链就绪与 `running < capacity`（取 Server 账本与节点上报较大值）才可派发；某 Agent 发生 `infra.agent` 后本机退避 15–30 分钟。


---

## 2. 仓库配置与平台匹配（原 §26.1、§26.7）

配置在 `.kiln/agent/config.yml`（`version: 1`，严格解析，未知字段报错）：

* **平台支持**：`macos/arm64`、`linux/amd64`、`linux/arm64`（兼容别名 `darwin`/`mac`/`x86_64`/`x64`/`aarch64`）。
* **单平台或可替代组（`any_of`）**：
  * `review.required_platforms[]`：每项生成一个审计任务（`review-<id>`）；单平台固定派发，`any_of`（必填 `id`）由组内最先有空闲槽位的节点执行一次；
  * `development.platform`：单平台或 `any_of`（默认 `macos/arm64`），每轮开发从远端新建工作区，返修与实现可跨组内机器续接；
  * `requirements.tools` 为组内所有平台解析 `.kiln/runtimes.lock`，任一平台缺条目即配置错误；`requirements.repositories` 声明同账号只读依赖仓库。
* **配置读取安全边界**：
  * PR 审计的说明文件（默认 `.kiln/agent/review.md`）与依赖仓库列表**一律从 PR** **`base`** **commit 读取**，PR head 不可改写；
  * 开发配置与说明（默认 `.kiln/agent/development.md`）**一律从默认分支读取**并冻结进 spec。
* **当前未实现（配置即报错）**：`review.triggers.schedule`（周期审计）与 finding 自动建 Issue。


---

## 3. AI 独立审计（原 §26.3–26.5、§33.7）

* **设计依据**：审计和开发只读任务 commit 上仓库里的文件，读哪些由仓库的审计说明和开发说明指明；Server 不绑定、不保存外部文档，`airunner.v2` 没有读取文档的 RPC。
* **触发与重跑**：PR 事件（与 CI 互不阻断）、手动 `kiln ai review REPO [--ref]`、Check Run/Suite 重跑（按 `delivery_id` 幂等，支持全部/仅失败/单任务重跑，其余沿用 `reused_from`）。
* **独立性（O3）**：`dev_work_items.dev_agents` 记录工作项实际参与过选题、实现、返修的所有 Agent；规划审计时从仓库配置的审计 Agent 中排除 `dev_agents`，全部冲突时调度层 `Mismatch` 拒绝派发并标明原因。
* **报告格式（`aireport`** **v2，最大 512 KiB）**：`verdict`（`no_issues` → `succeeded`；`issues_found` / `incomplete` / 报告无效 → `failed`）、`summary`、`scope`、`findings[]`（仅本次改动引入，含 `severity`、`evidence: reproduced|code_evidence|suspicion`、`proof`）、`checks[]`（含 `mutation` 变异验证）、`unverified`、`env_notes`、`preexisting`、`commands_run`。
* **PR Review 发布（C19 至多一次）**：经 outbox 发一条 COMMENT review（含 `<!-- kiln-ai-review ai-task:<id> -->` 去重标记与最多 50 条 diff 行内评论，422 时降级为无行内评论）；先查已有标记，再记 `publishing` 调用，结果不明只查不重发（记 `unknown` 可人工重试）。工作项返修后的审计携带上一轮 finding ID（`F<task_id>-<n>`）与开发自报处置供逐项复核。


---

## 4. AI 开发工作项、状态机与返修（原 §26.8–§26.15、§31）

### 4.1 任务池与原子选题

* **任务池（`dev_pool`）**：Issues webhook + 手动 `kiln ai dev sync`（无周期同步，C12）维护打开且带 `kiln:ready` 的 Issue 镜像；忽略 `updated_at` 更旧的乱序事件。
* **串行与槽位调度（C23 + §33.8）**：同仓有未结束工作项（`developing`/`delivering`/`pr_open`/`fixing`/`blocked`）时不规划新选题；跨仓并行受开发节点可用空闲槽位（含按平台最大匹配扣减排队任务）限制；`ai_dev_examined` 指纹未变时不空跑；`dev_issue_skips` 记录未选/无需改代码/人工终止的 Issue 摘要，重新打 `kiln:ready` 清除。
* **选题与领取**：节点就绪后调 `OfferDevCandidates`（20s 静默聚合，最多 50 候选取前 16 KiB），Agent 写 `selection.json`（含必填 `later` 与 `design_first`）并经 `ClaimDevIssues` 原子领取（持仓级锁校验占用、摘要未变与 `I1`/`I3`，冲突最多重选 2 次）。支持 `dry_run: true` 只选题不领取。

### 4.2 工作项状态机与不变量（I1–I18）

* **核心流转**：`developing → delivering → pr_open ⇄ fixing`；终态为 `merged`、`stopped`、`no_change`。
  * **`no_change`** **与** **`blocked`** **的严格分界**：**首次实现阶段（`StateDeveloping && PhaseImplement`）** Agent 确认无需改动代码时直接进入终态 `no_change`（立即释放 C23 仓库占用）；\*\*设计阶段（`PhaseDesign`）或返修阶段（`fixing`）\*\*无改动/无新提交，以及遇错、超轮数、推进被拒时，一律转入 `blocked`（保持仓库占用，可由人 `kiln ai dev retry` 恢复或 `stop` 终止）。
* **自主设计两阶段（C21，原 §31，当前生效）**：
  * 默认 `design_first=false`：单次执行完成设计与代码，一个 PR（分支 `kiln/dev-<id>`）；
  * `design_first=true`：先在 `kiln/design-<id>` 交仅改 `*.md` 的设计 PR（自动加 `release:skip`，不写 `Fixes`；只有完整改动全为 Markdown 才走设计审计，否则按实现审计 I12），\*\*真实合并后（I13）\*\*自动转入 `phase=implement` 规划实现任务（后续部分完成 `partial` 的续接轮次用 `kiln/dev-<id>-r<n>`，由人 `retry` 启动）；
  * 依赖等待：未选 Issue 填 `wait_for`，依赖关闭或同步复查自动唤醒。
* **推进与窄写凭据**：交付推到 `kiln/attempt-<id>` 后，仓库执行者用只覆盖任务仓库的一次性窄 token（`contents: write` 快进正式分支 `force=false`，`pull_requests: write` 建/更新 PR，返回即吊销）推进；PR 描述对 Agent 文字做 defuse（防伪造 `#N`/`@user`/关闭关键字），仅 `full` 写 `Fixes #N`，`partial` 写 `Refs #N`（I7）；12 小时后清理 attempt 分支。
* **红线暂停（`kiln:hold`）**：改动敏感路径（`.kiln/`、`.github/`、`AGENTS.md`、`CLAUDE.md`、`.claude/`、`.codex/`）、提交说明含未授权关闭关键字，或 `design.decisions` 声明 `confirmed_decision` 时，推进前先落盘 `hold_pending`（阻止自动入队），确认加上 `kiln:hold` 后清除。
* **两类独立返修预算**：
  * **CI / 审计返修**：非 infra CI 失败或审计 `issues_found` 触发，上限 `max_fix_rounds`（本轮按 `fix_rounds - round_base - round_conflicts` 计）；交付须逐条给出 finding 处置（`fixed`/`rejected`/`duplicate`/`unable`），全部拒采纳无新提交时转 `blocked` 交人裁决；
  * **合并冲突返修（C23，I15–I18）**：合并队列交回确认冲突后单开冲突返修（独立计 `round_conflicts`，上限同 `max_fix_rounds`），合并最新目标分支（不 rebase），正式分支只快进，新 head 重走 CI 与独立审计。
* **核心数据库不变量**：`I1` 一 Issue 至多一活跃工作项；`I3` 一次执行至多领取一次；`I4` epoch 校验；`I5` 正式分支只快进；`I6` 一工作项一轮至多一 PR；`I7` 仅 `full` 关闭 Issue；`I8` 审计与开发 Agent 独立；`I9` 交付由 git 与 GitHub 实核；`I10–I13` 设计/实现轮次隔离；`I14–I18` 同仓串行与冲突交回原子性。

---

## 5. Dot / Codex Cloud MCP 审计演练（可选）

`internal/server/ai/cloudreview` 与通用协议库 `internal/mcp` 提供默认关闭的 MCP 审计演练端点（`KILN_AI_CLOUD_REVIEW=true` 启用），与生产 Orca 审计、PR Review、Check Run 及合并队列完全隔离：

* **独立存储**：使用 `ai_mcp_principals`、`ai_mcp_oauth_clients`、`ai_mcp_oauth_codes`、`ai_mcp_tokens`、`ai_mcp_verified_callbacks`、`ai_mcp_subscriptions`、`ai_mcp_deliveries`、`ai_cloud_tasks`、`ai_cloud_attempts`、`ai_cloud_acquire_refs`、`ai_cloud_uploads`；仅只读查询 `dev_work_items.dev_agents` 做独立性核查，不写 `ai_requests` / `ai_reviews` 或 `outbox`。
* **认证、发现与环境绑定**：`/mcp`（兼容 `2025-03-26`、`2025-06-18`、`2025-11-25` 及 `params._meta`）与 `/.well-known/*` 走整页导航，不走 Dashboard SPA 取页；支持主体令牌与 OAuth 2.1（PKCE `S256`、`refresh_token` 轮换，`/mcp/oauth/token` 兼容 Basic 与表单 `client_id`），提供 RFC 9728（含 `/mcp` 路径级）、RFC 8414 与 OpenID 发现端点。`GET/POST /mcp/oauth/authorize` 复用管理员会话（非管理员返 `403`）与 CSRF 校验，支持零主体时一步新建身份并批准（带 RFC 9207 `iss`，CSP `form-action` 仅限自身与回调 origin）。主体信任 Server 派发（无仓库白名单，保留可选订阅 `repo` 过滤）；执行环境由 `environments`（仓库键或 `*`）绑定，可经授权页或 `GET /mcp/admin/principals`、`POST /mcp/admin/principals/{subject}/environments` 管理，未绑定时 `acquire_review` 与任务详情返回 `missing_environment_binding`。
* **事件与工具**：暴露版本化手册资源 `kiln://mcp/review-handbook/v1`、两个 Standard Webhooks 签名事件（`review.ready`、`review.cancelled`，含 challenge 验证、防 SSRF 拨号、密钥轮换双签名、未发 `review.ready` 合并投递与 `410`/`413` 死信停发；`review.ready` 载荷下发稳定 `data.acquire_ref` 并绑定订阅）和四个工具：`acquire_review`（按 `acquire_ref` 幂等对账，未领取引用核验活跃订阅与 `repo` 过滤，退订/过期或过期重订阅时失效并返 `idle`，已绑定引用校对可选 `repo` 并继续对账；游标分页扫描候选）、`sync_review_session`（会话绑定、运行中策略核验、进度更新与不可逆 `archived` 终态归档握手；策略阻塞/绑定超时/失活同步均尽量留存 `session_id` 供对账归档）、`submit_review`（校验任务当前有效 `attempt_id` 与 `epoch`，三选一提交与 `result_ack` 幂等重放，失败模式拒收冲突身份与 `verdict`）、`get_review_status`（只读无上下文对账，同时传 `acquire_ref` 与 `attempt_id` 时校验一致性，返回恢复所需字段与完整回执，禁止重复启动会话）。
* **调度与策略**：`.kiln/agent/config.yml` 支持可选 `review.cloud_instructions`（默认 `.kiln/agent/review-cloud.md`，存在时优先于 `review.md`）、`review.scheduling`（`after_fast_ci`、`after_full_ci`、`parallel`、`fast_checks`、`debounce_seconds` 默认 `45`）和 `review.execution`（`model`、`reasoning_effort`、`service_tier`、`execution_mode`、`model_verification` 为 `warn` 或 `enforce`）。所有审计统一使用仓库配置与任务级显式覆盖（不做自动风险分级），每个 attempt 固定策略快照并禁止静默升降档。PR 新范围先取消旧任务再做去重；Cloud 任务书明确 CI 与 Cloud 分工及忽略 `kiln-orca` 前缀。`declared_selection` 与请求不符、重复证据或采集错误在两种模式下均阻塞；仅平台未暴露字段在 `warn` 下放行并记录 `unverified_fields`。吊销主体同时清理未用授权码、待发通知、未领取引用并终止其在途任务。
* **三段式租约**：`bind_timeout` 默认 `5m`（超时隔离、标 `quota_leak_warned`，按 `lost_retries` 默认 `2` 有限重排）；执行时限默认 `60m`（进度更新不续期）；`result_grace` 默认 `10m`（动作返回 `reconcile`，仅接收 `completed_at <= execution_deadline`）。
* **报告与可选直传**：主路径接收 UTF-8 不超过 16 KiB 的紧凑 JSON（`commands_run.note` 最多 20 行）；可选只写 `PUT /mcp/uploads/{slot}?token=...` 由 `KILN_AI_CLOUD_DIRECT_UPLOAD=true` 控制（默认关闭），槽位有效期随任务三段租约派生（默认 `75m`）并校验主体活跃与未过绑定截止，提交回执须显式携带精确 `reviewed_head_sha`（差异模式含 `reviewed_base_sha`）。持久化报告与诊断日志脱敏本机路径、`Bearer`/`Basic`、`kmcp_*`、`code_*`、`whsec_` 与直传令牌，报告同时存原文 SHA-256。`GET /mcp/admin/tasks/{id}` 返回阶段延迟与跳过诊断，重跑仅限终态任务。

