# Kiln（kilnflow.dev）

自研的自托管 CI，替代 GitHub Actions 构建、测试和发布 Go / TS 二进制与 runtime。品牌名 **Kiln**：二进制 `kiln-server`、`kiln-runner`（CI Runner）、`kiln`（CLI），仓库配置目录 `.kiln/`。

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
| 贡献流程 | [CONTRIBUTING.md](CONTRIBUTING.md) |
| Dashboard 产品与设计 | [PRODUCT.md](PRODUCT.md)、[DESIGN.md](DESIGN.md)、[docs/I18N.md](docs/I18N.md) |
| 进行中的工作 | `gh issue list` |

## 2. 已确认的决定

改动不能违反这些决定。下面是索引，完整正文只在 [docs/decisions.md](docs/decisions.md)；判断一个改动是否违反时读正文。要改先和用户确认，再同时更新正文和本索引；涉及已确认决定的提案在决策记录中声明 `confirmed_decision`。

- **C1** Server 在公网小 VPS，Runner 在家里或云上，只发出站连接。
- **C2** 只服务自有私有仓库：只接受自己账号或组织的安装，fork PR 一律丢弃，不提供开关。
- **C3** PR 构建 head commit，不构建 `refs/pull/N/merge`。
- **C4** 发布目标只有 GitHub Release、npm、容器镜像、HTTP 上传，全部由 Server 执行；不用 SSH，不做 S3。
- **C5** Kiln 用 Kiln 构建、测试、打包和发布自己。
- **C6** Runner 的网络连通性由部署方保证；Kiln 不内置公共镜像列表或运营中转，只按部署方在本机配置的代理或下载源端点取包并用锁定摘要校验。
- **C7** 主要语言 Go、TS（Node / Bun / pnpm）和 C++（CMake / Ninja / sccache），Runner 原生支持 macOS、Linux 与 Windows，亦支持交叉编译与 Windows 声明式 MSVC 激活。
- **C8** 只做 CI，不做 CD，不提供审批或人工门禁。
- **C9** Environment、变量、secret 全在 Kiln 中配置，不用 GitHub Settings。
- **C10** 过程数据只保存 12 小时（服务日志 7 天），只长期保留结果；装好的 runtime 是工具，按版本复用。
- **C11** 管理员与其 GitHub 账号是同一人，绑定后 GitHub 登录即管理员。
- **C12** 默认事件驱动，不在启动或定时全量扫描。
- **C13** 只写单元测试和模块功能测试，不写端到端测试；外部系统用进程内替身。
- **C14** Dashboard 用 GitHub 风格（React + `@primer/react` 内嵌），开源保留双语与 `page/`；`AdminService` + `cmd/kiln` CLI 为 AI Agent 控制面（`CLI >= Web`）。
- **C15** Kiln（`kiln-server` 与 `kiln-runner`）专注 CI、多目标发布、合并队列与自动打 tag，不内置 AI 开发或 AI 审计（AI 与沙箱算力作为外部独立系统解耦演进）。
- **C16** Runner 升级包发布到公开 npm，不签名；Dashboard 侧按台升级为刚需（自动回滚非刚需）；Server 手动换镜像。
- **C17** 合并队列由 Kiln 自己实现，不用平台的 merge queue / auto-merge；每个仓库一个执行者，每次按最新状态重新判断。
- **C18** 经 PR 合入发版分支的非 fork PR commit（无 `release:skip`，无论合并者是人或机器人）由 Server 按 `.kiln/merge.yml` 打 tag 并规划发布；`auto: true` 须配置非空 `required`，验证通过后自动入队。
- **C19** 需要排队、互斥的场景沿用合并队列的做法（状态在 Postgres，每个对象一个执行者）；没有幂等键的外部写操作先写意图、最多尝试一次。
- **C20** （已退役）原“CI 与 AI 领域拆分”随内置 AI 卸载废止；Server 保留共用、CI、合并与组装边界，由 `internal/archtest` 强制校验。
- **C21** （已退役）内置 AI 开发已卸载，并入 C15 独立解耦策略。
- **C22** （已退役）原“托管池预留与 attempt phase 分阶段”已废止；CI 执行统一由 Native Runner（含多云弹性临时 Runner）原子领取并立即进入 `running`。
- **C23** （已退役）合并队列不再保留 `DevOwner` AI 冲突接管接口，PR 合并冲突统一出队并评论请提交者处理。
- **C24** 每台 Runner（常驻、按需、Spot）同一时刻仅执行 1 个 Job，常驻与弹性机统一按同一公式向当前 Job 释放整机可分配资源（`resources` 仅作准入与选型请求，不作单机切片限额）；云模板默认按标称套餐匹配（保留实测护栏与 `strict: true` 严格模式）；已就绪任务有空闲机或配额内可扩容云机即并行执行，不设人为延迟让位、串行复用拦截或矩阵 `max-parallel` 限流（2026-12-30/31 用户确认）。
- **D9** 拉源码保持操作级短期只读 token；Step 内 Git 收口为 job 级单仓只读 token + `credential-store`，结束即删文件并吊销。

## 3. 代码地图

| 位置 | 内容 |
|---|---|
| `cmd/` | `kiln-server`、`kiln-runner`、`kiln` 三个入口 |
| `internal/server/` | Server 组装层（跨领域接口在这里接线）；按领域分为 `ci/`、合并（`mergequeue`、`autotag`、`mqevents`）和共用（`store`、`outbox`、`oidc`、`gitcred`、`logstore` 等） |
| `internal/server/ci/` | CI 领域：`engine`（状态机与执行）、`planner`（规划）、`publish`（发布）、`runnerapi`、`cistore`、`scheduler`、`cicheck`、`retention`、`autoscale` |
| `internal/cloud/` | 多云弹性算力抽象与云驱动（`gcp`、`fakecloud`） |
| `internal/runner/`、`internal/runnerkit` | CI Runner；它的配置、注册、认证、日志上传、升级、服务安装 |
| `internal/archtest` | 领域边界检查（依赖、表归属）；新包、新表要先在这里归类 |
| `internal/workflow`、`expr`、`actionkey` | workflow 解析、表达式、action key |
| `internal/github`、`forge` | GitHub 客户端；平台接口（合并队列只依赖它） |
| `internal/mergecfg` | `.kiln/merge.yml` 解析与校验 |
| `internal/npm`、`oci`、`upload`、`release` | 发布协议与打包 |
| `internal/upgrade`、`toolchain` | Runner 自升级共用部分；runtime |
| `proto/` → `gen/` | CI Runner（`runner.v1`）、Admin API |
| `migrations/` | Postgres 迁移，启动时自动执行 |
| `web/` | Dashboard 前端（Vite + TS + pnpm） |
| `page/` | 在线说明静态站点（Cloudflare Pages 部署，见 [page/README.md](page/README.md)） |
| `.kiln/` | Kiln 自己的 workflows、`merge.yml`、`runtimes.lock` 与 `scripts/` |
| `docs/`、`.agents/notes/` | 现状文档（[docs/AGENTS.md](docs/AGENTS.md)）；决策记录（[README](.agents/notes/README.md)） |
| `scripts/governance/` | 文档与决策记录的检查脚本及其配置 |

## 4. 命令

```bash
make lint        # golangci-lint（按 Makefile 的 TARGETS 每个平台各查一次）+ go mod tidy -diff + 前端 eslint / tsc + lint-docs
make lint-docs   # 字数预算、决策记录、链接、治理树、归属、棘轮、脚本同步、注释与抑制卫生
make test        # go vet + go test -race + 前端 vitest
make build
make generate    # 改了 proto 时
make fmt         # gofumpt + goimports
go run ./cmd/kiln lint   # 改了 .kiln/ 时
```

环境：Go（版本见 `go.mod`）、Node 24+、pnpm（`web/` 执行 `pnpm install --frozen-lockfile`）。数据库测试需要 `KILN_TEST_DATABASE_URL` 或本机 `initdb` / `pg_ctl`，**都没有时会被跳过，这样的通过不算数**。

## 5. 动手之前

- **先查决策记录。** `rg -l -i "<模块或概念>" .agents/notes/{implemented,archived} | xargs head -n 3`，再读命中的记录。被否决的方案没有新证据不再提（[格式](.agents/notes/README.md)）。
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
- **测试和检查必须能失败。** 改坏代码时测试要变红（提交前做变异验证）；新增或改动的检查先造一个违规确认它报错。

## 7. 协作约定

- 用中文沟通；文档、注释、提交信息用中文。
- 交互会话中，提交或推送前先征求用户同意；不在 `master` 上直接提交，先建分支。
- 只跑能让这次改动的回归变红的最窄检查，如实报告跑了哪些命令；完整矩阵由 CI 负责。
- PR 描述关联 issue（`Fixes #N` 只用于完整解决的 issue）。本仓库 PR 跑 `ci`；`.kiln/merge.yml` 开了 `auto: true`，所需 CI 验证通过后自动入队、squash 合并并打下一个补丁版本 tag（`release:minor` / `release:major` / `release:skip` 改变版本递增，`kiln:hold` 不自动入队）。
- 回复审查意见时说明改了什么或不采纳的理由，不要只写"已修复"。
- 被要求做审查时：只产出报告、PR review 或 issue，不改代码、不留下临时测试文件，除非用户明确要求修复。

## 8. 修改本文件

项目约定只改这里（`CLAUDE.md` 导入本文件）。每条规则自成一句并链接它的归属；超出字数预算时先把细节搬到归属文档，最后才考虑提高上限。
