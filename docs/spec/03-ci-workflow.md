# 03 [K-CI-WF] Workflow 语义、表达式求值与构建规划

* **关联红线**：Git `AGENTS.md` C2、C3、C7、C9；D7、D10
* **依赖规格**：[02 [K-ARCH-01]](02-arch.md)、[04 [K-CI-EXEC]](04-ci-exec.md)、[05 [K-CI-STORE]](05-ci-store.md)
* **旧章节映射**：`PLAN §4`、`§7.4`、`§25.2` 相关条目
* **用户语法手册**：面向仓库用户的完整 `.kiln/workflows/*.yml` 字段写法与示例以 Git 仓库版本伴生手册为准（随代码版本同步）。

> **导读与核心不变量**： Kiln 沿用 GitHub Actions 写法，但去掉 `uses:` 与运行时表达式，使**所有 job 定义、依赖图与输入摘要在规划期即可静态确定**，从而在不占用 Runner 的前提下直接命中内容寻址缓存。
>
> 1. 配置一律在 `.kiln/` 下，绝不放在 `.github/workflows/`；`ai-review.yml`/`.yaml` 为保留名。
> 2. 所有表达式必须在规划期可求值；不支持 `steps.*.outputs` 或状态函数。
> 3. 工作区只检出 `inputs` 声明的文件、无 `.git`、不注入 `GITHUB_*`；PR 始终构建 `head.sha`。


---

## 1. 仓库配置目录与核心语义差异

```text
.kiln/
  workflows/*.yml    # 每个文件一个 CI workflow；保留名 ai-review.yml 禁止使用
  runtimes.lock      # 由 `kiln runtime lock` 生成，按平台锁定 runtime 版本与 sha256
  runtimes.toml      # 可选，monorepo 的 [declarations] 版本声明路径
  merge.yml          # 可选，合并队列、自动入队与自动打 tag 规则（见 K-GH-REL）
  agent/config.yml   # 可选，AI 审计与开发配置（见 K-AI-CORE）
```

与 GitHub Actions 的关键语义边界：

* **无** **`uses:`**：`checkout` → `inputs`，`setup-*` → `runtimes`，`cache` → `deps job` + `outputs`/`fetch` 或 `toolcache`，`upload/download-artifact` → `outputs`/`fetch`，签名证书 → `signing`。
* **触发事件**：
  * `push`：`branches`/`tags`/`paths`（含 `-ignore`）；`paths` 仅对分支 push 生效；
  * `pull_request`：`branches`（匹配 base）、`paths`、`types`（仅 `opened`/`synchronize`/`reopened`/`ready_for_review`，默认前三）；fork PR 一律丢弃；
  * `workflow_dispatch`：支持 `string`/`boolean`/`choice` inputs；
  * `schedule`：语法允许解析，**尚未实现触发**。
* **三种互斥 job 类型**：每个 job 只能是 `steps`（Runner 执行）、`release`（Server 发布，见 [06 [K-GH-REL]](06-github-release.md)）或 `image`（未实现）之一；后两者禁止写 `runs-on`/`container`/`runtimes`。
* **关键 Kiln 字段语义**：
  * `inputs`（默认整个仓库不含 `.kiln/workflows/`）：doublestar glob，`/` 结尾表目录，`!` 排除（最后匹配生效）；**未声明的文件执行时不可见**；符号链接按目标文本计入不跟随；子模块按 gitlink commit sha 计入、当前不检出。
  * `outputs` & `fetch`：输出上传 CAS 生成 manifest，仅保留内容与可执行位（空匹配或越界软链判 `user` 错误）；`fetch` 上游须在 `needs` 中，矩阵上游必须用 `matrix: {...}` 选出唯一变体。
  * `network`（默认 `false`）：`oci` 强断网（`--network none` 或仅连 `services` 的内部网）；`host` 仅设不可达代理提示、不强拦截直连 socket。
  * `cache`（默认 `true`）：`effects: true` 与发布 job 强制 `false`。
  * `resources`（默认 `{cpu: 1, memory: 1Gi}`）：调度装箱依据，`oci` 用 `--cpus`/`--memory` 强制，`host` 不硬限。
  * `services`：仅限 `container:` job，镜像须 digest 固定，按服务名访问无需 `ports`，支持 HEALTHCHECK（最长等 2 分钟），`env` 不允许引用 secret。
  * `toolcache`：不进 action key，按 `(Runner, 执行身份, 仓库, 平台, name)` 隔离，仅用于会自校验且支持并发的工具缓存（如 `GOCACHE`、`PNPM_CONFIG_STORE_DIR`）。
  * `repositories`：同 installation 额外只读仓库列表（拉私有依赖，计入 action key）。
  * `signing`：仅限 `darwin/*` host job；`buildkit: true` 仅限 `container:` job。
  * `concurrency`：仅支持 workflow 级（`cancel-in-progress` 默认 `false`）；job 级未实现。


---

## 2. 规划期上下文与表达式求值

| 上下文 | 可用字段与限制 | 是否进入 action key |
|-----|---------|-----------------|
| `github` | `event_name`、`sha`（tag 解开至 commit）、`ref`、`ref_name`、`ref_type`、`head_ref`、`base_ref`、`repository`、`repository_owner`、`actor`（不支持 `github.event.*`） | 是（插值后文本）        |
| `matrix` | 矩阵变量，未定义报错 | 是               |
| `inputs` | `workflow_dispatch` 输入，其他事件为空串 | 是               |
| `vars` | 规划时按 `environment > 仓库 > 账号` 合并读取；`environment` 名称本身含表达式时，矩阵先展开且此时只含账号/仓库级 `vars` | 是               |
| `kiln` | `workspace`（规划期不展开，保持占位符至 Runner 替换）、`commit_time`（commit committer Unix 秒）；不可用于 `if`/`name`/`environment` | `workspace` 占位符、`commit_time` 值 |
| `secrets` | 仅允许用于 `env`、`signing`、`release.images[].username/password`、`release.uploads[].token`（其中密码/token/证书密钥必须引用 secret；`release.npm` 禁止写凭据）。必需名称来自生效字段里真正的 `secrets` 引用；job 覆盖同名 workflow `env` 后，被盖掉的引用不计。变量值里即使出现同样的 `${{ secrets.NAME }}` 文本也不算引用。已保存的旧 Spec 若名单里的名称仍以占位符出现，领取和下发前按该 run 的 workflow 重新收集生效引用，且重新展开的 env、steps、signing、release 须与已保存的一致（只比较 `jobs.spec` 里保存的字段），否则不写回。其他 job 的配置错误不阻止这个 job 的名单核对，这个 job 自己引用的 environment 仍须存在。名单核对只展开这个 job 的已保存变体，其他 job 使整个 run 超过 job 上限时仍核对该 job。变量变更记录作用域类型和 ID。缺少类型且标签与仓库全名相同时，变量只出现在条件或矩阵之外则继续按已保存定义核对。从读取变量起，该 job 用到的变量或它引用的 environment 有过变更时也不写回，重新展开之后再核对一次；job 覆盖掉的 workflow `env` 里的变量不算用到；名单写回后按新名单重算尚未开始执行的 job 的 action key，并取消不再相同的跟随；已领取的 attempt 保持领取时的 key，完成时按这个 key 写缓存。跟随者只在双方 key 相同且名单都已修复时沿用结果。名单尚未修复的 job 不作为跟随对象；已在跟随的 job 在对方仍是不能领取的 pending 时解除跟随，并按当前 Spec 重算 action key。拒绝沿用结果时，尚未执行的 job 作废旧 key 再重算。缺少变量读取时间的旧 job 若用到变量，用到的变量有过变更就不写回名单；这个 job 创建之前的 environment 变更不阻止写回，创建之后的 environment 变更仍阻止。没有用到变量时，environment 的历史配置变更不阻止写回。常量，或已保存的 `github`、`inputs`、`matrix`，已经决定结果的 `&&`、`||` 右侧不会求值，其中的变量不算用到；连续短路同样只统计实际可能求值的一侧。常量对象的属性和下标按求值结果判断短路；下标的键可以由常量或已保存上下文决定。下标表达式里读到的变量算用到。上下文名 `vars` 不区分大小写，变量名按写下的大小写核对。条件恒为假，或已保存的 `github`、`inputs`、`matrix` 能确定为假的步骤不会执行，该步骤正文里的变量不算用到，条件本身读到的变量仍算用到。步骤的 `shell` 和 `working-directory` 只统计最终选用的那一层默认值；发布 job 和 image job 不展开步骤，这两项默认值不算用到。发布 job 在进入 running 之前重新收集旧名单；收集失败时保持 pending，其他发布 job 仍可领取。领取时再次核对名单。中断后续做的发布在解密凭据前核对旧名单；暂时无法核对时保持 running。提交前已请求取消的中断发布直接结束为 cancelled。名单里的名称已不在生效定义中时直接丢掉。同名 secret 已因真实引用下发时，Runner 仍替换各处相同的占位符 | 生效引用的名称计入；secret 值不计入       |

* **表达式子集**：支持字面量、属性访问、比较与逻辑运算、括号，以及 `contains`/`startsWith`/`endsWith`/`format`/`join`/`toJSON`/`fromJSON`（单个表达式上限 21,000 字节）；不支持 `hashFiles` 与状态函数。
* **`SOURCE_DATE_EPOCH`**：默认固定 `315532800`；需真实提交时间显式设 `${{ kiln.commit_time }}`（进入 action key）。
* **版本与缓存分离**：因不注入 `GITHUB_SHA` 与 `.git`，仅显式引用 `github.sha`/`github.ref_name` 的 job 随提交重建，适合将带版本号打包拆为独立 job。


---

## 3. Planner 规划流程（原 §7.4）

```text
plan(event):
  1. 解析目标 commit sha（push 用 after；PR 用 head.sha；tag 逐层剥开 annotated tag 至 commit）
  2. 经 Git Trees API（recursive）读取 .kiln/workflows/*.yml、runtimes.lock、agent/config.yml（一律读被构建 commit）
     - 当前若 tree 返回 truncated=true，规划直接报配置错误（延迟计算 key 尚未实现）
  3. 逐 workflow 匹配触发条件，构造 runs.dedupe_key（已存在则幂等跳过）：
     - push:            <repo_id>:<wf>:push:<ref>:<sha>
     - pull_request:    <repo_id>:<wf>:pull_request:<ref>:<sha>:<base_ref>
     - dispatch:        dispatch:<request_id>
     - 注：事件与分支匹配但被 paths 排除时，仍建 skipped run 及 skipped 汇总 Check Run，防止 required check 永久挂起
  4. 解析、严格校验、展开矩阵（单 run 上限 256 job，display_name 不可重名）、检查 DAG 无环
  5. 逐 job 求值 if、Bot 规则（sender_is_bot 跳过带 secret 与发布 job）、environment ref 策略
  6. 计算每个 job 的输入摘要：
     input_digest = sha256( 按 path 字节序拼接 "path\0mode\0object_sha\n" )
  7. 无上游 job 直接进入就绪判定（算 action key → 查缓存 → 同 key 合并 → pending）；有上游为 waiting
  8. 单事务落库 run / jobs、写 Check Run outbox、处理并发组
  9. PR 事件与 AI 审计规划互不阻断，两边都完成后写入 pr_plans
```


---

## 4. 静态校验与失败策略（`kiln lint` 与 Server 共用代码）

* **整个 workflow 规划失败（建** **`failure`** **汇总 Check Run 并带行号 annotation）**：YAML 语法/多文档/别名环/合并键 `<<`/未知字段/重复键；`needs` 缺失或成环；`fetch`/`release` 引用缺失或未选唯一变体；未知平台；容器或服务镜像未固定 `@sha256:`；lockfile 缺失或少平台条目；不支持表达式或 `uses:`；`secrets` 位置非法；`services`/`buildkit`/`signing` 错配 job 类型；environment 不存在或跨仓库发布越权/缺 `notes.from`；矩阵超 256 或显示名冲突。
* **仅单个 job 失败（同 workflow 其他 job 不受影响）**：先求值 `if`（false 为 `skipped`），否则用到未实现功能（`vm:`、`image:`、job 级 `concurrency`、`release.runtimes`、`verify-reproducible`、`sign: cosign`、`provenance`、`sbom`、`notes.from: commits`）、ref 策略不符、发布 job 非 tag 触发或无目标时，仅该 job 判 `failed`。
* **警告（照常规划并写入汇总 Check Run）**：引用 `secrets` 未设 `cache: false`；`inputs` 某项匹配为空。
* **执行期校验**：`repositories` 跨 installation 在签发源码 token 时拒绝。
