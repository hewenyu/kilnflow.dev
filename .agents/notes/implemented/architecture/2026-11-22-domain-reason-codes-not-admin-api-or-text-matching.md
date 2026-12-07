# Agent Note: 领域原因由 Go 领域层给原因码、Web 层映射为消息，不在 Admin API 加原因码，也不按中文反推

Status: implemented

## Problem

Dashboard 上有一部分说明来自领域层：Runner 不能升级或升级操作被拒绝的原因、本地缓存清理预览的说明、手动触发的校验错误、合并队列的排队状态和出队原因、设置页的校验和前提错误。领域层的 `Error()`、`String()` 和写进数据库的说明都是拼好的中文句子，CLI、日志和 Admin API 读的就是这句话。

英文界面需要知道"是哪种原因、参数是什么"，一句中文给不了这些信息。另一类文字是已经持久化或由 Runner 上报的原文：job 的 `Reason` / `WaitReason`、attempt 的 `Message`、发布错误、Runner 上报的升级失败原因。它们在写入时就只是一句话。

## Decision

- 领域层不接收语言，给出稳定的原因码和原始参数；`Error()` / `String()` 的中文说明从同一个判断生成，留给 CLI、日志和 Admin API。
  - `internal/server/upgradectl`：`Reason`（`Code` 加 `Current`、`Latest`、`Version`、`Expected`、`Detail`）。`Blocker` 返回它，`*RefusedError` 带着它；`RunnerInfos` 返回 `map[int64]RunnerInfo`，同时有 Admin API 的 `Info`（其中 `reason` 是中文说明）和 `Reason`。
  - `internal/server/admin`：`PreviewRunnerCachePurge` 返回 `[]CacheNote`（`Code` 加 Runner 名称、清单时间、job 数）；CLI 用的 `PurgeRunnerCache` 仍给中文 `notes`，两者共用 `purgeRunnerCache`。
  - 其他领域用同样的形状：`planner.DispatchError.Code`、`workflow.InputProblem`、`mergequeue.Note`、`autotag.Note`，以及设置页的哨兵错误和错误类型。
- `internal/server/web` 把原因码映射为消息：`upgradeReasonText`、`cacheNoteText`（`runner_text.go`）、`dispatchErrorText`、`mqNoteText`、`settingsErrText` 等。不认识的原因码有兜底消息，或者原样显示领域层的中文说明。升级原因的消息同时登记为 flash，升级操作被拒绝时直接作为跳转提示。
- Admin API 的 proto 不带原因码，`RunnerUpgradeInfo.reason` 是中文说明，CLI 输出不变。
- 没有原因码的持久化或上报原文作为 `rawText` 或消息参数原样显示，例如 job 的 `WaitReason` 由 `pages/job/sections.tsx` 原样显示。要让这类文字也双语，就在它的写入方加原因码。合并队列和自动打 tag 就是这样做的：迁移 `0046_merge_queue_i18n_reasons.sql` 加了 `reason_code` / `reason_params` 列；升级前写入、没有原因码的旧记录由 `mqNoteText` 原样显示记下的中文。

约定见 [docs/I18N.md](../../../../docs/I18N.md) 的领域层原因码一节。

## Alternatives considered

- **在 proto（`RunnerUpgradeInfo`）中加原因码字段，重新生成代码。** 落选：CLI 和其他 Admin API 客户端不需要按语言显示。只有 Dashboard 需要原因码，而 Dashboard 在 Go 进程内直接调用领域层，所以不必改 proto、不必加数据库列、也不改 CLI 输出。
- **在 Web 层或前端按中文说明反推原因码。** 落选：领域层改一个字，映射就静默失效，而且是用译文做判断。ESLint 规则 `kiln/no-hardcoded-ui-text` 禁止业务代码中出现中文字符串字面量（例如 `.includes('失败')`），这条路在 lint 上就走不通。
- **一次性给调度器、执行、发布、合并队列的写入方都加 `reason_code` 列和迁移。** 落选：一个改动要跨多个领域的写入路径和迁移，会和各领域正在进行的工作改到同一处。原文先原样显示，各领域需要时在自己的写入方结构化。

## Consequences

- 领域层不依赖 Web 层的消息和语言。同一个判断同时产出原因码和中文说明，CLI、日志和 Dashboard 不会分叉。
- 英文界面下，没有原因码的原文（调度器和执行记下的原因、发布错误、Runner 上报的错误、旧记录）仍是中文，作为参数嵌在英文句子中。哪些属于这一类列在 docs/I18N.md 的领域层原因码一节。
- 如果以后 CLI 或其他 Admin API 客户端也要按语言显示，再把原因码加进 proto。
- 由这些测试固定行为：`internal/server/web/runner_text_test.go` 的 `TestUpgradeReasonText`、`TestCacheNoteText`（每个原因码都有自己的消息，并且与 CLI 的中文说明一致）；`merge_queue_text_test.go` 的 `TestMergeQueueNoteText`、`TestAutoTagNoteText`（含旧记录原样显示）；`settings_text_test.go`；以及 `web/eslint/no-hardcoded-ui-text.test.js`（中文字符串字面量报错）。
