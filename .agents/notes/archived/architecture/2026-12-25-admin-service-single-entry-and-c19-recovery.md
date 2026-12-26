# Agent Note: 收拢 AI 审计操作至 admin.Service 并提供 C19 不确定状态人工恢复入口

Status: implemented
Archived: 2026-12-26

## Problem

Dashboard（`internal/server/web/ai_reviews.go`）此前直接调用 `ai.Service` 并自行记录审计日志，与 CLI 经 `admin.Service` 的入口分裂，导致 `admin.Service` 中多处操作未统一保护 `s.hub != nil`。同时，按 C19 原则进入不确定终态的外部写操作——`ai_review_runs.review_state` 为 `unknown`/`publishing` 以及合并队列 `merge_queue.issues_state` 为 `failed` 或含 `unknown` issue——缺乏 CLI、Admin RPC 与 Dashboard 的人工核对/恢复通道，运维只能直接改数据库。

## Decision

1. **统一以 `admin.Service` 作为 AI 审计管理入口**：在 `internal/server/admin/ai.go` 提供 `AIEnabled`、`ListAIReviews`、`GetAIReview`、`TriggerAIReview`、`RerunAIReview`、`CancelAIReview` 与 `ReconcileAIReview`，集中完成参数校验、错误转换与 `store.Audit`；`rpcAPI` 与 `internal/server/web/ai_reviews.go` 均委派给 `admin.Service`。同时在 `admin.Service` 内新增 `kickAll`/`kickOutbox` 守卫 `s.hub != nil`。
2. **以追加方式扩展 Admin Proto 与 C19 恢复接口**：在 `proto/kiln/api/v1/admin.proto` 中为 `AIReviewRun` 追加 `review_state = 25`、为 `ListAIReviewsRequest` 追加 `before_id = 4`、为 `MergeQueueEntry` 追加 `issues_state = 13`，并新增 `ReconcileAIReview` 与 `ResolveMergeQueueIssues` RPC。
3. **坚持 C19 最多尝试一次边界**：`ai.Service.ReconcileReview` 先查询 GitHub PR review 幂等标记（`reviewMarker`），已存在则直接回写 `published`；未找到时仅在操作员显式选择 `republish` 时才重置为 `pending` 并重新投递 outbox。`mergequeue.Service.ResolveIssues` 在 `retry` 时将 `unknown` issue 回退为 `closing`（先查平台状态、不重复留言）并允许 24 小时后至少再试一次，在 `dismiss` 时显式记为 `done` 并留存审计日志。

## Alternatives considered

- **维持 Dashboard 直连 `ai.Service`**：会导致审计字段、错误语义与未来新增恢复操作在 Web 和 RPC 两处持续漂移。
- **在后台任务中自动重试 `unknown` 外部写操作**：违反 C19，可能向 PR 重复发 review 或重复留言关闭 issue。
- **移除 `web.Deps.AI`**　切换管理入口时曾暂留该字段以缩小改动范围。后续核对组装点发现只有 `internal/server/server.go` 传入，业务均走 `d.admin`，已连同未读取的 `Dashboard.ai` 一并删除。

## Consequences

- `admin.Service` 成为 CLI 与 Dashboard 管理 AI 审计和合并队列异常的唯一业务入口，`s.hub == nil` 的单元测试不再 panic。
- 管理员可在 Dashboard 或通过 `kiln ai reconcile`、`kiln merge-queue resolve-issues` 显式核对与恢复 C19 不确定状态，所有动作均写入 `audit_log`。
- `proto` 变更严格追加，旧客户端保持兼容。
