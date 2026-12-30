# Agent Note: 三档确定性扩容策略、P50 复用抑制与离线负载回放，不引入黑盒代价求解器或 Webhook 预开机

Status: implemented

## Problem

多云弹性算力上线后，溢出扩容仅靠固定的 `queue_grace_seconds` 判断，暴露出两类实际问题：

1. **冷启动与闲置抖动**：短任务（如 30–60s 的 lint/单测）或已有兼容机器即将完成任务时，直接新拉一台云 VM 往往还没启动完，旧机已经空出，既多付一笔最低计费时长与启动空转费，又拉低有效执行率。
2. **调参缺少客观依据**：管理员在成本与排队延迟之间权衡时，无法直接判断改用更保守的策略或调整 `fast_idle_timeout_seconds` 会对真实团队负载的启动次数、费用和 P95 延迟造成多大影响。

## Decision

1. **全局确定性三档策略（`frugal` / `balanced` / `fast`）**：
   - 持久化在 `kv` 键 `autoscaling.policy`（默认 `balanced`），经 `SetAutoscalePolicy` RPC、Dashboard 全局控制区与 `kiln cloud policy [set ...]` 切换，同事务落审计 `autoscale.policy.set` 并立即唤醒控制器。
   - 参数全部显式命名、可预测：`frugal`（2x 宽限、`ReuseSlack=180s`、`ShortJobMax=120s`）、`balanced`（1x 宽限、`60s`、`60s`）、`fast`（0 宽限、关闭复用抑制）。
2. **基于历史 P50 耗时的溢出复用抑制与硬缺口豁免**：
   - 控制器按最近 20 条成功样本计算各任务耗时 P50 与各模板启动耗时 P50（无样本默认 `60s`）。
   - 仅对 `gapOverflow` 应用复用抑制：最早空闲的兼容忙碌机预计剩余时长 `minRem <= minBoot + ReuseSlack`，或短任务满足 `EstimatedDuration <= ShortJobMax` 且 `minRem <= 2*ShortJobMax` 时抑制开新机，并将本任务预估耗时累加到该机队列上避免同轮超订。
   - `gapMissing`（常驻机空载也无法承接的平台/规格）一律豁免，保证零等待立即扩容。
3. **只读离线历史负载回放（`ReplayAutoscale` / `kiln cloud replay`）**：
   - `LoadReplayWorkload` 只读加载 `1..90` 天（默认 14 天）历史已完成常规 job 与当前基础设施快照，`SimulateReplay` 复用同一纯函数 `Plan` 与拆项成本核算按离散事件对比多组 `(policy, fast_idle_seconds)`（组合上限 36），直接输出启动次数、总开机时长、有效率、估算成本与排队/完成 P50/P95。

## Alternatives considered

- **黑盒五维代价求解器 / 强化学习动态调参**：落选。中小团队 CI 负载稀疏且突发性强，在线黑盒权重难以解释「为何此刻没开机」，排障成本高且易因异常样本震荡；三档命名参数 + P50 规则完全确定性、易审计且可直接放进 `JobReasons`。
- **基于 GitHub Webhook（如 PR 打开/推送前）预开机**：落选。触发事件与实际是否需要弹性机之间噪声很大（常驻机可消化或 workflow 命中跳过/缓存），容易产生大量零任务空跑费，且违背「由真实排队需求驱动扩容」的成本可控原则。

## Consequences

- **可解释、可量化调优**：管理员可用 `kiln cloud replay` 在真实历史负载上先跑出成本/延迟前沿，再通过 `kiln cloud policy set` 或 Dashboard 一键切换，无需试错烧云费。
- **核心算法零分叉**：回放引擎与线上控制器共用同一 `Plan` 与 `EstimateInstanceCost`，线上规则演进时回放结果自动同步，无需维护两套逻辑。
