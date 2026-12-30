# Agent Note: 模板级拆项成本核算与 Attempt 执行画像，不依赖单一 hourly_cost 或接入云账单导出

Status: implemented

## Problem

弹性算力与任务可观测性存在两处关键盲区：

1. **成本估算与选型失真**：弹性模板此前仅有单一 `hourly_cost_usd` 估算，无法反映 Windows 按核 OS 授权、系统盘与持久化缓存数据盘月费、公网临时 IP 费用以及云厂商最低计费时长（如 GCP 60 秒）；月度用量也看不到实例有效执行占比（有效执行时长 vs 总计费运行时长），难以评估空转损耗与调优扩容参数。
2. **Job 执行画像缺失**：`attempts` 仅存起止时间与结果状态，排查慢构建、高内存或容器 OOM 时只能人工翻日志，无法直接观测 prepare / step / upload 分段耗时、内存峰值、是否 OOM 终止以及 `git` / `image` / `runtime` / `toolcache` 缓存命中情况。

## Decision

全栈按统一模型落地拆项成本核算与 attempt 执行画像（迁移 `0063_cost_model_and_attempt_profile.sql`、proto 仅追加新字段）：

1. **模板与实例拆项成本核算**：
   - `cloud_templates` 追加 `os_license_per_vcpu_hourly_usd`、`disk_gb_monthly_usd`、`ephemeral_ip_hourly_usd` 与 `min_billing_seconds`（默认 60）。
   - 扩容规划按包含算力、OS 授权、系统盘与公网 IP 的单位小时全成本进行摊薄选型；创建实例意图与持久化缓存盘意图时冻结单价快照，防止后续调价污染历史账单。
   - 终态实例结算按 `max(runtime_seconds, min_billing_seconds)` 拆项计算算力/授权/系统盘/IP 费用，并汇总该实例关联 attempt 的有效执行时长 `exec_seconds`；终态缓存数据盘按存活时长与容量结算存储费，统一入账 `cloud_usage_monthly`。
2. **Attempt 执行画像采集与展示**：
   - `kiln-runner` 在任务生命周期内采集 `prepare_ms`、`step_ms`、`upload_ms`（单调时钟）、内存峰值 `peak_memory_bytes`、容器 OOM 判定（`oom_killed` 与 `error_class = user.oom`）及四类缓存命中 `cache_hits`，经 `runner.v1.CompleteRequest` 上报。
   - `runnerapi` 钳制负值后由 `engine.FinishAttempt` 落库 `attempts`（旧版 Runner 空值写 NULL/false，完全兼容）。
3. **管理面、CLI 与 Dashboard 全栈透传**：
   - `AdminService`、`kiln cloud template create/update`、`kiln cloud usage`、`kiln job` 以及 Dashboard 弹性算力页与 Job 详情页全面支持上述配置、拆项费用、有效执行率与 attempt 画像展示（旧数据全空时不渲染杂乱占位）。

## Alternatives considered

- **直接对接云厂商 Billing Export（如 GCP BigQuery 账单）**：落选；引入额外云权限、跨项目数据管线与数小时至天级延迟，违背 Kiln 零云 SDK 与轻量自托管定位，且无法在规划选型时即时提供成本依据。
- **在日志文本中打印结构化指标再由前端正则解析**：落选；日志 12 小时后按 C10 清理，且无法支持 SQL 聚合统计与 CLI `--json` 稳定契约。
- **把 OS 授权/磁盘/IP 全部折算进人工填写的 `hourly_cost_usd`**：落选；换机型、改盘大小或启用缓存盘后需反复手算，且无法区分计算与持久化缓存盘存盘占比。

## Consequences

- **可量化调优**：管理员可在 Dashboard 和 `kiln cloud usage` 直接定位授权/磁盘/IP 成本占比与有效执行率，在 Job 详情与 `kiln job` 快速识别 OOM、慢准备与缓存未命中。
- **向后兼容**：新增列均具安全默认值，未填拆项单价的模板与旧版 Runner 零破坏兼容；单价快照保证历史月度统计幂等可追溯。
- **维护边界清晰**：所有新字段严格追加 proto 编号并复用 `cistore.AttemptsByJob` 与 `autoscale.EstimateInstanceCost` 单一真相来源。
