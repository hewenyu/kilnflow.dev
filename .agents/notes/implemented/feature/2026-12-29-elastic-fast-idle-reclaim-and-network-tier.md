# Agent Note: Server 侧空队列与 DAG 感知快速空闲回收及 GCP 默认 STANDARD 网络层，不靠一刀切缩短 idle_timeout 或隐式沿用 PREMIUM

Status: implemented

## Problem

弹性临时 Runner 存在两处持续放大云端账单的成本缺口：

1. **无任务空转浪费**：`run-ephemeral` 仅知自身空闲时长，不知道全局队列与同 run 下游 DAG 是否还有可承接任务。为避免多阶段流水线（如 build → test → package）在阶段切换时反复冷启 VM，默认 `idle_timeout_seconds = 600`（10 分钟）；但所有任务已结束、队列完全为空时，Spot/Windows VM 仍会白跑 10 分钟计费。
2. **GCP 出口默认走 PREMIUM**：GCP Compute Engine 创建公网 IP 时若不显式指定 `accessConfigs[].networkTier`，会隐式落到 `PREMIUM` 层，公网出口单价显著高于 `STANDARD` 层，而 CI 构建产物与源码拉取并不需要 Google 全球骨干网低延迟路由。

## Decision

已从模板模型、控制器、云驱动与管理面统一落地两项能力：

1. **队列与下游 DAG 感知的主动快速空闲回收**：
   - `cloud_templates` 新增 `fast_idle_timeout_seconds`（默认 Linux 60s、Windows 30s；合法值为 `0` 关闭或 `15 <= v <= idle_timeout_seconds`，调低 `idle_timeout_seconds` 时同步校验不得小于该值）。
   - `autoscale.Controller` 在每轮回收中仅当存在在线零在途任务且启用快速回收的实例时，查询活跃 run 下的 `pending`/`waiting` 常规 job，复用调度器 `accepts` 规则判断该实例（按空载快照）是否存在可承接的当前或下游任务。无任何匹配需求且距 `max(created_at, booted_at, last_finished_at)` 达阈值时，调用 `DrainInstanceAndRunner(..., "queue_empty_idle")` 置实例与 Runner 排空，经既有 `Acquire` 的 `RunnerDirectives.terminate` 驱动退出并在零任务时删 VM；若队列或下游 DAG 仍有可承接任务则继续保活，直到常规 `idle_timeout_seconds` 或 `first_idle_timeout_seconds` 兜底。
2. **模板级 GCP `network_tier` 默认 `STANDARD`**：
   - `gcp.TemplateConfig` 新增 `network_tier`（空值规范为 `STANDARD`，仅允许 `STANDARD`/`PREMIUM`），仅在启用公网 IP 时写入 GCE `accessConfigs[].networkTier`。
   - `AdminService`、proto、`kiln cloud template` CLI 与 Dashboard 弹性算力页同步暴露两项配置与 `queue_empty_idle` 终止原因展示。

## Alternatives considered

- **直接把 `idle_timeout_seconds` 统一调短到 30–60 秒**：落选；上游 job 运行中、下游同平台 job 处于 `waiting` 时会误杀实例，导致同一 run 内反复冷启 VM、抵消缓存与速度收益。
- **在 Runner 侧轮询全局队列状态**：落选；扩大 Runner 协议与权限暴露面，且 Server 侧控制器本来就持有权威数据库视图与排空通道，无需新增 `runner.v1` RPC。
- **将 `network_tier` 写死为全局常量 `STANDARD` 而不暴露模板配置**：落选；部分需要跨境拉取或低延迟上传的模板可能需要切换回 `PREMIUM`，模板级字段兼顾默认省钱与按需覆盖。

## Consequences

- **成本下降且不破坏 DAG 复用**：无后续需求时 Linux 实例约 60s、Windows 实例约 30s 内排空销毁，显著压缩空转计费；有待执行或下游 `waiting` 任务时零误杀。
- **安全向后兼容**：老模板缺失 `network_tier` 自动规范为 `STANDARD`；迁移 `0062_elastic_fast_idle.sql` 对既有模板补默认值 60，且管理员可随时设为 `0` 回退纯常规空闲策略。
- **协议零破坏**：复用了 `Acquire` 既有的 `terminate` 指令与 `DrainInstanceAndRunner` 事务状态机，不改 `runner.v1`，不引入旧版 Runner 兼容风险。
