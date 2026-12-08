# Agent Note: 移除外部设计文档集成，AI 任务从检出的仓库读设计依据

Status: implemented

## Problem

Kiln 提供过一套外部设计文档集成：仓库绑定一个外部文档集，Server 在规划 AI 审计和开发任务时把文档冻结成快照，Agent 经 `kiln-orca task doc` 读取；AI 开发的决策记录再由 Server 单向写到外部的一篇"待决策清单"。

维持它的代价与用处不成比例：

- 三个专用的包（文档提供方、冻结同步、待决策同步）加上散在 AI 领域、Admin API、CLI、Dashboard 和连接器里的支撑代码，连同测试约两万五千行，七张表。
- 冻结不是跨文档原子的，需要维护窗口、保留策略、读写账号的权限隔离和"结果不明"的人工结案流程，部署手册为此写了两节。
- 任务检出的 commit 已经是一份不可变的设计依据；外部快照只在设计文档不在仓库里时才有意义，而把文档放在仓库外正是规格和代码脱节的原因（见[设计规格放在仓库内](../process/2026-12-06-design-specs-in-repo-not-external-wiki.md)）。
- 待决策清单是 PR 之外的第二个队列，写进去的条目没有人处理。

## Decision

Kiln 没有外部文档集成。AI 审计和开发任务的设计依据是任务仓库在被审或被开发的 commit 上的文件，由仓库自己的 `.kiln/agent/review.md`、`.kiln/agent/development.md` 指明读哪些。

- Server 不绑定、不拉取、不保存任何外部文档，也不保存外部文档系统的凭据。`airunner.v2` 没有读取文档的 RPC，`kiln-orca task` 的子命令是 `info`、`check-report`、`claim`、`deliver`、`ci`、`exec`、`done`。
- AI 开发交付报告中的决策记录（`design.decisions`）照常进入 PR 描述的"决策记录"；`confirmed_decision` 照常让 PR 暂停（`kiln:hold`）。需要长期保留的决定由开发 Agent 写成仓库内的决策记录。
- 迁移 `0047_drop_external_docs.sql` 删除相关的表、序列、索引和 `ai_review_requests` 上的文档列。
- AI 协议版本不变：`agentcfg.AIProtocol` 和 `kiln-orca` 的 `protocolVersion` 仍然一致，删掉两个只读 RPC 不影响保留的消息。
- 审计沿用用的规则指纹（`review/plan.go` 的 `policyDigestVersion`）不包含文档摘要。

## Alternatives considered

- **保留集成，只把 Kiln 自己的规格搬回仓库。** 落选：功能没有自己在用的场景之后仍要维护全部代码、迁移和手册，而它解决的问题（给任务一份不可变的依据）在文档入库后由 git 直接解决。
- **保留只读冻结，只删待决策清单同步。** 落选：冻结那一半才是复杂度的主要来源（非原子冻结、保留、重跑时固定依据、权限隔离）。
- **保留 RPC 和 `task doc` 子命令，返回空列表以兼容旧说明。** 落选：留下一个永远为空的接口会让 Agent 和读代码的人以为还有第二个依据来源。旧说明里调用 `task doc` 的 Agent 得到明确的"未实现"错误。

## Consequences

- 使用过绑定的部署在升级后丢失已保存的文档快照、绑定配置和待决策同步记录；交付报告和 PR 中的决策记录不受影响。
- 升级时因"无法拉取设计文档"而受阻的工作项保持受阻，原因改为说明集成已移除，人工重试即可继续；尚未处理的待决策唤醒记录被删除。
- 规则指纹的版本变化使升级前完成的审计不能被合并队列沿用一次：这些 PR 在队列更新分支后重新审计。
- 设计文档不在任务仓库里的团队需要自己把文档同步进仓库；Kiln 不再替他们读。
- `internal/db/migrate_drop_external_docs_test.go` 检查迁移删除了全部对象并处理了已有的行；`internal/archtest` 把这些表登记为已删除，重新引入会失败。
