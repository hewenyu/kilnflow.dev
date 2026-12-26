# Agent Note: 卸载内置云端 AI 审计并将 AI 算力解耦为独立外部系统

Status: implemented

confirmed_decision: C15, C18, C20, C21, C23

## Problem

内置云端 AI 审计（`internal/server/ai`、`internal/mcp`、`internal/agentcfg`、`internal/aireport` 及 5 张表）和合并队列预留的 `DevOwner` 冲突接管接口把 AI 协议、OAuth 鉴权、审计报告状态机与 CI 控制面耦合在同一二进制中。AI 工作流与沙箱算力演进节奏远快于 CI，继续内嵌会推高控制面复杂度与维护成本；此前引入与收拢它的决定见[可插拔云端 AI 审计记录](../../archived/architecture/2026-12-25-cloud-ai-review-and-pluggable-drivers-not-orca-and-builtin-aidev.md)和[admin.Service 单入口记录](../../archived/architecture/2026-12-25-admin-service-single-entry-and-c19-recovery.md)。

## Decision

1. **彻底移除内置 AI 代码、配置与数据表**：删除 `internal/server/ai`（含 `codexmcp`）、`internal/agentcfg`、`internal/aireport`、`internal/mcp`、`cmd/kiln/ai*.go`、`docs/spec/07-ai-core.md`、`.kiln/agent/`（`config.yml`、`review.md`）以及相关 Dashboard 页面与 `admin.Service` AI 入口；新增迁移 `migrations/0054_drop_ai_review.sql` 删除 5 张 AI 表和 `merge_queue.conflict_base` 列，并清理未完成的 `ai.*` outbox 记录，Postgres 保留 32 张活跃表（共用 17 + CI 10 + 合并 5）。
2. **简化合并队列与自动入队规则**：`auto: true` 改为只需配置非空 `required`，CI 验证通过即自动入队；删除 `mergequeue.DevOwner` / `Deps.DevConflicts` 接口与 `conflict_dev` 路径，PR 合并冲突统一以 `conflict_author` 出队并评论请提交者处理。
3. **更新已确认决定并保持编号稳定**：更新 C15（Kiln 专注 CI、发布、合并队列与自动打 tag，AI 与沙箱算力作为外部独立系统解耦演进）和 C18，将 C20、C21、C23 标记为已退役；`internal/archtest` 收敛为共用、CI、合并三领域加组装层边界校验。

## Alternatives considered

- **保留内置驱动接口并通过配置开关默认关闭**：仍需持续维护 OAuth 2.1、MCP 协议、5 张表、前端页面与双语词典，无法消除耦合和演进阻力。
- **保留 `DevOwner` 占位接口与 `ai-review` 保留名**：没有真实消费方的抽象会持续增加合并队列分支与配置限制，外部系统可通过独立机制重新接入。

## Consequences

- `kiln-server`、`kiln` 与 Dashboard 只承载 CI、多目标发布、合并队列和自动打 tag 能力；外部 AI 或沙箱服务可独立演进，不牵动 CI 控制面与发布节奏。
- 仓库不再提供 `/mcp`、`/ai/reviews`、`kiln ai`、`KILN_AI_MCP_TOKEN` 与 `.kiln/agent/` 机制；升级到包含迁移 `0054_drop_ai_review.sql` 的版本后，5 张 AI 表与 `merge_queue.conflict_base` 会被删除。
- 历史 `archived/` 记录保留冻结状态，仅作追溯，不再作为现行设计依据。
