# Agent Note: 必需 secret 按生效引用收集，不按最终文本扫描

Status: implemented

## Problem

展开时 workflow 级 `env` 先插值，job 级同名变量再覆盖。secret 名称却取两次插值的并集。job 把 `TOKEN` 覆盖成 `local` 后，生效环境不再引用 `PROD`，名单仍包含它，缺少该 secret 时 job 无法执行。

后来改成扫描最终文本里的 `${{ secrets.NAME }}`。变量值可以是同样的普通文本，扫描会把它当成引用。领取按扫描结果判断独占，账本仍看保存的名单，两次结论可以不一致。

## Decision

展开时记录生效字段里真正求值到的 `secrets` 名称，覆盖同名 env 时替换该键。新 Spec 带 `secret_refs: effective`。领取、独占、FetchSecrets 和发布解密只保留名单里仍以固定占位符出现的名称。

旧 Spec 的名称若已不在生效定义中则丢掉。仍以占位符出现时，按原 workflow 和当前变量重新展开。env、steps、signing、release 须与已保存 Spec 一致，比较不含行列号。从读取变量起，用到的变量或 environment 有过变更则不写回，展开后再核对一次。被 job 覆盖的 workflow 变量不算用到。缺少读取时间时，相关配置有过变更就不写回。已开始执行的 job 不改名单。对不上时保持待修复；领取和预留跳过这些 job。重新收集有时限，一个 job 失败不挡住其他 job。

action key 计入排序后的生效 secret 名称，版本为 2。写回后只重算尚未开始执行的 job，并取消 key 不再相同的跟随，包括其他 run。已领取的 attempt 保持原 key，完成时按它写缓存。沿用结果前核对双方 key 和名单。secret 的值不计入。

## Alternatives considered

- **只扫描最终字符串。** 落选：变量文本会被当成引用。
- **只信任保存的 `Secrets`。** 落选：已被覆盖的名称仍会挡住执行。
- **旧 Spec 只按最终文本和名单求交。** 落选：变量文本里的同名占位符会被当成仍需配置。
- **变量变化后仍按当前展开覆盖名单。** 落选：两个分支可以展开成同样的文本。
- **领取时一直等到重新收集结束。** 落选：慢读取会挡住其他已就绪的 job。
- **任意变量变更都拒绝写回。** 落选：没用到的变量也会让旧任务排队。
- **整批修复共用一个时限且每轮从同一 job 开始。** 落选：前面的慢读取会挡住后面的旧任务。
- **占位符接受任意空白。** 落选：Runner 只认固定格式。
- **action key 不计入生效 secret 名称。** 落选：替换规则不同的 job 会混用缓存。
- **变量变更从入库时间算起。** 落选：读取之后、入库之前的变更会被漏掉。
- **environment 变更不视为配置变更。** 落选：同名仓库 environment 会取代账号级配置。
- **被覆盖的 workflow 变量仍算用到。** 落选：覆盖后它不再影响该 job。
- **执行中的 job 也重算 key。** 落选：旧 attempt 的结果会写到新 key 下。
- **跟随者在对方成功后直接沿用结果。** 落选：其他 run 可能拿到名单不同的结果。
- **缺少读取时间时回退到入库时间。** 落选：入库前的变更会被漏掉。

## Consequences

覆盖后不再引用的 secret 不必配置。变量示例文本不会被当成引用。旧任务领取前恢复引用；变量、environment 或定义对不上时保持未修复。名单不同的 job 不再共用缓存或互相跟随。回归测试见 `secrets_repair_test.go` 以及 actionkey、workflow、runnerapi、runner 的 secret 用例。
