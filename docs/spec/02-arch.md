# 02 [K-ARCH-01] 系统架构、领域边界、数据归属与安全模型

* **关联红线**：Git `AGENTS.md` C1–C2、C8–C11、C13
* **依赖规格**：[docs/PLAN.md](../PLAN.md)、[decisions.md](../decisions.md)
* **旧章节映射**：`PLAN §2`、`§3`、`§5`、`§16`、`§19.1`、`§25` 相关实现对齐

> **导读与核心不变量**： Kiln 是自托管单实例控制面（Go `kiln-server` + Postgres）加无状态出站 CI 执行器（Go `kiln-runner`）。
>
> 1. **唯一真相源**：所有业务状态在 Postgres；GitHub Check Run 只是投影。
> 2. **业务级外部写操作由 Server 独占**：Check Run、合并/tag 与多目标发布全部由 Server 经 outbox / publisher / 仓库执行者完成，无幂等键的最多尝试一次（C19）；唯一的窄例外是 CI 中显式声明 `effects: true` 的 job。
> 3. **三领域与组装边界**：共用、CI、合并三领域零跨领域非法包依赖，表归属由 `internal/archtest` 强制校验。
> 4. **四道安全闸门（C2）**：私有 App → `KILN_ALLOWED_ACCOUNTS` 白名单（非白名单自动卸载）→ fork PR 直接丢弃 → Bot 不下发 secret（可信自动 tag push 例外，见 C18）。


---

## 1. 总体拓扑与核心组件

```text
                        GitHub / npm / 镜像仓库 / HTTP 上传
          webhook │                         ▲ Check Run、Release、合并、tag、发布
                  │                         │ （业务级对外写操作只由 Server 调用）
                  ▼                         │
 ┌─────────────────────────────────────────────────────────────────┐
 │ kiln-server (Go，公网 VPS，单实例)                               │
 │  组装层: ingest / admin / web (内嵌 React+Primer Dashboard)      │
 │  CI 域:  planner -> engine <-> scheduler <-> runnerapi / publish / autoscale │
 │  合并域: mergequeue / autotag / mqevents                         │
 │  共用:   store / outbox / auth / oidc / gitcred / logstore       │
 │  存储:   Postgres（唯一状态） + 本地 KILN_DATA_DIR（CAS、日志）   │
 └───────▲─────────────────────▲───────────────────────────────────┘
         │ ConnectRPC (HTTPS，仅 Runner 发起出站连接)
 ┌───────┴──────┐      ┌───────┴──────┐
 │ kiln-runner  │      │ kiln-runner  │
 │ macOS / Linux│      │ Linux (oci)  │
 └──────────────┘      └──────────────┘
```

| 组件  | 语言与定位 | 状态  |
|-----|-------|-----|
| `kiln-server` | Go 单二进制唯一控制面（内嵌 `migrations/` 与 `web/` 前端构建产物） | 全部持久化在 Postgres 与 `KILN_DATA_DIR`（过程数据 12h 清理） |
| `kiln-runner` | Go CI Runner（执行 `host` / `oci` job） | 无业务状态，仅有可丢弃本地缓存与 30 天复用 runtime |
| `kiln` | Go 管理 CLI（`AdminService` ConnectRPC、含 `cloud` 与本地 `lint` / `runtime lock`） | 无状态 |
| Dashboard | React + `@primer/react` SPA，通过同 URL + `X-Kiln-UI: 1` 获取服务端 JSON | 无状态 |


---

## 2. 核心术语

| 术语  | 定义  |
|-----|-----|
| **Pool** | CI Runner 的分组标签（`ci_runners.pool`，默认 `default`） |
| **Executor** | CI job 执行方式：`host`（宿主机）、`oci`（容器）；发布 job 由 Server 执行（`server`）；`tart` 未实现 |
| **Platform** | `<os>/<arch>[/<abi>]`，如 `darwin/arm64`、`linux/amd64` |
| **Run / Rerun / Job / Attempt** | **CI 领域**四层实体：`runs.dedupe_key` 唯一确定一次触发；`rerun` 从 0 递增；`job` 为 DAG/矩阵节点；`attempt` 为一次执行尝试（由 `epoch` 护栏） |
| **Lease / Epoch** | 租约（带过期时间）与单调递增 fencing token，保证每个任务结果至多提交一次 |
| **Action key / CAS / Manifest** | CI job 全部输入规范化哈希（缓存键）；按 sha256 寻址的对象存储；RFC 8785 JCS 规范化文件清单 |
| **Runtime** | 版本固定、按平台区分、带 sha256 的工具链包（内置 Go/Node/pnpm/Bun） |
| **Outbox** | 与状态变更同事务写入的待投递记录，按 `dedupe_key` 合并，由后台 worker 异步投递 |


---

## 3. 三领域拆分与依赖规则（`internal/archtest` 强制校验）

当前 Postgres 共 **39 张活跃表**（共用 18 + CI 16 + 合并 5）：

| 领域  | 包含包 | 关键表 |
|-----|-----|-----|
| **共用（无领域判断）** | `internal/server/{auth,oidc,upgradectl,logstore,notify,outbox,store,repodir,checkrun,gitread,gitcred}`、`internal/upgrade` | `installations`、`repos`、`ref_heads`、`events`、`outbox`、`runners`、`enrollment_tokens`、`auth_nonces`、`runner_upgrade_requests`、`environments`、`variables`、`secrets`、`npm_accounts`、`oidc_signing_keys`、`admin_binding`、`audit_log`、`kv`、`blobs` |
| **CI 领域** | `internal/server/ci/{cistore,cicheck,planner,engine,scheduler,runnerapi,publish,retention,autoscale}`、`internal/{workflow,expr,actionkey,runner,runnerkit}`、`cmd/kiln-runner` | `ci_runners`、`runner_cache_purges`、`runs`、`run_reruns`、`jobs`、`attempts`、`action_cache`、`releases`、`release_targets`、`image_publishes`、`cloud_providers`、`cloud_templates`、`cloud_instances`、`cloud_cache_disks`、`cloud_usage_monthly`、`cloud_zone_health` |
| **合并领域** | `internal/server/{mergequeue,autotag,mqevents}`、`internal/mergecfg` | `merge_queue`、`merge_auto_candidates`、`auto_tags`、`auto_tag_candidates`、`pr_plans` |
| **组装与展示** | `internal/server`、`ingest`、`admin`、`web`、`cmd/kiln`、`cmd/kiln-server`、`internal/archtest` | 允许跨领域接线与展示 |

**强依赖约束（`internal/archtest` 自动验证）**：

1. 共用包与通用库（`github`/`forge`/`cas`/`cloud`（含 `gcp`、`fakecloud`）/`toolchain`/`npm`/`oci`/`upload` 等）不依赖任何业务领域；
2. 合并领域只依赖共用包与接口；CI 调度核心 `ci/scheduler` 禁止依赖任何 proto/Connect 协议包或云 SDK（`TestProtocolFree`）；
3. 各包 SQL 只允许访问本领域与共用表（组装与展示层除外）；新增包、新迁移表必须先在 `internal/archtest` 归类。

**跨领域接线接口（全部由 `internal/server` 组装注入）**：

* `store.VerificationSource`（由 CI 提供 `PRVerifications`）
* `autotag.Planner`（CI Planner → 自动打 tag 后直接规划 push）
* `pr_plans`（归属合并领域表，由组装层 `ingest` 在规划完成后写入）


---

## 4. 数据库约束与关键设计

完整 DDL 以 Git `migrations/` 为准（启动时经 advisory lock 顺序前向执行，只增不回退，pgx 手写 SQL）：

* **部分索引字面量约定**：`jobs_pending`、`jobs_leased`、`runs_concurrency` 等部分索引条件为字面量，查询 SQL 中的状态值必须写字面量而非 `$1` 参数，否则无法命中索引。
* **按 commit 索引**：`runs` 永久保留，建立 `(repo_id, sha)` 索引（`runs_repo_sha`），防止历史增长拖慢 PR 查验。
* **单实例现状**：`Server.Run` 启动最前面（租约续期与发布认领重置之前）在独立数据库连接上抢占会话级 advisory lock（`kiln:server-singleton`），冲突时立即失败退出；运行期每 30s 在持锁连接查 `pg_locks` 监测存活，失锁或断连立即取消运行态并返回错误。停服时待 HTTP 停止且全部后台循环退出后主动解锁，若后台退出超时则跳过主动 `pg_advisory_unlock` 直接销毁连接。进程内唤醒使用 `notify.Hub`（未用 Postgres `LISTEN/NOTIFY`）；生产注册 8 个常驻后台循环（`ingest`、`outbox`、`engine-sweeper`、`publish`、`retention`、`autoscale`、`mergequeue`、`autotag`）及按配置启用的 `reconcile`，非取消提前退出记 `ERROR` 并退避重启；`outbox` 按 `kind` 分车道有限并发投递，合并队列与自动打 tag 使用仓库级 advisory lock，`ci/autoscale` 使用全局 advisory lock（`kiln:ci-autoscale`）。


---

## 5. 安全模型、配置作用域与访问控制

### 5.1 信任边界（四道防线）

1. **私有 GitHub App**：安装范围 `Only on this account`。
2. **账号白名单**：`KILN_ALLOWED_ACCOUNTS` 校验，非白名单 installation 丢弃事件并自动调 API 卸载。
3. **Fork PR 丢弃**：`head.repo.id != base.repo.id` 直接丢弃，不建 run/Check Run，不进合并队列与自动打 tag，不提供开关。
4. **Bot 不下发 secret**：`sender_is_bot`（含 Dependabot/Renovate；**本 App 自己合并/更新分支不算 Bot**）的 run 中，引用 secret 的 job 与发布 job 规划时直接 `skipped`；可信自动 tag push（`SourceAutoTag`）除外，允许执行 secret 与发布 job（见 C18）。

### 5.2 威胁与对策

* **Webhook 与公网 RPC 边界**：Webhook 限制 8 路并发读体并按 `X-Hub-Signature-256` 流式计算 HMAC-SHA256，正文超 1 MiB 溢写至 `KILN_DATA_DIR/tmp`（启动时清理残留 `kiln-webhook-*`），恒定时间验签失败直接 401 关连接且不读回内存，`delivery_id` 去重落库。`AdminService`（2 MiB）与 `RunnerService`（5 MiB）在解码前经 `connect.WithRequestGate` 鉴权（`Enroll`/`Authenticate` 免 Bearer，但受 64 KiB 请求体上限、按客户端 IP 令牌桶限流与入库前令牌/参数形状快拒保护）；非 `/cas/` 的 POST/PUT 请求统一加 30s 读体超时（读完即清，不影响 `Acquire` 长轮询与 CAS 大对象上传）。
* **控制面签名密钥与 Runner 隔离**：`auth` 的 `runner_token_key` 与 `cas_url_key` 以 `secretbox` 信封加密（`enc:v1:` 前缀）存入 `kv`，兼容旧明文并就地升级。CI Runner 仅见分给自己的 job 与其引用的 secret（仅执行前经 `FetchSecrets` 下发、不落盘，日志多形式脱敏：长度 ≥4 字节，覆盖原文、base64 标准/无填充、URL Query/Path 编码与换行归一化/逐行，不覆盖 JSON/HTML 转义等变体）；源码凭据按操作签发只读短期 token、用后吊销；npm/镜像等发布凭据仅留 Server（macOS 签名证书除外，须放在带 ref 策略的 environment）。

### 5.3 Secret、变量与 Environment（三级作用域）

全部在 Kiln Server 配置（Dashboard / CLI），**不使用 GitHub Settings**：

* **加密**：信封加密（独立 AES-256-GCM DEK + `KILN_MASTER_KEY` 包装，AAD 绑定作用域/用途），只写不读，每次写入递增版本号，二进制（如 `.p12`）base64 存储上限 1 MiB。
* **作用域优先级**：`environment 级 > 仓库级 > 账号级`。environment 可定义在账号级或仓库级，同名时仓库级**整体替换**账号级（不合并）；引用不存在的 environment 规划直接报错。
* **Environment 配置项**：
  * `ref` 策略：完整 ref glob（如 `refs/tags/v*`、`refs/pull/*`），规划时校验，不符直接失败、永不调度；
  * `publish-to`：允许跨仓库发布的目标仓库白名单；
  * **无审批人、无等待门禁（C8）**。
* **审计与缓存**：修改均写 `audit_log`；变量值进入 action key，secret 不进 action key（轮换不触发重建）。

### 5.4 Dashboard 访问控制

* GitHub App OAuth 登录：`KILN_ADMINS`（全权限）、`KILN_USERS`（查看、启动、重跑、取消），名单外拒绝。
* **管理员绑定（C11）**：首登 admin token 后在“设置 → 登录与身份”绑定 GitHub 账号（按 ID 识别），经 GitHub 成功登录后可关闭 Dashboard token 登录（CLI 仍用 admin token，`kiln admin token-login on` 恢复）。
* 权限每请求实时重算（会话 7 天）；登录 OAuth state 绑定 `HttpOnly` cookie 防登录 CSRF；`POST /login` 与 `POST /logout` 均拒绝跨站请求（403），`POST /logout` 同时校验 CSRF；页面 JSON 须带 `X-Kiln-UI: 1`；禁止 iframe 嵌入（`X-Frame-Options: DENY`、`frame-ancestors 'none'`）；管理写操作与审计日志同事务提交（跨外部 API 的同步、对账与连通性诊断按 best-effort 记录）。

### 5.5 自托管 OIDC 与弹性云凭据

* **自托管 OIDC Issuer（`internal/server/oidc`）**：公开暴露只读发现文档（`/oidc/.well-known/openid-configuration`）与公钥集（`/oidc/jwks.json`），两类公网端点经 30s 内存缓存（密钥初始化/轮换/归档后主动失效）与令牌桶限流（超限 429）保护以防打穿数据库连接池；生产要求 `KILN_PUBLIC_URL` 为 `https://`；RS256 私钥按需生成并以 `KILN_MASTER_KEY` 经 `secretbox` 信封加密存入 `oidc_signing_keys`，支持 `active`/`retiring` 双公钥平滑轮换（非 `active` 清空私钥密文、超期 `retired` 由 retention 删除）与静态 JWKS 离线导出（`kiln cloud oidc jwks`）。
* **云账号凭据与身份隔离（`internal/cloud/gcp`）**：支持无密钥 WIF（`wif_oidc`：短命 RS256 JWT 经 STS 与 `iamcredentials` 模拟控制面专用 SA）与服务账号密钥（`service_account_key`：经 `secretbox` 按 `cloud_provider:<id>` AAD 信封加密存储，只写不读）。控制面 SA 与临时 VM 挂载的 `vm_service_account_email`（默认空）物理隔离，CI 任务无法获取控制面云凭据；配置与导入见 [DEPLOY.md](../DEPLOY.md)。


---

## 6. 测试与验证准则（C13）

**只写单元测试与模块功能测试，不写端到端测试**，测试必须在关键逻辑被改坏时失败（提交前做变异验证）：

* **核心逻辑**：纯函数状态机 `Transition(state, event)` 表驱动覆盖全部组合；
* **存储与事务**：真实 Postgres（`internal/pgtest`，经 `KILN_TEST_DATABASE_URL` 或本机 `initdb`，**跳过不算通过**）；
* **进程内替身**：`internal/fakegithub`、`internal/cloud/fakecloud`、`internal/oci/ocitest`、`internal/fakeupload`、`internal/fakenpm`；
* **前端组件**：`web/` 用 vitest + Testing Library 组件测试；
* **边界与覆盖检查**：`internal/archtest`（依赖方向、表归属、协议隔离、单文件千行上限，以及 `admin_coverage_manifest.json` 驱动的 Dashboard / AdminService / CLI 双向覆盖门禁 `make lint-coverage`）。
