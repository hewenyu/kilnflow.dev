# Agent Note: 统一 admin.Service、全覆盖 CLI（全局 JSON 与 CI 门禁）及自托管 OIDC WIF 导入 GCP，不走 Dashboard 分叉或 SA 私钥依赖

Status: proposed

## Problem

管理面与 GCP 接入存在两类缺口（#62、#63）：

1. **管理逻辑分叉**：弹性算力管理写在 `web/settings_autoscaling.go`，绕过 `admin.Service` 与 `admin.proto`；Docker 连接校验、Job 详情/产物/发布、Runner 详情与 `ephemeral`/`spot`、`runs` 筛选、`dispatch` 列表、运维/成员/审计日志均缺 CLI；`cmd/kiln` 缺统一 `--json` 与 CI 覆盖检查。
2. **GCP 依赖私钥且缺无交互导入**：`internal/cloud/gcp/auth.go` 仅支持 `service_account` 私钥 JSON，组织禁密即阻塞；`TestConnection` 只测 `projects.get`；`kiln-server` 部署在公网 VPS（C1），无云元数据身份，缺面向 AI 的无密钥、可续期、幂等 `gcloud` 导入链路。

## Proposal

分 4 批渐进交付（每批更新 `docs/`，全部合入后移入 `implemented/`）：

1. **单源 `admin.Service` 与全量 CLI（#62）**：将弹性算力、Docker 连接状态与推送校验、Job 详情/CAS 预签名产物下载/发布目标、Runner 详情（含 `ephemeral`/`spot`）、`runs` 过滤、`dispatch` workflow 及运维/成员/审计查询统一下沉至 `internal/server/admin.Service`，经 `AdminService` 暴露，`web/` 只做薄适配。弹性算力归入 `kiln cloud`（`status`/`enable`/`disable`/`provider`/`template`/`instance`/`usage`），补齐其余缺口与 `--help`。凭据支持 stdin，禁入参数、日志与输出，兼容旧版调用。
2. **全局 `--json` 与双向 CI 覆盖门禁（#62）**：为 `cmd/kiln` 建立统一 `--json` 输出与结构化错误（错误码、候选项、`next_steps`、重试提示、非零退出码）。维护单一操作清单（用户操作 → RPC → CLI 或显式 `cli_exempt` 理由），纳入 CI 与 `internal/archtest`：`Dashboard.Register` 业务路由必须入清单；清单 RPC 均被 `cmd/kiln` 调用，CLI 命令可达且在帮助可见。
3. **公网 VPS 自托管 OIDC WIF 与分项探针（#63）**：`kiln-server` 按需生成 RSA 密钥，私钥以 `KILN_MASTER_KEY` 经 `secretbox` 存入共用表 `oidc_signing_keys`（零新 VPS 环境变量），在 `<KILN_PUBLIC_URL>/oidc` 暴露只读 `/.well-known/openid-configuration` 与 `/jwks.json`，并支持导出静态 JWK 供 GCP `--jwk-json-path` 离线验签。`internal/cloud/gcp` 以纯标准库扩展 `TokenSource`：保留 `service_account_key`，新增 `wif_oidc`——签发短命 RS256 JWT（`iss` 为 `/oidc`，`aud` 为 WIF Provider 路径，`sub` 用确定性 `kiln:cloud:gcp:<provider_name>` 避免先配 IAM 未知自增 ID）→ GCP STS 换联邦令牌 → `iamcredentials` `generateAccessToken` 模拟控制面专用 SA。严格隔离控制面 SA 与临时 VM 身份 `ProviderConfig.ServiceAccountEmail`（默认空，绝不自动绑定管理 SA）；放宽 `autoscale.Store` 无密钥写入。升级 `TestConnection` 为只读分项诊断（认证身份、`projects.get`、`ListInstances`、网络/子网、可选 `testIamPermissions`），拆分 `verified`/`unverified`；更新支持先探后写，失败保旧。
4. **本机 `gcloud` 无交互导入（#63）**：新增 `kiln cloud gcp import --from-gcloud`（支持 `--dry-run --json` 与显式参数）。只读发现本机 `gcloud` 项目编号、区域/子网、自定义 SA（排除默认 Compute SA）、已启用 API 与 WIF 绑定，并与 Server OIDC 元信息及远端账号算 diff。缺 WIF 或区域/子网/SA 冲突时返回错误码、候选项与精确 `next_steps`；不扩 IAM、不改组织策略、不建 SA 密钥、不上传本机凭据或短期令牌；按名幂等更新，无差异返回 `unchanged`，不启用全局扩容或建 VM。

## Alternatives considered

- **仅查 `admin.proto` RPC 覆盖**：落选；漏检直接写在 `web/` 绕过 `AdminService` 的操作。
- **依赖云元数据或外部 IdP**：落选；与公网 VPS（C1）不符，抬高部署成本。
- **引入官方 GCP Go SDK**：落选；引入重依赖，违背零 SDK 与 `internal/cloud` 边界。
- **自动创建 SA 密钥或上传 `gcloud`/ADC 凭据**：落选；违背密钥禁令、重试留孤儿密钥且有泄露与无法续期风险。
- **复用 `ProviderConfig.ServiceAccountEmail` 存控制面 SA**：落选；易将管理 SA 误挂至不可信 CI VM。

## Acceptance criteria

- 核对「用户操作 → Admin API → CLI」清单并补齐弹性算力、Docker 及全部缺口；CLI 与 Dashboard 双向读回一致，凭据脱敏。
- CI 覆盖门禁生效并负向验证：缺映射的 Dashboard 管理路由或 RPC 必失败，补齐后通过。
- 进程内替身（`fakecloud`、模拟 STS/IAM/Compute 与模拟 `gcloud`）覆盖导入、编辑保旧凭据、轮换、区域冲突、权限不足、禁密、断本机+过期+重启 Server 自动续期、`unchanged` 幂等及更新失败保旧。
- `--dry-run --json` 与执行均无终端依赖，返回稳定结构与退出码；更新文档与 AI 样例。

## Risks

- **WAF/反代拦 OIDC 回源**：以导出静态 JWK + `--jwk-json-path` 离线验签兜底。
- **密钥轮换遇 GCP JWKS 缓存**：JWKS 保留 `active` 与 `retiring` 双公钥重叠窗口。
- **非 HTTPS 公网地址**：生产强校验 `https://`，仅测试注入自定义 STS 地址时放行 `http://`。
- **`cli_exempt` 滥用**：仅限 OAuth 回调与纯表单壳页，须写理由并经评审把关。
