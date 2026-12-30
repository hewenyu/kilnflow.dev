# Agent Note: 批次最大需求优先覆盖与统一时间轴增量成本并行门控，不引入黑盒权重求解器

Status: implemented

## Problem

同一平台配置 2C4G / 4C8G / 8C16G 等多档独占模板并受账号实例上限约束时，纯按到达顺序贪心扩容叠加单机独立 P50 复用判断会暴露三类问题：

1. **小任务抢占稀缺名额**：同优先级下先到的 2C 任务先耗尽仅剩名额，导致必须用 8C 或跨架构 ARM64 的任务无法启动，而大机原本可依次消化小任务。
2. **盲目多档并行**：`gapMissing` 豁免与单机剩余时间窗口未评估整批关键路径缩短量与完整增量成本（最低计费、授权、磁盘、IP、冷热缓存盘与 Spot 重试），常出现单台 4C8G 即可串行消化却额外加开 2C4G 几乎不省时的浪费；同时无样本时跳过在途任务导致复用失效，C10 12h 清理后历史 `attempts` 也丢失机型维度。
3. **回放漏算未覆盖任务**：离线回放未暴露滞留 `pending` 的未覆盖任务数与整批完成时间，单档与多档对比易因漏算不可调度任务而低估成本。

## Decision

1. **同优先级覆盖紧迫度排序与防饥饿**：保留 `Priority DESC` 绝对优先；等待超 `max(2*maxQueueGrace, 10m)` 的任务按创建时间优先排在同优先级未饥饿任务前；其余未满足任务按 `gapMissing` 优先 → 当前可用模板数最少（MRV）→ `CPU DESC` / `Memory DESC` → 时间与 ID 确定性排序，ARM64 与 AMD64 各自按模板计数并共享账号上限。
2. **持久化机型画像与四级确定性耗时兜底**：通过迁移 `0066_attempt_machine_profile.sql` 在 `attempts` 追加 `runner_cpu` 与 `machine_type`（领取与清理前写入，兼容旧行 `NULL`），建立 `(repo, workflow, job, platform, machine_spec)`（样本 ≥ 3）→ `(repo, workflow, job, platform)` → `(repo, platform)` → `120s` 四级兜底，在线与回放共享同一估算链。
3. **统一时间轴串行 vs 并行增量成本门控**：将在途实例（按 `CreatedAt` 折算剩余启动时间）、在线忙碌机与本轮已规划新机统一纳入时间轴，接入空闲热盘池（冷盘加准备惩罚与 12h 存盘费）与 `cloud_zone_health` 24h Spot 抢占重试成本。存在兼容机时对比串行与并行方案的整批关键路径净省时和 `EstimateInstanceCost` 精确成本差，由三档策略显式命名参数 `MinParallelTimeSaved` / `MaxParallelCostPerSavedMinute` 门控。
4. **决策与回放可观测性**：`PlanOutput` / `ScaleAction` 输出增量成本、省时、决策类型与未覆盖数；`ReplayScenarioResult` 与 `kiln cloud replay` 暴露 `uncovered_jobs`、整批完成 P50/P95、并行/复用次数、增量成本、预计省时与决策摘要。

## Alternatives considered

- **MILP / 多目标加权黑盒求解器**：落选。权重系数缺乏物理量纲，线上难以审计与解释“为何加开或复用某档”，且在稀疏突发队列上易震荡。
- **仅在 `cloud_instances` 关联查询机型不改 `attempts`**：落选。违反 C10 12h 清理后 7–90 天历史采样与离线回放仍需保留机型维度的前提。

## Consequences

- 账号名额紧张时大需求与稀缺架构任务不再被先到小任务挤出，同时通过饥饿阈值防止小任务无限延后。
- 多档并行仅在显著缩短整批关键路径且性价比达标时触发；离线回放可直接量化单档与多档的真实覆盖率、整批完工时长与增量成本。
