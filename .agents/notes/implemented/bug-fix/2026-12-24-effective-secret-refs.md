# Agent Note: 必需 secret 按生效引用收集，不做旧 Spec 在线修复

Status: implemented

## Problem

job 覆盖 workflow `env` 后，旧实现仍取 workflow 与 job 两次插值的 `secrets` 并集，或扫描最终文本，把变量里同样字样的 `${{ secrets.NAME }}` 误当成引用。

## Decision

- 展开时按生效字段记录真正求值到的 `secrets` 名称，被 job 覆盖的 workflow `env` 键不计入 `Spec.Secrets`。
- 领取、独占账本、下发与发布解密通过 `workflow.ReferencedSecrets` 只保留名单中仍以固定占位符 `${{ secrets.NAME }}` 出现的名称。
- `actionkey` 升级到 `v2`，计入排序后的生效 secret 名称（不计 secret 值），防止不同名单共用缓存。
- 引用了但未配置的 secret 在 `FetchSecrets` / `FetchCredentials` 拒绝下发，Runner 统一按 `user` 失败。
- 不做升级前旧 `Spec` 的在线回溯修复，通过版本升级生效。

## Alternatives considered

- **对升级前的旧 `Spec` 做在线回溯修复（静态语法树偏求值或运行时重新展开加 `config_versions` 快照水位）。** 落选：Kiln 是自托管单管理员 CI，已完成任务主要是历史记录，在线修复需要维护额外的迁移列、每次预留的全量扫描、变量变更核对与 action key 刷新，不仅复杂度高，还可能因变量历史记录把未修复任务卡在 `pending`。前向收集加版本升级能保持调度与凭据链路简单可靠。
- **只扫描最终字符串或保留 workflow 与 job 两次插值的并集。** 落选：前者把变量里的字面文本误当引用，后者保留已被 job 覆盖的失效名称。

## Consequences

覆盖后不再引用的 secret 不必配置，变量中的模板文本不会触发误跳过或缺失拒绝，不同名单不会共用缓存；调度预留与凭据下发无历史扫描开销。代价是升级前已经生成且仍处于未完成状态的旧任务仍按升级前的 `Spec.Secrets` 列表（经 `ReferencedSecrets` 过滤占位符后）处理，不再在线重算。
