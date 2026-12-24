# 08 [K-ORCA] Orca 执行节点、`kiln-orca` 连接器、工具链与按操作 git 凭据

* **关联红线**：Git `AGENTS.md` C10、C15、C20
* **依赖规格**：[02 [K-ARCH-01]](02-arch.md)、[05 [K-CI-STORE]](05-ci-store.md)、[07 [K-AI-CORE]](07-ai-core.md)
* **旧章节映射**：`PLAN §33`、`docs/design/git-credentials-per-operation.md`（第 3–5 节）、`§25.2` 对应差异

> **导读与核心不变量**： AI 执行节点由常驻的 **Orca Server** 与 TypeScript 连接器 **`kiln-orca`** 组成。Orca 拥有 Agent 会话、worktree 与多 Agent 编排权威；Kiln 拥有业务任务、租约、凭据与验收权威。
>
> 1. **只走有文档的** **`orca … --json --full`**：连接器不读 Orca DB、不调私有 RPC、不含 Agent 适配或终端屏幕解析。
> 2. **Agent 统一入口**：Agent 仅通过 `kiln-orca task …`（含 `done`、`exec`、`doc`、`ci`）与 Kiln/Orca 交互，连接器不冒充 Agent 发 `worker_done`。
> 3. **工作区用完即回收**：结果确认、Agent 停止、终端释放后回收工作区、临时检出与本地分支，未推送改动照样回收并在日志写明。
> 4. **按操作签发 git 凭据**：执行机零个人 git 凭据，每个网络操作独立签发单仓库短期 token，结束即吊销。


---

## 1. 连接器分层、数据目录与服务化（原 §33.1–33.3）

* **代码与分发**：`kiln-orca/`（TypeScript，pnpm + vitest），分为宿主无关的 `core/` 与外壳 `host/`（预留未来转为 Orca 插件），发布为 `@yuebanlaosiji/kilnflow-orca`，随 `optionalDependencies` 带入同平台 `kiln-runner` 二进制供受管理工具链调用。不自升级，用户用 `npm` 升级。
* **数据目录与单实例**：默认 macOS `~/Library/Application Support/kiln-orca`、Linux `$XDG_DATA_HOME/kiln-orca`（`--home` / `KILN_ORCA_HOME` 可配，支持同机多目录分别跑审计与开发节点）。服务标识严格绑定规范化数据目录，重注册改名不变；单实例锁 `run/kiln-orca.pid` 通过临时文件 `link` 原子创建与接管。
* **单写入者文件约定**：`config.json`、`state.json`（0600，仅 `enroll` 写）、`mailbox.json`（仅持锁连接器写）、`keys/node.ed25519`、`revoked`（按 `runner_id` 生效）、`drain`、`journal/`、`inbox/`、`tasks/`、`repos/`（或 `clone_root`）、`toolchains/`、`docker/`、`logs/`（7 天按日轮转，服务输出自动归档截断）。
* **外部输入硬上限**：报告文件 1 MiB、命令 stdout/stderr 16 MiB、工具 socket 请求 64 KiB / 回复 4 MiB；不调 `process.exit` 截断管道。
* **吊销处理**：任何 RPC 或重认证收到 `RUNNER_REVOKED` 时立即停领、写 `revoked`、按失效停止在途 Agent、释放终端并回收测试服务，全清完以退出码 0 退出（服务管理器仅非 0 重启）。


---

## 2. Orca 交互、邮箱、恢复与工作区回收（原 §33.4、§33.10）

### 2.1 就绪检查与版本门禁

* 最低支持 Orca 版本 **`1.4.258`**，所有 orchestration 命令强制带 `--json --full` 并显式指明 `--from` / `--terminal` / `--run`（消除调用方推断，且调用前清理 `ORCA_AGENT_SESSION_ID`）。
* 领取前同时就绪：Orca 可达且版本达标、邮箱终端存活、任务 Agent 已安装、需要测试服务时专用无凭据 `DOCKER_CONFIG` 与 Compose 可用、需要工具链时 `kiln-runner toolchain` 就绪、`journal/` 可写且无损坏记录、`running < capacity`。

### 2.2 邮箱终端与消息不丢

* 连接器在专属空仓库 `kiln-orca/` 中维护一个邮箱终端并绑定节点唯一 Run；**存活仅看** **`terminal.connected == true`（忽略** **`orphaned`）**，防止后台无窗格终端被反复重建；周期清理同仓库内多余的旧“kiln-orca 邮箱”终端。
* 邮箱循环用 `orca orchestration check --wait --timeout-ms 300000 --retry-request <UUID>`，请求参数先落盘 `mailbox.json` 再发出，崩溃/断连后同参数重放不丢 `worker_done`；优先过滤 `_orcaLifecycleRejection` 被拒消息，并按三类区分 `escalation` 与 `question`：


  1. **致命运行中断**（`turnOutcome === 'failure'` 或 `stopReason` 为 `needs-input` / `exited` / `lost`）：不发 `orca.reply`，经节点 `Redactor` 脱敏限长后原子落盘 `inbox/<dispatch>.abort.json`（保留首次根因）；任务直接以 `Outcome.FAILED` + `ai.runtime` 走统一收尾（不触发本机 30 分钟 Agent 退避，开发已领取且确认停止时照常推 checkpoint），避免空等至超时；
  2. **`stopReason === 'finished'`** **及未知** **`stopReason`**：仅记日志继续等待，不中止、不回复；
  3. **普通** **`question`** **与无停止/失败标记的主动** **`escalation`**：自动回复“无人值守，自行决定并记录在报告中”。 （同 `dispatchId` 的 `worker_done` 与 `abort` 写入/读取由 `dispatchLock` 串行且 `worker_done` 优先。）

### 2.3 任务执行、三步落盘与崩溃恢复

1. **准备**：按仓库加锁维护共享 clone（`<clone_root>/<repo_id>/<name>`，仅对 `bad object worktrees/*/HEAD` 重试 5×200ms），准备受管理工具链、按需拉起临时 tmpfs PG/Redis Compose 项目（项目名含数据目录标识，防同机多节点互删），写任务目录 `tasks/<attempt>/`。准备和启动时向 Orca 重新确认 clone 的仓库 ID，不沿用进程内可能失效的缓存。
2. **启动**：仓库锁内写启动幂等键（UUID）进 `journal/<attempt>.json`，调用 `worker-start --retry-request <UUID> --worktree new-top-level --name kiln-a<attempt>-e<epoch> --comment kiln:attempt=...;epoch=...;task=...;kind=<review|develop>`。明确的仓库登记错误记为 `infra.orca`，不让 Agent 退避。
   * 审计 worktree 建在 `base_sha`（防止加载 PR head 的 `AGENTS.md`），开发建在目标起点 `sha`。
3. **执行与结束**：5 秒心跳续租（10 分钟无成功心跳判 `infra.disconnected`）；收到 `worker_done`（或 `worker-show` 兜底发现退出）后立即 `worker-release` 释放终端、记 `finishing`、再校验与交付；**三步依次落 journal**：结论 → 推送交付/checkpoint → Complete 请求，崩溃重启按 journal 幂等续做而不重复校验。
4. **启动未知、停止未确认与崩溃恢复红线（绝不重复启动、绝不提前释放槽位）**：
   * **启动顺序语义**：仓库锁内写入 `startRequestId`（UUID）至 journal → 复核停止/取消状态 → 实际发出 `worker-start`；
   * **已有** **`dispatchId`**：崩溃恢复后仅恢复观察与收尾，绝不重发启动；
   * **仅有** **`startRequestId`** **而无** **`dispatchId`（启动结果未知）**：只允许调用 `orca orchestration request-show --request <UUID> --json` 查证；普通的 `absent`、超时或查询失败**不能证明 Orca 未启动**，一律按 `infra.lost` 结束、**绝不再启动第二份**；
   * **停止未确认继续占容量**：向 Agent 发出停止后若未获确认（`stopping` / `stop_unknown`），**继续计入节点占用槽位**并持续重试停止，绝不提前释放容量或回收工作区；只有 Agent 确认停止并进入 `releasing` / `reclaiming` 后才不再占容量（且 `release_unknown` 不视作已释放）。
5. **损坏 journal 处理**：任一损坏文件按占用 1 槽位计入 `running` 并进入 standby、不删文件不自动回收，日志与 `doctor` 指明文件交人工确认。

### 2.4 终端释放与工作区回收（O5）

* `--worktree new-top-level` 的终端默认 keep-open，必须由连接器显式 `worker-release`；结果不明记入 `releasing`（不占容量，每分钟重试，12 小时放弃）。
* **工作区回收**：仅在结果了结（Complete 确认或 attempt 失效/吊销）、Agent 确认停止、终端确认释放后触发（失败转 `reclaiming`，不占容量，每分钟重试，12h 放弃）：
  * 严格多重证据核验归属（所属 clone、Git worktree、备注匹配、名称匹配）；按 `repo list` 查找 clone，不沿用失效的仓库 ID；
  * 删除前核对无挂在界面窗格的活跃终端（`connected && !orphaned`）且全部 Orca Run 中无未释放 worker；
  * 删除前在日志记录未推送改动摘要（开发有未推改动记 warn 照样回收）；
  * **先脱离并删本地分支，再删临时检出** **`tasks/<attempt>/head`** **与 Orca 工作区**（`orca worktree rm`，仅确认脏工作区才 `--force`）；每小时另有有界历史残留回收（每轮最多 10 个，须 1 小时无活动且证据齐全）。


---

## 3. Agent 工具集与 `airunner.v2` 协议（原 §33.5–33.6、§33.9）

* **协议版本**：由 `agentcfg.AIProtocol` 定义，`kiln-orca/src/core/node.ts` 的 `protocolVersion` 与它一致；Server 只给上报当前版本的节点派任务。
* **`kiln-orca task <命令>`**（经本机 unix socket，按 attempt 校验；退出码 `0` 通过、`1` 失败/需修正、`2` 不适用、`3` 领取冲突重选）：
  * `info`：任务目录、阶段、剩余时间；
  * `check-report` / `claim`（回复落 journal 防重）/ `deliver`：校验报告与 git 状态；
  * `exec -- <命令>`：注入受管理工具链 `PATH`/`GOROOT`/`GOTOOLCHAIN=local` 与按操作只读 git 凭据环境；
  * `done --outcome succeeded|failed [--summary]`：先复用校验，再记请求 UUID，在 **Agent 自己的进程内**（继承 `ORCA_*` 环境、不带 `--from`）调用 `orca orchestration send --type worker_done`；
  * `ci [--sha]`：经 `GetVerification` 只读查询最新 CI 验证状态与失败日志尾部（单 job 16 KiB，总上限 128 KiB，过保留期返回 `log_expired`）。


---

## 4. 受管理工具链（原 §33.12）

* `.kiln/agent/config.yml` 的 `requirements.tools`（`go`/`node`/`pnpm`/`bun`）按任务 commit 的 `.kiln/runtimes.lock` 在规划期解析为多平台 `platform_tools` 冻结进 spec，领取时下发匹配节点平台的一份。
* 连接器调用随包安装的 `kiln-runner toolchain info|ensure|gc`（不读 CI Runner 配置、不连 Server），与 CI Runner 共用 `internal/toolchain` 全部下载、sha256 校验、原子安装、flock 并发锁与 30 天 / 容量回收规则，目录独立在 `<数据目录>/toolchains/<digest>/`。


---

## 5. 按操作签发 git 凭据（原 §33.13）

执行机不放个人 GitHub 凭据，每枚短期 installation token 仅归属一次网络操作与单个仓库、不续签、结束即吊销：

| 操作  | 持有者 | 权限与仓库 | 回收时机 |
|-----|-----|-------|------|
| 准备仓库（clone / fetch） | 连接器 `prepareClone` | `contents: read`，任务仓库 | 准备返回即关闭 |
| Agent 的 HTTP(S) git 传输 | `task exec` 传输包装到连接器的 socket 连接 | `contents: read`，任务仓库或 `requirements.repositories` 之一 | 包装退出/连接断开即关闭 |
| 推送 attempt 分支（交付 / checkpoint） | 连接器 `push` | `contents: write`，任务仓库（仅开发） | 推送并 `ls-remote` 确认后关闭 |
| 推进正式分支、写 PR | Server | `contents: write` / `pull_requests: write`，任务仓库 | 该组写操作返回即吊销 |

* **Server 内存登记（`internal/server/gitcred`，AI 与 CI 共用）**：键 `(领域, attempt, epoch, op_id)`；同 `op_id` 仅在 Server wire `UNAVAILABLE` 时重放返回同一枚，关闭和 attempt 失效为终态；交出前数据库复查 attempt/租约/节点状态并落盘审计日志 `ai.credential.issue`（仅记指纹）；attempt 结束或 AI sweeper 周期对账后后台并发吊销（30s 上限）。
* **连接器与 Agent 护栏**：
  * clone 本地配置对任务仓库主机设 `quit=1` helper 且置空 `http.<url>.extraHeader`，写入 `kiln-orca` git 身份；连接器自身网络 git 彻底隔离宿主配置与 netrc；推送前 `ls-remote` 防后缀 ref 误推，按 `git push --porcelain` 区分明确拒绝与结果未知；本地对象检查 `cat-file --batch-check` 只认 `missing` 行（命令出错直接抛出，不当作缺失）；
  * `task exec` 按 Agent 环境 PATH 上的 git 建 `GIT_EXEC_PATH` 镜像，并在已有 `GIT_CONFIG_COUNT` 后追加条目（原值非法时不篡改、保留 git 原生拒绝）；传输包装对所有 HTTP(S) 传输做三项认证冲突检查（URL 用户信息、`-z` 原始值非零长度的 `http.extraheader`——仅零长度清空、libcurl 读到的各 netrc 含主机名或 `default`；netrc 以 `O_NONBLOCK` 读且限 1 MiB / 超时 / 非普通文件按无法检查的冲突拒绝）；`NETRC`、`HOME`、`XDG_CONFIG_HOME` 与 `git --exec-path` 助手路径按原始分量拼接（`joinRaw`），**不经** **`path.join`** **提前词法规整**，确保检查与 git/libcurl 打开同一文件；依赖仓库以大小写不敏感模式写入 `GOPRIVATE`；
  * 所有签发到的 token 登记至节点 `Redactor` 在日志/输出中实时脱敏；socket 路径受 `sun_path` 长度限制（macOS 104 / Linux 108 字节）。
* **已知剩余风险**：Agent 与连接器同用户完全权限，以上属于护栏而非强隔离沙箱；未吊销的 token 以 \~1 小时自然过期兜底；“由 Server 代理推送 bundle”留作远期选项（见 `workbench/Proposals`）。
