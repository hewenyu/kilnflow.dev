# Agent Note: 时长用消息参数 `{name, duration}` 按秒传，不由服务端拼成文字或拆成两条消息

Status: implemented

## Problem

Dashboard 的页面数据和跳转提示（`?flash=`）里有时长：Runner 判为离线的阈值、租约有效期、一轮长轮询领取的最长时间。服务端不知道浏览器的语言，所以不能把时长拼成某种语言的文字（"2 分钟"）。跳转提示的参数只能是纯文字或整数，不能嵌套另一条消息；按格式显示的参数只有 `number`（数字）和 `time`（Unix 秒）两种。

## Decision

消息语法里有 `{name, duration}`：参数是秒数（整数），前端按语言显示。

- 前端：`web/src/i18n/messages.ts` 的 `placeholder` 正则识别 `duration`，`fill` 调用 `formatSpan(locale, seconds)`。整分钟写成分钟（`span.minutes`），其余写成秒（`span.seconds`），这两条都是复数文案。
- 服务端：`internal/server/web` 用 `runner_text.go` 的 `seconds(d)` 把 `time.Duration` 换成秒。提示里的时长是整数参数（`intArg(argPoll, …)`、`intArg(argLease, …)`，见 `actions.go`、`runner_detail.go`）；页面数据里的时长是秒数字段（`OfflineAfter`、`LeaseTTL`、`LongPoll`），由前端代入 `{offline, duration}` 这类文案。
- 契约：Go 的 `text_test.go` 里 `placeholderRe` 识别 `duration`，`TestMessagesInDictionaries` 要求这样显示的参数登记为整数。测试辅助 `textZH` 用 `zhDuration` 按与前端相同的规则显示中文，所以 Go 测试能断言完整的中文句子。

run 和 job 的耗时不走这条路：它们由 `lib/format.ts` 的 `dur` 从开始、结束时间算出，用 `duration.*` 文案显示，可以到小时。

## Alternatives considered

- **服务端传秒，每个页面自己格式化好再作为字符串参数传入。** 落选：跳转提示做不到，提示的参数只能是纯文字或整数，服务端生成提示时不知道语言；每个页面也会各写一份格式化代码。
- **每个时长写成两条消息（分钟版、秒版）。** 落选：每处用到时长的文案都要翻倍，选择哪一条的逻辑也要在服务端和前端各写一次。

## Consequences

- 一种格式同时覆盖页面数据和跳转提示，时长的文字只在 `span.*` 定义一次。新增带时长的消息时传秒，写 `{name, duration}`。
- `formatSpan` 只有分钟和秒两档。出现小时级的时长时，要扩展 `formatSpan` 和 `zhDuration`，两处规则必须一致。
- 由这些测试固定行为：`internal/server/web/runner_text_test.go` 的 `TestSeconds`（`seconds` 的取整；带 `{poll, duration}` 的提示显示为"最长约 2 分钟"），以及 `web/src/pages/runners.test.tsx` 的吊销对话框（同一个租约时长在中文下是"约 1 分钟后"，英文下是 "after about 1 minute"）。
- 约定见 [docs/I18N.md](../../../../docs/I18N.md) 的文案写法一节。
