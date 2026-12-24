# 02 [K-ARCH-01] 系统架构、领域边界、数据归属与安全模型

* **关联红线**：Git `AGENTS.md` C1–C2、C8–C11、C13、C20
* **依赖规格**：[docs/PLAN.md](../PLAN.md)、[decisions.md](../decisions.md)
* **旧章节映射**：`PLAN §2`、`§3`、`§5`、`§16`、`§19.1`、`§30.1–§30.3`、`§25` 相关实现对齐

> **导读与核心不变量**： Kiln 是自托管单实例控制面（Go `kiln-server` + Postgres）加无状态出站执行器（Go `kiln-runner` 做 CI，常驻 Orca + TS `kiln-orca` 做 AI）。
>
> 1. **唯一真相源**：所有业务状态在 Postgres；GitHub Check Run 与 PR review 只是投影。
> 2. **业务级外部写操作由 Server 独占**：正式分支推进、PR、Check Run、PR review、合并/tag、与多目标发布全部由 Server 经 outbox / publisher / 仓库执行者完成，无幂等键的最多尝试一次（C19）；仅存在两项明确的窄例外——CI 中显式声明 `effects: true` 的 job，以及 `kiln-orca` 使用按操作签发的单仓库短期写 token 向任务仓库推送 `kiln/attempt-*` / checkpoint 分支（见 [08 [K-ORCA]](08-orca.md)）。
> 3. **CI 与 AI 领域严格隔离（C20）**：零跨领域直接/传递包依赖，表归属由 `internal/archtest` 强制校验。
> 4. **四道安全闸门（C2）**：私有 App → `KILN_ALLOWED_ACCOUNTS` 白名单（非白名单自动卸载）→ fork PR 直接丢弃 → Bot 不下发 secret。


---

## 1. 总体拓扑与核心组件

```text
                        GitHub / npm / 镜像仓库 / HTTP 上传
          webhook │                         ▲ Check Run、PR review、Release、合并、tag、发布
                  │                         │ （业务级对外写操作只由 Server 调用；连接器仅窄例外推 attempt 分支）
                  ▼                         │
 ┌─────────────────────────────────────────────────────────────────┐
 │ kiln-server (Go，公网 VPS，单实例)                               │
 │  组装层: ingest / admin / web (内嵌 React+Primer Dashboard)      │
 │  CI 域:  planner -> engine <-> scheduler <-> runnerapi / publish │
 │  AI 域:  ai 核心 / review / aidev                                │
 │  合并域: mergequeue / autotag / mqevents                         │
 │  共用:   store / outbox / auth / runnerauth / gitcred / logstore │
 │  存储:   Postgres（唯一状态） + 本地 KILN_DATA_DIR（CAS、日志）   │
 └───────▲─────────────────────▲──────────────────────▲────────────┘
         │ ConnectRPC (HTTPS，仅 Runner 发起出站连接)
 ┌───────┴──────┐      ┌───────┴──────┐      ┌────────┴─────────┐
 │ kiln-runner  │      │ kiln-runner  │      │ Orca + kiln-orca │
 │ macOS / Linux│      │ Linux (oci)  │      │ AI 审计 / 开发    │
 └──────────────┘      └──────────────┘      └──────────────────┘
```

| 组件  | 语言与定位 | 状态  |
|-----|-------|-----|
| `kiln-server` | Go 单二进制唯一控制面（内嵌 `migrations/` 与 `web/` 前端构建产物） | 全部持久化在 Postgres 与 `KILN_DATA_DIR`（过程数据 12h 清理） |
| `kiln-runner` | Go CI Runner（执行 `host` / `oci` job） | 无业务状态，仅有可丢弃本地缓存与 30 天复用 runtime |
| `kiln-orca` + Orca | TypeScript 连接器 + 常驻 Orca Server（执行 AI 审计与开发） | 本地仅保 journal 与可回收 worktree/toolchain |
| `kiln` | Go 管理 CLI（`AdminService` ConnectRPC + 本地 `lint` / `runtime lock`） | 无状态 |
| Dashboard | React + `@primer/react` SPA，通过同 URL + `X-Kiln-UI: 1` 获取服务端 JSON | 无状态 |


---

## 2. 核心术语

| 术语  | 定义  |
|-----|-----|
| **Pool** | 仅属于 **CI 领域**的执行资源分组：同时匹配 Native Runner 的 `ci_runners.pool`（默认 `default`）与托管池的 `ci_managed_pools.key`（同名时均匹配，按可用性与延迟择优）；AI 节点不使用 pool |
| **Executor** | CI job 执行方式：`host`（宿主机）、`oci`（容器）；发布 job 由 Server 执行（`server`）；`tart` 未实现 |
| **Platform** | `<os>/<arch>[/<abi>]`，如 `darwin/arm64`、`linux/amd64` |
| **Run / Rerun / Job / Attempt** | **CI 领域**四层实体：`runs.dedupe_key` 唯一确定一次触发；`rerun` 从 0 递增；`job` 为 DAG/矩阵节点；`attempt` 为一次执行尝试（由 `epoch` 护栏） |
| **AI Request / AI Task / AI Attempt** | **AI 领域**独立三层实体（`ai_requests` → `ai_tasks` → `ai_attempts`），不复用 CI `jobs` 表 |
| **Lease / Epoch** | 租约（带过期时间）与单调递增 fencing token，保证每个任务结果至多提交一次 |
| **Action key / CAS / Manifest** | CI job 全部输入规范化哈希（缓存键）；按 sha256 寻址的对象存储；RFC 8785 JCS 规范化文件清单 |
| **Runtime** | 版本固定、按平台区分、带 sha256 的工具链包（内置 Go/Node/pnpm/Bun），CI 与 AI 共用安装/回收代码 |
| **Outbox** | 与状态变更同事务写入的待投递记录，按 `dedupe_key` 合并，由后台 worker 异步投递 |


---

## 3. 四领域拆分与依赖规则（C20，`internal/archtest` 强制校验）

| 领域  | 包含包 | 关键表 |
|-----|-----|-----|
| **共用（无领域判断）** | `internal/server/{auth,runnerauth,upgradectl,logstore,notify,outbox,store,repodir,checkrun,gitread,gitcred,runnerprogress}`、`internal/runnerkit`、`internal/upgrade` | `installations`、`repos`、`ref_heads`、`events`、`outbox`、`runners`、`enrollment_tokens`、`auth_nonces`、`runner_upgrade_requests`、`environments`、`variables`、`secrets`、`config_versions`、`npm_accounts`、`admin_binding`、`audit_log`、`kv`、`blobs` |
| **CI 领域** | `internal/server/ci/{cistore,cicheck,planner,engine,scheduler,managed,runnerapi,publish,retention}`、`internal/{workflow,expr,actionkey,runner}`、`cmd/kiln-runner` | `ci_runners`、`ci_managed_pools`、`runner_cache_purges`、`runs`、`run_reruns`、`jobs`、`attempts`、`action_cache`、`releases`、`release_targets`、`image_publishes` |
| **AI 领域** | `internal/server/ai/...`（核心、`aispec`、`aiprompt`、`review`、`aidev`）、`internal/{agentcfg,aireport,devreport}`、`kiln-orca/`（TS） | `ai_runners`、`ai_runner_agents`、`ai_requests`、`ai_review_requests`、`ai_dev_requests`、`ai_tasks`、`ai_attempts`、`ai_reviews`、`dev_work_items`、`dev_work_item_issues`、`dev_issue_skips`、`dev_pool`、`dev_offers`、`dev_pull_origins`、`dev_pull_origin_checks`、`dev_reports`、`dev_comments`、`dev_branches`、`ai_repo_state` |
| **合并领域** | `internal/server/{mergequeue,autotag,mqevents}`、`internal/mergecfg` | `merge_queue`、`merge_auto_candidates`、`auto_tags`、`auto_tag_candidates`、`pr_plans` |
| **组装与展示** | `internal/server`、`ingest`、`admin`、`web`、`cmd/kiln`、`cmd/kiln-server` | 允许跨领域接线与展示 |

**强依赖约束（`internal/archtest`** **自动验证）**：

1. CI 不依赖 AI，AI 不依赖 CI（含传递依赖）；共用包与通用库（`github`/`forge`/`cas`/`toolchain`/`toolchainctl`/`npm`/`oci`/`upload` 等）不依赖任何领域；
2. 合并领域只依赖共用包与下列接口；AI 领域禁止依赖任何终端驱动（`TestAINoTerminal`）；CI 调度核心 `ci/scheduler` 禁止依赖任何 proto/Connect 协议包（`TestProtocolFree`）；
3. 各包 SQL 只允许访问本领域与共用表；新增包、新迁移表必须先在 `internal/archtest` 归类。

**跨领域唯一合法接线接口（全部由** **`internal/server`** **组装注入）**：

* `aidev.CIResults`（CI `engine.PRSettled` → AI 返修判定）
* `ai.Verifications`（CI `engine.LatestVerification` → AI Agent `kiln-orca task ci` 只读查询）
* Outbox `pr.verified` 事件（CI 与 AI PR 验证结束写事件 → 组装层同事务提名自动入队、通知合并队列与 aidev）
* `store.VerificationSource`（CI 与 AI 各自提供 `PRVerifications`，调用方在同一 `REPEATABLE READ` 事务读取，`Builtin` 标明 AI 审计）
* `mergequeue.Deps.HoldPending`（AI `aidev.HoldPending` → 阻止未确认加好 `kiln:hold` 的 PR 自动入队）
* `mergequeue.Deps.DevConflicts`（AI `aidev.Owner` / `HandBack` → 合并队列冲突出队同事务交回工作项，加锁顺序：合并队列仓库锁 → `merge_queue` → `dev_work_items`）
* `aidev.Deps.PullRecorded`（合并 `mqevents.KickMergeQueue` → 记下 PR 编号时通知合并队列）
* `review.Deps.UpdatedFrom`（合并 `mergequeue.UpdatedFrom` → 队列更新分支后的审计沿用判断）
* `autotag.Planner`（CI Planner → 自动打 tag 后直接规划 push）
* `aidev.Deps.HoldLabel`、`ReleaseSkipLabel`（合并常量注入 AI）
* `pr_plans`（归属合并领域表，由组装层 `ingest` 在 CI 与 AI 规划都完成后写入）


---

## 4. 数据库约束与关键设计

完整 DDL 以 Git `migrations/` 为准（启动时经 advisory lock 顺序前向执行，只增不回退，pgx 手写 SQL）：

* **部分索引字面量约定**：`jobs_pending`、`jobs_leased`、`runs_concurrency` 等部分索引条件为字面量，查询 SQL 中的状态值必须写字面量而非 `$1` 参数，否则无法命中索引。
* **按 commit 索引**：`runs` 与 `ai_requests` 永久保留，建立 `(repo_id, sha)` 索引（`runs_repo_sha`、`ai_requests_repo_sha`），防止历史增长拖慢 PR 查验。
* **命名空间隔离**：CI 与 AI 各自序列可能出现相同数值 ID，共用通道强制带领域前缀（AI outbox `ai-*`、Check Run `external_id` 为 `ai-request:<id>` / `ai-task:<id>`、日志目录 `logs/ai/`，CI 为 `run:` / `job:` 与 `logs/`）。
* **单实例现状**：进程内唤醒使用 `notify.Hub`（未用 Postgres `LISTEN/NOTIFY`）；`ingest`/`outbox`/`publish` 各单 worker；合并队列、自动打 tag、AI 开发使用仓库级 advisory lock。


---

## 5. 安全模型、配置作用域与访问控制

### 5.1 信任边界（四道防线）

1. **私有 GitHub App**：安装范围 `Only on this account`。
2. **账号白名单**：`KILN_ALLOWED_ACCOUNTS` 校验，非白名单 installation 丢弃事件并自动调 API 卸载。
3. **Fork PR 丢弃**：`head.repo.id != base.repo.id` 直接丢弃，不建 run/Check Run，不进合并队列与自动打 tag，不提供开关。
4. **Bot 不下发 secret**：`sender_is_bot`（含 Dependabot/Renovate；**本 App 自己合并/更新分支不算 Bot**）的 run 中，引用 secret 的 job 与发布 job 规划时直接 `skipped`。

### 5.2 威胁与对策

* **Webhook 伪造/重放**：GitHub `X-Hub-Signature-256` HMAC 校验 + `delivery_id` 去重。
* **CI Runner 失陷**：仅见分给自己的 job 与其引用的 secret（仅执行前经 `FetchSecrets` 下发、日志多形式脱敏、不落盘）；源码凭据按操作签发只读短期 token、用后吊销；npm/镜像等发布凭据仅留 Server（macOS 签名证书除外，须放在带 ref 策略的 environment）。
* **AI 执行节点越权**：Agent 以完全权限运行，属于同用户护栏而非强安全沙箱；执行机不放个人 git 凭据，git 凭据由 Server 按操作签发用后吊销（见 [08 [K-ORCA]](08-orca.md)），不下发 Kiln secret，规则从 `base`/默认分支读，红线改动加 `kiln:hold` 且审计必须用不同 Agent。

### 5.3 Secret、变量与 Environment（三级作用域）

全部在 Kiln Server 配置（Dashboard / CLI），**不使用 GitHub Settings**：

* **加密**：信封加密（独立 AES-256-GCM DEK + `KILN_MASTER_KEY` 包装，AAD 绑定作用域/用途），只写不读，每次写入递增版本号，二进制（如 `.p12`）base64 存储上限 1 MiB。
* **作用域优先级**：`environment 级 > 仓库级 > 账号级`。environment 可定义在账号级或仓库级，同名时仓库级**整体替换**账号级（不合并）；引用不存在的 environment 规划直接报错。
* **Environment 配置项**：
  * `ref` 策略：完整 ref glob（如 `refs/tags/v*`、`refs/pull/*`），规划时校验，不符直接失败、永不调度；
  * `publish-to`：允许跨仓库发布的目标仓库白名单；
  * **无审批人、无等待门禁（C8）**。
* **版本化与缓存**：修改均写 `config_versions` 与 `audit_log`；变量值进入 action key，secret 不进 action key（轮换不触发重建）。

### 5.4 Dashboard 访问控制

* GitHub App OAuth 登录：`KILN_ADMINS`（全权限）、`KILN_USERS`（查看、启动、重跑、取消），名单外拒绝。
* **管理员绑定（C11）**：首登 admin token 后在“设置 → 登录与身份”绑定 GitHub 账号（按 ID 识别），经 GitHub 成功登录后可关闭 Dashboard token 登录（CLI 仍用 admin token，`kiln admin token-login on` 恢复）。
* 权限每请求实时重算（会话 7 天）；登录 OAuth state 绑定 `HttpOnly` cookie 防登录 CSRF；`POST /logout` 校验 CSRF；页面 JSON 须带 `X-Kiln-UI: 1`；禁止 iframe 嵌入（`X-Frame-Options: DENY`、`frame-ancestors 'none'`）；管理写操作全部记审计日志。


---

## 6. 测试与验证准则（C13）

**只写单元测试与模块功能测试，不写端到端测试**，测试必须在关键逻辑被改坏时失败（AI 审计强制执行变异验证）：

* **核心逻辑**：纯函数状态机 `Transition(state, event)` 表驱动覆盖全部组合；
* **存储与事务**：真实 Postgres（`internal/pgtest`，经 `KILN_TEST_DATABASE_URL` 或本机 `initdb`，**跳过不算通过**）；
* **进程内替身**：`internal/fakegithub`、`internal/oci/ocitest`、`internal/fakeupload`、`internal/fakenpm`；
* **前端与连接器**：`web/` 用 vitest + Testing Library 组件测试；`kiln-orca/` 用 vitest + Orca 真实输出契约夹具测试；
* **边界检查**：`internal/archtest`（依赖方向、表归属、协议隔离、无终端驱动）。
