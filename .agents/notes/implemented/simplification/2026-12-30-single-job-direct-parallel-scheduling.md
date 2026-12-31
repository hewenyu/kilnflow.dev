# Agent Note: 确立 C24 单机单任务、统一全量释放与直通并行调度，移除单机多任务切分与人为串行拦截

Status: implemented

confirmed_decision: C24

## Problem

Kiln 的 Runner 执行器与调度体系此前围绕“单机多任务装箱”（`max_jobs`）演化出多条互相耦合的分叉路径：

1. **Runner 侧资源配额分叉**：常驻机与 `max_jobs > 1` 机器对 OCI 容器严格按 `job.resources` 限死 `--cpus`/`--memory`，而“弹性独占机”（`ephemeral && max_jobs == 1`）单独走整机释放公式，导致同一 workflow 在常驻机与云机上的实际可用核数与内存行为割裂，且常驻机空闲算力被人为闲置。
2. **单机多任务记账与切片脆弱**：`host` 执行器本就不强制单任务容器配额，OCI 多任务切分又极易因并发编译/测试争抢 CPU、内存与磁盘缓存导致抖动和误 OOM；Runner 与 Server 两侧为此维护 `usedCPU`/`usedMem` 扣减、`max_jobs` 槽位与独占任务互斥判断。
3. **调度与弹性扩容的人为拖慢**：调度器设置延迟让位（`SchedDelay`）等待“更优空闲机”，弹性扩容再叠加串行复用门槛与策略档位估算，在多任务并发就绪时反而人为推迟并行执行并增加预测偏差。

经 2026-12-30 用户确认，确立新红线 **C24**，将执行器、调度与弹性扩缩容全面收口为单机单任务与直通并行模型。

## Decision

1. **单机单任务**：每台 Runner（常驻、按需、Spot）同一时刻仅执行 1 个 Job。Runner 移除 `config.toml` 的 `max_jobs` 配置项，向 Server 上报的 `Capacity.MaxJobs` 固定为 `1`，空闲非 drain 非升级试用时 `AcquireRequest.MaxJobs` 固定为 `1`（忙碌、drain 或升级试用期为 `0`，保持与既有 `runner.v1` 协议兼容）。Runner 移除多任务 `usedCPU`/`usedMem` 记账，改为单活跃任务追踪。
2. **常驻与弹性统一全量释放**：删除 `isEphemeralExclusive()` 分叉。所有 Runner 执行 OCI job 时统一释放全量 `ociCap.cpu`（已扣 `reserve_cpu` 与 Docker `NCPU`）及 `hostMem - max(reserve_memory, min(1GiB, hostMem/8)) - serviceReserve`；`job.resources` 仅作准入与云机选型请求，不作单机切片限额。`host` 执行器沿用宿主机可用容量且注入 `KILN_CPU_COUNT`。
3. **云模板标称套餐与直通并行**：云模板默认按标称套餐匹配（保留实测护栏与 `resources.strict: true` 严格模式）；已就绪任务只要有空闲机或配额内可扩容云机即并行执行，不设人为延迟让位或串行复用拦截。

## Alternatives considered

- **保留 `max_jobs` 可配置并仅将默认值改为 1**：仍需在 Runner、调度器、容量扣账、模板校验、CLI 与 Dashboard 中维护多任务分支与测试矩阵，无法消除常驻/弹性 OCI 配额分叉与多任务装箱复杂度。
- **仅对弹性机放开整机资源、常驻机继续按 `job.resources` 限额**：常驻单任务机器在执行小声明任务时白白闲置大部分 CPU 与内存，且需要维持两套 OCI 配额计算与日志分支；同机有其他常驻服务时改用 `reserve_cpu`/`reserve_memory` 留出宿主机安全余量即可精确保护。
- **保留串行复用预测与延迟调度作为可选开关**：历史耗时预测在冷启动与缓存变化场景下误差明显，维护多套策略开关与回放模型收益低于复杂度成本，直接按配额并行最可预期。

## Consequences

- **Runner 执行更简单且一致**：常驻与弹性机共享同一套 OCI 全量释放与日志输出路径，消除 `isEphemeralExclusive()`、多槽位记账与 `max_jobs` 配置项；旧 `config.toml` 若残留 `max_jobs` 键由 TOML 解码器自动忽略，不阻断启动，写回配置时不再输出该键。
- **协议向后兼容**：`runner.v1` 保持不变，新 Runner 上报 `Capacity.MaxJobs = 1` 与 `AcquireRequest.MaxJobs ∈ {0, 1}`，可无缝对接现有与升级后的 `kiln-server`。
- **BuildKit 缓存卷槽位锁保留**：`exec_buildkit.go` 的跨进程 `flock` 槽位命名（`state-<repo>-<plat>-<slot>.lock` / `kiln-bk-*`）继续保留，确保与 `cache.go`、`gc.go` 及既有持久化缓存盘兼容。
- **单机并行依赖水平扩展**：同一台常驻机不再同时运行多个 job；需要更高并发时通过多台常驻机或配额内弹性云机并行承接，同机共存其他服务时通过 `reserve_cpu`/`reserve_memory` 隔离资源余量。
