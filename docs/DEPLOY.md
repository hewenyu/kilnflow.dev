# Kiln 部署与使用

首次部署可按[在线部署步骤](https://kilnflow.dev/#quickstart)创建 GitHub App、启动 Server、注册 Runner 并接入第一个仓库。

一台机器跑 kiln-server 和 Postgres，Runner 可以多台（也可同机）。GitHub 要能访问 Server 的 `/webhook`，Runner 要能访问 Server，网络自己打通（Cloudflare Tunnel、Tailscale Funnel 等）。

## 1. 获取程序

从 [GitHub Releases](https://github.com/hewenyu/kilnflow.dev/releases/latest) 下载二进制文件，文件名不带版本号，Windows 文件带 `.exe` 后缀。

| 程序 | Release 下载平台 | 其他安装方式 |
|---|---|---|
| `kiln-server` | `darwin-arm64`、`linux-arm64`、`linux-amd64` | [Docker Hub](https://hub.docker.com/r/hewenyulucky/kilnflow) 镜像 `hewenyulucky/kilnflow`（`linux/arm64`、`linux/amd64`） |
| `kiln-runner` | `darwin-arm64`、`linux-arm64`、`linux-amd64`、`windows-amd64` | npm 包 `@yuebanlaosiji/kilnflow-runner-<os>-<arch>` |
| `kiln`（CLI） | `darwin-arm64`、`linux-arm64`、`linux-amd64`、`windows-amd64` | 从源码构建 |

```bash
# Release：<程序名>-<os>-<arch>（Windows 带 .exe），校验和在 SHA256SUMS
curl -fL -o kiln-runner https://github.com/hewenyu/kilnflow.dev/releases/latest/download/kiln-runner-darwin-arm64
chmod +x kiln-runner && sudo mv kiln-runner /usr/local/bin/
# Windows PowerShell（注意用 curl.exe 而非 PowerShell 别名 curl）：
# curl.exe -fL -o kiln-runner.exe https://github.com/hewenyu/kilnflow.dev/releases/latest/download/kiln-runner-windows-amd64.exe
# npm：包中只有这一个程序，在 package/ 下（Windows 为 package/kiln-runner.exe）
npm pack @yuebanlaosiji/kilnflow-runner-linux-amd64
tar -xzf yuebanlaosiji-kilnflow-runner-linux-amd64-*.tgz package/kiln-runner
```

从源码构建（Go 1.27、Node.js 24+、pnpm），在仓库根目录：

```bash
make dist  # 先构建前端，再输出 dist/release/<程序名>-<os>-<arch> 和 SHA256SUMS
make web build  # 只构建本机，输出 dist/local/；不先 make web 时 Dashboard 只显示提示页
```

## 2. Postgres

Postgres 14+，Server 启动时自动迁移。Mac 上：

```bash
brew install postgresql@16
brew services start postgresql@16
createdb kiln
# 连接串：postgres://$(whoami)@127.0.0.1:5432/kiln?sslmode=disable
```

也可以用 `deploy/compose.yml`（#4.2）。

## 3. 创建 GitHub App

Settings → Developer settings → GitHub Apps → New GitHub App：

| 项 | 填写 |
|---|---|
| GitHub App name | 随意，如 `kiln-myname` |
| Homepage URL | Server 地址，如 `https://kiln.example.com` |
| Callback URL | `https://kiln.example.com/auth/github/callback`（用 GitHub 登录 Dashboard 时才要） |
| Webhook | 勾选 Active；URL `https://kiln.example.com/webhook`；secret 用 `openssl rand -hex 20` 生成，即 `KILN_GITHUB_WEBHOOK_SECRET` |
| Subscribe to events | **Push**、**Pull request**、**Check run**、**Check suite**、**Repository** |
| Where can this GitHub App be installed? | **Only on this account** |

| Repository permissions | 用途 |
|---|---|
| **Contents: Read and write** | 读代码、发 Release、合并 PR、自动打 tag |
| **Checks: Read and write** | Check Run |
| **Issues: Read and write** | 合并后关闭 `Closes #N` 关联的 issue 并留言 |
| **Metadata: Read-only** | 必选 |
| **Pull requests: Read and write** | 读 PR、更新分支、加去 label、评论 |

创建后记下 **App ID**（`KILN_GITHUB_APP_ID`）；**Generate a private key**，`.pem` 即 `KILN_GITHUB_PRIVATE_KEY_FILE`；**Install App** 装到你的账号并选择仓库（跨仓库发布的目标仓库也要选）；用 GitHub 登录 Dashboard 时生成 Client secret、记下 Client ID。已有的 App 加权限后，要在 Settings → Applications → Installed GitHub Apps 中批准才生效。

## 4. 启动 kiln-server

### 4.1 配置

```bash
mkdir -p ~/kiln-server/data && cd ~/kiln-server
cp /path/to/repo/deploy/server.env.example server.env && chmod 600 server.env
cp ~/Downloads/<app>.private-key.pem github-app.pem && chmod 600 github-app.pem
openssl rand -hex 24  # → KILN_ADMIN_TOKEN
openssl rand -hex 32  # → KILN_MASTER_KEY（加密 secrets、npm token、云账号凭据与 OIDC 签名私钥；不支持在线无停机轮换，务必妥善备份）
```

`server.env` 必填 `KILN_DATABASE_URL`、`KILN_ADMIN_TOKEN`（至少 16 个字符）、`KILN_MASTER_KEY`（后两项可改用 `KILN_ADMIN_TOKEN_FILE`、`KILN_MASTER_KEY_FILE`）；`KILN_MASTER_KEY` 加密范围涵盖 secrets、npm token、云账号凭据与 OIDC 签名私钥，**不支持在线无停机轮换**，丢失后已加密数据无法解密，务必妥善备份；接 GitHub 还要 `KILN_GITHUB_APP_ID`、`KILN_GITHUB_PRIVATE_KEY_FILE`、`KILN_GITHUB_WEBHOOK_SECRET`、`KILN_ALLOWED_ACCOUNTS`（你的 GitHub 登录名，其他账号的安装会被自动卸载）。全部变量见 `kiln-server --help` 和 `deploy/server.env.example`，常用的：

| 变量 | 说明 |
|---|---|
| `KILN_PUBLIC_URL` | 外部地址 `https://主机[:端口]`（webhook、Runner 注册命令、OAuth 回调用） |
| `KILN_LISTEN`、`KILN_DATA_DIR` | 默认 `:8080`、`./kiln-data`（CAS 和日志） |
| `KILN_GITHUB_CLIENT_ID`、`KILN_GITHUB_CLIENT_SECRET` | Dashboard 的 GitHub 登录，两项同时设置 |
| `KILN_ADMINS`、`KILN_USERS` | 能用 GitHub 登录的管理员、成员（成员只能查看、手动触发、取消和重跑） |
| `KILN_TRUSTED_PROXIES` | 可信反向代理 IP/CIDR（逗号分隔，如 `127.0.0.1/32,::1/128`），默认空忽略 `X-Forwarded-For` |
| `KILN_LEASE_TTL` | CI Runner 租约时长（默认 `60s`） |

环境中已有的变量优先于 `--env-file`。

```bash
./kiln-server --env-file server.env  # 前台试运行
```

看到 `GitHub App slug=…` 和 `kiln-server 已启动` 即可。打开 `KILN_PUBLIC_URL` 用 admin token 登录（开了 GitHub 登录时在"管理员备用入口"）。

**管理员绑定 GitHub 账号**（PLAN #16.5）：**设置 → 登录与身份** →"绑定 GitHub 账号"，该账号即管理员；确认能用 GitHub 登录后，同一页"关闭 admin token 登录"（CLI 不受影响）。`kiln admin token-login on` 恢复；`kiln admin unbind` 解绑（同时恢复）。

### 4.2 作为服务运行

| 方式 | 做法 | 日志 |
|---|---|---|
| macOS | `deploy/macos/dev.kiln.server.plist` 中的 `YOU` 换成用户名，放到 `~/Library/LaunchAgents/`，`launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/dev.kiln.server.plist` | `~/kiln-server/logs/kiln-server-<日期>.log`，保留 7 天；`kiln-server.out.log` 只有启动失败和崩溃 |
| Linux | `deploy/linux/kiln-server.service`（读 `/etc/kiln/server.env`，用户 `kiln`） | journald；要只保留 7 天，设 `KILN_LOG_DIR=/var/log/kiln`（`kiln` 可写）或调 `MaxRetentionSec` |
| docker compose | 在 `deploy/` 下放 `server.env`、`github-app.pem`，`docker compose up -d`（镜像 `hewenyulucky/kilnflow:latest`，没有镜像时加 `--build`） | `docker compose logs server`，每个容器最多 5 个 20MB 文件 |

Server 只监听 HTTP，HTTPS 交给反向代理或隧道；经反向代理暴露时设置 `KILN_TRUSTED_PROXIES=127.0.0.1/32,::1/128`（或反代网段 CIDR），使登录限流与审计日志按真实客户端 IP 生效。升级即换程序或镜像后重启。

### 4.3 CLI

```bash
kiln login --server https://kiln.example.com  # 粘贴 admin token
kiln status                                   # 总览：24h 运行统计、Runner 概况与初始设置待办
kiln ops                                      # Server 版本、公网地址、OAuth、主密钥与 Outbox 状态
kiln repo list [--q Q] [--active]
kiln scope list                               # 一览账号、仓库与 environment 作用域
kiln admin [status|members|activity]          # 管理员绑定、成员与审计日志
kiln help
```

所有管理命令均支持全局 `--json` 输出稳定 JSON 与结构化错误。环境变量 `KILN_SERVER`、`KILN_ADMIN_TOKEN` 覆盖保存的配置。退出码：0 成功，1 运行错误，2 用法错误，130 被中断。

### 4.4 仓库、补对账与保留

Server 不主动请求 GitHub：仓库有事件后才出现在"设置 → 仓库"，要提前配置就点"刷新仓库"（`kiln repo sync`）。漏掉的 webhook（投递失败、停机、一次推送超过 3 个 tag）点"补对账"或 `kiln repo reconcile owner/name`（第一次只记基线）。周期对账默认关闭，两项都设才开启：

```bash
KILN_RECONCILE_INTERVAL=15m  # 至少 1m
KILN_RECONCILE_REPOS=owner/repo  # owner/name 逗号分隔；* 表示全部
```

**保留**（PLAN #10.3）：日志、产物在 run 结束 12 小时后删除（之后要看日志只能重跑），缓存条目在创建或最后命中 12 小时后删除，闲置弹性缓存数据盘在最后使用 12 小时后自动销毁；每小时清理，记在"设置 → 活动"的 `retention.collect`。`KILN_RETENTION=12h`（也可写 `1d`、`7d`，至少 `1h`）。

## 5. Runner

### 5.1 注册 CI Runner

生成一次性注册令牌（或 Dashboard 的"注册新的 Runner"）：

```bash
kiln runner token  # 可选 --pool P、--ttl 分钟
```

在构建机上以能执行 `docker info` 的普通用户运行（不要复制 admin token 或 App 私钥）：

```bash
kiln-runner enroll --server https://kiln.example.com --token kiln-enroll-… --name mini-01  # 不写 --name 时用主机名
# 可选：注册时指定本机 runtime 下载源（持久化到 config.toml 的 [runtime_sources]），或加 --interactive 交互配置
# kiln-runner enroll --server https://kiln.example.com --token kiln-enroll-… --name mini-01 \
#   --node-source https://npmmirror.com/mirrors/node --pnpm-source https://registry.npmmirror.com \
#   --cmake-source https://mirror.example.com/cmake --ninja-source https://mirror.example.com/ninja --sccache-source https://mirror.example.com/sccache
kiln-runner doctor
kiln-runner service install  # 复制为启动器和当前版本，安装并启动开机自启的服务
```

| | macOS | Linux | Windows |
|---|---|---|---|
| 服务 | LaunchAgent `dev.kiln.runner`（`~/Library/LaunchAgents/dev.kiln.runner.plist`） | systemd 用户服务 `kiln-runner`（`~/.config/systemd/user/kiln-runner.service`） | Windows 服务 `kiln-runner`（管理员 PowerShell 执行 `kiln-runner service install`） |
| 入口 | `~/kiln/bin/launcher/kiln-runner launch` | 同左 | `%USERPROFILE%\kiln\bin\launcher\kiln-runner.exe launch` |
| 重启 | `launchctl kickstart -k gui/$(id -u)/dev.kiln.runner` | `systemctl --user restart kiln-runner` | `Restart-Service kiln-runner` |
| 日志 | `~/kiln/logs/runner-<日期>.log`，保留 7 天；`runner.out.log` 只有启动失败和崩溃 | 同左；启动失败和崩溃在 `journalctl --user -u kiln-runner` | `%USERPROFILE%\kiln\logs\runner-<日期>.log`，保留 7 天；`runner.out.log` 只有启动失败和崩溃 |

Linux 还要执行一次 `sudo loginctl enable-linger "$USER"`（无人登录时继续运行）；Windows 用普通账号完成 `enroll` 与 `doctor`，安装或卸载服务时改用管理员 PowerShell（检查连通性时用 `curl.exe -fsS`）；Windows 服务当前未单独指定服务账号，由 SCM 默认以 `LocalSystem` 运行（依赖仅构建自有可信仓库的前提，见 C2）。服务的 `PATH` 取自执行 `service install` 的环境。其他命令：`run`（前台）、`service uninstall`、`version`。

**什么时候会被自动拉起**：服务（launchd `KeepAlive` 的 `SuccessfulExit=false`、systemd `Restart=on-failure`、Windows SCM 失败 5 秒自动重启）只在 Runner 以非 0 退出或被信号杀死时重启。Runner 收到停止信号（`kill <pid>`、`systemctl --user stop`、`Stop-Service kiln-runner`、Ctrl-C）时等正在执行的任务结束后以 0 退出，**不会**被拉起；被吊销后以 0 退出，同样不会被反复拉起；出错退出（例如连不上 Server、试用的新版本没有通过确认）、崩溃、`kill -9` 后会被拉起（systemd 与 Windows SCM 等 5 秒；launchd 按它的节流，两次启动至少间隔 10 秒）。手工停止后用上表的“重启”命令再启动。服务定义只在 `service install` 时写入，旧版本装的服务文件不会自动更新：升级到新版本后重新执行一次 `kiln-runner service install` 即可（会重启服务，旧进程等正在执行的任务结束后退出）。数据目录的路径中有 `%`、`$`、空格等字符时服务定义照样正确；systemd 不接受可执行文件的路径中有引号、反斜杠、控制字符，Linux 上这时 `service install` 报错且不改动任何东西，换一个数据目录（`KILN_RUNNER_DIR`）再安装。

**oci executor**：`docker info` 可用即启用（数据目录要共享给 docker 虚拟机，见 #9）。Apple Silicon 要 `linux/amd64` 时设 `oci_platforms`（需 Rosetta / QEMU）。

### 5.2 config.toml

数据目录 `~/kiln`（`KILN_RUNNER_DIR` 可改），配置在 `~/kiln/config.toml`，改后重启服务；本地缓存可经 `cache_dir` 或环境变量 `KILN_CACHE_DIR` 指向独立数据盘（优先级：`config.toml` `cache_dir` > `KILN_CACHE_DIR` > 数据目录）：

```toml
server = "https://kiln.example.com"
name = "mini-01"
reserve_cpu = 2  # 给宿主机预留，默认 2 核、"4Gi"；小机器写 0 和 "0"
reserve_memory = "4Gi"
# cache_dir = "/var/lib/kiln-cache/kiln"  # 本地缓存目录（默认回退 $KILN_CACHE_DIR 或数据目录）；仅由环境变量指定时不写回 config.toml
# extra_path = ["/opt/homebrew/bin"]  # 加到 host job 的 PATH（默认只有 runtime 和 /usr/bin:/bin:/usr/sbin:/sbin）；不计入缓存 key
# oci_platforms = ["linux/arm64", "linux/amd64"]
# buildkit = true  # 接受 buildkit: true 的 job
# toolcache_max_size = "10Gi"  # 单个 toolcache 目录上限，超过后整个删除
# runtime_max_size = "5Gi"  # 装好的 runtime（rt/）总量上限，超过后从最久没用的删起
# cache_max_size = "50Gi"  # 本地缓存总量上限，默认不限；超过时先删缓存，最后才删 runtime
# disk_high_watermark = 80  # 超过时回收到 disk_low_watermark（默认 65）以下（按 cache_dir 所在卷计算）；100 关闭

# [runtime_sources]  # 本机准备 runtime 的下载源（未配置时走官方源；不影响 .kiln/runtimes.lock，重启和升级后保持生效）
# default = "official"  # official，或通用下载代理前缀 URL（如 "https://dl-proxy.corp.example.com"）
# node = "https://npmmirror.com/mirrors/node"  # 单项优先于 default；写 "official" 可在设了 default 代理时单项切回官方源
# pnpm = "https://registry.npmmirror.com"      # 覆盖 pnpm 及平台原生包 @pnpm/exe.*
# go = "official"                              # 官方 https://go.dev/dl（镜像须提供 /?mode=json&include=all 与归档）
# bun = "https://npmmirror.com/mirrors/bun"    # 官方 https://github.com/oven-sh/bun/releases/download
# cmake = "official"                           # 官方 https://github.com/Kitware/CMake/releases/download
# ninja = "official"                           # 官方 https://github.com/ninja-build/ninja/releases/download
# sccache = "official"                         # 官方 https://github.com/mozilla/sccache/releases/download
# fallback_to_official = false                 # 默认 false（不自动回退）；true 在镜像请求失败时回退官方源，SHA-256 校验不匹配绝不回退
```

已有机器修改 `~/kiln/config.toml` 的 `[runtime_sources]` 后重启服务（`kiln-runner doctor` 核对脱敏后的生效配置）；本地已有相同 SHA-256 的安装直接复用，不重新下载。源 URL 带认证（`https://用户:密码@…`）时 `config.toml` 权限设 `600`，日志自动脱敏且跨主机重定向不携带凭据。

其他字段：`docker`（命令路径；`"-"` 关闭 oci executor）、`cleanup_image`（清理 root 写入文件的镜像，要能 pull）、`keep_workspaces = true`（调试用）、`upgrade = false`（本机关闭自升级）。独立设置 `cache_dir` / `KILN_CACHE_DIR` 时，身份与运行态（`config.toml`、`runner.json`、`keys/`、`drain`、`logs/`、`bin/`、`work/`）留在数据目录，全部缓存（`rt/`、`toolcache/`、`git/`、`cas/`、`buildkit/`、`images.json`、`gc.json`）落入缓存目录，水位按缓存目录所在卷计算，`kiln-runner doctor` 会一并核对缓存目录与空间。

每台 Runner 同一时刻仅执行 1 个 job（见 C24），常驻机与弹性机统一向当前 job 释放整机可分配资源（oci 放开 `--cpus` 至可分配核数，内存扣除宿主安全垫 `max(reserve_memory, min(1GiB, host_mem/8))` 与 `services` 预留）。job 的 `resources`（默认 1 CPU / 1GiB）仅作准入与选型请求，超出可分配量（规格减预留）时一直等待（PLAN #14.1），`kiln runner list` 看已分配 / 可分配。2 核 / 约 2GiB 的机器把 `reserve_cpu`、`reserve_memory` 设为 0；同机有其他服务时请通过 `reserve_cpu`、`reserve_memory` 留出宿主机安全余量。

**执行隔离边界**：`host` executor 以 Runner 同一操作系统用户执行 step，step 进程可访问数据目录中的 `keys/runner.ed25519`、`config.toml` 与 `work/` 目录。该模式依赖仅构建自有可信仓库的前提（见 C2），需要隔离时请改用 `oci` executor 或独立 VM。

### 5.3 清理与本地缓存

服务空闲时每小时按保留期、容量上限和磁盘水位清理（PLAN #8.3）：缓存、git 镜像、CAS、BuildKit 缓存卷（`kiln-bk-*`）、镜像和失败现场 12 小时；装好的 runtime（`rt/`）是工具，30 天没有用到才删，总量超过 `runtime_max_size` 时从最久没用的删起，为 `cache_max_size` 或磁盘水位回收时排在缓存之后（PLAN #12.8）。job 日志中 runtime 一行写明"已安装，直接使用"、"复用镜像预装版本（只读）"或"从 <源> 下载并安装，用时 …"。

| 要做的事 | 命令 |
|---|---|
| 本机清理 / 查看 | `kiln-runner gc [--json]`（服务运行中只按保留期清理；有对象删不掉时退出码 1）、`kiln-runner cache [--json]` |
| 远程查看 | `kiln runner cache NAME`，或 `/runners/cache/<名称>` |
| 远程清理 | `kiln runner cache purge NAME [--repo R] [--kind K] [--domain D] --dry-run` 预览，去掉 `--dry-run` 执行（Runner 没有 job 时执行） |

### 5.4 只能经代理上网的 Runner

step **不继承** Runner 进程的 `HTTP_PROXY` 等变量：Runner 能下载，step 中 `go mod download` 却报 `lookup proxy.golang.org …: network is unreachable`。各环节分别配置（PLAN #8.5）：

| 环节 | 配置 |
|---|---|
| Runner 自己（Server、git、runtime） | Linux `systemctl --user edit kiln-runner` 加 `Environment=HTTPS_PROXY=…`；macOS 在 `dev.kiln.runner.plist` 的 `EnvironmentVariables` 中加（`service install` 会覆盖） |
| host job 的 step | `[proxy.host]` |
| oci job 容器、BuildKit 拉 `FROM` | `[proxy.oci]` |
| docker 拉 job / service 镜像 | Docker daemon 的代理，Linux：`sudo systemctl edit docker` 加 `[Service]` 和 `Environment="HTTPS_PROXY=http://127.0.0.1:3128" "NO_PROXY=localhost,127.0.0.1"`，`sudo systemctl restart docker`，`docker pull busybox:1.37` 验证 |
| Dockerfile 的 `RUN` | buildctl 加 `--opt build-arg:HTTPS_PROXY=$HTTPS_PROXY` |

- CI Runner 拉取源码的 git 与宿主机的 Git 配置、模板和 netrc 隔离，不读 `~/.gitconfig` 中的代理或 CA；代理和 CA 只能经 Runner 进程的环境变量（`http_proxy` / `https_proxy` / `no_proxy`、`SSL_CERT_FILE` / `SSL_CERT_DIR` / `GIT_SSL_CAINFO` / `GIT_SSL_CAPATH`）配置，也就是上表第一行给 Runner 设置的那一份。

```toml
[proxy.host]
http_proxy = "http://127.0.0.1:3128"
https_proxy = "http://127.0.0.1:3128"
no_proxy = "localhost,127.0.0.1,.corp.example.com"

[proxy.oci]  # 必须是容器可达的地址，不接受本机地址（启动时报错）
http_proxy = "http://172.17.0.1:3128"
https_proxy = "http://172.17.0.1:3128"
no_proxy = "localhost,127.0.0.1"
```

- `[proxy.oci]` 用局域网代理，或让代理监听 docker 网桥网关（Linux 默认 `172.17.0.1`，见 `docker network inspect bridge`；有 `services` 的 job 网关不同，最好监听 `0.0.0.0` 并用防火墙只放行 docker 网段）。
- 只注入 `network: true` 的 job，`env` 可覆盖。带认证写 `http://用户名:密码@proxy.corp.example.com:8080`，`config.toml` 权限设 `600`。SOCKS 写 `socks5h://`，不要写 `socks5://`。
- 验证：`kiln-runner doctor --network`；容器内 `docker run --rm -e HTTPS_PROXY=http://172.17.0.1:3128 curlimages/curl -sSI https://proxy.golang.org`。

### 5.5 升级、暂停与删除

**升级 CI Runner**（PLAN #27）：Runner 每小时从 npm 查询自己包的最新正式版本，管理员在 Runner 详情页（`/runners/detail/<名称>`）按台升级，`/settings/runner-upgrade` 看全部版本、改 registry。CLI：

```bash
kiln runner upgrade  # registry、各 Runner 的版本、最新版本、升级状态和原因
kiln runner upgrade check [mini-01]  # 立即查询（不写名称表示全部）
kiln runner upgrade start mini-01 [0.1.45] # 写版本时必须仍是最新版本；start 可省略
kiln runner upgrade cancel mini-01  # 已开始切换时不能取消
kiln runner upgrade registry https://npm.example.com/  # npm 镜像（只有地址，不要 token）；default 恢复官方
```

Runner 等手上的 job 结束后切换，新版本连续 3 次启动都没连上 Server 时自动回到旧版本（`~/kiln/bin/versions/`）。只有经启动器运行的服务能切换，启动器本身只在 `service install` 时更新。

> [!IMPORTANT]
> **CI 先升级 Server，再升级 Runner**。按操作签发源码凭据（PLAN #8.4）之后的 Runner 只用 `FetchSecrets` / `IssueGitToken` / `RevokeGitToken`，不再调用旧的 `FetchCredentials`；遇到旧 Server 时每个 job 以 `infra.credentials` 失败，原因是"Server 版本过旧，不支持按操作签发的源码凭据，请先升级 Server"（不退化到旧方式）。Server 升级后再回滚到旧版本时，step 中受管的 git 访问同样以这个原因失败（写在 git 的输出中）。旧 Runner 在新 Server 下照常工作。

**暂停、吊销、删除**（Dashboard 也可）：`kiln runner drain NAME` / `undrain NAME` 暂停 / 恢复接单；`kiln runner revoke NAME` 吊销；`kiln runner delete NAME` 删除已吊销的（没有未结束的任务时；名称可重新注册）。构建机上 `kiln-runner drain` / `undrain` 本机停止 / 恢复领取（Dashboard 不显示）。

### 5.6 弹性云算力（GCP Spot，多云架构）

Kiln 支持按需拉起云端临时 Runner（多云抽象，当前云驱动为 `gcp`，基于 Compute Engine Spot / 按需 VM），用于补齐常驻构建机缺少的平台或规格（如 Windows + MSVC、大核构建），以及突发排队时的溢出扩容。临时 VM 只发起出站连接，执行结束后空闲自动销毁；Spot 临时 VM 不执行声明了 `effects: true` 的 job（非 Spot 按需临时模板允许）。

#### 三级开关与超时策略

在 Dashboard 的**设置 → 弹性算力**（`/settings/autoscaling`）或通过 `kiln cloud` CLI 配置三级开关，全部开启才触发扩容：

1. **L0 全局开关与策略**（`autoscaling.enabled` 默认关；`autoscaling.policy` 默认 `balanced`，支持 `frugal` 省钱 / `balanced` 均衡 / `fast` 极速三档，按档位缩放溢出宽限期并结合分层历史耗时、在途机、热盘与 Spot 抢占率评估复用与并行加速的增量成本；同优先级名额受限时先覆盖高需求/稀缺模板并设防饥饿护栏）。
2. **L1 云账号开关**（`enabled`）：控制单个云账号启停及账号级实例上限（`max_instances`）。
3. **L2 模板策略**（`scale_mode`）：
   - `off`：停用该模板；
   - `missing_only`：仅补常驻机硬缺口（无在线非暂停常驻机能在空载下满足平台、能力或单机 CPU/内存规格），零等待立即扩容；
   - `auto`：既补硬缺口（零等待），也在常规任务排队超过 `queue_grace_seconds`（默认 `60s`）时按装箱规划溢出扩容。

默认回收超时、网络层级与拆项成本：正常运行时由临时 Runner 按首次启动未接到任务空闲 **5 分钟**（`first_idle_timeout_seconds = 300`）、完成任务后空闲 **10 分钟**（`idle_timeout_seconds = 600`）或最大存活 **6 小时**（`max_lifetime_seconds = 21600`）主动调用 `Retire` 排空退役；同时控制器执行队列与下游 DAG 感知的主动快速空闲回收（`fast_idle_timeout_seconds`，默认 Linux **60 秒**、Windows **30 秒**，合法范围 `0` 或 `15..idle_timeout_seconds`，`0` 表示关闭）——当在线实例零在途任务且活跃 run 中无其可承接的 `pending`/`waiting` 常规 job 时，闲置超阈值即以 `queue_empty_idle` 主动排空并通知退出，存在下游待执行任务时继续保活。若 Runner 失联未上报，Server 兜底按首次空闲叠加离线宽限（至少 5 分钟）或常规空闲（至少 15 分钟）强制回收。GCP 模板公网出口默认使用 `network_tier = STANDARD`（可选 `PREMIUM`）。模板支持配置算力小时价（`hourly_cost_usd`）、OS 授权单价（`os_license_per_vcpu_hourly_usd`）、磁盘月单价（`disk_gb_monthly_usd`，用于系统盘与持久化缓存盘）、公网临时 IP 小时价（`ephemeral_ip_hourly_usd`）及单机最低计费时长（`min_billing_seconds`，默认 `60`）；月度用量与当月概览按算力 / 授权 / 磁盘 / IP 拆项核算并展示有效执行率（`exec_seconds / runtime_seconds`）。VM 启动超时默认 `12m`，一次性注册令牌有效期为 `max(启动超时+3m, 15m)`（默认 `15m`）。

#### 创建最小权限 GCP Service Account 与吊销轮换

1. 在目标 GCP 项目启用 Compute Engine API（`compute.googleapis.com`），创建专用 Service Account（如 `kiln-autoscale@<PROJECT_ID>.iam.gserviceaccount.com`）。
2. 授予最小权限：新建自定义角色，仅包含以下权限（或直接授予预定义角色 `roles/compute.instanceAdmin.v1`）：
   - `compute.projects.get`、`compute.networks.get`、`compute.subnetworks.get`（测试连接与网络/子网校验）
   - `compute.instances.create`、`compute.instances.get`、`compute.instances.delete`、`compute.instances.list`、`compute.instances.setMetadata`、`compute.instances.setLabels`、`compute.instances.setTags`、`compute.zoneOperations.get`
   - `compute.disks.create`、`compute.images.useReadOnly`、`compute.subnetworks.use`、`compute.subnetworks.useExternalIp`
   - **启用模板持久化缓存数据盘时额外所需权限**：
     * 项目级只读列举权限：`compute.disks.list`（追加到上述基础自定义角色，用于孤儿盘对账与反查；`kiln cloud provider test` 仅在该账号下存在已启用缓存盘的模板时，缺失 `compute.disks.list` 才报错，未启用缓存盘的账号仅标记 `unverified` 不阻断）。
     * 数据盘复挂、打标与销毁权限：`compute.disks.get`、`compute.disks.use`、`compute.disks.setLabels`、`compute.disks.delete`。**推荐通过 GCP 条件 IAM 绑定仅放行 `kiln-cache-` 前缀的磁盘**（与 Kiln 缓存盘命名 `kiln-cache-<slug>-<8hex>` 精准匹配，绝不影响项目内其他磁盘）：
       ```bash
       # 1. 基础角色补充只读 compute.disks.list
       gcloud iam roles update kilnAutoscale --project=<PROJECT_ID> \
         --add-permissions=compute.disks.list

       # 2. 创建缓存盘专用小角色并通过条件 IAM 限定资源类型与名称前缀
       gcloud iam roles create kilnCacheDiskManager --project=<PROJECT_ID> \
         --title="Kiln Cache Disk Manager" \
         --permissions=compute.disks.get,compute.disks.use,compute.disks.setLabels,compute.disks.delete

       gcloud projects add-iam-policy-binding <PROJECT_ID> \
         --member="serviceAccount:kiln-autoscale@<PROJECT_ID>.iam.gserviceaccount.com" \
         --role="projects/<PROJECT_ID>/roles/kilnCacheDiskManager" \
         --condition="title=kiln-cache-disks-only,expression=resource.type == 'compute.googleapis.com/Disk' && resource.name.extract('/disks/{name}').startsWith('kiln-cache-')"
       ```
   - Kiln 默认**不给 VM 绑定服务账号**（CI 任务无法拿到宿主机 GCP 凭据）；仅当云账号配置了 `vm_service_account_email` 时，才需对该目标 VM SA 额外授予 `roles/iam.serviceAccountUser`（含 `iam.serviceAccounts.actAs`）。`kiln cloud provider test` 另带只读 scope `cloud-platform.read-only` 尝试可选 `testIamPermissions` 探测（不含条件绑定的磁盘写权限，无权或未启用 CRM API 时仅标记为 `unverified`，不阻塞连通性通过）。
3. 为该 SA 生成 JSON 密钥，在 `/settings/autoscaling` 或通过 `kiln cloud provider create` 新增 GCP 云账号时填入 `project_id` 并通过标准输入（或 `--credentials-file`）传入密钥（Server 以 `KILN_MASTER_KEY` 信封加密保存，仅展示脱敏提示），执行测试连接通过后删除本地临时 JSON 文件。
4. **随时吊销与轮换**：在 GCP Console（IAM → Service Accounts → Keys）删除或禁用密钥可秒级切断云端调用；轮换密钥时先在 GCP 生成新 JSON 并执行 `kiln cloud provider rotate-credentials`（或在 `/settings/autoscaling` 更新），测试通过后再删除旧密钥；应急止损可执行 `kiln cloud disable` 或 `kiln cloud provider disable <NAME>`。

#### 使用 `kiln cloud` CLI 管理弹性算力

所有弹性算力操作与 Dashboard 共用 `AdminService` 鉴权、校验、加密存储与审计日志（Dashboard 云账号表单当前仅支持 `service_account_key`，自托管 OIDC + GCP WIF `wif_oidc` 认证与 OIDC 密钥操作由 `kiln cloud` CLI 管理）；加上全局 `--json` 参数可在无终端环境中输出稳定 JSON 与结构化错误（含 `error_code`、`message`、`candidates`、`next_steps`、`retryable` 及非零退出码）：

```bash
# 1. 创建云账号（凭据从标准输入读，严禁写入命令行参数）并执行只读分项连通性诊断
kiln cloud provider create --name gcp-prod --project-id my-gcp-proj \
  --network global/networks/ci-vpc --subnetwork regions/us-central1/subnetworks/ci-sub \
  --cluster-tag prod-ci --max-instances 8 < /private/path/kiln-sa.json
kiln cloud provider test gcp-prod --json  # 分项校验身份、projects.get、ListInstances、网络/子网与可选 testIamPermissions

# 2. 更新非敏感字段（不传 --credentials-file 时保留原加密凭据）或单独轮换凭据；--validate 先探后写失败保旧
kiln cloud provider update gcp-prod --max-instances 12 --cluster-tag prod-ci-v2 --validate
kiln cloud provider rotate-credentials gcp-prod < /private/path/kiln-sa-new.json

# 2b. 组织禁密时改用自托管 OIDC + GCP WIF 无密钥认证（无需新增 VPS 环境变量，要求 KILN_PUBLIC_URL 为 https://）
kiln cloud oidc info --init --json         # 查看 issuer_uri、jwks_uri 与默认 subject 前缀 kiln:cloud:gcp:
kiln cloud oidc jwks > kiln-jwks.json      # 可选：导出静态 JWKS 供 GCP --jwk-json-path 绕过 WAF 回源限制
kiln cloud oidc rotate                     # 轮换 OIDC 签名密钥（旧公钥保留在 retiring 重叠窗口）
kiln cloud provider create --name gcp-wif --project-id my-gcp-proj --auth-mode wif_oidc \
  --wif-audience '//iam.googleapis.com/projects/123456789/locations/global/workloadIdentityPools/kiln/providers/kiln-oidc' \
  --impersonate-sa kiln-autoscale@my-gcp-proj.iam.gserviceaccount.com \
  --wif-subject kiln:cloud:gcp:gcp-wif --validate --json   # 控制面 SA 与 --vm-service-account 严格隔离

# 3. 创建弹性模板（可选标称套餐匹配、快速空闲回收、网络层级、拆项计费单价与持久化缓存数据盘）、切换策略并开启全局开关
kiln cloud template create --provider gcp-prod --name linux-spot-4c \
  --platforms linux/amd64 --executors host,oci --cpu 4 --memory-gib 8 --max-jobs 1 --nominal-capacity \
  --machine-type e2-standard-4 --image projects/my-gcp-proj/global/images/family/kiln-linux \
  --zones us-central1-a,us-central1-b --scale-mode missing_only --max-instances 3 \
  --hourly-cost-usd 0.04 --os-license-cost 0 --disk-monthly-cost 0.1 --ephemeral-ip-cost 0.005 --min-billing-seconds 60 \
  --fast-idle-timeout 60 --network-tier STANDARD \
  --cache-disk --cache-disk-size-gb 80 --cache-disk-type pd-balanced
kiln cloud template update linux-spot-4c --fast-idle-timeout 0 --network-tier PREMIUM --disk-monthly-cost 0.17  # --fast-idle-timeout 0 关闭快速回收；--network-tier 可选 STANDARD|PREMIUM；--no-nominal-capacity 可关闭标称套餐匹配
kiln cloud template update linux-spot-4c --cache-disk-size-gb 100 --cache-disk-type ""  # 盘型传空字符串恢复继承 disk_type；--no-cache-disk 关闭缓存盘
kiln cloud template set-mode linux-spot-4c auto
kiln cloud enable && kiln cloud status --json
kiln cloud policy                               # 查看当前策略（frugal / balanced / fast）
kiln cloud policy set frugal                    # 切换全局扩容策略（Dashboard 亦可切换）
kiln cloud replay --days 14 --policies frugal,balanced,fast --idle 30,60,180  # 离线回放对比成本、增量省时、未覆盖数与整批延迟（支持 --json）

# 4. 查看活跃/近期实例、管理缓存数据盘（闲置超 KILN_RETENTION 默认 12h 自动销毁）、查看拆项用量/有效率与清理
kiln cloud instance list --all
kiln cloud instance terminate kiln-gcp-01
kiln cloud disk list --template linux-spot-4c   # 加 --all 包含已删除/失败历史记录
kiln cloud disk delete kiln-cache-linux-spot-4c-a1b2c3d4  # 接受 idle 盘且对 deleting 幂等；挂载中需先 terminate 实例
kiln cloud usage --month 2026-12 --json         # 含算力/授权/磁盘/IP 拆项成本与有效执行率
kiln cloud template delete linux-spot-4c && kiln cloud provider delete gcp-prod  # 存在未释放缓存盘时会拒绝，需先清理
```

#### 从本机 `gcloud` 无交互导入 GCP（面向 AI 与自动化）

管理员在本机用 `gcloud` 配好项目、VPC/子网、专用最小权限服务账号与 WIF 后，可直接由 AI 或脚本无交互执行两步导入（只读发现，绝不修改本机 `gcloud` 配置、绝不上传个人 `gcloud`/ADC 凭据、绝不创建 SA 密钥、绝不开启全局扩容或建 VM）：

```bash
# 1. 严格只读预览：发现项目/区域/网络/专用 SA、算 diff 并校验 API/WIF/IAM 前置条件
kiln cloud gcp import --from-gcloud --dry-run --json

# 2. 正式导入并远端验证：按名幂等创建或更新，先探后写失败保旧；重复执行无差异返回 unchanged
kiln cloud gcp import --from-gcloud --json

# 多项目/多子网/多配置时显式覆写（支持 --configuration / --project / --region / --zone / --network / --subnet / --service-account / --name / --wif-pool / --wif-provider / --wif-audience / --wif-subject）
kiln cloud gcp import --from-gcloud --configuration ci-profile \
  --region asia-east1 --subnet regions/asia-east1/subnetworks/ci-sub --json

# 兼容已有私钥模式（仅当组织允许且显式指定 --auth-mode service_account_key；拒绝 ADC authorized_user）
kiln cloud gcp import --from-gcloud --auth-mode service_account_key \
  --credentials-file /private/path/kiln-sa.json --json
```

成功导入的 JSON 输出结构（退出码 `0`）：

```json
{
  "ok": true,
  "action": "create",
  "dry_run": false,
  "server": "https://kiln.example.com",
  "discovered": {
    "project_id": { "value": "my-ci-proj", "source": "gcloud_config" },
    "project_number": { "value": "123456789012", "source": "gcloud_discovery" },
    "region": { "value": "asia-east1", "source": "flag" },
    "network": { "value": "global/networks/ci-vpc", "source": "gcloud_discovery" },
    "subnetwork": { "value": "regions/asia-east1/subnetworks/ci-sub", "source": "flag" },
    "service_account": { "value": "kiln-autoscale@my-ci-proj.iam.gserviceaccount.com", "source": "gcloud_discovery" },
    "vm_service_account_email": { "value": "", "source": "default" },
    "auth_mode": { "value": "wif_oidc", "source": "default" },
    "wif_audience": { "value": "//iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/kiln/providers/kiln-oidc", "source": "gcloud_discovery" },
    "wif_subject": { "value": "kiln:cloud:gcp:gcp-my-ci-proj", "source": "default" }
  },
  "diff": { "action": "create", "changes": [] },
  "prerequisites": [
    { "name": "server.oidc.https_ready", "status": "ok" },
    { "name": "gcp.apis", "status": "ok" },
    { "name": "gcp.wif.provider", "status": "ok" },
    { "name": "gcp.wif.iam_binding", "status": "ok" },
    { "name": "gcp.sa.compute_iam", "status": "ok" }
  ],
  "verification": {
    "ok": true,
    "auth_mode": "wif_oidc",
    "verified": ["auth", "compute.projects.get", "compute.instances.list", "compute.networks.get", "compute.subnetworks.get"],
    "unverified": ["compute.instances.live_create"],
    "checks": []
  },
  "retryable": false
}
```

常见阻塞与故障恢复（退出码 `1` 为阻塞/远端失败，`2` 为用法错误；输出始终包含 `error_code`、`candidates`、`next_steps`、`retryable`）：

| `error_code` | 原因与恢复方式 |
|---|---|
| `region_subnet_conflict` / `ambiguous_subnet` | `gcloud` 默认区域与项目专用子网冲突或存在多子网（拒绝回退 `default` 网络）；直接复制 `candidates` 中的 `--region ... --network ... --subnet ...` 重试 |
| `ambiguous_service_account` / `service_account_not_found` | 自动排除默认 Compute/App Engine 与 Google 托管账号后剩余多于 1 个或 0 个专用 SA；按 `candidates` 传 `--service-account` 或先创建最小权限 SA |
| `oidc_not_https_ready` | `KILN_PUBLIC_URL` 非公网 `https://`；修正 Server 配置并重启后执行 `kiln cloud oidc info --json` 复核 |
| `missing_wif_provider` / `missing_wif_iam_binding` | 缺少匹配 `issuer_uri` 的 WIF Provider 或 `roles/iam.workloadIdentityUser` 绑定；直接执行 `next_steps` 中的 `gcloud` 命令（若 WAF 拦截回源 JWKS，按提示执行 `kiln cloud oidc jwks > kiln-jwks.json` 并加 `--jwk-json-path=kiln-jwks.json`） |
| `connection_test_failed` | 远端 Server 用自身身份探测失败；更新场景保留原可用配置不变，按 `verification.checks` 与 `next_steps` 排查后直接重试 |

#### 分层制作 Golden Image（Windows 与 Linux）

镜像固化操作系统与系统级工具链；模板配置 `runner_download_url` 后，VM 启动脚本在缺少 `kiln-runner` 时自动下载对应平台二进制，runtime 默认由 Runner 按仓库 `.kiln/runtimes.lock` 动态安装并支持 `[runtime_sources]`（可通过模板 `startup_extra` 预写 `config.toml`）。追求极限冷启动速度时，可按下方要点制作**预烤基础镜像**（镜像升级时随主版本一并刷新）。

- **预烤快启动基础镜像要点（Linux）**：
  - 预装 `kiln-runner` 至 `/usr/local/bin/kiln-runner`（同时保留模板 `runner_download_url` 兜底，免除每次开机下载耗时）；
  - 预写 `/etc/docker/daemon.json` 为 `{"data-root":"/var/lib/kiln-cache/docker"}` 并禁用 `docker.service` 与 `docker.socket` 开机自启（`systemctl disable docker.service docker.socket`），配合缓存盘挂盘脚本走免停启快路径；
  - 在系统盘 `$KILN_RUNNER_DIR/rt/<sha256>` 预放常用只读 runtime（带 `.kiln-runtime.json` 标记），开启缓存盘后 Runner 优先查数据盘 `KILN_CACHE_DIR/rt/<sha256>`，未命中时自动只读回查系统盘（按锁定 SHA-256 强校验、不修改 mtime、不参与缓存 GC），即使缓存盘超过 12 小时销毁仍可秒级复用；
  - 启用持久化缓存盘后，Linux 系统盘配置 `20–30GB`（`disk_size_gb`）即可，toolcache、源码镜像、CAS 与 Docker 镜像层全部落入缓存数据盘。
- **开启缓存盘后的自动挂盘与自愈**（VM 启动引导在 `startup_extra` **之前**确保支持 `prepare-cache-disk` 的 `kiln-runner` 就位——若预装旧版不支持且配了 `runner_download_url` 则自动下载覆盖，否则告警降级系统盘——并调用纯 Go 子命令 `kiln-runner prepare-cache-disk --cloud gcp --device-name <name> [--size-gb <gb>]`；所有告警写 stderr，可降级错误均留空 stdout 并以 0 退出回退系统盘，不阻断启动）：
  - **Linux**：等待 `/dev/disk/by-id/google-<device-name>`（最多 30 秒），首次自动 `mkfs.ext4 -F -L kiln-cache`，复用时执行 `e2fsck -p`（退出码 ≥ 4 重格式化），以 `noatime` 挂载至 `/var/lib/kiln-cache`（挂载失败重格式化重试一次）并输出 `KILN_CACHE_DIR=/var/lib/kiln-cache/kiln`。若镜像装有 `dockerd`：当 `/etc/docker/daemon.json` 已指向 `/var/lib/kiln-cache/docker` 且 `docker.service` 与 `docker.socket` 均未运行时，走预烤快路径直接一次性 `systemctl start docker.service`；否则停止运行中的 Docker、以纯 Go 幂等原子合并写 `/etc/docker/daemon.json`（不依赖 Python/jq）再启动，两条路径共用启动失败清空目录重试一次的自愈兜底。
  - **Windows**：以强类型 HTTP/JSON 查询 GCE 实例磁盘元数据核验 `deviceName` 与 `index`（查询成功但未匹配时直接跳过任何初始化并降级系统盘；元数据不可用时保留严格本地磁盘筛选降级），经 `golang.org/x/sys/windows` 只读探测非引导/非系统、排除 USB 与 File Backed Virtual、按精确容量与 `KILN-CACHE` 卷标匹配缓存盘（最多等待 30 秒），多盘歧义或非 `KILN-CACHE` 外来盘均 fail-closed 告警降级系统盘；首次对 RAW 新盘初始化 GPT 并格式化 NTFS（卷标 `KILN-CACHE`），优先绑定 `K:`（被占用则自动分配或沿用现有盘符）并探写 `.kiln-cache-probe` 自愈，尽力加入 Windows Defender 排除列表，并输出 `<盘符>:\kiln` 作为 `KILN_CACHE_DIR`。
- **Windows（MSVC / Git / pwsh）**：
  - *从现有 Windows 磁盘切镜像*：在 GCP 启动基础 Windows Server VM，按默认路径安装 Git for Windows、PowerShell 7（`pwsh`）与 Visual Studio C++ Build Tools（含 `vcvarsall.bat` 与 Windows SDK），清理个人凭据与临时文件后执行 `GCESysprep` 关机，再从系统盘切出镜像：
    ```bash
    gcloud compute images create kiln-win-msvc-v1 \
      --source-disk=<vm-disk> --source-disk-zone=<zone> --family=kiln-win-msvc
    ```
  - *Packer 自动化*：用 Packer `googlecompute` builder 基于 `windows-server-2022` 无人值守安装上述工具并产出同一 image family，模板的 `image` 填 `projects/<PROJECT_ID>/global/images/family/kiln-win-msvc`。
- **Linux（Docker / BuildKit / Git）**：
  - 基于 Debian/Ubuntu 最小镜像安装 `git`、`curl`、`ca-certificates` 与 Docker Engine（搭配缓存盘走预烤快路径时预写 `/etc/docker/daemon.json` 并禁用 `docker` 开机自启；需要 `buildkit: true` 时在 `startup_extra` 写入 `config.toml` 的 `buildkit = true`），清理包缓存与 SSH 主机密钥后切盘或用 Packer 产出 image family。
- 模板的 `zones` 建议填写同一 region 下 2–3 个可用区（如 `["us-central1-a", "us-central1-b", "us-central1-c"]`），控制器按近 24 小时缺货与抢占健康度自动排序候选区并在缺货时回退其余可用区；同一 job 因 Spot 抢占重跑且存在可用非 Spot 按需模板时自动回退按需执行。同一云账号下同架构、同盘型、同容量的多个套餐模板（如 2C/4C/8C）自动共享缓存盘池，并优先复用同仓库最近使用的热盘。

#### `kiln-runner run-ephemeral`

GCP 启动脚本会自动注入 `KILN_SERVER`、`KILN_ENROLL_TOKEN`、`KILN_RUNNER_NAME` 并执行 `run-ephemeral`；在自定义镜像调试或自建外部拉起流程时也可手动运行：

```bash
kiln-runner run-ephemeral --server https://kiln.example.com --token kiln-enroll-… \
  --name kiln-gcp-01 --cloud-metadata gcp --poweroff-on-exit
# 可选覆盖超时（未传时沿用 Server 在 EnrollResponse 中下发的模板默认值）：
#   --idle-timeout 10m --first-idle-timeout 5m --max-lifetime 6h
```

`run-ephemeral` 强制关闭按台自升级；开启 `--cloud-metadata gcp` 后持续监听 GCP 30 秒 Spot 抢占元数据并在抢占时上报 `infra.preempted` 与 `Retire`；退出前在 `--poweroff-on-exit` 开启时执行本机关机，配合 Server 定时孤儿实例对账（仅操作带 `managed-by=kiln` 标签的 VM）防止云主机残留计费。`run-ephemeral` 假设独占弹性 VM 上的 Docker daemon，启动时会跨 `RunnerID` 清理带 `dev.kiln.runner` 标签的已停/僵尸容器、网络与悬空卷，请勿与常驻 Runner 共用同一 Docker daemon。

## 6. 第一个 workflow

下面以 Go 仓库为例。将 `main` 换成仓库的默认分支，`darwin/arm64` 换成已注册 Runner 的平台（如 `linux/amd64`）。

```yaml
# .kiln/workflows/ci.yml
name: ci
on:
  push:
    branches: [main]
  pull_request:
jobs:
  test:
    runs-on: darwin/arm64  # host executor
    runtimes: [go]
    network: true
    toolcache:
      - { name: gomod, env: GOMODCACHE }
      - { name: gocache, env: GOCACHE }
    steps:
      - run: go test ./...
```

```bash
kiln runtime lock  # 按 go.mod、package.json 生成 .kiln/runtimes.lock（需联网；monorepo 见 PLAN #12.3）
kiln lint  # 本地检查 workflow（和 .kiln/merge.yml）
git add .kiln && git commit -m "kiln" && git push
```

要点（PLAN #4）：

- 只认 `.kiln/workflows/*.yml`，不支持 `uses:`；表达式只能用 `github`、`matrix`、`inputs`、`vars`、`secrets`、`kiln`，`secrets` 只能用在 `env` 和发布凭据字段中。
- job 只看到 `inputs`（默认整个仓库，不含 `.kiln/workflows/`；CI 中跑 `kiln lint` 要写 `inputs: ["**"]`），工作区没有 `.git`，版本用 `${{ github.sha }}` 传入。
- 默认 `network: false`，下载依赖要写 `network: true`。
- 工作区没有 `.git`；要本仓库的历史时在 step 中补取：`git init -q && git fetch https://github.com/<owner>/<repo> <ref>`（不用声明）。私有依赖仓库写在 job 的 `repositories: [owner/name]` 中，step 里照常 `git fetch` / `go mod download`（Go 还要在 `env` 中设 `GOPRIVATE`）。每次 git 传输由 Runner 按需签发这一个仓库的只读 token、传输结束即吊销，不写任何凭据文件（PLAN #8.4）；不经系统 git 的 HTTP 客户端拿不到凭据。`container:` 的 job 只在 Linux 上的 Runner 支持这一点（macOS 上的 Docker Desktop / colima 不支持：声明了 `repositories` 的 job 失败，其他 job 照常运行，只是 git 要凭据时报错；远端的 Docker 不能挂载宿主机路径，与工作区一样不支持，容器启动失败）；镜像中要有 git 和 POSIX sh、`cksum`、`cut`、`ln`、`mkdir`、`mv`、`rm`（常见的 Debian、Alpine 镜像都有），缺少时同样按不可用处理。step 中途改 `PATH` 换用另一个 git、用 `git -c` 或自己改 git 的环境变量时不保证经过 Kiln 的凭据（PLAN #8.4）。Runner 拉取源码（缓存缺失时）时，只读 token 在那次 `git fetch` 及其远程助手的进程环境中，同一用户或 root 能读到，fetch 结束即吊销。
- job 间传文件用 `outputs` + `fetch`（12 小时后清理）；`toolcache` 持久保存 Go module / build cache 等。
- runtime（`runtimes: [go]` 等）由 Runner 下载安装并按版本复用（PLAN #12.8）。pnpm 12 起按平台发行原生程序，`kiln runtime lock` 为它写按平台的条目（如 `"linux/arm64"`）；这样的条目要由包含 PLAN #12.8 的 kiln-runner 安装，旧版 Runner 会下载到 npm 上的包装包，以"sha256 与 lockfile 不一致"（`infra.runtime`）失败。**先把所有会领到这些 job 的 Runner 升级（#5.5），再在 workflow 中改用 `runtimes: [pnpm]`**；在此之前照常在 step 中安装 pnpm。Node 容器中用 pnpm runtime 时，包存储可以放进 toolcache：`toolcache: [{ name: pnpm-store, env: PNPM_CONFIG_STORE_DIR }]`。
- 在 Docker 中执行：`runs-on: linux/arm64` 加 `container: <镜像>@sha256:…`（必须固定 digest，镜像带 shell，参考 [ci.yml](../.kiln/workflows/ci.yml)）；`resources: { cpu: 2, memory: 4Gi }` 只限制主容器；不挂载 Docker socket，Dockerfile 用 `buildkit: true`（#7.1）。

## 7. Secret、变量、Environment、发布

分账号级、仓库级、environment 级，在**设置**（`/settings/scope?account=<账号>` 或 `?repo=<owner/name>`，加 `&env=<名称>`）或 CLI 中配置。secret 只写不读，编辑时留空保持原值。同名的仓库级 environment **整体覆盖**账号级的（不继承其变量和 secret）。

```bash
echo -n 'xxx' | kiln secret set API_TOKEN --repo owner/myapp  # 值从标准输入读
kiln var set DEPLOY_HOST build.example.com --repo owner/myapp
kiln env set release --repo owner/myapp --ref 'refs/tags/v*'  # 只允许 v* tag 使用
kiln secret list --repo owner/myapp
```

`kiln env set` 整体替换，没写的 `--ref`、`--publish-to`（允许发布到另一个仓库 `owner/name`）会被清空。job 写 `environment: release`，`env:` 中用 `${{ vars.X }}`、`${{ secrets.X }}`。

**发布**：只有推送 tag 才发布（人推送，或合并后自动打，#8.2）。

```yaml
# .kiln/workflows/release.yml
name: release
on:
  push:
    tags: ["v*"]
jobs:
  build:
    runs-on: darwin/arm64
    runtimes: [go]
    network: true
    strategy:
      matrix:
        include: [{ os: darwin, arch: arm64 }, { os: linux, arch: amd64 }]
    env: { GOOS: "${{ matrix.os }}", GOARCH: "${{ matrix.arch }}", CGO_ENABLED: "0" }
    steps:
      - run: go build -trimpath -ldflags "-X main.version=${{ github.ref_name }}" -o dist/myapp .
    outputs:
      bin: dist/
  publish:
    needs: [build]
    environment: release
    release:
      assets:  # 打包一次，各目标共用（PLAN #13.4）；默认 .tar.gz，archive: zip | none
        - { from: build.bin, name: "myapp-${{ github.ref_name }}-${{ matrix.os }}-${{ matrix.arch }}" }
      github: {}  # 本仓库的 GitHub Release
```

其他目标：`github: { repository: owner/myapp-public, notes: { from: CHANGELOG.md } }` 发到另一个仓库（environment 要 `--publish-to`）；`uploads: [{ url: …, token: "${{ secrets.DL_TOKEN }}" }]`（[UPLOAD-PROTOCOL.md](UPLOAD-PROTOCOL.md)）；`npm: [{ from: build.bin, name: "myapp-${{ matrix.os }}-${{ matrix.arch }}", access: public }]` 发布为 `@<scope>/myapp-<os>-<arch>`。

```bash
git tag v1.0.0 && git push origin v1.0.0
```

所有目标暂存成功后才正式发布，重跑不会重复发布；Bot 触发的 run 不发布。同一 tag 已有别的正式 Release 时失败（先手动删除）；目标已有同版本但内容不同时失败（只能发新版本）。

**npm 账号级配置**（`release.npm` 用；Dashboard：设置 → 连接与发布凭据）：

```bash
kiln npm set --account your-github-login --scope @your-scope  # token 从标准输入读（粘贴后 Ctrl-D）；--registry 默认 https://registry.npmjs.org/
kiln npm list  # 确认 scope、registry；token 不显示
kiln npm delete --account your-github-login
```

token 用 npmjs.com 的 granular access token：对该 scope 读写，勾选 bypass 2FA；到期前重新 `kiln npm set`。

### 7.1 构建并发布容器镜像（Dockerfile + Docker Hub）

`buildkit: true` 的 job 在 Runner 上构建 OCI layout，由 **Server** 推送，不用 `docker login`（PLAN #13.8）；只支持公开的基础镜像。

**1. Runner 开启 buildkit**（Linux Runner，一次）：`config.toml` 加 `buildkit = true`，重启，`kiln-runner doctor` 的 executor 一行应有 `buildkit`。

**2. 凭据**：Docker Hub 建 PAT（Read & Write），存入账号级 environment `docker-release`（所有仓库共用）：**设置** → Docker Hub 卡片 →"配置 Docker Hub"（environment 不存在时按 `refs/tags/v*` 创建），或用 CLI（token 仅从标准输入读取，编辑非敏感字段时可加 `--keep-token` 保旧）：

```bash
kiln docker set --account your-github-login --username <Docker Hub 用户名> --namespace <命名空间> --ref 'refs/tags/v*' < /private/path/dockerhub-pat.txt
kiln docker list --account your-github-login --json
kiln docker delete --account your-github-login
```

**3. workflow**（完整例子见 [docker.yml](../.kiln/workflows/docker.yml)；上游矩阵合并为多平台 index）：

```yaml
  image:
    runs-on: linux/arm64
    container: docker.io/library/golang@sha256:…  # 只需要 sh；buildctl 由 Kiln 挂载
    buildkit: true
    network: true
    env: { VERSION: "${{ github.ref_name }}" }
    steps:
      - run: |
          buildctl build --progress plain --frontend dockerfile.v0 \
            --local context=. --local dockerfile=deploy \
            --opt platform=linux/arm64 --opt build-arg:VERSION="$VERSION" \
            --output type=oci,dest=out/image,tar=false
    outputs: { image: out/image/ }  # OCI image layout 目录
  publish:
    needs: [image]
    environment: docker-release
    release:
      images:
        - from: image.image
          name: docker.io/${{ vars.DOCKERHUB_NAMESPACE }}/myapp
          tags: ["${{ github.ref_name }}"]  # 不可变：已指向其他 digest 时失败
          floating-tags: [latest]  # 只在本版本是 Kiln 发布过的最大正式版时移动
          username: ${{ vars.DOCKERHUB_USERNAME }}
          password: ${{ secrets.DOCKERHUB_TOKEN }}
          sign: none  # 只能是 none
```

### 7.2 Kiln 自己的镜像：镜像名与隔离验收

Kiln 的镜像发布到 Docker Hub：`docker.io/hewenyulucky/kilnflow`（本仓库，`linux/arm64`、`linux/amd64`）。只用于 Kiln 自己发版，见仓库的 `.kiln/workflows/docker.yml` 与 `deploy/`；设计见 [06 [K-GH-REL]](spec/06-github-release.md)。

凭据和 #7.1 相同，放在账号级 environment `docker-release` 中（`DOCKERHUB_USERNAME`、`DOCKERHUB_NAMESPACE`、`DOCKERHUB_TOKEN`），只是命名空间是 `hewenyulucky`、镜像名是 `kilnflow`。镜像是公开的，拉取不需要登录。

### 7.3 Kiln 自己的二进制：release.yml 与 environment `release`

只用于 Kiln 自己发版，见仓库的 `.kiln/workflows/` 与 `deploy/`；设计见 [06 [K-GH-REL]](spec/06-github-release.md)。

Windows AMD64 构建机需按默认路径安装 Git for Windows。若需执行带 `msvc:` 的 C++ 构建任务，在 Windows 构建机安装 Visual Studio C++ Build Tools（含 `vcvarsall.bat` 与 Windows SDK）后重启 Runner，`kiln-runner doctor` 会自动上报 `msvc` 能力。发布任务用 Git Bash 执行与其他平台相同的构建脚本，运行两个 `.exe` 核对版本。PR 只构建和验证，推送版本 tag 时才发布到 GitHub Release 和 npm。

### 7.4 macOS App 签名与公证

Runner 要有 Xcode 或 Command Line Tools；证书和公证凭据只在 job 期间导入临时 keychain（PLAN #8.10）。

**1. 导出证书**：钥匙串访问中右键"Developer ID Application: …"（含私钥）导出带证书链的 .p12 并设密码。公证用 App 专用密码（appleid.apple.com）或 App Store Connect API key（.p8）。

**2. 存入 Kiln**（推荐仓库级 environment + tag ref 策略；PR 也要签名时放仓库级，或 ref 策略加 `refs/pull/*`）：

```bash
kiln env set macos-release --repo owner/myapp --ref 'refs/tags/v*'
base64 -i DeveloperID.p12 | kiln secret set DEVELOPER_ID_P12 --repo owner/myapp --env macos-release
kiln secret set DEVELOPER_ID_P12_PASSWORD --repo owner/myapp --env macos-release  # 交互输入 .p12 的密码
kiln secret set NOTARY_PASSWORD --repo owner/myapp --env macos-release  # App 专用密码
kiln var set APPLE_ID you@example.com --repo owner/myapp
# 可选：MAC_PROFILE（base64 -i MyApp.provisionprofile）；ASC_KEY（< AuthKey_XXXXXXXXXX.p8，代替 Apple ID），同样 --env macos-release
```

**3. workflow**（例子见 PLAN #8.10）：job 写 `environment: macos-release`、`network: true`、`cache: false`，`signing.certificates` 填 `p12`、`password`，`signing.notary` 填 `profile`（如 `example-notary`）、`apple-id`、`team-id`、`password`。step 中有 `KILN_KEYCHAIN`（临时 keychain 路径）和 `KILN_PROVISIONING_PROFILES`（已装 profile 的路径，`:` 分隔）。`xcrun notarytool --keychain-profile <名字>` 会先用登录 keychain 中的同名 profile，要加 `--keychain "$KILN_KEYCHAIN"` 或用本机没有的名字。引用 secret 的 Mac job 独占 Runner。

### 7.5 跨平台 C++ 构建与打包示例

C++ 仓库可直接用内置的 `cmake`、`ninja`、`sccache` runtime（版本由 `CMakeLists.txt`、`CMakePresets.json` 或 `.kiln/runtimes.toml` 的 `[versions]` 推导并锁定进 `.kiln/runtimes.lock`），配合 `submodules` 与 Windows 声明式 `msvc` 一份矩阵覆盖全平台：

```yaml
# .kiln/workflows/cpp-release.yml
name: cpp-release
on:
  push:
    tags: ["v*"]
  pull_request:
jobs:
  build:
    strategy:
      matrix:
        include:
          - { os: linux, arch: amd64 }
          - { os: darwin, arch: arm64 }
          - { os: windows, arch: amd64 }
    runs-on: ${{ matrix.os }}/${{ matrix.arch }}
    msvc: ${{ matrix.os == 'windows' }}
    submodules: recursive
    runtimes: [cmake, ninja, sccache]
    toolcache:
      - { name: sccache, env: SCCACHE_DIR }
    steps:
      - run: |
          cmake -B build -G Ninja -DCMAKE_BUILD_TYPE=Release \
            -DCMAKE_C_COMPILER_LAUNCHER=sccache -DCMAKE_CXX_COMPILER_LAUNCHER=sccache
          cmake --build build
          ctest --test-dir build --output-on-failure
          cmake --install build --prefix dist/sdk
          cpack --config build/CPackConfig.cmake -B dist/pkg
    outputs:
      sdk: dist/sdk/
      pkg: dist/pkg/*.tar.xz
  publish:
    if: startsWith(github.ref, 'refs/tags/v')
    needs: [build]
    environment: release
    release:
      assets:
        - { from: build.sdk, archive: tar.gz, name: "mylib-sdk-${{ github.ref_name }}-${{ matrix.os }}-${{ matrix.arch }}" }
        - { from: build.pkg, archive: none, name: "mylib-${{ github.ref_name }}-${{ matrix.os }}-${{ matrix.arch }}" }
      github: {}
```

若需要固定 `cmake` / `ninja` / `sccache` 版本，在 `.kiln/runtimes.toml` 写入 `[versions]` 后执行 `kiln runtime lock`。使用 CPack 产物或版本化共享库（如 `.tar.xz`、`.dSYM.tar.gz`、`.deb`、`.msi`、`libfoo.so.1.2.3`）配合 `archive: none` 时，Kiln 会保留完整后缀且不重复追加。

## 8. 日常操作

| 要做的事 | Dashboard | CLI |
|---|---|---|
| 看最近的 run 与详情 | 运行 | `kiln runs [--repo R] [--state S] [--actor A]`、`kiln run <run> [--rerun N]` |
| 看 job、产物、发布与下载 | job 页面 | `kiln job <job>`、`kiln job outputs\|release <job>`、`kiln job download <job> --output O --path P -o FILE` |
| 看日志或下载完整日志 | job 页面 | `kiln logs <job> [-f] [--tail] [-o FILE]` |
| 看 Runner 与弹性实例 | Runner 页面 | `kiln runner list [--state S] [--pool P]`、`kiln runner get <name>` |
| 取消 | run 页面 | `kiln cancel <run>` |
| 重跑未成功的 / 全部 / 不用缓存 | run 页面"重跑"；或 Check Run 的 "Re-run" | `kiln rerun <run> --mode failed\|all\|all_no_cache [--keep]` |
| 重跑一个 job 及其下游 | job 页面"重跑这个 job…" | `kiln rerun-job <job> [--keep]` |
| 手动触发（需要 `on: workflow_dispatch`） | 运行 →"启动构建"（`/runs/new`） | `kiln dispatch list owner/repo [--ref main]`、`kiln dispatch owner/repo ci.yml [--ref main] [-i key=value] [--request-id ID]` |
| 让仓库缓存全部失效 | — | `kiln cache bump owner/repo` |
| GitHub 请求失败（Check Run 没更新） | 设置 → 运维（outbox） | `kiln outbox --state dead`、`kiln outbox retry <id>` |

**界面语言**：Dashboard 支持简体中文和英文，不需要在 Server 上配置。第一次打开时按浏览器的语言偏好（中文为简体中文，英文为英文，都不是时为简体中文）；在头像菜单的"语言"（未登录时在页面右上角）中切换，选择保存在这个浏览器中，刷新、重新登录后保持。CLI 和 GitHub 上的 Check Run、评论不受影响。

### 8.1 合并队列

PR 加 label `kiln:merge`（或 run 页"加入合并队列"、`kiln merge-queue add owner/repo <PR>`）入队，验证通过后由 App 合并（落后时先更新分支、重跑 CI）并关闭 `Closes #N` 的 issue（PLAN #28），不需要分支保护。

验证失败、冲突、新 commit、转为 draft 时移出并在 PR 上评论原因，处理后重新加 label。手动移出：去掉 label 或 `kiln merge-queue remove owner/repo <PR>`。状态：`/merge-queue?repo=owner/name` 或 `kiln merge-queue list [owner/repo]`。合并后关闭关联 issue 失败或结果不明时，可在合并队列页或执行 `kiln merge-queue resolve-issues owner/repo <PR> [--dismiss]` 重试或标记已处理。

配置在**默认分支**的 `.kiln/merge.yml`（PR 中改它不影响该 PR；`kiln lint` 会检查）：

```yaml
method: squash  # squash（默认）| merge | rebase
required:  # 必须存在并成功的验证：<workflow> 或 <workflow>/<job>（不带 .yml）
  - ci/test
auto: true  # 可选：验证全部通过后自动入队；须配置非空 required
branches: [main, dev]  # 可选：允许合并到的目标分支，不写时只允许仓库的默认分支
tag:  # 可选：合并后自动打 tag（#8.2）
  prefix: v  # 默认 v
  initial: 0.1.0  # 还没有版本 tag 时的第一个版本
  branch: main  # 可选：发版分支，不写时是合并那一刻的默认分支
```

- `branches` 允许合并到多个分支（最多 64 条，合法的分支名，不能重复）；每条分支各自排队，目标是其他分支的 PR 会被移出并评论。不写时只允许默认分支；**不要写空列表或 `null`**（配置错误）。`kiln lint` 会检查 `required` 中的 workflow 的 `pull_request` 分支过滤覆盖每一条。
- 开启 `auto` 后，不想自动入队的 PR 加 `kiln:hold`；`auto` 只对 `branches` 中的分支生效。被移出过的 head 不再自动入队（推新 commit 或手动加 `kiln:merge`）。
- 关闭 issue 需要 **Issues: Read and write**（#3）；没有时合并照常完成，加上权限后自动补上（合并 24 小时后仍失败则放弃）。

### 8.2 合并后自动打 tag

`.kiln/merge.yml` 有 `tag:` 时，非 fork PR 合入发版分支（`tag.branch`，不写时是合并那一刻的默认分支）后，无论合并者是人还是机器人，只要没有 `release:skip`，Kiln 就打下一个版本 tag 并规划发布（PLAN #29）。合入其他分支（`branches` 中的 dev 等）的合并跳过、不打 tag，同一个 commit 随后合入发版分支时会重新判断；默认升 patch，PR label `release:minor` / `release:major` 升 minor / major，`release:skip` 不打。直接推送的 commit 不打；最大版本 tag 不在该 commit 历史中时跳过。记录在合并队列页（可重试），或 `kiln autotag list owner/repo [-n 50]`、`kiln autotag retry owner/repo <sha>`。创建 tag 和发布规划分别计数。规划连续失败 6 次后停止自动重试，手动重试沿用已创建的 tag，即使之后改了版本前缀。

## 9. 排查

| 现象 | 原因 | 处理 |
|---|---|---|
| push 后没有 run | webhook 没送达；账号不在 `KILN_ALLOWED_ACCOUNTS`；`on:` 不匹配 | Server 日志搜 `webhook`；App 的 "Advanced → Recent Deliveries"；补对账或重新投递 |
| job 一直排队 | Runner 离线、平台不对、资源不够 | job 页面看原因；`kiln runner list` |
| 排队："Runner … 没有开启 buildkit" | 没开 buildkit | `config.toml` 设 `buildkit = true` 并重启 |
| runtime 下载失败，或 step 中联网失败 | 访问不了 go.dev、nodejs.org、registry.npmjs.org、github.com；step 不继承 Runner 的代理 | 打通网络、配 `[runtime_sources]` 镜像（#5.2）或配代理（#5.4） |
| "docker 看不到 Runner 的数据目录" | 没共享给 docker 虚拟机（colima 默认只共享 `$HOME`） | 放到 `$HOME` 下，或加入 colima mounts / Docker Desktop 共享目录 |
| 不能升级："还没有查到最新版本" | 查询 npm 失败 | 看原因中的 npm 错误，必要时改 registry（#5.5） |
| 不能升级："没有经过启动器运行" / "版本不支持按台升级" | 入口不是启动器 | 换新版本后再 `service install`；入口应是 `…/bin/launcher/kiln-runner launch`（`launchctl print gui/$(id -u)/dev.kiln.runner \| grep -A2 arguments` 或 `systemctl --user cat kiln-runner`） |
| "job publish 引用的 environment release 不存在" | 没建 environment | `kiln env set` 建好后 `kiln rerun <run> --mode all`，不用重打 tag |
| "账号 … 没有配置 npm" | 没配 npm | `kiln npm set`（#7）后重跑 |
| 镜像发布"认证失败" | 凭据不对 | 查 `DOCKERHUB_USERNAME`、`DOCKERHUB_TOKEN`（PAT 需 Read & Write） |
| "不可变 tag 已指向其他 digest" | 该版本发布过不同内容 | 换新版本号 |
| 签名身份为 0 或 `unable to build chain` | .p12 没带证书链 | 重新导出带链的 .p12，或装 G2 Developer ID 中间证书（https://www.apple.com/certificateauthority/） |
| CI job 失败（`infra.credentials`）："Server 版本过旧，不支持按操作签发的源码凭据" | Runner 比 Server 新（或 Server 回滚了） | 先升级 Server（#5.5）；step 中 git 报同样的原因时也是这样 |
| step 中 git 报"kiln-runner：拒绝这次 git 传输…会带上别的凭据的配置" | 执行环境中有对这个地址生效的 `http.extraheader`、地址中带用户名密码，或 `~/.netrc` 中有这个主机或 `default`（host executor 以 Runner 用户运行，读得到它的全局 git 配置和 netrc） | 按说明中的键和来源去掉这些配置；Kiln 不使用机器上的个人凭据 |
| step 中 git 报"kiln-runner：地址 … 不是任务仓库 …，也不在 job 的 repositories 中" | 访问了没有声明的私有仓库 | 在 job 的 `repositories` 中声明（同一 installation） |
| CI job 失败（`infra.prepare`）："job 声明了 repositories，但 Kiln 的 git 凭据通道在这个执行环境中不可用" | `container:` 的 job 在不是 Linux 的 Runner 上（Docker Desktop、colima），`kiln-runner` 不是静态链接的，或者容器中连不上 socket（例如 `TMPDIR` 不在 docker 看得到的位置） | 把这类 job 放到 Linux Runner 上；用发布的 `kiln-runner`；`infra.prepare` 说"socket 路径…超过…上限"时把 Runner 的 `TMPDIR` 设为较短的目录 |
| 系统临时目录（`TMPDIR`）中有 `kiln-git-*` 目录 | Runner 被强行终止（SIGKILL、断电）时没有删掉的 git 凭据通道目录，里面只有 socket 文件，不含凭据；Runner 不在启动时回收它们 | 没有 Runner 在运行时可以手工删除；也可以留给系统的临时目录清理 |
| 要看失败现场 | 工作区默认删除 | 重跑时勾选"失败时保留工作区"，看 Runner 的 `~/kiln/work/<attempt>/`（保留 12 小时） |
| 弹性云模板不扩容或 `effects: true` 任务不派给 Spot 机 | L0/L1/L2 开关未开、Spot 缺货冷却中，或 Spot Runner 禁止执行 `effects: true` 任务 | 在 `/settings/autoscaling` 检查三级开关、模板冷却状态与可用区配置；`effects: true` 任务需由常驻机或非 Spot 模板执行 |
