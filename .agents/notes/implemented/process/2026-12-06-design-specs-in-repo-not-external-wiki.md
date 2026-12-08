# Agent Note: 设计规格和决策记录放在仓库内，不放外部文档系统

Status: implemented

## Problem

正式设计规格放在仓库外的文档系统（Outline）里，仓库只留一份路由索引，审计说明还明确写着"代码 PR 不要求同步外部规格"。这样代码和规格不能在同一个改动里更新，也没有任何检查能发现两者不一致：

- 规格在最后一次人工整理之后就不再变化，之后合入的行为改动（例如 AI 任务租约的恢复规则）只改了仓库里的手册；规格里写的 AI 协议版本比代码落后一个版本。
- AI 开发的决策记录被单向同步到外部的"待决策清单"，写入后没有人处理，也不随 PR 一起被审计。
- 旧的设计归档已经从仓库删除，外部文档系统成了设计规格的唯一副本。
- 根目录的 `AGENTS.md` 约 4,200 词，其中 58% 是 `C1–C23` 的完整表格，每次会话都全量加载。

## Decision

所有设计文档都在本仓库，按四层分工，并由脚本检查：

- `AGENTS.md`：每次会话都要遵守的规则，每条一到三行；`C1–C23` 在这里只有索引。`CLAUDE.md` 只有一行 `@AGENTS.md`，Codex 和 Claude Code 读同一份。
- `docs/`：系统现在怎么运转。`docs/decisions.md` 是 `C1–C23`、`D1–D12` 的唯一正文；`docs/spec/` 每个领域一篇规格；`docs/PLAN.md` 是规格目录和 `PLAN #x.y` 映射。分工写在 `docs/AGENTS.md`。
- `.agents/notes/`：决定的原因和被否决的方案，格式见 `.agents/notes/README.md`。AI 开发的非平凡取舍由开发 Agent 写成决策记录，随 PR 一起审计。
- `scripts/governance/`：`verify-doc-budgets.mjs`（字数上限）、`verify-agent-notes.mjs`（决策记录格式）、`verify-md-links.mjs`（相对链接和锚点）、`docs-context.mjs`（路径到文档的归属）。`make lint-docs` 运行它们，CI 的 `governance` job 调用 `make lint-docs`。

行为改动和它的规格在同一个 PR 里更新，审计按这一条检查。AI 任务读到的设计依据就是任务检出的那个 commit 里的 `docs/`。

这套分层和脚本来自 `sustainable-engineering` 等四个 skill，装在 `.claude/skills/` 和 `.agents/skills/`，来源记在 `skills-lock.json`。

## Alternatives considered

- **规格留在外部文档系统，由 Server 冻结快照给 AI 任务读。** 落选：代码 PR 改不了仓库外的文档，不一致只能靠人定期整理；冻结快照要靠一整套绑定、拉取、保留和权限隔离的代码来维持，而任务检出的 commit 本身就是不可变的快照。
- **保留外部的待决策清单，改成在 Dashboard 里处理。** 落选：仍然是 PR 之外的第二个队列。决定和代码一起进 PR，独立审计能同时看到两者，合并后记录留在仓库里。
- **`C1–C23` 的完整正文继续放在 `AGENTS.md`。** 落选：常驻上下文过大。索引留在 `AGENTS.md`，判断是否违反时读 `docs/decisions.md`。
- **把被搁置的远期提案也搬进 `docs/`。** 落选：`docs/` 只写现状。没有实现的能力在 `docs/PLAN.md` 末尾列出名字，具体提案用 issue 或 `proposed/` 记录跟踪。

## Consequences

- 规格和代码一起被审计、一起合并；外部文档系统不再是 Kiln 开发自己的依赖。
- 规格文件会和功能 PR 发生合并冲突；每个领域一篇、按契约拆分可以减少冲突。
- Kiln 的 CI 工作区没有 `.git`，脚本的 `--base` 模式（禁止悄悄提高字数上限、禁止修改冻结的记录）不能在 CI 里运行，这两条由审计按 `.kiln/agent/review.md` 检查。
- `docs/DEPLOY.md` 等手册的字数上限按落地时的字数设定，是待拆分的存量；上限只降不升。
- `PLAN #x.y` 形式的代码注释保持可用，靠 `docs/PLAN.md` 的映射表解析。
