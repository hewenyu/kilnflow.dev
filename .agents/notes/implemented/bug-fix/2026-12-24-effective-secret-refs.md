# Agent Note: 必需 secret 按生效引用收集，旧任务靠运行时求值追踪变量

Status: implemented

## Problem

job 覆盖 workflow `env` 后，旧实现仍取 workflow 与 job 两次插值的 `secrets` 并集，或扫描最终文本，把变量里同样字样的 `${{ secrets.NAME }}` 误当成引用。升级前留下的旧 `Spec` 没有记录哪些占位符来自真实引用，而重算期间如果变量或 environment 变化，两个分支可能展开成完全相同的文本，导致错误清空必需 secret 或卡住阶段 B 发布。

## Decision

- 展开时按生效字段记录真正求值到的 `secrets` 名称，新 `Spec` 标记 `secret_refs: effective`。领取、独占账本和下发只保留固定占位符 `${{ secrets.NAME }}` 仍在的名称。
- `actionkey` 升级到 `v2`，计入排序后的生效 secret 名称（不计 secret 值），防止不同名单共用缓存。写回后只重算尚未执行的 job；已领取 attempt 保持原 key；跟随要求双方 key 相同且名单均已修复。
- 修复旧 `Spec` 时，调用 `workflow.ExpandJobVariant` 只展开该 job 已保存的矩阵变体，通过实现 `expr.Object` 的 `*trackedVars` 在真实求值过程中记录实际读取的 `vars`（区分控制流/选择 secret 的变量，跳过被 job 覆盖的 workflow `env` 键），并复用 `dispatchInputs` 的布尔转换与默认值语义。
- 在展开前和写回事务内两次核对 `config_versions`（新记录带 `scope_kind`/`scope_id` 和 `changed_xid`）及 `environment` 变更，并结合规划快照 `jobs.vars_read_snapshot`（`pg_visible_in_snapshot`）拦截在 `vars_read_at` 之前开启但之后提交的事务；同时要求 `environment`、`env`、`steps`、`signing`、`release` 与已保存 `Spec` 一致。缺少 `vars_read_at` 的迁移旧行忽略创建前的 environment 变更；当 `workflow.GuaranteedSecrets` 证明候选 secret 全部是不依赖变量的直接引用时，也忽略创建前的变量变更。
- 预留前的批量修复独立限时并公平轮转；发布 job 在领取前修复，中断且提交前取消的发布直接结束为 `cancelled` 并关闭 `releases` 记录，阶段 B 暂时无法核对时保持 `running`。

## Alternatives considered

- **用独立静态语法树分析器推断用到的变量（`StringRefsLiveContext` + `secrets_vars.go`）。** 落选：独立分析器必须持续复刻求值器的短路、属性/下标、`dispatchInputs` 布尔转换、矩阵变体选择和大小写规则，每次漏掉一处语义（如常量下标 `vars[format('OPTIONAL')]`、`workflow_dispatch` 布尔 `false`）都会误把未读变量算作依赖或漏掉真实依赖。直接在真实展开中挂 `*trackedVars` 观察实际读取，从构造上与求值语义完全一致。
- **只扫描最终字符串或只信任保存的 `Secrets`。** 落选：前者把变量里的字面文本误当引用，后者保留已被 job 覆盖的失效名称。
- **变量变更后仍按最终文本一致写回。** 落选：两个互斥分支可以展开成完全相同的步骤和占位符文本，覆盖后会丢掉真实 secret 引用。
- **整 run 重新规划后再核对单 job。** 落选：无关 job 的配置错误或矩阵上限会阻断阶段 B 发布恢复，也会混入其他矩阵变体读到的变量。
- **缺少 `vars_read_at` 时回退到 `jobs.created_at`，或一律拒绝所有历史变更。** 落选：对依赖变量的分支切换会漏掉读取后、入库前的变更；对无条件直接引用的阶段 B 发布，创建前记录又会造成永久阻塞。
- **领取时无上限等待修复，或执行中的 CI job 也重算 action key。** 落选：慢读取会挡住其他仓库领取；执行中的 CI job 改 key 会让旧 attempt 污染新缓存条目。
- **只按作用域标签区分变量变更。** 落选：账号级 environment 可以与仓库同名（`owner/name`）。

## Consequences

覆盖后不再引用的 secret 不必配置，变量中的模板文本不会触发误跳过或缺失拒绝，不同名单不会共用缓存。旧任务核对不再维护第二套表达式求值逻辑；代价是展开单个旧变体时需要拉取一次 workflow 与 `runtimes.lock`（按 run 缓存）并保持 `ExpandJobVariant` 与 `Expand` 共用同一展开代码。
