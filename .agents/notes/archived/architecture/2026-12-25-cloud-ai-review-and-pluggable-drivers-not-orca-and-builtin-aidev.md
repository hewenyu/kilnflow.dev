# Agent Note: 可插拔云端 AI 审计与多云端驱动（替代 Orca 与内置 AI 开发）

Status: implemented
Archived: 2026-12-26

confirmed_decision: C10, C15, C18, C20, C21, C23, D4, D5, D8, D9

## Problem

常驻 Orca 专机连接器（`kiln-orca` + `airunner.v2`）与内置 AI 开发工作项子系统（`aidev`）占用 30 张数据库表和大量轮询、凭据签发与工具链复用代码。云端 AI 执行环境（如 Codex Cloud 及后续其他云端 Agent）可以直接承接 PR 审计，保留旧专机连接器与本地开发状态机会妨碍异构云端接入并推高维护成本。

## Decision

通过两步改造合入 `feat/cloud-ai`：

1. **彻底卸载旧体系（迁移 `0049_drop_legacy_ai.sql`）**：删除 `kiln-orca/`、`proto/kiln/airunner/`、`internal/toolchainctl/`、`internal/devreport/` 及 30 张旧表、7 个旧前端页面和 CI/Release 的 `kiln-orca` job。保留零表纯资产 `internal/aireport/` 与 `.kiln/agent/review.md`。`autotag` 简化为：任意合入发版分支的非 fork PR（无 `release:skip`，无论合并者是人或机器人）均走 `SourceAutoTag` 打 tag 并规划发布。
2. **建设可插拔云端 AI 审计（迁移 `0050_ai_cloud_review.sql`）**：
   - 5 张精简生产表：`ai_cloud_oauth_clients`、`ai_cloud_oauth_grants`、`ai_cloud_subscriptions`、`ai_review_runs`、`ai_review_attempts`。
   - `internal/agentcfg` 支持严格 YAML（`version: 1|2`），`review.provider` 与 `review.model` 为开放字符串（默认 `codex-cloud`），不限制封闭枚举。
   - `internal/server/ai` 提供驱动注册表、防抖与前置 CI 门禁（`parallel` / `after_fast_ci` / `after_full_ci`）、单事务领取（C22，`epoch+1`）、超时回收重试、Check Run（`ai-review`）与幂等 PR Review 发布、合并队列 `VerificationSource` 适配及 12 小时过程数据清理（`retention.Purger`）。
   - 安全边界：启用开关和语法检查读 PR `ev.SHA`，权威 `review.instructions` 与 `allowed_repositories` 始终读目标分支 `ev.BaseSHA`；`SubmitResult` 严格校验 `epoch`。
   - `internal/server/ai/driver/codexmcp` 为首个驱动，复用 Dashboard 管理员会话实现单管理员一键 OAuth 2.1（强制 `S256` PKCE，兼容 `[::1]`、`BasicAuth`、可选 `resource` 及 `/oauth/*` 与 `/mcp/oauth/*` 双路径），并支持可选静态 Bearer（`KILN_AI_MCP_TOKEN[_FILE]`），暴露 `kiln://mcp/review-handbook/v1` 与 4 个精简 MCP 工具（`acquire_review`、`bind_review_session`、`get_review_status`、`submit_review`），事件推送经 `secretbox` 与 `outbox`（`ai.mcp_webhook`）投递。
   - `internal/mcp` 兼容 4 个协议版本（`2025-11-25`、`2025-06-18`、`2025-03-26`、`2024-11-05`）、可选 `_meta`/`cursor` 与 `1 << 20` 请求体上限，不内置正则提示注入拦截。

## Alternatives considered

- **保留 Orca 并新增影子演练通道**：双轨维护 30 张旧表与新表会显著增加复杂度。
- **把 `review.provider` 写成封闭枚举**：不同云端平台（Codex Cloud、agy、Grok 等）接入方式不同，开放字符串 + 驱动注册表避免每次接入都改核心校验。
- **高频心跳轮询**：云端长任务可持续数十分钟，按绑定/执行超时回收重试与 `get_review_status` 对账更稳妥。

## Consequences

- 旧 Orca 专机连接器与内置 AI 开发子系统彻底下线，数据库减少 30 张旧表、新增 5 张云端审计精简表，`internal/archtest` 与迁移 `0049`/`0050` 测试覆盖表归属与边界。
- 单元测试与功能测试覆盖 `ev.BaseSHA` 规则防篡改、`epoch` 冲突拒绝、PKCE `S256` 校验与兼容性、前置 CI 门禁与超时回收、`retention.Purger` 保留报告、`kiln lint` 及 Dashboard/CLI 集成；变异验证确认移除 `epoch` 检查、绕过 PKCE `S256` 或改读 `ev.SHA` 规则均会使对应测试失败。
- 后续多云端 AI 开发能力将按独立云端驱动或扩展接口重新设计（`mergequeue.DevOwner` 接口已保留）。
