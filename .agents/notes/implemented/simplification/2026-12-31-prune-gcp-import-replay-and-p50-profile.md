# Agent Note: 精简 GCP CLI 导入器、离线回放引擎与 3 级任务耗时 P50 查询，而非继续维护低频周边复杂度

Status: implemented

## Problem

在确立 C24（单机单任务、直给并行扩容）后，弹性算力模块仍残留三块高维护成本、低实际收益的周边代码：

1. `kiln cloud gcp import --from-gcloud`（约 3,760 行）：为一次性初始化动作在 CLI 中维护了整套 `gcloud` 输出解析、VPC/子网启发式消歧与 WIF 探测逻辑，强耦合 `gcloud` CLI 版本且单厂商专用。
2. 离线回放引擎（`replay*.go`、`ReplayAutoscale` RPC 与 `kiln cloud replay`，约 1,500+ 行）：最初用于对比 C24 前的串行复用策略档位；策略档位退场后，回放与线上规划器形成双份模拟维护面。
3. 3 级历史任务耗时 P50 SQL 与 `ErrUnbilledInstances` 删除拦截：任务耗时估算在直给并行模型下仅服务于 `buildCandidatePlan` 单一单价比较消费点，却在每轮对账触发多层 `LATERAL` 窗口查询；同时仅因异步月度估算账本尚未落账就拒绝管理员删除已无活跃资源的模板/云账号，造成不必要的运维阻塞。

## Decision

- 整块移除 `cmd/kiln/gcp_*` 及 `cloud gcp import` 子命令；在 `docs/DEPLOY.md` 中改为直接组合标准 `gcloud` 与 `kiln cloud oidc jwks` / `cloud provider create --validate` / `cloud provider test`。
- 移除 `internal/server/ci/autoscale/replay*.go`、`ReplayAutoscale` RPC 及 `kiln cloud replay`；同步更新 `admin.proto`、`gen/` 与 `admin_coverage_manifest.json`。
- 从 `controller_profile.go` 与 `controller_snapshot.go` 移除 3 级历史任务耗时 P50 查询及 `PendingJob` 估算字段，`planner_select.go` 改用固定 `defaultJobDuration = 120s` 参与全成本比较；保留 `queryTemplateBootMedians` 供在线在途机 ETA 使用。
- 移除 `ErrUnbilledInstances` / `UnbilledInstancesError`；`DeleteTemplateGuarded` 与 `DeleteProviderGuarded` 保留活跃实例和未释放缓存盘守卫，并在同事务删除前先结算未入账终态实例与终态缓存盘至 `cloud_usage_monthly`。
- **明确保留**：多云驱动抽象（`internal/cloud`）、GCP 无 SDK 驱动与 WIF 无密钥认证、持久化缓存数据盘池、以及基于冻结单价的拆项月度成本核算与有效执行率。

## Alternatives considered

- **维持现状或仅标记 deprecated**：继续承担跨平台 lint、CLI 覆盖门禁、proto 维护与 Postgres 慢查询回归负担，而 C24 之后这些能力已无主路径价值。
- **删除模板/账号时直接丢弃未结算记录**：虽更简单，但会在删模板瞬间丢失近期终态实例的月度估算费用；改为同事务内先结算再删仅增几十行代码即可兼顾无阻塞与账本完整。
- **连同缓存盘与拆项成本一并裁剪**：缓存盘与拆项单价直接影响冷启动速度与多规格选型准确性，属于线上核心收益，必须保留。

## Consequences

- 删除约 5,000+ 行高熵周边代码与单测，缩短对账 SQL 链路与 CLI 表面积；历史迁移文件与 `cloud_usage_monthly` 数据结构保持只追加兼容。
- 管理员接入 GCP 改由明确透明的 `gcloud` + `kiln` 命令组合完成；删模板与云账号不再因异步账本未结算而卡住，同时保留活跃实例与未释放缓存盘的安全护栏。
