# 07 [K-AI-CORE] 云端 AI 审计与可插拔驱动

* **关联红线**：Git `AGENTS.md` C10、C15、C18–C23
* **依赖规格**：[02 [K-ARCH-01]](02-arch.md)、[06 [K-GH-REL]](06-github-release.md)
* **决策记录**：[可插拔云端 AI 审计与多云端驱动](../../.agents/notes/implemented/architecture/2026-12-25-cloud-ai-review-and-pluggable-drivers-not-orca-and-builtin-aidev.md)

## 1. 模块组成

* **`internal/aireport`**：纯报告解析与校验库，规范化 Agent 输出的 `aireport` v2 JSON（`verdict`、`findings[]`、`checks[]`、`unverified`、`env_notes`、`preexisting`、`commands_run`）。
* **`internal/agentcfg`**：严格解析 `.kiln/agent/config.yml`（`version: 1|2`），`review.provider` 与 `review.model` 为开放字符串（默认 `codex-cloud`），定义说明文件路径、允许仓库、触发模式（`parallel`、`after_fast_ci`、`after_full_ci`）、防抖与超时参数。
* **`internal/mcp`**：无外部依赖的 MCP Streamable HTTP JSON-RPC 2.0 协议库（上限 `1 << 20` 字节，兼容 `2025-11-25`、`2025-06-18`、`2025-03-26`、`2024-11-05`，允许可选 `_meta`/`cursor`）及 Standard Webhooks 签名与防 SSRF 校验。
* **`internal/server/ai`**：AI 审计状态机与调度核心（驱动注册表、`PlanPullRequest`、前置 CI 门禁 `after_fast_ci`/`after_full_ci`（经 `pr.verified` 驱动）、按仓库行锁复核 `max_concurrency`、单事务领取 `epoch+1`、`BindSession` 或直接 `SubmitResult` 时写入 `started_at`（C22）、超时回收重试、`ai.check_run` 与 C19 至多一次的 `review_state` / `ai.pr_review` outbox（`review_state` 为 `unknown`/`publishing` 时经 `ReconcileReview` 先核对 GitHub 幂等标记，仅显式 `republish` 才重入队）、合并队列 `PRVerifications`、`retention.Purger`）。
* **`internal/server/ai/driver/codexmcp`**：首个内置驱动（`codex-cloud`），实现单管理员一键 OAuth 2.1（强制 `S256` PKCE，复用 Dashboard 会话，含客户端数量上限、清理与授权码/令牌 TTL）与可选静态 Bearer（`KILN_AI_MCP_TOKEN[_FILE]`），提供手册资源 `kiln://mcp/review-handbook/v1`、4 个工具（`acquire_review`、`bind_review_session`、`get_review_status`、`submit_review`）及 `ai.mcp_webhook` 订阅推送（DNS 解析固定防 SSRF、连续失败自动禁用）。

## 2. 数据表（迁移 `0050–0053`）

* `ai_cloud_oauth_clients`、`ai_cloud_oauth_grants`：OAuth 客户端与授权码/令牌哈希。
* `ai_cloud_subscriptions`：加密保存的 Webhook 订阅（`review.ready`、`review.cancelled`）。
* `ai_review_runs`、`ai_review_attempts`：审计运行结果与单次尝试（过程字段 `task_brief`/`raw_output`/`instructions` 在保留期后清空，保留 `verdict`/`report`/`summary_markdown`/`review_url`）。

## 3. 安全与一致性约束

* **基线规则防篡改**：PR 的启用开关与配置语法检查读取 `ev.SHA`，权威 `instructions` 与 `allowed_repositories` 始终读取目标分支 `ev.BaseSHA`。重复规划和合并队列更新分支时，审计说明摘要与规范化后的仓库列表都一致才能复用已有审计。
* **单次写入防脑裂**：`AcquireNext` 在同一事务选中、`epoch+1` 并创建 attempt（C22）。同一幂等键的领取串行执行，匹配当前运行时恢复原 attempt，超时后重新领取同一任务须用新键。`BindSession` 与 `SubmitResult` 校验 `epoch`，同一 attempt 重交相同报告或失败原因只返回原结果。
* **取消与重跑**：取消和重跑先锁定 PR 分组（无 PR 时锁定同一轮审计），再读取并锁定运行记录。PR 只能重跑当前审计及其重跑记录，同一投递在组内先去重再替换。审计说明已清理时不再创建重跑记录。
* **重复规划**：只复用当前审计链的最新非取消记录。切换规则或目标分支后再切回时重新规划。`ingest` 在 `markPRPlanned` 之前同步调用 `PlanPullRequest`；发布 PR review 前先原子落盘 `review_state`（C19）。
* **AI 开发接口**：`mergequeue.DevOwner` 接口保留以便后续接入多云端 AI 开发。
