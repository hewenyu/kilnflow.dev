# Agent Note: 原生支持 Windows CI Runner 与四大工具链，不依赖 WSL 或符号链接特权

Status: implemented

confirmed_decision: C7

## Problem

Kiln 仅提供 `darwin` 与 `linux` CI Runner，Windows 产物只能靠交叉编译产出，无法在真实 Windows 宿主上执行原生构建、测试（含 NTFS 路径、Win32 API、PowerShell 行为）或验证 Windows 发行包。Windows 缺少 POSIX `execve`、`flock`、进程组信号与非特权符号链接，沿用 Unix 实现会导致服务托管、双版本自升级、进程树清理、按操作 git 凭据隔离及四大内置工具链（Go、Node、pnpm、Bun）无法开箱运行。

## Decision

经用户确认更新 `C7`：CI Runner 原生支持 `windows/amd64` 与 `windows/arm64`（`host` executor），四大内置工具链同步覆盖 `darwin`/`linux`/`windows`，同时保留交叉编译能力。将 `golang.org/x/sys` 提升为直接依赖，用于调用 Windows Service SCM、Job Object、文件锁与控制台事件 API，全程保持零 `unsafe`（不放宽 `internal/archtest` 的 `unsafe` 限制）。

具体设计：

- **服务托管与无 `execve` 自升级**：通过 Windows Service SCM 安装开机自启服务 `kiln-runner`（延迟 5 秒故障重启、`Stop-Service` 优雅排空后以 0 退出不重启）。由常驻 `kiln-runner.exe launch` 作为 SCM 服务主进程监管子进程；需要切换版本时，工作进程本地排空并写 `trial` 状态后以约定退出码 `75` 退出，由常驻 `launch` 立即按最新 `state.json` 拉起目标版本，沿用连续 3 次未确认自动回滚机制。
- **进程树回收与默认 Shell**：`host` executor 在 Windows 默认使用 `pwsh`（另支持 `powershell`、`cmd`、`bash`、`sh`、`python` 及含 `{0}` 的自定义命令）。每个步骤挂入独立 Windows Job Object（配合 `KILL_ON_JOB_CLOSE` 与控制台中断宽限），取消或超时能回收全部孙进程，不引入 `unsafe`。
- **免符号链接特权的 git 凭据通道与工具链包装**：按操作源码凭据在 Windows 使用 `AF_UNIX` 域套接字承载通道，并额外检查 Windows 惯用的 `_netrc`（与 `.netrc`、`NETRC` 一同拦截认证冲突）；`GIT_EXEC_PATH` 镜像目录使用 NTFS 硬链接复制 `git-remote-*.exe` 并在同卷替换传输包装，四大工具链（`.zip` 归档）使用 `.cmd` 包装脚本与硬链接提供入口，无需开启开发者模式或管理员符号链接权限。
- **平台边界**：`container:` 保持仅限 `linux/*`；`toolcache.env` 保留变量检查大小写不敏感。

## Alternatives considered

- **使用 Windows 计划任务（Task Scheduler）托管 Runner。** 落选：缺乏原生服务状态查询、优雅停止控制、标准故障重启策略与 `Restart-Service` 运维体验，且难以与 `launch` 常驻监管模型配合。
- **要求通过 WSL2 或 Windows 容器运行 Runner。** 落选：引入额外虚拟化与镜像维护面，且 WSL2 属于 Linux 环境，无法执行真正的 Windows 原生构建与测试。
- **在 Windows 系统调用处放宽 `internal/archtest` 的 `unsafe` 限制。** 落选：会破坏仓库统一的内存安全守卫；直接依赖 `golang.org/x/sys/windows` 与 `golang.org/x/sys/windows/svc` 已能完整覆盖 SCM、Job Object 与文件锁能力。
- **依赖 NTFS 符号链接构造 `GIT_EXEC_PATH` 镜像与工具链 shim。** 落选：普通账号在未开启开发者模式时创建符号链接会失败，抬高部署门槛；NTFS 硬链接与 `.cmd` 包装在标准权限下即可工作。

## Consequences

- `kiln-runner`、`kiln`、内置工具链与自升级 npm 包（`@yuebanlaosiji/kilnflow-runner-windows-<arch>`）均覆盖 `windows/amd64` 与 `windows/arm64`。
- `golang.org/x/sys` 成为直接依赖；`internal/archtest` 继续保持严格零 `unsafe`。
- Windows Runner 需在本地 NTFS 卷上存放数据目录（以支持 `GIT_EXEC_PATH` 硬链接），使用普通账号执行 `enroll`，安装或卸载 Windows 服务时使用管理员 PowerShell。
