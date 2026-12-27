# Agent Note: 原生支持跨平台 C++ 工具链、声明式 MSVC 与子模块检出及复合后缀打包，不内置巨型编译器包也不新增发布目标

Status: implemented

confirmed_decision: C7

## Problem

Kiln 仅内置 `go`、`node`、`pnpm`、`bun` 四类 runtime，在构建和打包 C++ 仓库时存在四处断点：

1. 缺少跨平台的 C++ 构建与编译缓存工具链（`cmake`/`ctest`/`cpack`、`ninja`、`sccache`），也缺少在 `.kiln/runtimes.toml` 直接固定无原生清单文件工具版本的能力；
2. Kiln 不运行 `uses:` 且无跨 step 的 `$GITHUB_ENV`，Windows `host` executor 净化环境时未透传 `CommonProgramFiles`/`ProgramW6432` 等 VS/SDK 变量，也无法在 PowerShell step 中声明式激活 MSVC（`cl.exe`/`link.exe`/`INCLUDE`/`LIB`）；
3. 源码检出跳过 Git Submodule 且工作区不含 `.git`，大量依赖子模块的 C++ 仓库默认检出为空目录；
4. `release.assets` 的 `archive: none` 用 `path.Ext` 拼后缀，会把 CPack 产物（`.tar.xz`/`.tar.gz`/`.dSYM.tar.gz`）和 Linux 版本化动态库（`libfoo.so.1.2.3`）截断为 `.xz`/`.gz`/`.3`，并在 `name` 自带后缀时重复拼接。

## Decision

经用户确认更新 `C7` 并保持 `C4` 四类发布目标不变：

- **内置 `cmake`、`ninja`、`sccache` runtime 与 `[versions]`**：不把数 GB 的 GCC/Xcode/MSVC 编译器塞进 runtime，编译器继续由宿主机（Xcode/MSVC）或固定 digest 容器镜像提供；内置 `cmake`（macOS 前置 `CMake.app/Contents/bin`，Linux 拒 `/musl`）、`ninja`（`Strip: 0`，无上游清单时由 `kiln runtime lock` 计算 SHA-256 锁定）、`sccache`（Linux 静态 musl 兼容 glibc/musl），同步接入 `[runtime_sources]` 与 `kiln-runner enroll`。`.kiln/runtimes.toml` 新增 `[versions]`，支持从 `CMakeLists.txt`（`cmake_minimum_required`）与 `CMakePresets.json` 推导最低版本；无声明的 `ninja`/`sccache` 沿用已有 lockfile 或取最新正式版并锁定。
- **Windows 声明式 `msvc` 与环境透传**：`proc_windows.go` 补齐 `CommonProgramFiles*`/`ProgramW6432`/`PROCESSOR_ARCHITEW6432`；`toolcache` 拦截 `INCLUDE`/`LIB`/`LIBPATH`/`CL`/`_CL_`/`LINK`/`_LINK_` 等编译器注入变量。新增 job 字段 `msvc`（支持布尔/架构简写/映射及 `msvc: ${{ matrix.os == 'windows' }}` 表达式）与调度能力 `CapMSVC`；Windows Runner 经 `vswhere.exe` 或标准目录定位 `vcvarsall.bat`，在 `toolchain.ApplyEnvWithSep` 之前合并 MSVC 环境，确保锁定的 `cmake`/`ninja`/`sccache` 在 `PATH` 中优先于 Visual Studio 自带旧版工具。
- **声明式 Git Submodule 安全检出**：新增 job 字段 `submodules`（`false` | `true` | `recursive`），计入 `action_key`。Runner 直接从 bare 镜像读取 `.gitmodules` 并以纯 Go 防注入解析（拦截 `-` 开头、反斜杠与越界路径），将同主机 SSH 地址自动改写为 HTTPS，禁止 HTTP 仓库拉取 `file://`/`ext::`；授权仓库（任务仓库或 `job.repositories`）走 `<repo_id>-sub-auth-<hash>.git` 并按操作签发/吊销只读 token，公开或未授权仓库走隔离的 `<repo_id>-sub-pub-<hash>.git` 无凭据拉取，防止同机未授权任务借缓存旁路；全过程经 `os.Root` 写入并限制递归深度与环路。
- **复合后缀与版本化动态库打包修复**：`archive: none` 保留 `.tar.gz`/`.tar.xz`/`.tar.zst`/`.dSYM.tar.gz`/`.dSYM.zip` 与 `.so.<digits>` 完整后缀，忽略非 `.so` 版本号二进制末尾纯数字段，并对 `name` 已包含同后缀的情况去重。

## Alternatives considered

- **内置 LLVM/Clang 或 MinGW/MSVC 巨型编译器 runtime。** 落选：单平台体积动辄数 GB、压缩格式与系统库耦合强，且宿主机 Xcode/VS Build Tools 与固定 digest 容器镜像已能稳定提供编译器。
- **让 Windows C++ workflow 在每个 step 手动调用 `cmd` + `vcvarsall.bat`。** 落选：与 Kiln 默认 `pwsh` shell 及多 step 写法冲突，且缺少调度期 `CapMSVC` 过滤，容易把任务派给未装 VS Build Tools 或旧版 Runner。
- **所有仓库共用同一份按 URL 哈希命名的子模块 bare 镜像。** 落选：授权仓库拉下的私有子模块 commit 会被同机未声明 `repositories` 的任务命中本地缓存绕过权限，必须按 `repo_id` 与 `auth`/`pub` 双桶隔离。
- **新增 Conan/vcpkg 私有源或 APT/Yum 发布目标。** 落选：保持 `C4` 发布边界精简，现有 `release.assets` + GitHub Release / HTTP Uploads / OCI 镜像 / npm 已覆盖二进制、SDK 与 CPack 安装包。

## Consequences

- `proto/kiln/runner/v1/runner.proto` 追加 `Source.submodules`（`7`）与 `JobSpec.msvc`（`29`），兼容旧版字段；旧版 Windows Runner 不上报 `msvc` 能力，不会误领 `msvc` 任务。
- Windows Runner 安装 Visual Studio C++ Build Tools 后自动具备 `msvc` 能力；Linux 容器若基于 Alpine/musl 仍可直接安装静态 `sccache`，`cmake`/`ninja` 需使用 glibc 镜像或镜像内自带版本。
- 子模块 bare 镜像命名沿用 `<repo_id>-sub-*`，自动归属 `repo_id` 接受 12 小时 GC 与 `kiln runner cache purge --repo` 管理。
