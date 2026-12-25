# Agent Note: 必需 secret 按生效引用收集，不按最终文本扫描

Status: implemented

## Problem

展开 job 时先插值 workflow 级 `env`，再让 job 级 `env` 覆盖同名变量。secret 名称却取两次插值的并集。workflow 写 `TOKEN: ${{ secrets.PROD }}`、job 覆盖成 `local` 之后，生效环境已经不再引用 `PROD`，`Spec.Secrets` 仍包含它。缺少 `PROD` 时这个 job 无法执行。

后来改成扫描生效定义里的 `${{ secrets.NAME }}`。变量可以把同样的文本当作普通值写入 env，扫描会把它当成必需 secret。领取按扫描结果判断独占，账本却仍看保存的 `Secrets`，两次领取对同一个 host job 的结论可以不一致。

## Decision

展开时记录生效字段里真正求值到的 `secrets` 名称。job 覆盖同名 env 时，用覆盖后的引用替换该键。`Spec.Secrets` 只保存这些名称。

新规划的 Spec 带 `secret_refs: effective`。领取、独占账本、FetchSecrets 和发布解密只保留这份名单里仍以固定占位符出现的名称。占位符两侧各有一个空格。

旧 Spec 没有这个标记。名称已不在生效定义中则丢掉。名称仍以占位符出现时，按该 run 的 workflow 和当前变量重新展开。只有 env、steps、signing、release 与已保存 Spec 一致时才写回新名单和标记。比较不含解析时的行列号。从读取变量起，该 job 用到的变量或它引用的 environment 有过变更时不写回；重新展开之后再核对一次。job 覆盖掉的 workflow `env` 里的变量不算用到。不一致或变量已变时保持待修复。领取和预留跳过仍待重新收集的 job。预留前的重新收集有时限，超时后仍领取其他已就绪的 job。一个 job 超时或失败不挡住其他仍待修复的 job。

action key 计入排序后的生效 secret 名称，算法版本为 2。占位符文本相同、但一个 job 会替换 secret、另一个不会时，两者的 key 不同。旧任务写回名单后重算尚未结束 job 的 key，并取消不再相同的跟随。secret 的值仍不计入。

## Alternatives considered

- **只扫描最终字符串。** 落选：变量值可以是 `${{ secrets.EXAMPLE }}`，扫描分不清这是引用还是普通文本。
- **只信任保存的 `Secrets`。** 落选：旧 Spec 的名单仍含已被覆盖的名称，缺少那个 secret 时 job 仍无法执行。
- **旧 Spec 也只按最终文本和名单求交。** 落选：被覆盖的名称若又出现在变量文本里，求交会把它当成仍需配置的 secret。
- **变量已经变化时仍用当前变量的重新展开覆盖名单。** 落选：条件步骤可能被新变量去掉，或两个分支展开成同样的文本。
- **领取路径上一直等到旧任务重新收集结束。** 落选：读取 workflow 变慢时，其他已就绪的 job 也领不到。
- **同一作用域里任意变量变更都拒绝写回。** 落选：没用到的变量也会让旧任务一直排队。
- **整批修复共用一个时限，每轮都从同一个 job 开始。** 落选：前面的慢读取会挡住后面的旧任务。
- **扫描时接受占位符两侧的任意空白。** 落选：变量可以把 `${{secrets.EXAMPLE}}` 当作普通文本。Runner 只认固定格式。
- **action key 不计入生效 secret 名称。** 落选：占位符相同但只有一个 job 会替换 secret 时，缓存和同 key 合并会混用结果。
- **变量变更从 job 入库时间算起。** 落选：读取变量之后、写入 job 之前的变更会被漏掉。
- **environment 的创建和删除不视为配置变更。** 落选：同名仓库 environment 会整体取代账号级配置。
- **workflow env 被 job 覆盖后仍计入其中的变量。** 落选：覆盖后这个变量不再影响该 job。

## Consequences

覆盖后不再引用的 secret 不必配置。变量里的示例文本不会让 job 被当成引用了 secret。已下发同名 secret 时，Runner 仍替换变量文本里的相同占位符。旧任务领取前按原 workflow 恢复引用。变量或 environment 变了、或定义对不上时，名单保持未修复。占位符相同但生效名单不同的 job 不再共用缓存或互相跟随。回归测试见 planner 的 `secrets_repair_test.go` 以及 actionkey、workflow、runnerapi、runner 中的 secret 用例。
