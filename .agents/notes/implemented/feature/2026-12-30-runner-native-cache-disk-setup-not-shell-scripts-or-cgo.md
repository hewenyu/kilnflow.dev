# Agent Note: Cache disk setup lives in pure-Go kiln-runner subcommand, not generated cloud startup scripts or CGO

Status: implemented

## Problem

在 `internal/cloud/gcp/startup.go` 中以字符串拼接生成数百行 Bash（含内嵌 Python/jq）与 Windows PowerShell 脚本存在根本性缺陷：

- **PowerShell 弱类型数组陷阱（Issue #88）**：Windows PowerShell 5.1 的 `Invoke-RestMethod` 解析 GCE `/instance/disks/?recursive=true` 多盘 JSON 数组并经 `@(...)` 包装后，管道内 `$_.index` 触发成员枚举返回数组，导致 `[int]$_.index` 抛出类型转换异常并降级跳过元数据校验。
- **跨平台不可测**：手拼字符串脚本无法通过 Go 编译器类型检查，也难以对多盘歧义、外盘卷标保护、探写重建、Docker `daemon.json` 合并等安全守卫做进程内确定性单元测试。
- **宿主机工具耦合**：Linux 脚本依赖镜像预装 `python3` 或 `jq` 合并 `daemon.json`，且启动脚本体积膨胀、难以跨云复用。

## Decision

将 Linux 与 Windows 缓存盘探测、初始化、自愈与 Docker `data-root` 配置统一收编为纯 Go（`CGO_ENABLED=0`）的 `kiln-runner prepare-cache-disk` 子命令（`internal/runner/cachedisk*.go`），`internal/cloud/gcp/startup.go` 精简为极简引导器：

- **纯 Go 强类型元数据查询**：跨平台共享 `net/http`（直连无代理、5s 超时、`Metadata-Flavor: Google`）与 `encoding/json` 解析 `[]gceMetaDisk`，自定义 `flexInt` 兼容 JSON number 与 string 类型的 `index`；元数据可用但无匹配 `deviceName` 时立即告警并跳过全部磁盘写操作，不可用时安全降级为严格本地筛选（`singleGCEDataDisk = false`）。
- **平台逻辑与 OS 适配分离**：Windows 与 Linux 的完整状态机与安全守卫沉淀在无构建标签的 `cachedisk_windows_logic.go`、`cachedisk_linux_logic.go`（抽象 `windowsDiskOps` / `linuxDiskOps`），在所有开发与 CI 平台上均可 100% 进程内替身单测。Windows 只读探测基于 `golang.org/x/sys/windows`（零 `unsafe`、`CGO_ENABLED=0`）调用 `DeviceIoControl`、`FindFirstVolume`、`GetVolumeInformation`、`GetLogicalDrives` 解析磁盘/分区/卷信息，破坏性写操作由极薄适配层隔离；Linux 经无 shell 的 `exec.CommandContext` 调用标准块设备工具，并用纯 Go `encoding/json` 原子合并 `/etc/docker/daemon.json`，完整保留预烤镜像快路径与启动失败清空重试自愈。
- **安全回退契约与平滑升级**：`prepare-cache-disk` 成功时仅向 stdout 输出 `KILN_CACHE_DIR`，全部告警写 stderr；所有可降级错误均以退出码 0 留空 stdout 安全回退系统盘。云启动引导器先用 `kiln-runner prepare-cache-disk -h` 探测已装版本，不支持且配置了 `runner_download_url` 时自动下载覆盖最新版，否则告警降级系统盘，兼容既有旧版预烤镜像。

## Alternatives considered

- **在 `startup.go` 中修补 PowerShell 数组解包**：落选；只能局部修补单个表达式，无法根治 PowerShell 弱类型行为、内嵌 Python/jq 依赖及脚本无法在 Go 中单测的结构性债务。
- **引入 CGO / C++ 或自编 Windows DLL 调用 Win32 / VDS COM**：落选；破坏 Kiln 全 6 平台 `CGO_ENABLED=0` 单二进制交叉编译与零外部构建工具链约束，大幅增加 Windows/Linux/macOS 发布复杂度。
- **在 `internal/runner` 下新建独立子包承载缓存盘逻辑**：落选；缓存盘准备仅服务 `kiln-runner` 子命令，放在 `internal/runner/cachedisk*.go` 即可复用现有 `runnerkit` 与依赖边界，避免无谓增加包与架构映射负担。

## Consequences

- `kiln-runner` 新增无状态子命令 `prepare-cache-disk`（不读 `config.toml`），全 6 平台继续保持 `CGO_ENABLED=0` 零 `unsafe` 单二进制构建。
- `internal/cloud/gcp/startup.go` 缩减为极简引导器，后续新增其他云厂商驱动时可直接复用同一 `prepare-cache-disk` 契约。
- Windows 与 Linux 缓存盘状态机及 GCE 多盘元数据解析均具备全平台可运行的进程内替身单测，彻底消除 Issue #88 同类弱类型回归。
