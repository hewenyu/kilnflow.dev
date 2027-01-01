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
* **上传、下载与压缩协商**：`PrepareUpload` 仅对缺失对象签发 1 小时 HMAC 预签名上传 URL，返回分片大小 `chunk_size`（默认 `32 MiB`，客户端上限 `64 MiB`）与 `supports_zstd = true`（已有对象校准 `blobs.size` 并刷新 `last_ref_at`）：
  * 小于等于 `chunk_size`（或旧版 `chunk_size = 0`）的对象单次 `PUT` 直传；大于 `chunk_size` 走分片续传会话（响应带 `Cache-Control: no-store`）：`POST`（`Upload-Length`，超 `10 GiB` 返回 `413`）创建 `.upload-<sha256>-<size>_<token>` 并返回 `Upload-ID`；`PATCH`（`?upload=<id>` + `Upload-Offset`）按序追加；中断后经 `HEAD` 查询已落盘 `Upload-Offset` 续传，预签名过期返回 `403` 时重新 `PrepareUpload` 续签沿用原会话，错误与日志剥离预签名 URL。
  * **CAS zstd 传输**：协商支持时，Runner 对 `>= 4 KiB` 且压缩后更小的 `PUT` / `PATCH` 载荷附 `Content-Encoding: zstd`（`Upload-Offset`、`Upload-Length` 与心跳进度始终按未压缩逻辑字节对齐）；服务端流式有界解压（防压缩炸弹，未知编码 `415`、损坏流 `400`、超限 `413`）后按原始字节重算 `sha256` 再原子 `rename` 更新 `blobs`，校验失败删临时文件。`PrepareDownload` 签发预签名 `GET`，Runner 附 `Accept-Encoding: zstd`（对象 `>= 4 KiB` 服务端返回 `Content-Encoding: zstd` + `Vary: Accept-Encoding`），落盘前有界解压并重算原始 `sha256`；`Complete` 前核对结果 manifest 引用对象全部存在。
  * **日志 zstd 协商**：`JobSpec.log_compression_zstd = true` 时，Runner 对 `>= 1 KiB` 且压缩更小的 `AppendLog` 分块设 `compression = "zstd"`，服务端以 `4 MiB` 上限有界解压并沿用未压缩逻辑 `offset`（未知编码或超限返回 `InvalidArgument`）；老端不带字段自动走原文兼容。

### 1.2 保留期限总表（C10）

| 类别  | 保留规则 |
|-----|------|
| 业务结果（run/job/attempt 状态、发布记录、合并队列、自动打 tag、审计日志、月度弹性云用量 `cloud_usage_monthly`） | **永久** |
| Server 过程数据（日志、job 产物、未命中 `action_cache`、已处理 `events`/已完成 `outbox`/注册令牌、单机超 20 条终态 `runner_cache_purges`、已结算终态 `cloud_instances`、归档临时 `runners`、闲置及终态 `cloud_cache_disks`；死信 `outbox` ≥7 天；非排队 `pr_plans` ≥30 天） | **12 小时**（`KILN_RETENTION`，最低 `1h`） |
| Runner 本地过程缓存（`cas/`、`git/`、`toolcache/`、`buildkit/` 及 `kiln-bk-*` 缓存卷、失败现场、拉取镜像、runtime 安装残留） | **12 小时**（镜像拉取满 12h 即删） |
| Runner 装好的 runtime（`rt/<digest>/`） | **30 天未用**，或超 `runtime_max_size`（默认 `5Gi`）按最久未用淘汰，排在缓存之后 |
| 服务自身日志（`kiln-server` / `kiln-runner`） | **7 天**（按天切分） |

### 1.3 GC 机制与 Runner 缓存布局

* **Server GC（每小时）**：
  1. run 行锁下删超期日志并记 `runs.purged_at`（与重跑互斥）；删过期 `action_cache`、events、outbox、注册令牌、单机超 20 条过期终态 `runner_cache_purges` 及非运行中残留 `publish/`；
  2. 只读快照内从未清理 job manifest 与有效缓存做可达性标记（读 manifest 出错则本轮不清除），行锁复查删不可达且 `last_ref_at` 过期对象；
  3. 调领域 `Purger`：`autoscale.Store.Purge` 删超期已结算（`billed_reported = true`）终态 `cloud_instances` 与归档无在途临时 `runners`（先回填 `attempts.runner_name` 并清 `auth_nonces`/`enrollment_tokens.runner_id`；`cloud_usage_monthly` 永不删），将超期 `idle` 缓存盘标 `deleting`（唤醒 `notify.Hub` 删云盘）并删超期 `deleted`/`failed` 行；`oidc.Issuer.Purge` 归档超窗 `retiring` 密钥（清私钥密文）并删超期 `retired` 行；`mergequeue.Service.Purge` 删超 30 天非排队 `pr_plans`；写审计 `retention.collect`。
* **Runner 统一缓存目录与本地 GC**：
  * **目录隔离**：`cache_dir`（`config.toml`）> `KILN_CACHE_DIR` > 默认 `KILN_RUNNER_DIR`（`cfg.Dir`）；身份与运行态（`config.toml`、`runner.json`、`keys/`、`drain`、`logs/`、`bin/`、`work/`）留数据目录，全部缓存（`rt/`、`toolcache/`、`git/`、`cas/`、`buildkit/`、`images.json`、`gc.json`）落缓存目录，容量与磁盘水位（`80% → 65%`）按缓存目录所在卷计算。
  * **常驻与临时机 GC**：按保留期、容量阈值（`toolcache_max_size` 10Gi、`runtime_max_size` 5Gi、`cache_max_size`、磁盘水位）及远程 `kiln runner cache purge` 清理，仅操作白名单子目录、拒绝软链穿越，root 文件经无网络 `busybox:1.37` 容器删除。`run-ephemeral` 启动先做轻量崩溃恢复（清 `rt/` 半成品、`.buildctl-*`、`git/` 顶层及 `refs/` 锁、跨 `RunnerID` 的已停/创建/死亡 `dev.kiln.runner` 容器及孤儿网络/dangling 卷），仅 O(1) 水位超限才启动前同步 GC，否则直进 `Acquire`；从 `cache_dir/gc.json` 延续 `lastGC`，待队列空闲且满 1h 执行完整 GC 与清单上报。
* **BuildKit 持久化缓存卷**：按 `(repo_id, platform)` 在 `cache_dir/buildkit/` 以非阻塞 `flock` 申请槽位 `state-<repo_id>-<platform>-<slot>.lock`，挂载带 `dev.kiln.buildkit-cache=1`（无 `dev.kiln.runner` 标签）命名卷 `kiln-bk-<repo_id>-<platform>-<slot>` 至 `/var/lib/buildkit`；job 结束删 daemon 容器与 socket 卷，刷锁文件 mtime 并释放槽位锁；复用已有卷启动/就绪失败时自动 `docker volume rm -f` 重建脏卷重试一次；空闲 GC 对超 12h 且拿到非阻塞 `flock` 的槽位执行 `docker volume rm -f` 并删锁文件。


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
* **原子安装、文件锁与只读预装回查**：下载校验 → `.extract-*` 解包 → 写 `.kiln-runtime.json` → 原子 `rename`（半成品永不命中）；同 digest 用 `rt/.locks/<digest>` `flock` 跨进程互斥（锁文件不删）；命中凭 `.kiln-runtime.json` 元数据复用（不重算目录内容，信任同 UID 缓存边界）并刷新 mtime，换源无需重下。当 `cache_dir != dir` 时，先查 `cache_dir/rt/<sha256>`，未命中则经 `toolchain.Lookup` 只读回查系统盘 `dir/rt/<sha256>`（校验 `.kiln-runtime.json` 与摘要后只读复用，不加锁、不改 mtime、不入缓存清单与 GC），仍未命中才安装至 `cache_dir/rt/<sha256>`。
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
  * 流程：**后台下载并流式核对 sha512（上限 512 MiB）+ `version` 自检** → **本地排空（不改 Server drain，等在途 job 结束）** → **原子写 `trial{version, boots: 0}` 交回启动器（Unix `exec` / Windows 退出码 `75`）** → **启动器 `boots+1` 拉起试用版** → **新版本完成 Authenticate + 首次空 Acquire 晋升 `current`、旧版降 `previous`、删多余版本**；
  * **核对失败分类**：integrity/包内容或 `version` 自检不符则写入 `failed`；自检 `exec` 遇 `ETXTBSY` 重试仍失败则仅结束本轮、不写 `failed`。
  * **自动回滚**：启动失败、被拒、崩溃或 10 分钟未确认则非 0 退出，连续 **3 次**自动回滚 `current` 并记 `(version, generation)` 为 `failed`。
* **逃生开关**：前台 `run` 或 `config.toml` 设 `upgrade = false` 仅上报 `manual`、不切换；不自动升级，坏版本隔离在单台机器。
