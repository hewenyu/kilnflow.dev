# Agent Note: 弹性独占机释放全核与内存护栏、准备期四路并发及 GCP 预烤快路径，而非写死高配资源或串行准备

Status: implemented

## Problem

弹性临时 Runner 在执行单任务时存在三处可观的端到端延迟浪费，直接拉长按秒计费的 VM 存活时间：

1. **大核独占机被小额 `resources` 限死**：workflow 出于兼容低配常驻机通常只声明 `{cpu: 2, memory: 4Gi}`（本仓库 `.kiln/workflows/` 甚至硬编码了 `GOMAXPROCS: "2"`、`GOFLAGS: "-p=2"`）。该任务落到 4C/8C 弹性独占临时机（`max_jobs = 1`）时，OCI 容器仍被 `--cpus=2` 限死，整机一半以上算力闲置。
2. **准备期独立 I/O 串行执行**：`FetchSecrets` 之后，拉取源码、拉取/检视 OCI 镜像、准备 runtime 与预下载上游 `fetch` CAS blobs 四类互不依赖的 I/O 逐项串行，把冷启准备耗时累加在一起。
3. **GCP 挂盘启动脚本无条件停启 Docker**：未区分预烤基础镜像与普通镜像，Linux 启动脚本每次都停掉已启动的 `docker.service`、合并重写 `/etc/docker/daemon.json` 再启动 Docker，平白消耗数秒冷启时间。

## Decision

1. **弹性独占机释放全核并强制保留宿主机内存安全垫**：
   - 仅当 `ephemeral && max_jobs == 1` 时，OCI 主容器 `--cpus` 放开至整机可分配核数，`--memory` 按整机内存扣除宿主机安全垫 `max(reserve_memory, min(1GiB, machine_mem/8))`（存在 `services` 时额外为服务预留内存，且主容器上限不低于 `job.resources.memory`、不超过 `machine_mem - 安全垫`）；常驻机与 `max_jobs > 1` 弹性机维持严格按 `job.resources` 限额。
   - step 统一注入 `KILN_CPU_COUNT`（可用正整数核数），同时移除本仓库 `.kiln/workflows/{ci,release}.yml` 中的 `GOMAXPROCS: "2"` 与 `GOFLAGS: "-p=2"`，让 Go 自动按实际配额并行。
2. **准备期四路并发（安全顺序收尾）**：
   - `FetchSecrets` 保持串行先执行（完成 secret 脱敏注册与 Server 版本探测）。
   - 随后用 `errgroup.WithContext` 并发执行源码拉取检出、executor/镜像准备、runtime 下载/预装检查与上游 CAS blob 预下载；待四路全部成功后，再按确定顺序调用 `rtMount` 与 `placeFetches` 写工作区，保持错误分类与执行画像统计不变。
3. **GCP 预烤基础镜像快路径与兼容回退**：
   - `writeLinuxCacheDiskSetup` 新增 `kiln_docker_daemon_json_ready` 检测：若 `/etc/docker/daemon.json` 已指向 `/var/lib/kiln-cache/docker` 且 `docker.service`/`docker.socket` 均未运行，跳过 `systemctl stop` 与重写配置，挂盘后直接一次性 `systemctl start docker.service`；未满足条件则自动回退停服务 → 合并写配置 → 启动，并共用启动失败清盘重试自愈。

## Alternatives considered

- **直接在 workflow 中调大 `resources.cpu` 或写死高核数**：落选；会导致低配常驻机无法调度该 job，破坏常驻优先与弹性溢出共存策略。
- **弹性独占机完全不设 `--memory` 上限**：落选；单步内存泄漏会触发宿主机 OOM 杀掉 `kiln-runner` 或 `dockerd`，使任务被误判为 `infra.lost` 并触发无效重试。
- **把 `placeFetches` 与 `fetchSource` 一并并发写工作区**：落选；两者同写 `dirs.ws` 存在目录清理与文件覆盖竞态，拆分为「并发预下载到 CAS + 汇合后顺序落盘」既保并发收益又杜绝竞态。
- **强要求 GCP 模板使用预烤镜像、移除停启与合并写逻辑**：落选；破坏普通官方镜像的零门槛兼容性，保留条件快路径 + 完整回退无额外维护负担。

## Consequences

- **单机吞吐与准备耗时同步改善**：独占弹性机可自动吃满全部可用核数且不误伤宿主机，准备期 I/O 并行叠加，预烤镜像省去一次 Docker 停启与配置改写。
- **零配置破坏与完全向后兼容**：常驻机、多槽位弹性机与未预烤 GCP 镜像行为保持不变；`docs/spec/07-ci-autoscale.md` 从 `04-ci-exec.md` 独立拆分并更新归属清单，为后续弹性算力演进留足文档预算。
