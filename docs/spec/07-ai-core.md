# 07 [K-AI-CORE] AI 领域现状（重构过渡态）

* **关联红线**：Git `AGENTS.md` C15、C19–C20
* **依赖规格**：[02 [K-ARCH-01]](02-arch.md)、[06 [K-GH-REL]](06-github-release.md)

> **导读**：本阶段已彻底卸载旧版常驻 Orca 执行节点、内置 AI 开发与演练表（迁移 `0049_drop_legacy_ai.sql`），仅保留零表的纯报告解析库与审计标准文档；新的可插拔云端 AI 审计方案见 [.agents/notes/proposed/](../../.agents/notes/proposed/architecture/2026-12-25-dot-codex-cloud-review-not-orca-and-builtin-aidev.md)。

## 1. 保留资产

* **`internal/aireport`**：纯库，无数据库表与网络依赖，负责校验并规范化 Agent 审计报告 JSON（`verdict`、`findings[]`、`checks[]`、`unverified`、`env_notes`、`preexisting`、`commands_run`）。
* **`.kiln/agent/review.md`**：本仓库的 PR 审计说明与变异验证标准。
* **`mergequeue.DevOwner` 接口**：合并队列保留扩展接口，当前运行态无活跃 AI 开发实现。
