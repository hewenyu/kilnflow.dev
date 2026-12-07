# Agent Note: 日志接口的错误正文是消息 JSON，不是中文纯文本

Status: implemented

## Problem

日志片段接口 `/jobs/{id}/log` 和 `/ai/tasks/{id}/log` 由页面脚本轮询调用，CI 的 job 页和 AI 任务页共用 `LogViewer`。接口出错时（未登录、参数无效、找不到对象或 attempt、内部错误）要给用户一句说明。服务端不知道浏览器的语言，这句说明要能随 Dashboard 的语言显示，切换语言后也要跟着变。Admin 层（`admin.Service`）对"找不到"的说明是中文原文，不能直接显示。

## Decision

- 错误响应的正文是消息的 JSON，格式与页面数据中的 `uiText` 相同（`{"id", "params"}`），`Content-Type: application/json`。正常响应仍是日志原文（`text/plain`），元数据在 `X-*` 头中。
- 服务端：`internal/server/web/errors.go` 的 `apiError(w, status, uiText)` 写出错误。`logError` 只判断错误是不是 `connect.CodeNotFound`：是就返回 404，由 `logSubject.notFound(id, attempt)` 按请求的 id 和 attempt 判断找不到的是对象本身还是指定的 attempt。job 和 AI 任务各有一组消息，不解析 `admin.Service` 的说明原文。其他错误返回 500，带 `log.errServer` 和错误编号。参数无效是 400（`log.errBadAttempt`、`log.errBadOffset`）；未登录是 401（`api.unauthorized`，见 `web.go`）。
- 前端：`web/src/pages/job/poller.ts` 的 `errorText` 在响应是 `application/json` 时用 `parseText` 解析成消息保存，其他响应原样作为文字。`LogViewer` 显示时按当前语言翻译，所以切换语言只需重新渲染，不重新请求。AI 任务日志走同一套机制，用另一组消息。

约定见 [docs/I18N.md](../../../../docs/I18N.md) 中页面脚本调用的接口一节。

## Alternatives considered

- **错误仍是纯文本，前端只按状态码给通用说明。** 落选：纯文本正文是中文，英文界面下不能直接显示；只按状态码给说明，又会丢掉具体信息，比如找不到的是对象本身还是指定的 attempt，以及内部错误的编号。

## Consequences

- 两个日志接口的错误格式与页面数据相同，前端只有一种解析方式，共用的 `LogViewer` 不会遇到两种错误格式。
- 错误响应的 `Content-Type` 是 `application/json`。如果有脚本依赖日志接口错误的纯文本，它们会读到 JSON。目前只有 Dashboard 调用这两个接口；新增其他调用方时，要按 JSON 处理错误正文。
- 前端对非 JSON 的错误正文原样显示，声明是 JSON 却解析不了的也原样显示。
- 由这些测试固定行为：`internal/server/web/detail_test.go` 的 `TestGetLog`（未登录、job 不存在、attempt 属于别的 job、offset 和 attempt 无效时的状态码、`application/json` 和中文说明）；`ci_text_test.go` 的 `TestLogSubjectNotFound`（job 和 AI 任务、有无 attempt 的四种说明）；`web/src/pages/job/poller.test.ts`（JSON 错误按消息保存，纯文本和无法解析的 JSON 原样显示）。
