# Agent Note: AI 审计迁至 Dot 与 Codex Cloud，不继续维护 Orca 审计专机和内置 AI 开发

Status: proposed

## Problem

当前 Kiln 依赖常驻的 Orca 审计专机（`kiln-orca` + `airunner.v2`）执行 AI 审计，并同时维护内置的 AI 开发子系统（`aidev`）。随着 Dot 与 Codex Cloud 可直接承接云端只读审计，继续为审计维护本地专机、工具链安装、git 写凭据下发及长连接轮询带来额外的运维成本与故障面。另一方面，若在云端通道未经完整演练的情况下直接删除 Orca 或改写生产门禁，会导致 PR 审计中断、重复发布或配额失控。

## Proposal

采用两阶段演进，先交付相互隔离的增量演练能力（Milestone A），待全部验收通过并记录证据后再在独立变更（Milestone B）中删除 Orca 审计专机与内置 AI 开发并同步修订 `C1–C23`。

Milestone A 在 `kiln-server` 内新增可选模块（`KILN_AI_CLOUD_REVIEW`，默认关闭）：

1. **存储与领域隔离**：新增独立的 `ai_mcp_*`、`ai_cloud_*` 表与 `internal/mcp`、`internal/server/ai/cloudreview` 包，只读查询 `dev_work_items.dev_agents` 做独立性核查；演练任务不写 `ai_requests` / `ai_reviews`，不发 GitHub Check Run、PR Review 或 `pr.verified` 事件，不影响合并队列。
2. **协议与鉴权**：对外暴露 MCP 端点（OAuth 2.1 PKCE `S256`、RFC 9728/8414 元数据、复用 Dashboard 管理员会话的浏览器授权确认页及主体级 `allowed_repos` 与订阅 `repo` 过滤）、版本化首唤手册资源 `kiln://mcp/review-handbook/v1`、两个 Standard Webhooks 签名事件（`review.ready` 下发稳定 `data.acquire_ref`，`review.cancelled`）和四个工具（`acquire_review`、`sync_review_session`、`submit_review`、`get_review_status`）。
3. **调度与三段式租约**：支持 `after_fast_ci`、`after_full_ci`、`parallel` 触发模式、防抖窗口（默认 45 秒）、`review.cloud_instructions`（默认 `.kiln/agent/review-cloud.md` 优先于 `review.md`）与 CI/Cloud 分工说明；PR 新范围先取消旧任务再去重；绑定超时（默认 5 分钟，隔离并告警潜在配额泄漏，有限重排 2 次）、硬执行时限（默认 60 分钟，进度更新不续期）与结果接收宽限期（默认 10 分钟，返回 `reconcile` 且仅接收 `completed_at <= execution_deadline`）；`review.execution` 支持 `warn` 与 `enforce`。
4. **交付与脱敏**：主路径接收 UTF-8 不超过 16 KiB 的紧凑 JSON 报告；可选只写 `PUT` 直传回执路径默认关闭（`KILN_AI_CLOUD_DIRECT_UPLOAD`，有效期随租约派生且须提交精确 SHA）；全部持久化副本（含 `raw_report`）入库前剥离本机路径、`Bearer`、`whsec_` 及直传令牌并留存原文 SHA-256。

## Alternatives considered

- **继续维护 Orca 专机**：需要长期运营常驻机器、本机代理、runtime 缓存和 `airunner.v2` 协议，无法发挥 Codex Cloud 的弹性与免运维优势。
- **由 Server 直接调用未公开的 ChatGPT Cloud API**：接口稳定性与授权边界不受官方协议保障，违背面向稳定契约集成的原则。
- **在 Webhook 中直接携带完整 prompt 与 diff**：受事件大小上限与重放风险限制，也不利于并发槽位互斥和 `acquire_ref` 幂等对账。
- **对云端长任务沿用高频心跳轮询**：Codex Cloud 任务可持续数十分钟，心跳抖动易误判失联并触发重复启动浪费配额；改为三段式租约加按需 `get_review_status` 对账。
- **先删 Orca 再接入云端审计**：缺乏真实演练证据前拆除生产门禁风险过高，因此坚持 Milestone A/B 严格隔离。

## Acceptance criteria

- 单元与真实 Postgres 模块功能测试覆盖全部四份验收清单（首次唤醒/订阅/OAuth、多模式/基线漂移/长租约/归档、防抖/CI 门禁/并发合并/故障恢复、16 KiB 边界/脱敏/受限直传/指标）。
- Server 集成测试证明影子演练开启时零新增 GitHub Check Run、零新增 `ai_reviews` 行、不影响 `review.PRVerifications`。
- 关键防线（策略核验、`acquire_ref` 幂等映射、直传回执归属校验）均通过变异验证。
- 所有默认关闭开关不影响现有 Orca 与合并队列行为。

## Risks

- Codex Cloud 平台若未暴露部分实际生效的模型策略字段，`enforce` 模式会阻断启动；默认先用 `warn` 采集证据并记录 `unverified_fields`。
- 绑定超时后远端云会话仍可能继续消耗配额；Server 记录 `quota_leak_warned` 告警并发送 `review.cancelled`，仍需在真实云环境演练中观察清理效果。
- 当前直传回执路径默认关闭，若后续报告普遍超过 16 KiB 需先完成公网安全评估再开启。
