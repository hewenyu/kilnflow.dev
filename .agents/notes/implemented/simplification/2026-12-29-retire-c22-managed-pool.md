# Agent Note: 退役 C22 并移除未接通的托管 Runner 池代码与遗留列

Status: implemented

confirmed_decision: C22

## Problem

原已确认决定 C22 为未接通的托管 Runner 池预留了 `attempts.managed_pool`、`attempts.phase`（`reserved`/`submitting`/`queued`/`running`/`unknown`）、`ManagedSource`/`ManagedPool` 调度模型、引擎分阶段状态转移（`Release`/`MarkStarted`/`markUnknown`/`cancelReserved`）与 `cicheck` 未开始特判。多云弹性算力已在[多云弹性按需临时 Runner 与 GCP Provider 决策记录](../feature/2026-12-28-multi-cloud-ephemeral-runners-and-gcp-provider.md)中确立统一走 Spot/按需临时 Native Runner 出站注册与领取链路，托管池直派从未在生产接入，继续保留会产生无消费方的代码分支、调度快照结构与数据表死列。经 2026-12-29 用户确认退役 C22 并彻底清理遗留代码、测试与数据库列。

## Decision

1. **退役已确认决定 C22 并同步规格文档**：在 `docs/decisions.md` 与 `AGENTS.md` 将 C22 标记为已退役（保持编号稳定），明确 CI 执行统一由 Native Runner（含多云弹性 Spot/按需临时 Runner）领取并立即进入 `running`，同事务完成选中、`epoch+1`、建 attempt 与签发租约；移除 `docs/PLAN.md` 与 `docs/spec/04-ci-exec.md` 中托管分阶段与托管池表述，保留 Native 原子领取与多云弹性扩缩容/缓存盘规格。
2. **追加迁移清理遗留列并恢复约束**：新增 `migrations/0061_drop_managed_pool.sql`（不修改 `0001–0060`），清理可能残留的托管 attempt 后删除 `attempts.managed_pool`、`attempts.phase` 及约束 `attempts_executor_known`、`attempts_native_running`，恢复 `attempts_runner_known CHECK (runner_id IS NOT NULL OR runner_name IS NOT NULL)`；在 `migrations/schema_test.go` 补充死列已删除检查与 `attempts_runner_known` 约束违例验证。
3. **移除托管池代码并精简调度核心与状态机**：
   - 删除 `internal/server/ci/engine/managed.go` 与 `managed_test.go`，将 `ErrStale` 迁至 `engine.go`，清理 `engine.go`、`sweeper.go` 与 `cicheck/checkrun.go` 中托管分阶段、托管租约/超时与未开始特判。
   - 精简 `internal/server/ci/cistore/attempts.go`，删除 `Phase`、`AttemptExec`、`GetAttemptExec`、`ManagedPoolLabel`，将 `AttemptExecutorSQL` 简化为 `coalesce(r.name, a.runner_name, '')`。
   - 精简 `internal/server/ci/scheduler/`，删除 `ManagedPool`、`PoolState`、`CapServices`、`Resource`、`Snapshot.Pools`、`ManagedSource`、`ManagedTrigger`、`Trigger`、`Reserved` 与托管账本查询，`Reserve` 收敛为纯 Native 领取并完整保留 `NativeRunner`、`Requirements`、`RequirementsOf`、`OutranksNative`、`AcceptsNow`、`LegacyFree` 与 `CapEffects` 供 `autoscale/planner` 复用。

## Alternatives considered

- **保留 `ManagedSource` 接口与 `attempts.phase` 列作为未来扩展点**：落选；现网弹性算力已走临时 Native Runner，没有真实消费方的预留抽象与数据库约束会持续增加调度核心、状态机和迁移维护负担，后续若确有外部直派需求可按届时契约重新设计。
- **仅删除代码而不删数据库列**：落选；保留 `attempts.managed_pool`/`phase` 与旧约束会导致 schema 与业务模型漂移，新代码与测试容易误用死列。

## Consequences

- `internal/server/ci/scheduler`、`engine`、`cistore`、`cicheck` 与 `runnerapi` 仅维护单一的 Native Runner 领取与生命周期路径，调度核心继续保持零协议、零云 SDK 边界。
- 升级到包含迁移 `0061_drop_managed_pool.sql` 的版本后，`attempts.managed_pool` 与 `attempts.phase` 被移除，已删除 Runner 的历史 attempt 继续由 `attempts.runner_name` 和 `attempts_runner_known` 约束保障。
