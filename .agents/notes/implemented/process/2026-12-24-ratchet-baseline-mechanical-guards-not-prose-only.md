# Agent Note: 接入 ratchet-baseline 机械门禁，不靠纯口头约定也不一刀切封禁 nolint

Status: implemented

## Problem

`AGENTS.md` §6 与 `unslop` 约定禁止包级 `init()`、`unsafe`、TypeScript `as any`、无说明的 `@ts-ignore` / `@ts-expect-error` 及随意新增或扩大 `eslint-disable`，但仓库此前尚未启用已部署在 `scripts/governance/ratchet-baseline.mjs` 的棘轮基线，也缺少对 Go `init()` / `unsafe` 的自动阻断。只写在文档里的规则容易在后续会话中被局部绕过，而纯正则扫描代码本体则会对普通字符串字面量产生误报。

## Decision

按“能用语法分析就用 AST，语法工具覆盖不到的注释抑制用棘轮”分工落地：

- **Go AST 检查（`internal/archtest`）**：直接遍历 `cmd/` 与 `internal/` 下的业务 Go 源码（排除测试文件、`testdata/` 与生成代码，覆盖跨平台独立包与 cgo 文件），通过 `go/parser` 禁止包级 `func init()` 与 `"unsafe"` 导入，避免正则误报 `return "unsafe"` 等字面量，并自带正反例与文件枚举单测。
- **TypeScript `any` 检查（ESLint AST）**：沿用 `web/eslint.config.js`（`strictTypeChecked`）与 `kiln-orca/eslint.config.js`（`recommended`）已启用的 `@typescript-eslint/no-explicit-any`，避免正则误报含 `as any` 的提示文本。
- **注释抑制棘轮（`scripts/governance/ratchet.config.json`，接入 `make lint-docs` 与 CI `governance` job）**：
  - `no-unexplained-ts-suppression`：禁止无具体说明的 `@ts-ignore` / `@ts-expect-error` / `@ts-nocheck`（当前 0 存量）。
  - `no-new-eslint-disable`：开启多行模式并匹配**完整抑制指令及规则名**；仓库现有存量已全部收紧为 5 条单行 `eslint-disable-next-line no-control-regex`（无块级 `eslint-disable`），新增指令、改为块级豁免或扩大规则范围都会改变指纹并失败。

## Alternatives considered

- **用正则在 `ratchet.config.json` 中同时检查 Go `unsafe` 与 TS `as any`**：无需依赖 Go/ESLint，但正则无法区分导入/断言与普通字符串，已实测会误报 `return "unsafe"` 与含 `as any` 的提示文本，故移交 AST 工具负责。
- **维持现状（仅靠 `AGENTS.md` 文本约定与人工审计）**：无法在提交前与 CI 中自动阻断新增或扩大的抑制指令。
- **将所有 Go `//nolint` 也纳入棘轮基线冻结**：本仓库 `gosec`（已知有界的 `int32(...)` 转换）与 `nilerr` 存在合理且受 `nolintlint` 强制说明理由的用法，一刀切冻结会阻塞正常 PR。

## Consequences

- `make lint-docs` 与 CI `governance` job 仅用 Node 内置模块校验 TS 抑制棘轮（毫秒级）；`make test-go` 与 CI `test` job 经 `internal/archtest` 做零误报的 Go AST 检查。
- 清理现有 5 条 `eslint-disable-next-line` 中的任意一条后，需在同一改动中运行 `node scripts/governance/ratchet-baseline.mjs --prune --base master` 同步缩小基线。
- 未来若需新增抑制或文本类门禁，优先评估能否由 AST linter 承担，其余再通过 `ratchet-baseline.mjs --init-rule <id>` 增量接入并做反例验证。
