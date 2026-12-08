# Agent Note: 托管执行在外部平台上跑一次性 Runner，不把 workflow 翻译成平台原生步骤

Status: proposed

## Problem

CI job 只能在注册过的常驻 Runner 上执行。调度核心能把 job 预留到托管池（C22，[规格](../../../../docs/spec/04-ci-exec.md) §2.3），但没有任何 Provider。

第一个要接的平台是 GCP，它有两种额度：

- Cloud Build 每个结算账号每月 2,500 分钟免费构建，只有 `linux/amd64`。
- 赠金可以花在 Compute Engine 上，`linux/arm64` 只有那里有。

Kiln 自己的 job 全是 `linux/arm64` 上的容器 job，其中一个带 Postgres service，只接 Cloud Build 接不住。

## Proposal

**执行体是一次性 Runner。** `kiln-runner` 增加一次性模式：拿一个只对一次 attempt 有效的 token 向 Server 要 `JobSpec`，用现有的 `oci` executor 执行，上传日志和产物，`Complete` 后退出。它不注册、没有长期身份；拿到 `JobSpec` 之后和 Native 走同一份代码。

**Provider 只负责在外面起一个一次性 Runner。** 契约有三个操作：`Submit`（带上由 attempt 和 epoch 算出的标记）、`Observe`（按标记查：不存在、排队、执行中、已结束）、`Cancel`。提交的是固定模板加 token，不含 step。

**生命周期沿用已有的阶段。**

- `reserved` → 写下提交意图（`submitting`）→ `Submit` 至多调用一次（C19）→ `queued` → 一次性 Runner 的第一个 RPC 把它变为 `running`。
- `Submit` 结果不明时转 `unknown`，由对账按标记 `Observe`：找到就接上；过了平台的一致性窗口仍不存在时，先作废 token 再按基础设施错误重排，之后冒出来的执行提交不了结果。
- 已提交的 attempt 是否还在执行只由 `Observe` 判断（I11）：平台上已结束而没有 `Complete` 的按基础设施错误处理；取消时调 `Cancel`。对账只轮询在途的托管 attempt。

**attempt token。** 随机生成，Server 只存摘要；只在这次 attempt 仍是 job 的当前 attempt 时有效，只能调它的执行接口。`runner.v1` 追加一个开始执行的 RPC，已有消息不变。

**托管池在 Kiln 中配置（C9）。** 新表记录 Provider、平台、能力、执行槽规格、并发上限和每月分钟预算；云凭据用 `secretbox` 加密保存。预算用完时池不可用。调度规则不变：Native 优先，`pool:` 可以指定只在某个池上执行。

**先做两个 Provider，都在 GCP 上。**

| Provider | 一次执行 | 平台 | 用的额度 |
|---|---|---|---|
| `gcp-cloudbuild` | 一个 build、一个 step（Runner 镜像），job 容器是 step 的兄弟容器 | `linux/amd64` | 每月免费分钟 |
| `gcp-compute` | 一台虚拟机，执行完自己删除，Server 按标签回收漏掉的 | `linux/amd64`、`linux/arm64` | 赠金 |

两个都只用 REST 接口，不引入云 SDK。Runner 镜像随版本发布，池配置中用 digest 固定。

## Alternatives considered

- **把 workflow 翻译成 Cloud Build 的原生步骤。** 落选：secret、缓存、日志、git 凭据、runtime 每接一个平台都要重做一遍，同一个 workflow 在 Native 和托管上行为不同。
- **常驻的弹性 Runner（Provider 开关机加伸缩循环）。** 本提案不做：要维护伸缩循环、空闲计费和孤儿实例回收，用不上 Cloud Build 的免费分钟。它的本地缓存是热的，冷启动成为瓶颈时再单独提。
- **Cloud Run Jobs。** 落选：只有 x86_64，没有 docker daemon，镜像固定在 Job 定义里，跑不了任意 job 镜像和 service。
- **用平台签发的身份（Google OIDC）代替 attempt token。** 落选：每个平台一套校验，而 token 换平台不用改。

## Acceptance criteria

- 用进程内的替身 Provider（C13）：`Submit` 结果不明时不重复提交；对账找到后继续；确认不存在后先作废 token 再重排。
- 一次性 Runner 的 token 调不了别的 attempt 的接口，attempt 结束后被拒绝。
- 预算用完的池不接 job，job 回到 Native。
- 在真实的 Cloud Build 上跑通本仓库的 `ci/lint`（改为 amd64）和带 Postgres 的 `ci/test`，在 Compute Engine 的 arm64 上跑通 `ci/test`；步骤写进 `docs/DEPLOY.md`。

## Risks

- Cloud Build 的 step 能用宿主机的 docker socket、`/workspace` 在宿主机上是同一路径，这两点来自社区的用法，不是文档的承诺。写第一个 Provider 之前先用真实的 build 验证；不成立时从 `docker inspect` 取宿主机路径。
- 每次执行都是冷的：git 镜像、toolcache、runtime 重新下载，CAS 流量经过 Server 所在的小 VPS（C1）。
- token 写在提交给平台的请求里，能查看 build 的项目成员看得到；它只对一次 attempt 有效，secret 不进请求。
- 免费分钟数可能被平台调整；预算是 Kiln 按执行时长估的，不是账单。
