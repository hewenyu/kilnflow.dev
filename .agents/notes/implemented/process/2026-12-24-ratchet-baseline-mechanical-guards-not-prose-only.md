# Agent Note: 接入 ratchet-baseline 机械门禁，不靠纯口头约定也不一刀切封禁 nolint

Status: implemented

## Problem

`AGENTS.md` §6 与 `unslop` 约定禁止包级 `init()`、`unsafe`、TypeScript `as any`、无说明的 `@ts-ignore` / `@ts-expect-error` 及随意新增 `eslint-disable`，但仓库此前仅接入了文档预算、决策记录、链接和归属检查，尚未启用已部署在 `scripts/governance/ratchet-baseline.mjs` 的棘轮基线。只写在文档里的规则容易在后续会话中被局部绕过。

## Decision

在 `scripts/governance/ratchet.config.json` 启用 5 条高信噪比、零误报的静态棘轮规则，并接入 `Makefile` 的 `lint-docs` 目标（CI 的 `governance` job 自动执行）：

- `no-go-init`：禁止非测试 Go 源码新增包级 `func init(`（当前 0 存量）。
- `no-go-unsafe`：禁止非测试 Go 源码引入 `"unsafe"`（当前 0 存量）。
- `no-ts-any-cast`：禁止非测试 TypeScript 源码使用 `as any`（当前 0 存量）。
- `no-unexplained-ts-suppression`：禁止无具体说明的 `@ts-ignore` / `@ts-expect-error` / `@ts-nocheck`（当前 0 存量）。
- `no-new-eslint-disable`：将非测试 TypeScript 源码中的 `eslint-disable` 冻结在现有 4 条 `no-control-regex` 存量指纹上，只减不增。

每条规则都自带 `mustMatch` / `mustNotMatch` 自测，并在引入时通过人工注入违规的反例验证确认检查变红。

## Alternatives considered

- **维持现状（仅靠 `AGENTS.md` 文本约定与人工审计）**：不增加维护成本，但无法在提交前和 CI 中自动阻断新增违规，尤其 `kiln-orca` 的 ESLint 配置比 `web` 更宽松，容易漏入 `as any` 或无说明类型抑制。
- **将所有 Go `//nolint` 也纳入棘轮基线冻结**：能阻止新增 `//nolint`，但本仓库 `gosec`（如已知有界的 `int32(...)` 转换）与 `nilerr`（配置解析错误转为业务诊断返回）存在合理且受 `nolintlint` 强制说明理由的用法；棘轮不支持 `--add`，会错误阻塞正常业务 PR。

## Consequences

- `make lint-docs` 与 CI `governance` job 额外增加一次纯 Node 内置模块扫描（毫秒级，不联网、不装依赖）。
- 清理现有 4 条 `eslint-disable` 中的任意一条后，需在同一个改动中运行 `node scripts/governance/ratchet-baseline.mjs --prune --base master` 同步缩小基线。
- 未来若发现新的高频缺陷类别，通过 `ratchet-baseline.mjs --init-rule <id>` 增量接入并做反例验证。
