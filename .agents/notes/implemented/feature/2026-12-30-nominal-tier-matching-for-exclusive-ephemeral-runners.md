# Agent Note: 独占弹性机按标称套餐统一匹配容量并区分严格内存请求，而非放宽全量逐字节约束或按实测缩填模板

Status: implemented

## Problem

在云上单任务独占弹性机（如 GCE 的 2C4G、4C8G、8C16G）中，操作系统内核、固件和保留内存会使实测物理内存略低于标称规格（例如标称 16 GiB 在 Linux AMD64 / ARM64 / Windows AMD64 上实测仅约 15.60–15.99 GiB，4C8G 实测约 7.8 GiB）。

- 扩容规划按模板 `cpu`/`memory_bytes` 模拟，而 Runner 上线后按操作系统实测 `Machine - Reserved` 并经 `Resources.Covers` 逐字节比较：若模板按标称值填写，4C8G 上线后拒接 `4 CPU / 8 GiB` 任务导致空转；若为防空转把模板调小（如 6 GiB），请求 `4 CPU / 8 GiB` 被迫升档到 8C16G，且 Dashboard 模板卡片将缩减后的规划值显示为规格，造成套餐信息失真。
- Runner 端 `exclusiveOCIResources` 在存在 `services` 时执行 `min(max(jobMem, targetMem), maxContainerMem)`，当 `jobMem` 等于标称 8 GiB 时会反超 `targetMem` 并完全吃掉 `serviceReserve`；同时 Linux host 与 Windows host 缺少实际可用容量与限额原因日志。

## Decision

1. **单一真相源容量判定（`internal/server/store/capacity.go`）**：
   - `RunnerCapacity` 追加 `Nominal *Resources`，并引入 `NominalValid()` 实测护栏（要求 `MaxJobs == 1`、实测 CPU 不少于标称、实测物理内存不少于标称 75%，防止小机错配冒充大档）。
   - 提供唯一入口 `MatchCapacity(executor, ephemeral, strict)`：仅当 `!strict && ephemeral && MaxJobs == 1 && NominalValid()` 时按标称套餐匹配（显式缩容低于实测的 cgroup / Docker 上限仍被尊重）；`strict: true`、常驻机与 `MaxJobs > 1` 一律回落 `ExecutorCapacity` 逐字节匹配。
2. **模板显式开关与 workflow 严格语义**：
   - 迁移 `0065_nominal_capacity_matching.sql` 为 `cloud_templates` 新增 `nominal_capacity BOOLEAN NOT NULL DEFAULT false` 及 `CHECK (NOT nominal_capacity OR max_jobs = 1)`；workflow `resources:` 支持可选 `strict: true`（默认 `false`），透传至 `Spec.ResourcesStrict` 与 `scheduler.Requirements.StrictResources`。
3. **规划、在途、在线接单与离线回放四路径统一**：
   - `runnerapi.touchRunner` 与 `nativeTrigger` 在落库 `ci_runners.capacity` 和更新内存 `NativeTrigger.applyTo` 前合并模板标称 `Nominal`（保留 Runner 实测 `Machine`/`Reserved`/`Limits` 不变）。
   - `autoscale` 的 `templateRunner`、`controller` 兜底与 `replay` 对开启 `nominal_capacity` 的独占模板统一设置 `Nominal` 并以 `NominalEstimatedMachineMemory`（扣除 `min(512MiB, mem/16)`）模拟实测内存，使常规套餐请求命中本档且在途不重扩，超档或 `strict: true` 在四路径一致升档不空转。
4. **Runner 独占 OCI 内存修复与三路径日志**：
   - 修复 `exclusiveOCIResources` 为严格不超过 `maxContainerMem - serviceReserve`，确保宿主安全垫与 `services` 预留不被 `jobMem` 挤占；在 `setupExecutor` 统一输出 Linux OCI、Linux host、Windows host 的实际可用容量、生效限额及选择原因。
5. **Admin / CLI / Dashboard 展示一致**：
   - `admin.proto`、`cmd/kiln` 与 Dashboard 模板页区分展示「套餐规格」与「规划可调度内存（严格模式基线）」，Runner 列表与详情同时展示实测规格与标称套餐。

## Alternatives considered

- **全局放松 `Resources.Covers` 的内存误差容忍比例（如允许少 10%）**：落选；会影响常驻机与多任务装箱安全，导致多任务并跑时实际超卖内存并破坏严格内存请求的确定性。
- **通过解析云机型名称后缀（如 `e2-standard-4`）推算标称规格**：落选；对自定义机型、不同云厂商命名和旧模板不可靠，违反显式配置单一真相源原则。
- **新增第二列 `nominal_memory_bytes` 分别填写标称与规划内存**：落选；增加用户双份配置负担且易与 `memory_bytes` 漂移，复用模板 `(cpu, memory_bytes)` 作为明确标称规格配合确定性保守基线与 `nominal_capacity` 显式开关更简洁一致。

## Consequences

- **消除 4C8G→8C16G 误升档与空转**：2C4G/4C8G/8C16G 独占弹性机在三平台均可按标称套餐接非严格单，严格请求与超档请求在规划/在途/接单/回放四路径完全一致。
- **零破坏向后兼容**：既有模板默认 `nominal_capacity = false`，常驻机与多任务机行为不变；OCI 独占任务与 `services` 共跑不再互相挤占内存。
