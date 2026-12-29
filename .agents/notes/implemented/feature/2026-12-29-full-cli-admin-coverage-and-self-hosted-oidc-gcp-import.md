# Agent Note: 统一 admin.Service、全覆盖 CLI（全局 JSON 与 CI 门禁）及自托管 OIDC WIF 导入 GCP，不走 Dashboard 分叉或 SA 私钥依赖

Status: implemented

## Problem

管理面与 GCP 接入曾存在两类缺口：

1. **管理逻辑分叉**：弹性算力管理写在 `web/settings_autoscaling.go`，绕过 `admin.Service` 与 `admin.proto`；Docker 连接校验、Job 详情/产物/发布、Runner 详情与弹性字段、`runs` 筛选、`dispatch` 列表及运维/成员/审计查询均缺 CLI；`cmd/kiln` 缺统一 `--json` 与覆盖门禁。
2. **GCP 依赖私钥且缺无交互导入**：`internal/cloud/gcp` 仅支持 `service_account` 私钥 JSON，组织禁密即阻塞；`TestConnection` 只测 `projects.get`；`kiln-server` 部署在公网 VPS（C1），无云元数据身份，缺面向 AI 的无密钥、可续期、幂等 `gcloud` 导入链路。

## Decision

已按四部分统一落地：

1. **单源 `admin.Service` 与全量 CLI**：弹性算力、Docker 连接状态与推送校验、Job 详情/CAS 预签名下载/发布结果、Runner 详情（含 `ephemeral`/`spot`）、`runs` 过滤、`dispatch list` 与运维/成员/审计查询均收口至 `internal/server/admin.Service`，经 `AdminService` 暴露，`web/` 仅做薄适配。弹性算力由 `kiln cloud`（`status`/`enable`/`disable`/`provider`/`oidc`/`gcp`/`template`/`instance`/`usage`）管理；凭据仅经 stdin 或文件读取，禁入参数、日志与输出。
2. **全局 `--json` 与双向 CI 覆盖门禁**：`cmd/kiln` 全局支持 `--json`（稳定 JSON、结构化错误码/候选项/`next_steps`/重试提示与语义退出码 0/1/2/130）。单一清单 `internal/archtest/admin_coverage_manifest.json` 纳入 `make lint-coverage` 与 CI：`Dashboard.Register` 业务路由（含多态 `{op}` 变体）及 `Server.Handler()` 顶层路由/注册器白名单双向核验；清单 RPC 均被 `cmd/kiln` 调用，CLI 路径可达且在 `--help` 可见。
3. **公网 VPS 自托管 OIDC WIF 与先探后写**：`internal/server/oidc` 按需生成 RSA 密钥，私钥以 `KILN_MASTER_KEY` 经 `secretbox` 存入 `oidc_signing_keys`（零新环境变量），在 `<KILN_PUBLIC_URL>/oidc` 暴露只读发现文档与 `/jwks.json`，支持 `kiln cloud oidc jwks` 导出静态公钥供 `--jwk-json-path` 离线验签，以及双公钥 `active`/`retiring` 重叠轮换。`internal/cloud/gcp` 以纯标准库支持 `service_account_key` 与 `wif_oidc`（短命 RS256 JWT，`sub` 默认 `kiln:cloud:gcp:<provider_name>` → STS 联邦令牌 → `iamcredentials` 模拟控制面专用 SA），严格隔离控制面 SA 与临时 VM `service_account_email`（默认空）。`DiagnoseConnection` 分项验证身份、`projects.get`、`ListInstances`、网络/子网与可选 `testIamPermissions`，拆分 `verified`/`unverified`；创建与更新支持 `validate_connection` 先探后写，失败保旧。
4. **本机 `gcloud` 无交互导入**：`kiln cloud gcp import --from-gcloud`（支持 `--dry-run --json`、`--configuration` 及显式覆盖参数）以只读 JSON 查询发现项目编号、区域/VPC/子网、自定义 SA（自动排除默认 Compute/App Engine 与 Google 托管 SA）、已启用 API、WIF Provider 及 IAM 绑定。区域与专用子网冲突、多项目/多子网/多 SA 或缺少 WIF/HTTPS/权限时返回精确错误码、`candidates` 与可执行 `next_steps`，避免回退 `default` 网络或误报接入完成；`--dry-run` 严格只读且不初始化 OIDC 密钥；正式执行按名幂等创建/更新，无差异返回 `unchanged` 并做远端验证，绝不上传个人 `gcloud`/ADC 凭据、不改 IAM 或组织策略、不开启全局扩容、不创建 VM。

## Alternatives considered

- **仅查 `admin.proto` RPC 覆盖**：落选；漏检直接写在 `web/` 绕过 `AdminService` 的管理操作。
- **依赖云元数据或外部 IdP**：落选；与公网 VPS（C1）不符，抬高部署成本。
- **引入官方 GCP Go SDK**：落选；引入重依赖，违背零 SDK 与 `internal/cloud` 边界。
- **自动创建 SA 密钥或上传 `gcloud`/ADC 凭据**：落选；违背组织禁密、重试留孤儿密钥且有泄露与无法续期风险。
- **复用 `ProviderConfig.ServiceAccountEmail` 存控制面 SA**：落选；易将管理 SA 误挂至不可信临时 CI VM。

## Consequences

- **单源一致与防漂移**：Dashboard 与 CLI 共用 `admin.Service` 校验、加密存储与审计；新增管理路由或 RPC 遗漏清单/CLI/帮助时 `make lint-coverage` 直接拦截；`cli_exempt_routes` 仅限静态资源、浏览器认证、纯表单壳页与一次性令牌页。
- **组织禁密与无本机续期**：无密钥 WIF 导入后，断开本机、访问令牌过期并重启 Server 仍可凭借数据库内加密 OIDC 私钥自动续期完成云端查询；同时保留 `service_account_key` 兼容路径。
- **运维边界与兜底**：公网地址非 `https://` 时阻塞 WIF 接入（测试仅在注入自定义 STS 地址时放行）；WAF/反代拦截回源 JWKS 时以 `kiln cloud oidc jwks` + `--jwk-json-path` 离线验签兜底；OIDC 密钥轮换通过 `active`+`retiring` 重叠窗口平滑过渡 GCP JWKS 缓存。
- **测试覆盖**：以真实 Postgres、进程内替身（`fakecloud`、模拟 STS/IAM/Compute 与模拟 `gcloud`）完整覆盖导入、冲突、缺前置、禁密续期、幂等、更新失败保旧与全链路脱敏。
