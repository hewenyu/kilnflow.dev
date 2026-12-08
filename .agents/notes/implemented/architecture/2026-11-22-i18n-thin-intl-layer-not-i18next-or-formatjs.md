# Agent Note: Dashboard 多语言用自写的薄层加浏览器 Intl，不用 i18next 或 FormatJS

Status: implemented

## Problem

Dashboard 要按用户的语言显示简体中文或英文。翻译层要满足这些要求：

- 键有类型检查；按数量选择复数形式。
- 富文本只能是词典里预先写好的标签，参数中的内容不能变成标签或 HTML。
- 非 React 模块（`lib/api.ts`、`lib/format.ts`、`app/router.tsx`）也要能翻译。
- 服务端不知道浏览器的语言，只给消息（键加参数），由前端翻译。
- 仓库约定不新增模块级的可变状态，所以不能有全局的"当前语言"或可变的 translator。

## Decision

翻译层在 `web/src/i18n/` 里自己实现，复数、数字、日期交给浏览器的 `Intl.PluralRules`、`Intl.NumberFormat`、`Intl.DateTimeFormat`：

- `messages.ts` 只有纯函数（`translate`、`segments`、`parseText`、`formatSpan`、`placeholders`），语言总是由调用方传入。文件中的两个 `Map` 只缓存按语言创建、内容不变的 `Intl` 对象。
- `locale.tsx` 提供 `LocaleProvider`、`useLocale`、`useT`、`useText`、`<Msg>`、`<Trans>`，当前语言放在 React context 里。非 React 的函数显式接收语言，例如 `format.ts` 的 `ago(t, now, locale)`。
- 文案语法只有四种：`{name}`；`{name, number|time|duration}`；按参数 `count` 选择的复数对象（`{"one": …, "other": …}`）；成对标签 `<tag>…</tag>`，由 `<Trans tags={…}>` 提供元素。参数在切分标签之后才代入，参数中的 `<`、`>` 永远是普通文字。
- `web/package.json` 没有 i18n 依赖。`web/src/i18n/` 的非测试代码有 4 个文件，约 360 行，其中 `messages.ts` 200 行。

约定和用法写在 [docs/I18N.md](../../../../docs/I18N.md)。

## Alternatives considered

- **i18next + react-i18next。** 落选：它围绕一个运行时的全局实例工作，与"语言显式传入、没有模块级可变 translator"的约定冲突。服务端消息的校验和富文本不注入仍要另外约束，还要新增依赖。
- **FormatJS（react-intl，ICU 消息格式）。** 落选：自带 ICU 解析器，概念和体积都超出实际需要（键查找、参数代入、复数、受限标签）。服务端消息和富文本注入同样要另外约束，也要新增依赖。

## Consequences

- 不新增 npm 依赖。翻译函数是纯函数，非 React 模块和测试可以直接调用。
- 不支持 ICU 的 `select`、序数、嵌套复数等语法。如果需要这些能力的文案经常出现，再评估换成 FormatJS。
- 占位符语法有两份实现：前端 `messages.ts` 的 `placeholder` 正则，以及 Go 契约测试 `internal/server/web/text_test.go` 的 `placeholderRe`。两者靠手工保持一致，改语法时要同时改。词典格式见 [JSON 词典的决策记录](2026-11-22-i18n-json-dictionary-not-ts-literal.md)。
- 由这些测试固定行为：`web/src/i18n/messages.test.ts` 覆盖两种语言的键和参数一致、0/1/2 的复数、未知键和缺参的兜底、参数中的标签不生效；`web/src/i18n/locale.test.tsx` 覆盖语言优先级、浏览器存储不可用、切换后保存语言并更新 `<html lang>`。
