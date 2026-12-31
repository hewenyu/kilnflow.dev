# Agent Note: 简化 D9 Step 内 Git 凭据通道为 job 级 credential-store，并同步产品边界

Status: implemented

confirmed_decision: D9, C14, C16

## Problem

Kiln 此前在 CI Runner 中沿用了已退役 AI 沙箱（`kiln-orca`）的 Step 内 Git 防逃逸体系：通过 `GIT_EXEC_PATH` 全量镜像、`argv[0]=git-remote-http(s)/ftp(s)` 传输劫持、AF_UNIX 长连接按传输开闭状态机、130+ 行容器 shell `eval` 脚本与 `.netrc` 正则冲突扫描，为单次 `git` 传输签发/吊销凭据。这套机制超过 1,800 行代码且将 OCI 鉴权限死在 Linux 静态链接同核容器，而 Kiln 按 C2 只服务自有私有仓库（代码可信），并不需要对抗恶意 step 逃逸。

同时，合并队列关闭关联 issue 时额外发送装饰性评论增加了无幂等键外部写状态（`commenting`）；产品边界（国际开源与双语、`CLI >= Web` 控制面、Dashboard 按台升级刚需与自动回滚非刚需）也需同步落入长期决策。

## Decision

1. **收口 D9 Step 内 Git 鉴权**：保留 `fetchSource` 与 `submodules` 的操作级短期只读 token（拉完立刻 `RevokeGitToken`），保持 `runner.v1` `IssueGitToken`/`RevokeGitToken` wire 兼容。删除 `GIT_EXEC_PATH` 镜像、`gitremote.go`（及 `kiln-runner` 的 `GitCommand` 入口）、AF_UNIX `gitChannel`、容器 shell `eval` 脚本与 `.netrc` 扫描；改为在 `setupGit` 签发 job 级单仓只读 token，写入 attempt 私有目录的 `0600` 凭据文件（`work/<attempt>/git/credentials`），经标准 `GIT_CONFIG_COUNT`/`GIT_CONFIG_KEY_N`/`GIT_CONFIG_VALUE_N` 精确绑定 `credential.<scheme>://<host>.useHttpPath=true` 与只读 `git credential-store --file=<credPath> get`（忽略 `store`/`erase` 避免 `:ro` 挂载报错及瞬时 401 误擦除），OCI 以只读挂载 `/kiln/git/credentials`；`cleanup` 立刻删文件并吊销全部 token。
2. **精简合并队列关 issue 状态机**：去掉关闭 issue 前的装饰性留言，直接执行 `pending → closing → closed`，保留对升级前遗留 `commenting` 行的兼容处理且不改数据库迁移。
3. **同步产品边界（C14、C16）**：明确面向国际开源用户保留双语 i18n 与 `page/`、`AdminService` + `cmd/kiln` 作为 AI Agent 完整控制面（`CLI >= Web`）、Dashboard 按台升级为刚需（自动回滚非刚需）。

## Alternatives considered

- **继续保留 AF_UNIX 凭据通道与 `GIT_EXEC_PATH` 镜像**：维护成本高，且容器内强依赖 Linux 静态链接 `kiln-runner` 与 POSIX sh 镜像脚本，在 macOS/Windows Docker 及极简镜像下均不可用，收益与 C2 信任模型不匹配。
- **使用自定义脚本型 `credential.helper` 或按 host 注入 `http.extraHeader`**：自定义脚本在 Windows/OCI 下引入 shell 兼容风险；全局 `http.extraHeader` 无法区分同主机其他未授权仓库。Git 2.x 原生内置 `git credential-store` 配合 `useHttpPath=true` 与仓库级绑定兼顾跨平台零依赖和单仓隔离。
- **在合并队列关 issue 时保留留言作为可选开关**：GitHub 时间线已原生展示合并 PR 引用，额外开关增加配置与状态机复杂度。

## Consequences

- Runner 删除约 1,800 行凭据包装与容器脚本代码，OCI 凭据不再受限于 Linux 同核静态二进制，Linux/macOS/Windows 共享同一套 `git credential-store` 机制。
- Step 内 token 生命周期由“单次 git 传输”放宽为“单个 job 执行期”，token 仅存 `0600` 私有文件且不进环境变量与日志，job 结束（含失败/取消/保留工作区）即删文件并调用 `RevokeGitToken`，Server 侧 `AttemptEnded` 与到期时间继续兜底。
- 合并队列关 issue 少一次无幂等键外部写调用，兼容升级前在途 `commenting` 状态。
