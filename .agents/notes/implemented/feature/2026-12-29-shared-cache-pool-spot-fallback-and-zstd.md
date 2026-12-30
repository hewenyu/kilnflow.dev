# Agent Note: 跨套餐共享缓存盘池、可用区健康度与 Spot 按需回退，以及 CAS 与日志的 zstd 双向协商压缩

Status: implemented

## Problem

弹性 Runner 与远程构建在多规格扩容和公网传输场景下存在三类效率与稳定性瓶颈：

1. **缓存盘按单一模板孤立**：同架构、同盘型、同容量的 2C/4C/8C 模板各自维护热盘，小任务与大任务无法共享已有 Docker 镜像层、Go/pnpm 缓存与裸仓库，既拉低命中率又放大 12 小时闲置存盘费。
2. **Spot 抢占与可用区缺货缺乏记忆**：多可用区每次仍从固定配置顺序试探，频繁撞上正在缺货或高抢占的可用区；已被抢占重跑的 job 在存在按需模板时仍可能再次落入 Spot 形成连续失败。
3. **CAS 产物与日志在公网未压缩传输**：弹性云 Runner 与公网 VPS 上的 `kiln-server` 跨网交互时，文本日志、源码清单与未压缩产物占用带宽并推高出网流量费用，同时需保持新旧 Server/Runner 滚动升级的零破坏兼容。

## Decision

1. **跨套餐共享缓存盘池与仓库亲和**：
   - 在 `cloud_cache_disks` 追加 `arch_key`（回填模板主平台 `platforms[0]`）与 `last_repo_id`，建立 `(provider_id, arch_key, disk_type, size_gb, last_used_at DESC)` 部分索引。
   - `ClaimIdleCacheDiskForInstance` 按 `(provider_id, arch_key, disk_type, size_gb, zone)` 跨模板认领，优先命中 `last_repo_id` 同仓库亲和（实例终结回盘时按最近一次执行回填）；策略兼容校验与池上限均按共享池汇总匹配模板 `max_instances` 之和（不超云账号上限）。
2. **可用区 24h 健康度排序与 Spot 抢占按需回退**：
   - 新增 `cloud_zone_health` 表记录可用区缺货、抢占与成功次数（超 24h 自动衰减归零），建机前按 `stockout*2 + preempt*3` 升序稳定排序候选区。
   - `PendingJob` 统计历史 `infra.preempted` 次数；当 `PreemptedCount >= 1` 且存在可用非 Spot 按需模板时自动跳过 Spot 回退按需，无可用按需模板时仍允许 Spot 兜底不饿死。
3. **CAS 与日志的 zstd 双向兼容压缩传输**：
   - 引入纯 Go 库 `github.com/klauspost/compress/zstd`（单协程配置并显式关闭，无 `init()`/`unsafe` 进业务代码）。
   - `runner.proto` 追加 `JobSpec.log_compression_zstd`、`AppendLogRequest.compression`、`PrepareUploadResponse.supports_zstd` 实现双向协商：仅当对端声明支持、载荷达阈值（日志 ≥ 1 KiB、CAS ≥ 4 KiB）且压缩更小时才发送 `zstd`；CAS `Upload-Offset`、`Upload-Length`、心跳进度与日志 `offset` 全部坚持未压缩逻辑字节语义，下载通过 `Accept-Encoding: zstd` 协商。
   - 服务端与客户端解压均施加硬字节上限与内存上限（日志 4 MiB、CAS 不超声明长度/对象上限），并在完整解压后重算原始 `sha256` 校验，抵御压缩炸弹与损坏流。

## Alternatives considered

- **仅按仓库维度拆盘而非共享池 + 亲和排序**：落选；多仓库低频场景会建出大量孤立盘并显著拉高存盘费，池化加亲和优先兼顾命中率与盘数上限。
- **使用标准库 `compress/gzip` 替代 `zstd`**：落选；`zstd` 在日志与二进制产物上的压缩率与单核吞吐明显优于 `gzip`，且纯 Go 实现支持全部 6 平台零 CGO 交叉编译。
- **在 HTTP 层强制要求所有上传使用 `zstd` 或以压缩后字节作为 `Upload-Offset`**：落选；会破坏旧版 Runner 滚动升级兼容，且分片重传时无法稳定对齐断点偏移。

## Consequences

- **热盘利用率与网络效率双升**：同架构多规格弹性机共享热盘且优先服务同仓库；高故障可用区与重复抢占自动避让；公网日志与 CAS 传输体积大幅缩减且完全兼容旧版 Server/Runner。
- **安全与演进边界清晰**：`cloud_zone_health` 已纳入 `internal/archtest` CI 域校验，解压上限与原始 `sha256` 校验作为硬护栏常驻，不增加额外部署配置项。
