# Agent Note: 移除矩阵 strategy.max-parallel 并发限流，仅由前置依赖与算力可用性决定并行

Status: implemented

confirmed_decision: C24

## Problem

在确立 C24（单机单任务与直给并行扩容）并接入多云弹性 Runner 之后，`strategy.max-parallel` 反而成为人为卡慢矩阵构建的反向闸门：

1. **原前提已失效**：早期 `.kiln/workflows/release.yml` 与 `docker.yml` 写死 `max-parallel: 1` 是为避免单台 Runner 多任务并发争用 Go toolcache；单机单任务落地后，同机本就不会并发跑两个 job，跨架构矩阵与弹性云机反被强制串行。
2. **错误方向的阻拦**：已就绪任务应当只受前置 `needs` 依赖与真实算力可用性（空闲机或配额内可扩容云机）约束；未来多租户场景应由租户级托管算力配额管控并发（租户自接 Runner 不占平台配额），而非靠 workflow 层的矩阵串行开关人为限流。
3. **调度与扩容链路额外开销**：调度器与扩容规划器为 `max-parallel` 额外维护 `Siblings` 统计、`MatrixRunning`/`MatrixMaxParallel` 快照、按 run 查询运行中兄弟变体 SQL 与无仓库上限时的事务级 advisory lock。

经 2026-12-31 用户确认，将 `strategy.max-parallel` 从引擎与仓库 workflow 中彻底移除。

## Decision

1. **调度与扩容层彻底移除**：删除 `workflow.Spec.MaxParallel`、`scheduler.QuotaCounts.Siblings`、`lockAndLoadQuotas` 中的矩阵运行数查询与锁触发分支，以及 `autoscale` 规划器中的 `MatrixKey`/`MatrixGroup`/`MatrixRunning`/`MatrixMaxParallel`。同一矩阵的所有就绪变体只要有空闲 Runner 或配额内可扩容云机即直接并行执行。
2. **解析期按警告忽略以平滑兼容**：`internal/workflow/parse.go` 保留对旧配置键 `"max-parallel"` 的识别但不校验取值，记录位置到 `Strategy.DeprecatedMaxParallel`，在 `Expand` 中发出一条去重告警并忽略该字段（与 `on.schedule` 走同一告警通道，同时呈现在 `kiln lint` 与 GitHub 汇总 Check Run）。
3. **清理自身与关联仓库 workflow**：移除 `.kiln/workflows/{release,docker}.yml` 与 `page/public/app.js` 示例中的 `max-parallel: 1`，并同步更新 `docs/WORKFLOW.md`、`docs/spec/03-ci-workflow.md`、`docs/spec/04-ci-exec.md`、`docs/spec/07-ci-autoscale.md` 与 C24 条目。

## Alternatives considered

- **仅删除 workflow 中的 `max-parallel: 1`，引擎继续保留该特性**：仍需在调度器、扩容规划器与测试矩阵中维护一套与 C24 直给并行方向相悖的限流路径，并继续诱导后续 workflow 照搬 `max-parallel: 1` 卡慢发布。
- **在 `Parse` 阶段将 `strategy.max-parallel` 改为硬错误**：会立刻破坏依赖 `planner/rerun.go` 重跑历史 commit/tag 的场景（旧提交的 YAML 仍含 `max-parallel: 1`），也会在 `kiln-server` 先于业务仓升级时导致存量仓库规划失败。

## Consequences

- **历史与跨仓平滑过渡**：Postgres `jobs.spec` JSON 中已落盘的 `"max_parallel"` 由 `encoding/json` 自动忽略；旧仓库或历史提交的 YAML 仍可正常规划与重跑，并立即享受并行执行，同时在 `kiln lint` 与 Check Run 中收到清理提示。
- **调度热路径更轻**：无 `max_concurrency` 上限的仓库不再因矩阵变体获取仓库级 advisory lock，调度与扩容快照各减少一次 `GROUP BY run_id, rerun, job_name` 查询。
- **配额演进边界清晰**：单机并发由 C24 固定为 1，前置顺序由 `needs` 决定，资源边界由可用 Runner 与云端模板/账号/全局上限（以及未来多租户托管算力配额）统一承担。
