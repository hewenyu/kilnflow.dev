# Kiln（kilnflow.dev）

自研的自托管 CI，替代 GitHub Actions 构建、测试和发布 Go / TS 二进制与 runtime。品牌名 **Kiln**：二进制 `kiln-server`、`kiln-runner`（CI Runner）、`kiln`（CLI），AI 执行节点的连接器 `kiln-orca`（npm 包），仓库配置目录 `.kiln/`。

本文件是 Codex、Claude Code 等 AI 工具和人共用的唯一项目说明（`CLAUDE.md` 只有一行 `@AGENTS.md`）。每条规则一到三行，细节在它链接的文档里。

## 1. 先读什么

| 要做的事 | 读 |
|---|---|
| 了解设计、找 `PLAN #x.y` | [docs/PLAN.md](docs/PLAN.md)：`docs/spec/` 规格目录与 `PLAN #x.y` 映射；改 `internal/` 前先读 [docs/spec/02-arch.md](docs/spec/02-arch.md) |
| 为什么这样设计、否决过什么 | [.agents/notes/](.agents/notes/README.md) |
| 写文档 | [docs/AGENTS.md](docs/AGENTS.md) |
| 写 workflow、查表达式与上下文 | [docs/WORKFLOW.md](docs/WORKFLOW.md) |
| 部署、配置、使用 | [docs/DEPLOY.md](docs/DEPLOY.md) |
| HTTP 上传协议 | [docs/UPLOAD-PROTOCOL.md](docs/UPLOAD-PROTOCOL.md) |
| 审计标准（也是写代码的标准） | [.kiln/agent/review.md](.kiln/agent/review.md) |
| AI 开发任务说明 | [.kiln/agent/development.md](.kiln/agent/development.md) |
| 贡献流程 | [CONTRIBUTING.md](CONTRIBUTING.md) |
| Dashboard 产品与设计 | [PRODUCT.md](PRODUCT.md)、[DESIGN.md](DESIGN.md)、[docs/I18N.md](docs/I18N.md) |
| 进行中的工作 | `gh issue list` |

## 2. 已确认的决定

改动不能违反这些决定。下面是索引，完整正文只在 [docs/decisions.md](docs/decisions.md)；判断一个改动是否违反时读正文。要改先和用户确认，再同时更新正文和本索引；AI 开发在 PR 的决策记录中声明 `confirmed_decision`，这样的 PR 会暂停（`kiln:hold`）等用户确认（C21）。

- **C1** Server 在公网小 VPS，Runner 在家里或云上，只发出站连接。
- **C2** 只服务自有私有仓库：只接受自己账号或组织的安装，fork PR 一律丢弃，不提供开关。
- **C3** PR 构建 head commit，不构建 `refs/pull/N/merge`。
- **C4** 发布目标只有 GitHub Release、npm、容器镜像、HTTP 上传，全部由 Server 执行；不用 SSH，不做 S3。
- **C5** Kiln 用 Kiln 构建、测试、打包和发布自己。
- **C6** Runner 的网络连通性由部署方保证；Kiln 不内置公共镜像列表或运营中转，只按部署方在本机配置的代理或下载源端点取包并用锁定摘要校验。
- **C7** 主要语言 Go 和 TS（Node / Bun / pnpm），Windows 产物交叉编译。
- **C8** 只做 CI，不做 CD，不提供审批或人工门禁。
- **C9** Environment、变量、secret 全在 Kiln 中配置，不用 GitHub Settings。
- **C10** 过程数据只保存 12 小时（服务日志 7 天），只长期保留结果；装好的 runtime 是工具，按版本复用，AI 执行节点同样按 lockfile 准备。
- **C11** 管理员与其 GitHub 账号是同一人，绑定后 GitHub 登录即管理员。
- **C12** 默认事件驱动，不在启动或定时全量扫描。
- **C13** 只写单元测试和模块功能测试，不写端到端测试；外部系统用进程内替身。
- **C14** Dashboard 用 GitHub 风格，React + `@primer/react`，内嵌在 kiln-server。
- **C15** AI 任务由常驻的 Orca 经连接器 `kiln-orca` 执行；审计 AI 开发 PR 的 Agent 不能是开发时用过的 Agent；git 凭据由 Server 按操作签发、用后吊销；PR 只由 Server 创建；Agent 只通过 `kiln-orca task` 交互。
- **C16** Runner 升级包发布到公开 npm，不签名；管理员按台升级，本地留两个版本可回滚；Server 手动换镜像。
- **C17** 合并队列由 Kiln 自己实现，不用平台的 merge queue / auto-merge；每个仓库一个执行者，每次按最新状态重新判断。
- **C18** 经 PR 合入发版分支的 commit 由 Server 按 `.kiln/merge.yml` 打 tag 并规划发布；开启 `auto` 的仓库在验证和 AI 审计通过后自动入队。
- **C19** 需要排队、互斥的场景沿用合并队列的做法（状态在 Postgres，每个对象一个执行者）；没有幂等键的外部写操作先写意图、最多尝试一次。
- **C20** CI 与 AI 在领域上彻底分开：各自的表、调度、生命周期和协议，只共用代码层面的机制。
- **C21** AI 开发的设计由开发 Agent 自己完成，一个 PR 完成不了时先交付设计 PR；只有影响已确认的决定时 PR 暂停，由人确认。
- **C22** 领取（Native）或预留（托管）即 `running`：同一事务中选中、`epoch+1`、创建 attempt，两者走同一个调度核心。
- **C23** AI 开发同一个仓库按完整工作项串行、跨仓库并行；Server 记录的工作项 PR 冲突或审计不通过时自动返修原 PR，第三方 PR 由提交者处理。

## 3. 代码地图

| 位置 | 内容 |
|---|---|
| `cmd/` | `kiln-server`、`kiln-runner`、`kiln` 三个入口 |
| `internal/server/` | Server 组装层（跨领域接口在这里接线）；按领域分为 `ci/`、`ai/`、合并（`mergequeue`、`autotag`、`mqevents`）和共用（`store`、`outbox`、`runnerauth`、`gitcred` 等） |
| `internal/server/ci/` | CI 领域：`engine`（状态机与执行）、`planner`（规划）、`publish`（发布）、`runnerapi`、`cistore`、`scheduler`、`managed`（托管池）、`cicheck`、`retention` |
| `internal/server/ai/` | AI 领域：`review`（独立审计）、`aidev`（开发工作项与返修）、`aiprompt`、`aispec` 等 |
| `internal/runner/`、`internal/runnerkit` | CI Runner；它的配置、注册、认证、日志上传、升级、服务安装 |
| `kiln-orca/` | AI 执行节点的连接器（TypeScript）：`src/core/` 协议、领取、执行状态机、恢复、交付校验，`src/host/` 服务、配置、本机工具 |
| `internal/archtest` | 领域边界检查（依赖、表归属）；新包、新表要先在这里归类 |
| `internal/workflow`、`expr`、`actionkey` | workflow 解析、表达式、action key |
| `internal/github`、`forge` | GitHub 客户端；平台接口（合并队列只依赖它） |
| `internal/agentcfg`、`aireport`、`devreport`、`mergecfg` | `.kiln/agent/config.yml`、AI 审计报告、AI 开发的选题和交付报告、`.kiln/merge.yml` |
| `internal/npm`、`oci`、`upload`、`release` | 发布协议与打包 |
| `internal/cloudbuild` | Google Cloud Build 客户端（托管池的 Provider 用） |
| `internal/upgrade`、`toolchain` | Runner 自升级共用部分；runtime |
| `proto/` → `gen/` | CI Runner（`runner.v1`）、AI 执行节点（`airunner.v2`，Go 与 `kiln-orca/src/gen` 的 TS）、Admin API |
| `migrations/` | Postgres 迁移，启动时自动执行 |
| `web/` | Dashboard 前端（Vite + TS + pnpm） |
| `.kiln/` | Kiln 自己的 workflows、`merge.yml`、`agent/`（审计、开发的配置和说明） |
| `docs/`、`.agents/notes/` | 现状文档（[docs/AGENTS.md](docs/AGENTS.md)）；决策记录（[README](.agents/notes/README.md)） |
| `scripts/governance/` | 文档与决策记录的检查脚本及其配置 |

## 4. 命令

```bash
make lint        # golangci-lint（按 Makefile 的 TARGETS 每个平台各查一次）+ go mod tidy -diff + 前端与 kiln-orca 的 eslint / tsc + lint-docs
make lint-docs   # 文档字数预算、决策记录格式、Markdown 链接、文档归属配置
make test        # go vet + go test -race + 前端与 kiln-orca 的 vitest
make build
make generate    # 改了 proto 时
make fmt         # gofumpt + goimports
go run ./cmd/kiln lint   # 改了 .kiln/ 时
```

环境：Go（版本见 `go.mod`）、Node 24+、pnpm（`web/`、`kiln-orca/` 各自 `pnpm install --frozen-lockfile`）。数据库测试需要 `KILN_TEST_DATABASE_URL` 或本机 `initdb` / `pg_ctl`，**都没有时会被跳过，这样的通过不算数**。

## 5. 动手之前

- **先查决策记录。** `rg -l -i "<模块或概念>" .agents/notes/{implemented,rejected,proposed} | xargs head -n 3`，再读命中的记录。被否决的方案没有新证据不再提（[格式](.agents/notes/README.md)）。
- **按改动的路径找文档。** `node scripts/governance/docs-context.mjs --context <路径...>` 列出要读的规格和说明。
- **最佳实践只读相关的。** Go 读 `.claude/skills/golang-*/SKILL.md`，TS 读 `.claude/skills/typescript-best-practices/SKILL.md`；仓库治理读 `sustainable-engineering`，提 PR 前读 `unslop`（同一份也在 `.agents/skills/`）。来源记在 `skills-lock.json`，用 `npx skills update -p` 更新。

## 6. 约定

- **一个事实只有一个归属。** 写之前先搜，已有就链接过去（[各层放什么](docs/AGENTS.md)）。
- **文档写现状，决策记录写原因。** `docs/` 不写"原来……现在……"、计划和状态批注，不引用已关闭的 issue；理由和被否决的方案写进 [决策记录](.agents/notes/README.md)。
- **行为变了，文档在同一个改动里更新。** 设计与模块契约改 `docs/spec/`，部署、配置或使用方式改 `docs/DEPLOY.md`，workflow 语法或表达式改 `docs/WORKFLOW.md`，上传协议或前端契约改 `docs/UPLOAD-PROTOCOL.md` / `DESIGN.md`。
- **非平凡的决定才写决策记录。** 新能力、新依赖、接口、数据格式、流程规则、在真实备选之间做选择；错别字、改名、局部修复不写。
- **新代码默认不写注释。** 看不懂就改名字、拆函数；"不要删、要先调 X"这类警告改成类型、测试或检查；契约写进 `docs/`，原因写进决策记录。只留外部系统的怪癖、对外接口说明、带理由的 lint 指令和指向决策记录的一行链接。
- **已发布的格式只追加。** 不改已合入的迁移和已发布的 proto 字段编号；新增迁移，删字段时 `reserved`。
- **依赖在构造时注入。** Server 组件不新增包级可变状态；不写魔法数字；同一个值、同一条规则只定义一次。
- **只写单元测试和模块功能测试**（C13）。替身：Postgres `internal/pgtest`、GitHub `internal/fakegithub`、镜像仓库 `internal/oci/ocitest`、HTTP 上传 `internal/fakeupload`、npm `internal/fakenpm`，前端 vitest 组件测试。
- **测试和检查必须能失败。** 改坏代码时测试要变红（审计会做变异验证）；新增或改动的检查先造一个违规确认它报错。

## 7. 协作约定

- 用中文沟通；文档、注释、提交信息用中文。
- 交互会话中，提交或推送前先征求用户同意；不在 `master` 上直接提交，先建分支。
- 只跑能让这次改动的回归变红的最窄检查，如实报告跑了哪些命令；完整矩阵由 CI 负责。
- PR 描述关联 issue（`Fixes #N` 只用于完整解决的 issue）。本仓库 PR 跑 `ci` 和 `ai-review`，结论发为 PR review；`.kiln/merge.yml` 开了 `auto: true`，验证通过后自动入队、squash 合并并打下一个补丁版本 tag（`release:minor` / `release:major` / `release:skip` 改变版本递增，`kiln:hold` 不自动入队）。
- 回复审计 finding 时说明改了什么或不采纳的理由，不要只写"已修复"。
- 被要求做审计或审查时：只产出报告、PR review 或 issue，不改代码、不留下临时测试文件，除非用户明确要求修复。

## 8. 修改本文件

项目约定只改这里（`CLAUDE.md` 导入本文件）。每条规则自成一句并链接它的归属；超出字数预算时先把细节搬到归属文档，最后才考虑提高上限。
