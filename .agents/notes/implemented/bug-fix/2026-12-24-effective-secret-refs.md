# Agent Note: 必需 secret 按生效定义收集，不按插值历史

Status: implemented

## Problem

展开 job 时先插值 workflow 级 `env`，再让 job 级 `env` 覆盖同名变量。secret 名称却取两次插值的并集。workflow 写 `TOKEN: ${{ secrets.PROD }}`、job 覆盖成 `local` 之后，生效环境已经不再引用 `PROD`，`Spec.Secrets` 仍包含它。缺少 `PROD` 时 FetchSecrets 拒绝，这个 job 无法执行。

## Decision

规划结束后，从生效的 `env`、step `env`、`signing` 和发布凭据里重新收集仍出现的 `${{ secrets.NAME }}`。领取、FetchSecrets 和发布解密也按这份生效引用判断，已经保存的 Spec 即使 `Secrets` 仍是旧列表，也不再要求已被覆盖的名称。

## Alternatives considered

- **覆盖同名变量时不再插值被盖掉的 workflow 值。** 落选：只修正新的规划。已经写入 `jobs.spec` 的 `Secrets` 仍是旧列表，领取时继续拒绝；signing 和发布字段也要从最终定义收集。
- **继续信任 `Spec.Secrets`。** 落选：Bot 跳过、cache 警告和独占 Runner 仍会把未使用的名称当成引用。

## Consequences

覆盖后不再引用的 secret 不必配置，job 可以执行。某个名称若仍被其他 step、signing 或发布字段引用，缺失时仍拒绝。回归测试是 `TestExpandOverrideDropsUnusedSecret`、`TestService_FetchSecrets_overriddenUnused` 和 `TestService_FetchSecrets_stepStillReferences`。
