# Agent Note: 移除 Orca 与内置 AI 开发，改用可插拔云端 AI 审计

Status: proposed

confirmed_decision: C10, C15, C18, C20, C21, C23, D4, D5, D8, D9

## Problem

Kiln 原先依赖常驻 Orca 专机（`kiln-orca` + `airunner.v2`）执行 AI 审计，并内置完整的 AI 开发工作项子系统（`aidev`），占用了 30 张数据库表和大量轮询、凭据签发、工具链复用代码。随着云端 AI 执行环境（如 Codex Cloud、未来的其他云端 Agent）能够直接承担 PR 审计，继续维护专机连接器与本地开发状态机成本过高，且会阻碍不同云端的异构接入。

## Proposal

采用两步清理与重建（统一合入 `feat/cloud-ai` 分支）：

1. **PR1（彻底清理）**：一次性删除 `kiln-orca/`、`proto/kiln/airunner/`、`internal/toolchainctl/`、`internal/devreport/`、`internal/agentcfg/`、`internal/mcp/`、`internal/server/ai/` 及对应 30 张表（迁移 `0049_drop_legacy_ai.sql`）、前端 7 个旧 AI 页面与 CI/Release 的 `kiln-orca` job。保留零表纯资产 `internal/aireport/` 与 `.kiln/agent/review.md`。同步简化 `autotag`：任意合入发版分支的非 fork PR（无 `release:skip`，无论合并者是人还是机器人）均走 `SourceAutoTag` 打 tag 并规划发布。PR1 期间 `.kiln/merge.yml` 临时设为 `auto: false` 并移除 `ai-review`。
2. **PR2（云端 AI 审计与可插拔驱动）**：新增 5 张精简表（迁移 `0050_ai_cloud_review.sql`），以开放字符串 `review.provider` / `review.model` 与驱动接口支持多云端接入（首个驱动为 `codex-cloud` MCP）。采用单管理员一键 OAuth 2.1（`S256` PKCE，复用 Dashboard 会话）及可选静态 Bearer，提供 4 个精简 MCP 工具（`acquire_review`、`bind_review_session`、`get_review_status`、`submit_review`）与三段式租约（5m/60m/10m）。启用开关读 PR `ev.SHA`，审计说明与 `allowed_repositories` 始终读基线 `ev.BaseSHA`。恢复 `.kiln/merge.yml` 的 `ai-review` 与 `auto: true`。

## Alternatives considered

- **继续保留 Orca 并新增影子演练通道**：会同时维持 30 张旧表与新表双轨运行，增加复杂度且无必要。
- **在 PR1 中保留空壳 `agentcfg`/`mcp`**：残留旧枚举与未用表结构会误导后续驱动设计，一次性删净后再按多云端接口重建更清晰。
- **将 `review.provider` 限制为封闭枚举**：不同云端（Codex Cloud、agy、Grok 等）的接入形式差异很大，开放字符串与驱动注册避免每次新增云端都改核心校验。
- **沿用高频心跳轮询**：云端长任务可持续数十分钟，心跳抖动易误判失联；三段式租约配合 `get_review_status` 对账更稳妥。

## Acceptance criteria

- PR1：`migrations/0049_drop_legacy_ai.sql` 在真实 Postgres 上干净卸载全部 30 张旧表与 AI 行；`make fmt`、`make web`、`make lint`、`make test`（零跳过数据库测试）、`make build`、`go run ./cmd/kiln lint` 与治理检查全部通过。
- PR2：5 张新表迁入并在 `archtest` 归类；OAuth 2.1 `S256` PKCE、4 个 MCP 工具、基线 `ev.BaseSHA` 读取、`epoch` 原子提交、C19 最多尝试一次发布均通过单元测试和真实 Postgres 功能测试；关键防线（`epoch` 校验、PKCE `S256`、基线 `ev.BaseSHA` 读取）在 `/tmp/kiln-mut` 变异验证中全部变红。

## Risks

- PR1 与 PR2 之间暂时没有自动 AI 审计，因此 PR1 期间 `.kiln/merge.yml` 关闭 `auto`；待 PR2 合入后再恢复自动入队。
- 不同云端平台对 MCP 协议版本及 `resource` / BasicAuth 参数支持存在差异，驱动层需兼容多版本与可选字段。
- 绑定超时后远端云会话可能继续消耗配额，需通过告警日志与 `review.cancelled` 通知及时止损。
