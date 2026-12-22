# Agent Note: Runner 本机按机器与工具配置 runtime 下载源，不内置公共镜像列表也不放进仓库配置

Status: implemented

## Problem

CI Runner 在执行 job 步骤之前，按仓库锁定的 `.kiln/runtimes.lock` 下载 Go、Node.js、pnpm、Bun 发行包。若下载地址固定为四个上游官方域名（`go.dev`、`nodejs.org`、`registry.npmjs.org`、`github.com`），当某台构建机到特定官方源链路极慢或不可达时（例如 `darwin/arm64` 构建机回收本地 runtime 后从 `nodejs.org/dist` 下载 53 MB 的 Node.js 连续超时，任务以 `infra.runtime` 失败，而同一台机器从 `npmmirror` 下载同一 SHA-256 的发行包仅需 5 秒），Runner 进程的 `HTTPS_PROXY` 只能转发连接，无法将请求切换到同摘要的下载镜像或企业缓存代理；作业步骤中的 `GOPROXY`、npm registry 又只作用于步骤内的依赖安装，覆盖不到步骤前的 runtime 准备。

`docs/decisions.md` 的 `C6` 要求网络连通性由部署方负责，同时需界定部署方自备端点与 Kiln 职责之间的边界。

## Decision

经用户确认，同步澄清已确认决定 `C6`（`confirmed_decision: C6`）：网络连通性与代理、镜像源端点由部署方负责提供，Kiln 不内置第三方公共镜像列表、不运营下载中转、不自动探测选路，只按部署方在 Runner 本机配置的端点取包，并始终以仓库 `.kiln/runtimes.lock` 锁定的 SHA-256 校验。

具体设计：

- **配置归属 Runner 本机**：在 `~/kiln/config.toml` 配置 `[runtime_sources]`（`default`、`go`、`node`、`pnpm`、`bun`、`fallback_to_official`），注册时可通过 `kiln-runner enroll` 的命令行参数或 `--interactive` 交互向导写入，已有机器直接改 `config.toml` 重启生效，自升级保持不变。下载源不进入 `.kiln/runtimes.lock`、不计入 `action_key`，不同网络环境的 Runner 运行同一份 workflow 和锁文件。
- **两级优先级与单项切回官方源**：工具单项配置优先于机器级 `default`；当 `default` 设为通用下载代理前缀（拼为 `<default>/<官方源基地址>`）时，单项设为 `official` 可单独切回官方源。
- **冷安装全链路覆盖与凭据隔离**：生效源覆盖 Go 版本索引与归档（安装失败时失效该源的内存索引缓存以便重试拉取新索引）、Node `SHASUMS256.txt` 与归档、pnpm 包及平台原生包 `@pnpm/exe.<os>-<arch>` 元数据与 tarball（透明反代未改写 `dist.tarball` 的官方前缀时自动改写到生效源）、Bun `SHASUMS256.txt` 与归档。URL 中的凭据仅对同源请求发送 Basic 认证，跨主机重定向自动剥离，并在日志、报错和 `kiln-runner doctor` 中全程脱敏。
- **强校验与显式回退边界**：清单摘要与下载字节流均与锁文件 SHA-256 比对；本地已有同摘要完整安装时直接复用。`fallback_to_official` 默认 `false`；显式设为 `true` 时仅在元数据或下载请求失败且未取消时回退官方源一次，SHA-256 校验不匹配绝不回退。

## Alternatives considered

- **在仓库 `.kiln/`（workflow 或 `runtimes.toml`）中配置下载镜像。** 落选：下载源取决于构建机所在的网络环境而非代码仓库；写进仓库会迫使所有构建机使用同一镜像，或者为换源而改动代码提交。
- **在 Kiln 中内置公共镜像站预设别名并自动测速切换。** 落选：违反 `C6` 边界；第三方镜像站的可用性、同步延迟与信任决策由部署者自己把控，Kiln 只接受部署者显式给出的 URL。
- **默认在镜像失败（含校验失败）时自动回退官方源。** 落选：官方源不通的内网或慢速机器会在镜像报错后再卡在官方源长超时，掩盖镜像故障；而 SHA-256 校验失败时回退会掩盖镜像内容损坏或篡改。因此默认不回退，仅在开启 `fallback_to_official` 且属于上游获取失败时回退。
- **只替换归档下载 URL，索引和 `SHASUMS256.txt` 仍访问官方源。** 落选：官方域名不可达时冷安装仍会在元数据或清单阶段失败，无法独立完成安装。

## Consequences

- 不同机器可按各自网络独立配置官方源、镜像或缓存代理，已有相同 SHA-256 的本地安装跨源直接复用。
- Go 镜像源需要同时提供 `/?mode=json&include=all` 索引接口与归档文件（如 `golang.google.cn/dl` 或反向代理缓存）。
- 任务日志和错误上报包含脱敏后的下载源与具体失败环节，可区分镜像故障、官方源回退与完整性校验失败。
