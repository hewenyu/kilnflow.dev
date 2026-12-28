# Agent Note: 多云弹性按需临时 Runner 与 GCP Provider，不耦合单云 SDK 或托管直派

Status: implemented

## Problem

自有常驻 Runner 在跨平台缺口（如缺少常驻 Windows/MSVC 节点）、单机规格缺口（如大核大内存任务超过常驻机上限）以及突发排队溢出时无法自动补位。同时，扩展弹性算力必须守住既有架构边界：Runner 仅发出站连接（C1）、调度核心不依赖协议或云 SDK（C22）、过程数据按期清理而结果永久保留（C10）、不引入包级 `init()` 或 `unsafe`。

## Decision

建立多云弹性临时 Runner 底座，复用既有 Native Runner 出站注册与拉取链路，由纯函数规划器驱动按需扩缩容，并以 GCP 作为首个云驱动实现。

- **多云抽象与零依赖 GCP 驱动**：新增库包 `internal/cloud`（`Driver`、`Provider`、显式构造的 `Registry` 与统一错误分类），首个驱动 `internal/cloud/gcp` 仅用 Go 标准库完成 Service Account RS256 JWT 签发与缓存、GCE Compute REST API 调用、多可用区库存回退及 Spot 调度配置，并在删除 VM 前强制校验 `managed-by=kiln` 与 `kiln-cluster` 标签；配套进程内替身 `internal/cloud/fakecloud` 支撑模块测试（C13）。
- **意图先行的实例与凭据持久化**：通过追加迁移 `0055_elastic_runners.sql` 扩展 `enrollment_tokens`、`ci_runners`，并新增 `cloud_providers`、`cloud_templates`、`cloud_instances`、`cloud_usage_monthly`。云账号凭据以 `secretbox` 按 `cloud_provider:<id>` AAD 信封加密存储；创建实例意图与绑定名称、临时/Spot 标记的一次性注册令牌在同一事务中写入（C19）。全局开关保存在 `kv` 表（`autoscaling.enabled`，默认关闭）。
- **调度核心分级择优与 Spot 安全隔离**：`internal/server/ci/scheduler` 保持零协议、零云 SDK 依赖。`outranks` 维持严格弱序：常驻 Native > 临时 Native（非 Spot > Spot，同级别按装箱优先 `Running` 更多者，其次剩余容量更小者，使空闲临时机尽快冷却回收）> 托管池。Spot Runner 在 `accepts` 与候选 SQL 预过滤同步拒绝 `effects: true` 任务（保持不变量 I7）；归档临时 Runner（`archived_at IS NOT NULL`）退出调度快照。
- **纯函数扩容规划与过程数据回收**：`internal/server/ci/autoscale` 规划器先将待执行任务模拟放入常驻、在线临时与启动中（`creating`/`booting`）虚拟资源池，再在仓库 `max_concurrency` 与矩阵 `max-parallel` 约束内区分硬缺口（无在线非暂停常驻机在空载下可容纳，零宽限）与常规溢出（仅 `auto` 模板且过宽限期），对多模板执行贪心装箱并按单任务摊薄成本、剩余资源、模板优先级与 ID 确定性排序。实例进入终态后凭 `billed_reported = false` 原子守卫幂等累加到 `cloud_usage_monthly`；`Store.Purge` 实现 `retention.Purger`，清理过期的已结算实例及已吊销归档临时 Runner，并在删除前将名称回填到 `attempts.runner_name` 以保留历史结果。

## Alternatives considered

- **在调度核心或 Server 中直接接入官方云 SDK**：落选；引入庞大第三方依赖与传递协议包，难以平滑接入多云，并违反 `TestProtocolFree` 的隔离边界。
- **走 `ManagedPool` 由 Server 直派远程执行**：落选；需为各云平台单独实现作业投递与日志采集协议，无法直接复用 `kiln-runner` 的原生 `host` executor（Windows/MSVC）与本地工具链机制。
- **允许 Spot Runner 执行 `effects: true` 任务，或对临时机采用与常驻机相同的分散均衡**：落选；Spot 随时可能被云厂商抢占导致有副作用任务中断或重放，分散调度则会让多台临时机交替接单而迟迟无法空闲回收。
- **直接删除归档临时 Runner 或依赖外部账单接口统计用量**：落选；直接删行会触发 `attempts_executor_known` 约束违例并丢失历史执行者名称，外部账单查询则会破坏 C10 的自包含结果模型。

## Consequences

- `internal/archtest` 将 `internal/cloud` 归类为 `lib`，将 4 张新表归类为 `ci`，继续强制零 `init()`、零 `unsafe` 与调度核心无云 SDK 依赖。
- 扩容决策完全为纯函数，可脱离数据库与网络做表驱动全场景验证；控制器编排与管理面接口将在后续变更中直接接入 `Store` 与 `Plan`。
- 历史 `attempts` 永久保留临时 Runner 名称，而过期的 `cloud_instances` 与归档临时 Runner 随 12 小时保留周期自动清理。
