# 07 [K-CI-AUTOSCALE] 多云弹性扩缩容、缓存盘与成本核算

* **关联红线**：`AGENTS.md` C1、C10、C15、C19、C24
* **依赖规格**：[02 [K-ARCH-01]](02-arch.md)、[04 [K-CI-EXEC]](04-ci-exec.md)、[05 [K-CI-STORE]](05-ci-store.md)
* **旧章节映射**：`PLAN §15`

> **核心不变量**：`internal/server/ci/autoscale` 与 `internal/cloud`（驱动 `gcp`，零云 SDK）负责按需拉起出站临时 Runner、拆项成本核算、主动空闲回收与持久化缓存数据盘管理。
>
> 1. **先意图后调云（C19）**：创建实例与新建缓存盘均在数据库事务内落盘意图行及绑名一次性令牌，再发起云 API 请求。
> 2. **安全删资源**：删 VM 前核验 `managed-by=kiln` 与 `kiln-cluster`；删缓存盘前额外核验 `kiln-disk-role=cache` 且 `users` 为空。
> 3. **隔离边界**：控制面云账号与临时 VM 身份隔离（VM 默认不挂服务账号）；Spot 实例不接 `effects: true` job（见 [04 [K-CI-EXEC]](04-ci-exec.md)）。


---

## 1. 三级开关与直给并行扩容规划

* **三级开关**：L0 全局开关（`kv` `autoscaling.enabled`，默认关）→ L1 云账号 `enabled` → L2 模板 `scale_mode`（`off` / `missing_only` / `auto`），三级同时启用才触发扩容。
* **直给并行三步规划**：全链路坚持单机单任务（C24），不设策略档位与串行复用门控，规划器按三步确定性执行：
  1. **空闲在线机分配**：就绪 `pending` 任务按 `Priority DESC`、创建时间与 ID 顺序分配给空闲在线机（常驻 > 按需弹性 > Spot，每台在线机仅接 1 个任务），并扣减仓库 `max_concurrency`（>0 时）与矩阵 `max-parallel` 配额；余项按无在线未暂停常驻机空载可容标记硬缺口（`gapMissing`，零宽限），否则标记溢出（`gapOverflow`，模板 `auto` 且等待超 `queue_grace_seconds`，默认 `0`）。
  2. **1 对 1 匹配在途机**：对按紧迫度选出的未满足任务，先核验并发配额，再 1 对 1 匹配未分配的 `creating`/`booting` 在途机（已被 Spot 抢占过且存在可用按需模板的任务跳过 Spot 在途机；多台在途机可承接时按预计剩余启动时间最短、出单优先级与 ID 择优）。
  3. **全成本选型直接开机**：仍未满足的任务从可用模板中选全成本最低者，**直接开机 1 台并行执行**，仅受 `scale_mode`、可选 `queue_grace_seconds`（无倍率）、冷却期及模板/账号/全局 `max_instances` 硬上限限制。
* **配额受限紧迫度与防饥饿**：同优先级下，等待达饥饿阈值 `max(2*maxQueueGrace, 10m)` 的任务排在未饥饿任务前按创建时间保序；未饥饿任务按 `gapMissing` 优先 → **`HasDownstream` 优先**（在活跃 run 当前 rerun 中被 `waiting` 任务经 `jobs.needs` 依赖的前置任务）→ 可用模板数最少（MRV）→ 资源需求更大（`CPU DESC`、`Memory DESC`）→ 创建时间与 ID 排序，确保配额受限时先释放关键路径下游与稀缺平台任务；ARM64 与 AMD64 各自按模板 `max_instances` 计数并共享账号/全局上限。
* **默认标称套餐匹配**：所有弹性模板均为单机单任务并默认启用标称套餐匹配，规划、在途、在线接单与离线回放统一经 `store.RunnerCapacity.MatchCapacity` 判定：
  * 非严格请求（`resources.strict: false`，默认）在弹性机实测物理容量通过护栏（CPU 不少于标称、内存不少于标称 75%，防小机错配冒充大档；显式缩容的 cgroup/Docker 上限仍生效）时按模板标称规格（如 2C4G/4C8G/8C16G）匹配；超出标称自动升档。
  * 严格请求（`resources.strict: true`）与常驻机跳过标称、按实测/保守可用容量逐字节匹配；`templateRunner` 与 `loadRunnerSnapshots` 兜底同步扣除典型 OS/固件预留 `min(512MiB, mem/16)` 作为规划基线，确保严格请求在四条路径一致升档不空转。
  * Dashboard 与 CLI 区分展示模板标称规格、严格模式规划可调度内存与在线实例实测容量。
* **分层历史耗时、全成本选型与 Spot 抢占回退**：`attempts` 持久化 `runner_cpu` 与 `machine_type`（C10 清理后保留机型画像）；控制器与回放引擎按四级确定性兜底估算任务耗时：`(repo_id, workflow, job_name, platform, machine_spec)`（样本 ≥ 3 取 P50）→ `(repo_id, workflow, job_name, platform)` → `(repo_id, platform)` → `120s` 兜底，模板启动耗时取近 20 条 P50（兜底 `60s`）。单任务全成本综合算力、OS 授权、系统盘、公网 IP、冷缓存盘准备与 12h 存盘增量及 `cloud_zone_health` 近 24h Spot 抢占重试成本，同成本按剩余 CPU/内存、优先级与 ID 确定性择优。当任务已有 `infra.preempted` 历史重试（`PreemptedCount >= 1`）且存在可用非 Spot 按需模板时，跳过 Spot 模板与 Spot 在途机自动回退按需（无可用按需模板时仍允许 Spot 兜底）。


---

## 2. 拆项成本核算与有效率

* **模板计费参数**：模板配置 `hourly_cost_usd`、`os_license_per_vcpu_hourly_usd`、`disk_gb_monthly_usd`、`ephemeral_ip_hourly_usd` 与 `min_billing_seconds`（默认 `60s`）。
* **单价冻结与月度结算**：实例与缓存盘在写入意图行时冻结单价；终态结算按算力、授权、磁盘与公网 IP 拆项累计写入 `cloud_usage_monthly`，并统计 `exec_seconds` 有效执行率。
* **离线历史负载回放**：`LoadReplayWorkload` 只读加载指定窗口（`days` 默认 14，范围 `1..90`）内的已完成常规任务（含 `machine_type`）与当前算力/热盘/可用区健康度快照，`SimulateReplay` 复用同一 `Plan` 与拆项成本公式按离散事件模拟各 `fast_idle_seconds` 档位（默认 `[30, 60, 180]`，上限 36），经 `ReplayAutoscale` RPC 与 `kiln cloud replay` 输出开机次数、未覆盖任务数、总开机时长、有效率、估算费用、排队/单任务/整批完成 P50/P95 及摘要。


---

## 3. 实例生命周期、主动回收与预烤镜像快启动

* **意图与令牌**：同事务写入 `cloud_instances` 与绑名一次性注册令牌（启动超时默认 `12m`，令牌 TTL 为 `max(启动超时+3m, 15m)`），再调用云驱动建机。
* **网络与可用区健康度排序**：GCP 公网出口默认 `network_tier=STANDARD`（可选 `PREMIUM`）；控制器在 `cloud_zone_health` 记录近 24h 可用区缺货、抢占与建机成功统计（超窗自动重置衰减），建机前按故障分（`stockout*2 + preempt*3`）升序稳定排序候选可用区，遇缺货/配额自动回退其余可用区，全区缺货进入冷却。
* **被动退出与兜底**：`run-ephemeral` 禁用按台自升级，按空闲（`10m`）、首空（`5m`）、最大存活（`6h`）与 GCP 30s 抢占通知（上报 `infra.preempted` 重试并 drain）调用 `Retire` 并可 `--poweroff-on-exit`；控制器负责超时兜底回收、删除 VM、归档记录与 5m 周期孤儿实例对账（宽限 `2m`）。
* **队列与 DAG 感知主动空闲回收**：在线零任务实例且活跃 run 无其可承接的 `pending` / `waiting` 常规 job 时，闲置超 `fast_idle_timeout_seconds`（默认 Linux `60s` / Windows `30s`，`0` 关闭）由控制器以 `queue_empty_idle` 主动排空，经 `Acquire` 的 `RunnerDirectives.terminate` 驱动退出并在零任务后删 VM；存在下游待执行任务时保持在线。
* **GCP 预烤基础镜像快启动**：弹性 VM 启动引导脚本仅负责确保 `kiln-runner` 就位（若启用缓存盘且既有旧版不支持 `prepare-cache-disk`，配了 `runner_download_url` 则下载覆盖最新版，否则告警回退系统盘），随后执行纯 Go 跨平台子命令 `kiln-runner prepare-cache-disk --cloud gcp` 完成挂盘、自愈与导出 `KILN_CACHE_DIR`。Linux 侧用纯 Go `encoding/json` 原子合并 `/etc/docker/daemon.json` 配置 Docker `data-root`（`/var/lib/kiln-cache/docker`）并区分两条路径：
  * **预烤快路径**：`/etc/docker/daemon.json` 已存在且其 JSON `data-root` 已等于 `/var/lib/kiln-cache/docker`，同时 `docker.service` 与 `docker.socket` 当前均未运行（镜像已禁用开机自启），则跳过 `systemctl stop` 与重写 `daemon.json`，挂载缓存盘后直接一次性 `systemctl start docker.service`。
  * **通用回退与自愈**：未满足快路径（普通未预烤镜像、`daemon.json` 未指向缓存盘，或 `docker` 已先于子命令启动）沿用 `systemctl stop`（仅在运行中时）→ 纯 Go 幂等原子合并写 `daemon.json` → `systemctl start docker.service`；两条路径共用启动失败清空 `/var/lib/kiln-cache/docker` 并重试一次的自愈逻辑。Windows 侧以强类型 `net/http` + `encoding/json` 核验 GCE 多盘元数据 `deviceName` 与 `index`（兼数字/字符串），基于 `golang.org/x/sys/windows` 只读探测与纯 Go 安全守卫状态机完成多盘歧义/外盘卷标保护、GPT+NTFS 初始化（优先 `K:`）、探写自愈与 Defender 排除；所有可降级错误均告警至 stderr、留空 stdout 并以 0 退出回退系统盘。镜像制作与配置要点见 [DEPLOY.md](../DEPLOY.md)。


---

## 4. 持久化缓存数据盘与 GCP 条件 IAM 兼容

* **盘归属、跨套餐共享池与库层约束**：模板启用后挂载独立 `autoDelete: false` 数据盘（命名 `kiln-cache-<slug>-<8hex>`，≤63 字节；三标签 `managed-by=kiln`、`kiln-cluster`、`kiln-disk-role=cache`；留空盘型继承 `disk_type`）；`cloud_cache_disks` 记录 `arch_key`（取 `platforms[0]`）与 `last_repo_id`，并在库层约束单实例独占及 `attached_instance_id ON DELETE RESTRICT`。同一云账号下同 `(arch_key, disk_type, size_gb)` 的多个套餐模板（如 2C/4C/8C）共享热盘池。
* **同区共享认领、仓库亲和与原子建盘**：扩容复用单个 `cloud_instances` 意图行，按健康度排序可用区并优先 `FOR UPDATE SKIP LOCKED` 认领同 `(provider_id, arch_key, disk_type, size_gb, zone)` 的 `idle` 盘（优先命中 `last_repo_id` 同仓库亲和，次按 `last_used_at DESC`；实例释放回盘时按该 runner 最近一次执行回填 `last_repo_id`）；遇 `ErrDiskInUse` 回 `idle` 冷却 `15s`（不罚模板），遇 `ErrNotFound` 标 `deleted`，缺货/配额除区回退，重试切换盘或可用区时更换 `request_id`；无可用盘则写 `creating` 意图经 `initializeParams` 原子新建，并按 `ListDisks` 周期补确认。
* **熔断与池级淘汰顺序**：`Enroll` 同事务清零 `boot_failures` 并刷新 `last_used_at`；`boot_failures` 仅计未上线启动失败，**`>= 2` 解绑直转 `deleting`**（运行期损坏由启动 `e2fsck` / Windows 探写自愈、12h 闲置淘汰与手动 `kiln cloud disk delete` 兜底）。控制器每轮依序执行：实例回收 → 策略淘汰（按 `(provider_id, arch_key, disk_type, size_gb)` 共享池核验：只要存在任一匹配启用模板且包含该 `zone` 即兼容，池上限为匹配模板 `max_instances` 之和且不超云账号上限，超限时按 `last_used_at ASC` 淘汰多余 `idle` 盘，不动挂载盘）→ 删盘 → 扩容 → 孤儿对账；闲置过期归 `retention`（见 [05 [K-CI-STORE]](05-ci-store.md#12-保留期限总表c10)）。
* **删盘守卫与孤儿对账**：`DeleteDisk` 前 `GET` 核验三标签且 `users` 为空（非空重试）；5m 孤儿对账清理非库内活跃、无 `users` 且超 `2m` 宽限的缓存盘；存在非终态盘时禁止删除模板/账号或修改项目/集群标签/认证模式；删除账号前检查远端实例与缓存盘（瞬态错误阻断，鉴权不足跳过并记审计）。
* **GCP 条件 IAM 兼容**：`DiagnoseConnection` 以只读 `ListDisks` 探测 `compute.disks.list`（不将条件绑定的磁盘写权限纳入 `testIamPermissions`）；仅当账号下存在启用缓存盘的模板时缺失该权限升级为 `failed` 报错，否则标 `unverified` 不阻断。
