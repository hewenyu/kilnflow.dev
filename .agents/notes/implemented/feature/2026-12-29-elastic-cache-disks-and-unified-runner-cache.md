# Agent Note: 弹性缓存数据盘与 Runner 统一缓存目录，不做停机保盘、双盘分治或模板独立 TTL

Status: implemented

## Problem

弹性临时 Runner 每次冷盘启动都要重拉基础镜像、工具链、git 镜像、依赖与 BuildKit 层，拉长构建并放大外网流量。引入缓存复用须守住既有红线：过程数据 12h 清理（C10）、不引 S3 等外部存储（C4）、意图先写 Postgres 由单执行者对账（C19）、调度核心零云 SDK 依赖（C22），以及 GCP 最小权限边界（防误删非 Kiln 磁盘）。

## Decision

采用**单持久化缓存盘 + Runner 统一缓存目录 + 全局 12h 时钟**：

- **独立 `autoDelete: false` 数据盘与库层约束**：迁移 `0058_cloud_cache_disks.sql` 给模板加 `cache_disk_enabled`、`cache_disk_size_gb`（GCP 可选 `cache_disk_type`，空值继承 `disk_type`）并建 `cloud_cache_disks`（归 `ci` 域），用 `UNIQUE(name)`、部分唯一索引与 `CHECK` 强制单实例独占、云端引用完备与 `attached_instance_id ON DELETE RESTRICT`。盘名固定 `kiln-cache-<slug>-<8hex>`（≤63 字节），打三标签（`managed-by=kiln`、`kiln-cluster`、`kiln-disk-role=cache`）。
- **同区复用、原子建盘与安全回收**：扩容复用单 `cloud_instances` 意图行，优先 `FOR UPDATE SKIP LOCKED` 认领同区兼容 `idle` 盘；遇 `ErrDiskInUse` 回 `idle` 冷却 15s（不罚模板），遇 `ErrNotFound` 标 `deleted` 无缝建新，缺货除区换 `request_id` 回退；无可用盘经 GCE `initializeParams` 一步原子建盘（缺货不生空盘）。`Enroll` 同事务清零 `boot_failures` 并刷 `last_used_at`，未上线即毁递增，`boot_failures >= 2` 熔断转 `deleting`。关闭/改配置或非终态盘超 `max_instances` 按 `last_used_at ASC` 淘汰多余 `idle` 盘。闲置超全局 `KILN_RETENTION`（默认 12h）由 `retention.Collector` 经 `autoscale.Store.Purge` 标 `deleting` 并唤醒 `notify.Hub` 触发删盘。`DeleteDisk` 前 `GET` 核验三标签与空 `users`，控制器每 5m 对账清理孤儿盘。`DeleteProvider/Template` 与 `UpdateProvider` 以 `FOR UPDATE` 拦截非终态盘。GCP 诊断以只读 `ListDisks` 探 `compute.disks.list`（仅存在启用缓存盘模板时缺失报错），兼容条件 IAM。
- **Runner 统一缓存目录、只读预装回查与 BuildKit 卷**：新增 `cache_dir` / `KILN_CACHE_DIR`（默认回退 `KILN_RUNNER_DIR`），身份/密钥/工作区留系统盘，全部缓存（`rt/`、`toolcache/`、`git/`、`cas/`、`buildkit/`、`images.json`、`gc.json`）落数据盘，水位按缓存卷计算；GCP 启动脚本在 `startup_extra` 前自动挂盘自愈，Linux 迁 Docker `data-root` 至 `/var/lib/kiln-cache/docker`，Windows 联机 `K:` 并加 Defender 排除。`cache_dir != dir` 时查找 `rt/<sha256>` 未命中数据盘则经 `toolchain.Lookup` 只读回查系统盘预装目录（不改 mtime、不入 GC）。`run-ephemeral` 启动仅清残留锁/半成品及跨 `RunnerID` 僵尸容器，水位未超限即先接单，空闲续用 `gc.json` 做完整 GC。BuildKit 按 `(repo_id, platform)` 非阻塞 `flock` 槽位挂载命名卷 `kiln-bk-*` 至 `/var/lib/buildkit`，带断电重建与 12h 回收。

## Alternatives considered

- **Stop/Start 停机保盘**：落选；停机 VM 长期占区且保留旧系统盘、旧密钥与运行态，Spot 抢占与跨区缺货调度复杂，无法保证系统盘干净。
- **30 天环境盘 + 12h 编译盘双盘**：落选；翻倍磁盘数、配额与故障面；单盘配合系统盘可选只读预装 `rt/<sha256>` 回查，即可在 12h 删盘后秒级复用常用工具链。
- **模板级独立 TTL**：落选；引入多套时钟违背 C10 极简原则；全局统一跟随 `KILN_RETENTION` 使过程数据与缓存盘生命周期一致。
- **GCS/S3 远程缓存**：落选；违反 C4（不做 S3），且跨网同步编译产物与镜像层的带宽和 I/O 延迟远逊本地块盘挂载。
- **直接 `ON DELETE CASCADE` 删库或不校标签删盘**：落选；删模板/账号会级联抹掉活跃盘记录留下永久计费孤儿盘，跳过三标签与空 `users` 核验则有误删他用盘或并发删挂机盘风险。
- **将磁盘写权限纳入项目级 `testIamPermissions` 硬检**：落选；项目级接口无法静态验证条件 IAM 绑定的写权限，会误伤按 `kiln-cache-` 前缀授权的最小权限账号。

## Consequences

- `cloud_cache_disks` 归 `ci` 域，调度核心保持零云 SDK/磁盘感知，常驻 Runner 未设 `cache_dir` / `KILN_CACHE_DIR` 时行为不变。
- 管理员经 `kiln cloud template`、`kiln cloud disk` 与 `/settings/autoscaling` 管理缓存盘，可用条件 IAM 将写权限收窄至 `kiln-cache-` 前缀磁盘。
- 缓存盘闲置 12h 自动销毁，受 `max_instances` 上限、毒盘熔断、删除守卫与 5m 孤儿对账四重保护。
