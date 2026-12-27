# 参与贡献

提 PR 前请读完本页：**没有本地跑通、也没自己审过一遍的 PR 会被直接关闭。**

## 1. 先有 issue

- bug：写清复现步骤、预期与实际行为、版本（`kiln version`）、相关日志。
- 新功能或设计改动：先开 issue 讨论，确认方向再写代码。与 [AGENTS.md](AGENTS.md)（Claude Code 经 `CLAUDE.md` 的 `@AGENTS.md` 导入）"已确认的决定"（正文在 [docs/decisions.md](docs/decisions.md)）冲突的 PR 不会合并（如支持 `uses:`、审批门禁、fork PR 构建开关、把 workflow 放进 `.github/`）。
- 一个 PR 只做一件事，描述中关联 issue（`Fixes #123`）。

## 2. 本地开发与验证

环境：Go 1.27、Node 24+、pnpm；数据库测试需要本机 `initdb` / `pg_ctl`，或 `KILN_TEST_DATABASE_URL` 指向可随意建库的 Postgres。**都没有时数据库测试会被跳过，这样的"通过"不算数。**

在仓库根目录安装前端依赖并构建本机二进制文件。修改 `proto/` 后运行 `make generate` 更新 Go 和 TypeScript 代码，修改 Go 代码后用 `make fmt` 格式化。

```bash
pnpm --dir web install --frozen-lockfile
make web build           # 构建 Dashboard，输出二进制文件到 dist/local/
```

提交前检查：

```bash
make lint                # golangci-lint（按 Makefile 的 TARGETS 每个平台各查一次）、go mod tidy -diff、前端 eslint/tsc、文档治理检查（lint-docs）
make test                # go vet、go test -race、前端 vitest
make build
go run ./cmd/kiln lint   # 改了 .kiln/workflows 或 .kiln/merge.yml 时
```

把结果（至少最后几行和退出码）贴进 PR 描述；改了 Dashboard（`web/`）的附前后截图。

## 3. 提交前自查

提 PR 前先按正确性、安全、内聚与耦合、常量与变量、最佳实践、测试和设计文档逐项自查 `git diff master...HEAD`，并对关键逻辑做变异验证确认测试有效；修掉发现的问题，剩下的写进 PR 描述并说明理由。

## 4. 代码要求

- 遵循 [`.claude/skills/`](.claude/skills/) 中的最佳实践（各 AI 工具按路径读取，人也照此执行）：Go 用 `golang-*`，TS 用 `typescript-best-practices`。
- Server 子包按领域划分（共用、CI、合并），领域之间不直接依赖，跨领域只经接口在组装层接线（边界见 [docs/spec/02-arch.md](docs/spec/02-arch.md)），由 `internal/archtest` 检查；依赖在构造时注入，不新增包级可变状态。子包说明见 [AGENTS.md #3](AGENTS.md#3-代码地图)。
- 不写魔法数字和字符串，用命名常量；同一个值只定义一次。
- 只写单元测试和功能测试，**不写端到端测试**。测试要有效：断言结果本身（不只是 `err == nil`），覆盖失败路径；提交前临时还原你的修复，确认测试会失败（避免改坏代码仍通过的无效测试）。替身：Postgres `internal/pgtest`、GitHub `internal/fakegithub`、镜像仓库 `internal/oci/ocitest`、HTTP 上传 `internal/fakeupload`、npm registry `internal/fakenpm`，前端 vitest。
- 行为或设计变了就在同一个 PR 里更新对应的文档（设计规格见 [docs/PLAN.md](docs/PLAN.md) 列出的 `docs/spec/`，workflow 语法见 [docs/WORKFLOW.md](docs/WORKFLOW.md)，部署或使用方式见 [docs/DEPLOY.md](docs/DEPLOY.md)，上传协议见 [docs/UPLOAD-PROTOCOL.md](docs/UPLOAD-PROTOCOL.md)，前端契约见 [DESIGN.md](DESIGN.md)）。新能力、新依赖、接口或数据格式这类非平凡的决定，另写一篇[决策记录](.agents/notes/README.md)说明原因和被否决的方案。文档的分工见 [docs/AGENTS.md](docs/AGENTS.md)，`make lint-docs` 检查字数预算、链接和决策记录格式。
- 文档和注释用中文。

## 5. PR 之后

- 本仓库分支的 PR 会跑 Kiln CI（`ci`、`release`、`docker` 的构建）。
- 通过后由合并队列合并（[`.kiln/merge.yml`](.kiln/merge.yml)：所需 CI 验证通过后自动入队，不想自动合并就加 label `kiln:hold`）；合并后 Kiln 自动打版本 tag 并发布，PR 加 `release:minor` / `release:major` 升次版本 / 主版本，`release:skip` 不发版。
- **fork 的 PR 不构建**（Kiln 只构建自有代码，PLAN #16.1），所以第 2、3 节的本地结果尤其重要：维护者先看你贴的结果，值得才迁到本仓库分支跑 CI。
- 对审查意见有异议就在对应评论下回复理由；不要只回"已修复"，要说明改了什么。
