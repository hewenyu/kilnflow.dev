# 07 [K-AI-CORE] 云端 AI 审计与可插拔驱动

* **关联红线**：Git `AGENTS.md` C10、C15、C18–C23
* **依赖规格**：[02 [K-ARCH-01]](02-arch.md)、[06 [K-GH-REL]](06-github-release.md)
* **决策记录**：[可插拔云端 AI 审计与多云端驱动](../../.agents/notes/implemented/architecture/2026-12-25-cloud-ai-review-and-pluggable-drivers-not-orca-and-builtin-aidev.md)

## 1. 模块组成

* **`internal/aireport`**：纯报告解析与校验库，规范化 Agent 输出的 `aireport` v2 JSON（`verdict`、`findings[]`、`checks[]`、`unverified`、`env_notes`、`preexisting`、`commands_run`）。
* **`internal/agentcfg`**：严格解析 `.kiln/agent/config.yml`（`version: 1|2`），`review.provider` 与 `review.model` 为开放字符串（默认 `codex-cloud`），定义说明文件路径、允许仓库、触发模式（`parallel`、`after_fast_ci`、`after_full_ci`）、防抖与超时参数。
* **`internal/mcp`**：无外部依赖的 MCP Streamable HTTP JSON-RPC 2.0 协议库（上限 `1 << 20` 字节，兼容 `2025-11-25`、`2025-06-18`、`2025-03-26`、`2024-11-05`，允许可选 `_meta`/`cursor`）及 Standard Webhooks 签名与防 SSRF 校验。
* **`internal/server/ai`**：AI 审计状态机与调度核心（驱动注册表、`PlanPullRequest`、CI 门禁、单事务领取 `epoch+1`、会话绑定、超时回收重试、`ai.check_run` / `ai.pr_review` outbox、合并队列 `PRVerifications`、`retention.Purger`）。
* **`internal/server/ai/driver/codexmcp`**：首个内置驱动（`codex-cloud`），实现单管理员一键 OAuth 2.1（强制 `S256` PKCE，复用 Dashboard 会话）与可选静态 Bearer（`KILN_AI_MCP_TOKEN[_FILE]`），提供手册资源 `kiln://mcp/review-handbook/v1`、4 个工具（`acquire_review`、`bind_review_session`、`get_review_status`、`submit_review`）及 `ai.mcp_webhook` 订阅推送。

## 2. 数据表（迁移 0050、0051）

* `ai_cloud_oauth_clients`、`ai_cloud_oauth_grants`：OAuth 客户端与授权码/令牌哈希。
* `ai_cloud_subscriptions`：加密保存的 Webhook 订阅（`review.ready`、`review.cancelled`）。
* `ai_review_runs`、`ai_review_attempts`：审计运行结果与单次尝试（过程字段 `task_brief`/`raw_output`/`instructions` 在保留期后清空，保留 `verdict`/`report`/`summary_markdown`/`review_url`）。

## 3. 安全与一致性约束

* **规则来源**。同仓 PR 的开关和运行参数取自 head，`instructions` 与 `allowed_repositories` 取自 base。通过[授权](02-arch.md#51-信任边界四道防线)的 fork PR 只读 base SHA 的配置和说明，审计范围收窄到目标仓库。任务通过目标仓库的 `refs/pull/N/head` 定位源码，须校验取到的提交等于任务的 head SHA。
* **来源与重跑**。fork 审计的去重键包含来源仓库 ID。重跑核对来源 ID、head SHA、目标分支及 base SHA，相符且规则仍可复用时才创建新审计。审计说明已清理时，从固定的 base SHA 重读并核对原摘要。来源未知的历史 PR 审计先向 GitHub 查证，同仓可重跑，fork 需按当前 PR 新建。
* **单次写入防脑裂**：`AcquireNext` 在同一事务选中、`epoch+1` 并创建 attempt（C22）；`BindSession` 与 `SubmitResult` 严格校验 `epoch`；`ingest` 在 `markPRPlanned` 之前同步调用 `PlanPullRequest`。
* **AI 开发接口**：`mergequeue.DevOwner` 接口保留以便后续接入多云端 AI 开发。
