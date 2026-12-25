# Agent Note: 必需 secret 按生效引用收集，不按最终文本扫描

Status: implemented

## Problem

展开 job 时先插值 workflow 级 `env`，再让 job 级 `env` 覆盖同名变量。secret 名称却取两次插值的并集。workflow 写 `TOKEN: ${{ secrets.PROD }}`、job 覆盖成 `local` 之后，生效环境已经不再引用 `PROD`，`Spec.Secrets` 仍包含它。缺少 `PROD` 时 FetchSecrets 拒绝，这个 job 无法执行。

后来改成扫描生效定义里的 `${{ secrets.NAME }}`。变量可以把同样的文本当作普通值写入 env，扫描会把它当成必需 secret，Bot 触发的 job 被跳过。领取时按扫描结果判断独占，运行中的账本却仍看保存的 `Secrets` 列表，两次领取对同一个 host job 的结论可以不一致。

## Decision

展开时记录生效字段里真正求值到的 `secrets` 名称。job 覆盖同名 env 时，用覆盖后的引用替换该键。`Spec.Secrets` 只保存这些名称。

新规划的 Spec 带 `secret_refs: effective`，`Secrets` 只含生效引用。领取、独占账本、FetchSecrets 和发布解密只保留这份名单里仍以固定占位符出现的名称。占位符两侧各有一个空格。

旧 Spec 没有这个标记。名单里的名称若已不在生效定义中，直接丢掉。若名称仍以占位符出现，只看最终文本分不清它是仍有效的引用，还是被覆盖的名称又出现在变量文本里。这时按该 run 的 workflow 和当前变量重新展开。只有重新得到的 env、steps、signing、release 与已保存 Spec 一致时，才只保留新名单里仍出现在已保存 Spec 中的那些名称并写回标记。比较只看 `jobs.spec` 里保存的字段，不含解析时的行列号。规划之后该 job 用到的变量有过变更时不写回，因为不同条件分支可以展开成同样的文本；重新展开之后再核对一次。没有用到的变量变更不阻止写回。不一致或变量已变时保持待修复。领取和预留跳过仍待重新收集的 job。预留前的重新收集有时限，超时后仍领取其他已就绪的 job。一个 job 超时或失败不挡住其他仍待修复的 job。

## Alternatives considered

- **只扫描最终字符串。** 落选：变量值可以是 `${{ secrets.EXAMPLE }}`，扫描分不清这是引用还是普通文本。
- **只信任保存的 `Secrets`。** 落选：旧 Spec 的名单仍含已被覆盖的名称，缺少那个 secret 时 job 仍无法执行。
- **旧 Spec 也只按最终文本和名单求交。** 落选：被覆盖的名称若又出现在变量文本里，求交会把它当成仍需配置的 secret。
- **变量已经变化时仍用当前变量的重新展开覆盖名单。** 落选：条件步骤可能被新变量去掉，已保存步骤仍引用的 secret 会被写成空名单并标成生效引用。两个分支也可以展开成同样的文本，只比较展开结果仍会用新分支的空名单覆盖旧引用。
- **领取路径上一直等到旧任务重新收集结束。** 落选：读取 workflow 变慢时，其他仓库已经就绪的 job 也领不到。
- **同一作用域里任意变量变更都拒绝写回。** 落选：这个 job 没用到的变量也会让旧任务一直排队。
- **整批修复共用一个时限，每轮都从同一个 job 开始。** 落选：排在前面的慢读取会让后面仍待修复的旧任务一直得不到重试。
- **扫描时接受占位符两侧的任意空白。** 落选：变量可以把 `${{secrets.EXAMPLE}}` 当作普通文本写入 env。Runner 替换 secret 时也只认固定格式。

## Consequences

覆盖后不再引用的 secret 不必配置。某个名称若仍被其他 step、signing 或发布字段引用，缺失时仍拒绝。变量里的示例文本不会让 job 被当成引用了 secret，也不会让独占账本和领取得出不同结论。同一 job 已下发同名 secret 时，Runner 仍替换变量文本里的相同占位符。升级前已规划、覆盖后又撞上同名变量文本的任务，领取前按原 workflow 恢复引用。规划后变量变了、已保存定义对不上或条件分支展开成同样文本时，名单保持未修复，这个 job 先不领取。回归测试是 `TestExpandOverrideDropsUnusedSecret`、`TestExpandSpacedLiteralTemplateIsNotSecret`、`TestReferencedSecretsIgnoresStaleList`、`TestRepairLegacyOverrideAndLiteral`、`TestRepairKeepsReferencedSecret`、`TestRepairRefusesChangedVars`、`TestRepairReleaseIgnoresSourcePos`、`TestRepairRefusesSameRenderedBranch`、`TestRepairIgnoresUnrelatedVariable`、`TestRepairRefusesConcurrentVarChange`、`TestRepairOpenSecretsSlowJobDoesNotStarve`、`TestReserveSkipsUnrepairedSecrets`、`TestService_FetchSecrets_overriddenUnused`、`TestService_FetchSecrets_spacedTemplate`、`TestService_FetchSecrets_legacyOverrideLiteral`、`TestService_Acquire_repairFailureKeepsSecretList`、`TestService_Acquire_slowRepairStillClaimsReadyJob`、`TestExecuteSubstitutesDeliveredSecretInVarText` 和 `TestService_Acquire_exclusiveHostJobLedger`。
