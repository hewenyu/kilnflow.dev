# Agent Note: 必需 secret 按生效引用收集，不按最终文本扫描

Status: implemented

## Problem

展开 job 时先插值 workflow 级 `env`，再让 job 级 `env` 覆盖同名变量。secret 名称却取两次插值的并集。workflow 写 `TOKEN: ${{ secrets.PROD }}`、job 覆盖成 `local` 之后，生效环境已经不再引用 `PROD`，`Spec.Secrets` 仍包含它。缺少 `PROD` 时 FetchSecrets 拒绝，这个 job 无法执行。

后来改成扫描生效定义里的 `${{ secrets.NAME }}`。变量可以把同样的文本当作普通值写入 env，扫描会把它当成必需 secret，Bot 触发的 job 被跳过。领取时按扫描结果判断独占，运行中的账本却仍看保存的 `Secrets` 列表，两次领取对同一个 host job 的结论可以不一致。

## Decision

展开时记录生效字段里真正求值到的 `secrets` 名称。job 覆盖同名 env 时，用覆盖后的引用替换该键。`Spec.Secrets` 只保存这些名称。

领取、独占账本、FetchSecrets 和发布解密使用同一规则：只保留 `Spec.Secrets` 里仍以固定占位符出现在生效定义中的名称。占位符两侧各有一个空格。已经保存的 Spec 即使名单仍含被覆盖的名称，也不再要求它。变量插入的相同文本不在名单里，不会被当成引用。

## Alternatives considered

- **只扫描最终字符串。** 落选：变量值可以是 `${{ secrets.EXAMPLE }}`，扫描分不清这是引用还是普通文本。
- **只信任保存的 `Secrets`。** 落选：旧 Spec 的名单仍含已被覆盖的名称，缺少那个 secret 时 job 仍无法执行。
- **扫描时接受占位符两侧的任意空白。** 落选：变量可以把 `${{secrets.EXAMPLE}}` 当作普通文本写入 env。Runner 替换 secret 时也只认固定格式。

## Consequences

覆盖后不再引用的 secret 不必配置。某个名称若仍被其他 step、signing 或发布字段引用，缺失时仍拒绝。变量里的示例文本不会让 job 被当成引用了 secret，也不会让独占账本和领取得出不同结论。回归测试是 `TestExpandOverrideDropsUnusedSecret`、`TestExpandSpacedLiteralTemplateIsNotSecret`、`TestReferencedSecretsIgnoresStaleList`、`TestService_FetchSecrets_overriddenUnused`、`TestService_FetchSecrets_spacedTemplate` 和 `TestService_Acquire_exclusiveHostJobLedger`。
