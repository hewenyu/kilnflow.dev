# Agent Note: 多语言词典用 JSON，不用 TS 字面量加生成给 Go 的快照

Status: implemented

## Problem

同一份界面文案有两个读者：前端打包时把它构建进 `kiln-server`；Go 的契约测试要检查服务端发出的每条消息在词典中都有，而且参数一致。词典格式要让两边都能读到同一份文案，并且尽早发现缺键和参数不一致。

## Decision

- 词典是 `web/src/i18n/locales/zh-CN.json` 和 `en.json`，由 `web/src/i18n/messages.ts` 直接 import。
- 键在编译期检查：`MsgKey = keyof typeof zh`；`zhDict` 的类型按 `keyof typeof en` 标注，`enDict` 按 `MsgKey` 标注，所以任一语言缺键都是类型错误。`msg()`、`useT()` 返回的函数、`<Trans id>` 都只接受 `MsgKey`。
- 参数在测试期检查：
  - 前端的 `messages.test.ts`（"词典完整性"）检查两种语言的键集合相同，每条文案的参数名和格式相同。
  - Go 的 `internal/server/web/text_test.go` 用 `loadDict` 直接读这两个 JSON 文件。`TestMessagesInDictionaries` 检查 `messages` 中登记的每条服务端消息在两种语言里都有、参数名与登记的一致、按格式显示的参数登记为整数；`TestMsgIDsRegistered` 检查包中声明的每个 `msgID` 常量都已登记。

## Alternatives considered

- **TS 字面量词典（`as const`，编译期能推导出每条文案的占位符），Go 读取一份生成的快照。** 落选：多一个生成步骤，还要多维护一份必须与源文件同步的产物。用 JSON 只有一个文件，前端和 Go 都能直接读，文案只定义一次。

## Consequences

- 文案只有一份，Go 侧不需要生成步骤。
- JSON 导入后值的类型是 `string`，编译期拿不到占位符。前端调用 `t()` 时参数名写错，编译不会报错；页面上该位置显示 `…`（`missingParam`），要靠页面测试发现。如果出现参数写错而测试没有发现的情况，再考虑生成参数类型。
- 服务端消息的参数由 Go 契约测试兜底；前端自己的消息只有页面测试和 `pages/fixtures_locale.test.tsx`（逐份检查全部 fixtures 在英文下没有残留的中文）兜底。
- 翻译层本身的取舍见 [自写薄层的决策记录](2026-11-22-i18n-thin-intl-layer-not-i18next-or-formatjs.md)，约定见 [docs/I18N.md](../../../../docs/I18N.md)。
