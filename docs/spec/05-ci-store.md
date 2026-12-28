# 05 [K-CI-STORE] 存储、CAS 缓存、action key、Runtime 与 CI Runner 升级

* **关联红线**：Git `AGENTS.md` C6、C7、C10、C16；D6
* **依赖规格**：[02 [K-ARCH-01]](02-arch.md)、[03 [K-CI-WF]](03-ci-workflow.md)、[04 [K-CI-EXEC]](04-ci-exec.md)
* **旧章节映射**：`PLAN §8.3`、`§10`、`§11`、`§12`、`§27`、`§25.2` 相关条目

> **导读与核心不变量**：
>
> 1. **过程数据 12 小时清理，工具链 30 天复用（C10）**：Server 与 Runner 都不需要无限增长的长期存储；已装好的 runtime 属于工具而非过程数据。
> 2. **内容寻址强校验**：CAS 上传与下载均重算 sha256；manifest 采用 RFC 8785 JCS 规范化。
> 3. **CI Runner 按台升级五不变量（U1–U5）**：只装管理员确认的 npm 版本且 sha512 校验一致；本地双版本 + 固定启动器；坏版本 3 次自动回滚；不打断执行中任务；只升不降。


---

## 1. CAS 存储、保留策略与 GC（原 §10、§8.3）

### 1.1 布局与传输

* **Server 存储**：抽象 `cas.Store` 接口，当前实现为本地磁盘 `KILN_DATA_DIR`（预留未来替换 R2）：
  * `cas/sha256/<前2位>/<hex>`：文件对象、输出 manifest（`kiln.output.v1`）、结果 manifest（`kiln.result.v1`）；
  * `logs/<attempt_id>.log`；
  * `publish/`：发布 job 临时工作目录，结束删除。
* **上传与下载**：`PrepareUpload` 仅对缺失对象签发 1 小时 HMAC 预签名上传 URL 并返回分片大小 `chunk_size`（默认 `32 MiB`，客户端上限 `64 MiB`；已有对象校准 `blobs.size` 并刷新 `last_ref_at`）：
  * 小于等于 `chunk_size`（或旧版 `chunk_size = 0`）的对象单次 `PUT` 直传；
  * 大于 `chunk_size` 的对象沿用同一预签名 URL 走分片续传会话（响应带 `Cache-Control: no-store`）：`POST`（`Upload-Length`，超 `10 GiB` 返回 `413`）在同分片目录创建 `.upload-<sha256>-<size>_<token>` 并返回 `Upload-ID`；`PATCH`（`?upload=<id>` + `Upload-Offset`）按序追加分片；传输中断后 Runner 经 `HEAD`（`?upload=<id>`）查询服务端已落盘 `Upload-Offset` 并仅补传剩余字节，心跳进度对齐至已确认偏移量；长传期间预签名过期返回 `403` 时 Runner 重新调用 `PrepareUpload` 续签并沿用原会话，错误与日志均剥离预签名 URL；
  * 全部字节落盘后服务端重算完整对象 `sha256` 校验一致再原子 `rename` 到位并更新 `blobs`；摘要不符、负数或越界偏移（`400`）、重复或乱序分片（`409`）、超 `10 GiB`（`413`）立即报错并删除临时文件，未完成且超期的 `.upload-*` 临时文件由 Server GC 统一清理。
  * `Complete` 前核对结果 manifest 引用对象全部存在；`PrepareDownload` 签发预签名 `GET`，Runner 落盘前必重算 `sha256`。

### 1.2 保留期限总表（C10）

| 类别  | 保留规则 |
|-----|------|
| 业务结果（run/job/attempt 状态、发布记录、合并队列、自动打 tag、审计日志、月度弹性云用量汇总 `cloud_usage_monthly`） | **永久** |
| Server 过程数据（日志、job 产物、未命中 `action_cache`、已处理 `events`/已完成 `outbox`/注册令牌、已结算终态 `cloud_instances`、已吊销归档的临时 `runners`；死信 `outbox` 保留至少 7 天） | **12 小时**（`KILN_RETENTION`，最低 `1h`） |
| Runner 本地过程缓存（`cas/`、`git/`、`toolcache/`、`buildkit/`、失败现场、拉取镜像、runtime 安装残留） | **12 小时**（镜像不论是否在用，拉取满 12h 即删） |
| Runner 装好的 runtime（`rt/<digest>/`） | **30 天未用**，或超过容量上限（默认 `5Gi`）按最久未用淘汰，排在缓存之后 |
| 服务自身日志（`kiln-server` / `kiln-runner`） | **7 天**（按天切分） |

### 1.3 GC 机制

* **Server GC（每小时）**：


  1. 在 run 行锁下删除超期 run 日志并记 `runs.purged_at`（与重跑互斥）；
  2. 删除过期 `action_cache`、events、outbox、注册令牌及残留 `publish/`；
  3. 只读快照内从未清理 job manifest 与有效缓存条目出发做可达性标记（读 manifest 出错则本轮不清除）；
  4. 行锁复查不可达且 `last_ref_at` 过期对象并删除，调用各领域 `Purger`（`autoscale.Store.Purge` 清理超期且已月度结算 `billed_reported = true` 的终态 `cloud_instances`，以及已归档、已吊销且无在途任务的临时 `runners`，删前将名称回填至 `attempts.runner_name` 并清理关联 `auth_nonces`、`enrollment_tokens.runner_id`；`cloud_usage_monthly` 按月保留启动、失败、抢占、任务数、运行时长与估算费用汇总，永不清理），写审计 `retention.collect`。
* **Runner 本地 GC（空闲时每小时）**：
  * 时间淘汰 + 容量阈值（单个 `toolcache_max_size` 默认 10Gi、`runtime_max_size` 默认 5Gi、总量 `cache_max_size`、磁盘水位 `80% → 65%`）；
  * 仅操作白名单子目录，拒绝路径软链穿越；容器 root 文件使用固定 digest 的无网络 `busybox:1.37` 一次性容器删除；
  * 支持管理员远程按范围下发清理（`kiln runner cache purge`，空闲执行）。


---

## 2. 缓存与 Action Key（原 §11）

### 2.1 计算公式

`action_key = sha256(JCS(payload))`，包含字段： `v`（当前 1）、`salt`（`repo.cache_salt`，`kiln cache bump` 重置）、`platform`、`executor`（oci 镜像 / buildkit 镜像 / host profile 名 / signing 占位 / msvc 参数）、`inputs`（`input_digest`）、`submodules`（启用时计入）、`runtimes`（排序）、`env`（合并插值后，secret 以占位符）、`steps`（已去 `if: false`）、`outputs`、`upstream`（`job_key.output` + 上游 manifest digest）、`fetch_to`、`services`（排序）、`network`、`repositories`。

* **明确不计入**：secret 实际值、environment 名称、Runner 身份、时间、未声明文件、`toolcache`、`resources`、`timeout-minutes`、`pool`、`reproducible`、`cache`、名称、`extra_path`、代理、本机 runtime 下载源。
* **共享与写入**：分支/PR/tag 及当前内容相同的仓库共用缓存；仅 Server 在 `Complete` 校验 epoch 后写入；命中顺延 `last_hit_at`。强制重跑成功覆盖时重置创建时间并清空上次命中时间。
* **当前边界**：引用 secret 未设 `cache: false` 时仅警告仍缓存；不做 `reproducible` 抽样校验；强制重跑失败不主动失效旧条目。


---

## 3. Runtime 体系与工具链持久化（原 §12）

### 3.1 内置 Importer 与 `kiln runtime lock`

当前支持 **Go、Node、pnpm、Bun、CMake、Ninja、sccache**（`darwin`/`linux`/`windows` × `arm64`/`amd64`；Windows 使用 `.zip` 或纯 Go 解包的 `.tar.gz` 与 `.cmd`/硬链接包装，无需符号链接特权；CMake 与 Ninja 官方 Linux 包依赖 glibc 不支持 `/musl`，sccache Linux 为静态 musl 兼容 glibc/musl），Runner 直接按本机生效的下载源（默认各工具官方源，见 `3.2`）获取并用 `.kiln/runtimes.lock` 锁定的 SHA-256 校验（不经 CAS）：

* **版本推导优先级**：
  * 显式固定：`.kiln/runtimes.toml` `[versions]` 最高优先（不能与 `[declarations]` 重复声明同一工具）；
  * Go：`go.work` > `go.mod`（`toolchain` > `go` 行）；
  * Node：`package.json` `devEngines.runtime` > `.node-version`/`.nvmrc` > `engines.node`；
  * pnpm/Bun：`packageManager` > `devEngines.runtime`（pnpm 12+ 按平台锁定 `@pnpm/exe.<os>-<arch>` 原生包，覆盖 Linux glibc、macOS 与 Windows，旧 JS 版为 `any`）；
  * CMake：`.cmake-version` > `CMakePresets.json`（`cmakeMinimumRequired`）> `CMakeLists.txt`（`cmake_minimum_required` 转为 `>=min`）；
  * Ninja/sccache：`.ninja-version` / `.sccache-version`；均未声明时若已有 lockfile 则沿用其版本，否则锁定最新正式版。
* **Monorepo 查找**：`.kiln/runtimes.toml` `[versions]` > `[declarations]` > 根目录 > Git 已跟踪及未忽略的未跟踪项目文件（跳过隐藏目录、`node_modules`、`vendor`、`testdata`、`build`、`_deps`、`third_party`、`cmake-build-*`；非 Git 目录按同规则遍历；多版本歧义则报错）。
* **平台集**：自动合并所有 workflow 所需平台写入 `.kiln/runtimes.lock`。
* **Go 工具约定**：golangci-lint、buf 等 Go 工具经独立 `go.mod` 的 `go tool -modfile=...` 锁定运行，无需做 runtime。

### 3.2 挂载、并发安装与复用（§12.8）

* **环境变量注入**：Go 设置 `GOROOT`、`GOTOOLCHAIN=local` 并前置 `bin`；CMake 在 macOS 前置 `CMake.app/Contents/bin`、其余平台前置 `bin`；Node/Bun/pnpm（`.kiln-bin`）/Ninja/sccache 前置 `PATH`；多 runtime 冲突时失败。
* **挂载**：`host` 直接指向 `rt/<digest>/`；`oci` 只读挂到 `/opt/kiln/rt/<name>`（平台须与容器一致）。
* **原子安装与文件锁**：下载校验 → `.extract-*` 临时目录解包 → 写 `.kiln-runtime.json` 标记 → 原子 `rename` 到位（半成品永不命中）。同一 digest 用 `rt/.locks/<digest>` 的 `flock` 跨进程互斥（锁文件永不删除）；命中直接复用并刷新 mtime，切换下载源无需修改锁文件或重新下载。
* **本机下载源与回退边界（`[runtime_sources]`，C6）**：
  * `default` 设置机器级默认策略（`official` 或通用下载代理前缀 `<default>/<官方源基地址>`）；`go`、`node`、`pnpm`、`bun`、`cmake`、`ninja`、`sccache` 单项覆盖优先于 `default`，单项写 `official` 忽略 `default` 切回官方源。
  * 冷安装全程走生效源，覆盖 Go 发行索引与归档、Node `SHASUMS256.txt` 与归档、pnpm 包及平台原生包 `@pnpm/exe.<os>-<arch>` 元数据与 tarball（未改写 `dist.tarball` 的 `https://registry.npmjs.org/` 前缀自动改写到生效源）、Bun `SHASUMS256.txt` 与归档、CMake `cmake-<ver>-SHA-256.txt` 与归档、Ninja 归档（锁文件 SHA-256 校验）、sccache `.sha256` 与归档。
  * 源 URL 含 userinfo 时仅对同源请求附带 Basic 认证，跨主机重定向自动剥离 `Authorization`；`doctor`、任务日志与失败上报全程隐藏凭据，日志标明本地复用、实际下载源或具体失败环节（版本索引、版本元数据、校验清单、下载发行包、校验摘要、解包）。
  * 始终用仓库锁定的 SHA-256 校验清单与实际下载包体。默认镜像不可用不自动回退（`fallback_to_official = false`）；设为 `true` 时仅在索引/元数据/清单/下载请求失败且未取消时回退官方源重试一次，**SHA-256 摘要校验不匹配与解包失败绝不回退**。


---

## 4. CI Runner 按台自升级（原 §27，C16）

仅适用于 `kiln-runner`（`kiln-server` 手动换镜像）。

* **升级包与查询**：公开 npm 包 `@yuebanlaosiji/kilnflow-runner-<os>-<arch>`（单二进制 `package/kiln-runner`）。Runner 自己从 Server 级无凭据配置 `runner_upgrade.registry`（默认官方，与账号级 npm 发布配置/token 完全无关）后台查询 `dist-tags.latest`（成功每小时、失败每 10 分钟，或 `upgrade_check` 立即查），Server 不保存包也不访问 npm。
* **按台触发**：管理员在 Runner 详情页或 `kiln runner upgrade start RUNNER [VERSION]` 触发创建 `runner_upgrade_requests`（每台至多一个 `pending`，`generation` 从 1000 递增），随 `Acquire` 下发；其中可选的 `VERSION` **仅用于确认目标仍等于该 Runner 当前上报的** **`latest`**（不是任意版本安装接口，版本已漂移时直接拒绝）。
* **本地双版本 + 固定启动器（`bin/`）**：
  * `bin/launcher/kiln-runner launch` 为 launchd/systemd/Windows Service SCM 服务入口（升级不替换），加 `state.lock` 读 `state.json` 后拉起目标版本（Unix 用 `execve` 替换进程；Windows 由常驻 `launch` 监管子进程，工作进程排空写 `trial` 后以切换退出码 `75` 退出触发启动器立即切换，实现无 `execve` 切换）；
  * 流程：**后台下载并流式核对 sha512（上限 512 MiB）+ 运行** **`version`** **自检** → **本地排空（不改 Server drain，等在途 job 结束）** → **原子写** **`trial{version, boots: 0}`** **并交回启动器（Unix `exec` / Windows 退出码 `75`）** → **启动器** **`boots+1`** **拉起试用版** → **新版本完成 Authenticate + 首次空 Acquire 后确认晋升** **`current`、旧版降** **`previous`、删多余版本**；
  * **核对失败的分类**：integrity 或包内容不符、`version` 自检的输出或退出码不对时，这一轮失败并把 `(version, generation)` 写入 `failed`；自检的 `exec` 暂时失败时（刚写完的程序返回 `ETXTBSY`）先重试，仍然失败只结束这一轮，不写入 `failed`。
  * **自动回滚**：启动失败、被拒绝、崩溃或 10 分钟未确认则以非 0 退出交服务拉起，连续 **3 次**未确认自动回滚 `current` 并将该 `(version, generation)` 写入 `failed` 阻止循环。
* **逃生开关**：前台 `run` 或 `config.toml` 设 `upgrade = false` 仅上报 `manual`、不切换；不自动升级，坏版本隔离在单台机器。
