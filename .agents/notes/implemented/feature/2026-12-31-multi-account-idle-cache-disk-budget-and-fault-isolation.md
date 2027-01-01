# Agent Note: 多账号空闲缓存盘三层预算、故障域隔离与防先删再建调度

Status: implemented

## Problem

多平台（Linux AMD64 / ARM64 / Windows）与多 GCP 账号并行弹性扩容下，持久化缓存数据盘暴露出四类问题：

1. **故障域串扰**：VM 创建遇可用区缺货（`ErrStockout`）、配额不足（`ErrQuota`）或其他非盘错误时，将报错写入复用的 `cloud_cache_disks.last_error`，导致健康闲置盘被标红告警；同时正常生命周期淘汰（超池上限、闲置过期、配置不匹配、手动删除）也复用 `last_error`，与真实盘故障难以区分，而跨区成功后的回退轨迹丢失。
2. **多平台与多账号空闲盘失控**：单池物理上限仅约束单个 `(provider_id, arch_key, disk_type, size_gb)` 池，三平台并发波峰后各池空闲盘叠加超出单账号预期，且突发溢出账号无法设为“用完即清零空闲盘”，多账号之间也缺少可选全局存盘上限。
3. **先删再建抖动**：原 `ReconcileOnce` 在 `scaleUp` 之前执行容量淘汰，上一批任务刚释放热盘而队列仍有同池 `pending` 任务时，热盘可能先被删掉再重新建冷盘。
4. **多账号热盘与故障切换迟钝**：多 GCP 账号同等单价模板未按热盘优先决胜；主账号全区缺货进入冷却时需等下一轮周期才切换到备选账号。

## Decision

1. **故障域与诊断列隔离**：
   - 迁移 `0071` 为 `cloud_cache_disks` 增加 `deletion_reason`，为 `cloud_instances` 增加 `zone_fallback_note`，并幂等清理历史被 VM 缺货/配额错误污染的闲置盘 `last_error` 及回填正常淘汰原因。
   - 非盘建机错误回盘时清空 `last_error`，跨区回退轨迹写入 `cloud_instances.zone_fallback_note`；仅真实盘故障（`ErrDiskInUse`、`ErrNotFound`、删盘失败、`toxic_boot_failures`）保留在盘 `last_error`。
   - 管理面 `CloudCacheDisk` 暴露 `arch_key`、`deletion_reason` 与确定性 `error_kind`（`""` / `retired` / `create_failed` / `disk_fault`），CLI 与 Dashboard 同步区分展示且仅 `disk_fault` 标红告警。
2. **三层空闲缓存盘预算与防先删再建顺序**：
   - 迁移 `0072` 为 `cloud_providers` 增加 `max_idle_cache_disks`（`NULL` 跟随 `max_instances`，`0` 不保留空闲盘，`N > 0` 显式上限），并在 `kv` 增加可选跨账号全局上限 `autoscaling.max_idle_cache_disks`。
   - `ReconcileOnce` 调整为七步：`reclaimInstances` → `reconcileIncompatibleCacheDisks` → `reclaimDisks` → `scaleUp` → `reconcileCacheDiskBudgets` → `reclaimDisks`（同轮对已失败盘去重，不重复调云）→ `reconcileOrphans`。
   - 三层预算按顺序执行：Layer 1 单池物理上限（`creating + attached + idle <= poolCap`）→ Layer 2 账号空闲盘预算（仅计 `idle`，不可调度盘优先，按池内 `poolRank = activeInPool + idx` 保底留热盘）→ Layer 3 全局空闲盘上限（跨账号按 `arch_key` 计算 `globalArchRank`，停用账号或关闭模板盘最先淘汰）。仅在预算超限时懒加载活跃 `pending` 需求保护匹配热盘，并跳过冷却盘。
3. **多账号热盘决胜与快速故障切换**：
   - 规划器同成本比较在 `unitCost` 之后即优先 `hasWarmDisk`，再比较剩余规格与优先级。
   - `scaleUp` 中若某模板刚因缺货/配额进入冷却且仍有待办任务，单轮内有界重算（最多 4 轮）立即切换到同级可用账号。

## Alternatives considered

- **按账号总盘数（含 `creating`/`attached`）而非仅按 `idle` 盘计预算**：落选；突发并发时挂载盘会挤占其他平台正在使用的热盘配额，而 Layer 1 已保证单池物理上限不会失控。
- **按简单全局 LRU 直接淘汰多余空闲盘**：落选；某一平台连续高频构建会把低频平台（如 Windows 或 ARM64）的唯一热盘全部挤掉，按 `poolRank` / `globalArchRank` 优先淘汰重复热盘可兼顾跨平台保底与冷启动性能。
- **新增后台独立定时协程专门做缓存盘淘汰**：落选；引入跨协程竞态与先删再建风险，并入单一持有 advisory lock 的 `ReconcileOnce` 主循环更简单且确定。

## Consequences

- 正常淘汰与建机缺货不再制造虚假红字告警，排障可直接区分云区缺货、建机失败与真实盘故障。
- 突发溢出账号可设 `max_idle_cache_disks=0` 用完即清零，主账号与多账号共享集群可精确控制存盘成本并保留各平台保底热盘。
- 涉及的 `SetAutoscaleGlobalDiskBudget` RPC、`POST /settings/autoscaling/disk-budget` 路由与 `kiln cloud disk budget` 命令均已纳入 `admin_coverage_manifest.json` 双向覆盖门禁。
