# 决策记录

一篇决策记录写一个影响本仓库的决定：为什么这样做、放弃了什么。这些是代码和 `docs/` 写不下的部分：`docs/` 写系统现在怎么运转，决策记录写它为什么这样运转。

## 什么时候写

只为代码、测试和文档解释不了的长期理由写，并且和改动放在同一个 PR 里：

| 写 | 不写 |
|---|---|
| 新能力、新模块、新依赖、新的对外接口 | 错别字、格式、不改行为的改名 |
| 数据格式、协议、持久化的变化 | 从 diff 就能看出原因的局部修复 |
| 在真实的备选方案之间做选择，或否决一个诱人的方案 | 局部界面调整、文案、依赖升级 |
| 流程或工具规则（新的检查、工作流、策略） | 沿用已有决策记录的决定 |

更新已有的那篇就算满足要求，不要另写一篇。一篇记录一个决定，不是 PR 日志或任务清单：跨多个 PR 的工作在范围全部交付之前留在 `proposed/`，每合入一部分就更新 `docs/`，最后一部分合入时移到 `implemented/`。

AI 开发在交付报告 `design.decisions` 中写下的取舍，属于上表左列的，由开发 Agent 在同一个 PR 里写成决策记录，独立审计一起审。

## 目录

`{生命周期}/{类别}/yyyy-mm-dd-主题.md`，日期是这个主题第一次提出的日期。路径就是索引，没有 `INDEX.md`，并行的分支不会在同一个文件上冲突。设计之前先搜，再看标题和状态行：

```sh
rg -l -i "<模块或概念>" .agents/notes/{implemented,rejected,proposed} | xargs head -n 3
```

标题同时写出选中的方案和它胜过的方案（"设计规格放在仓库内，不放外部文档系统"），两个关键词都能搜到。

- `proposed/`：动手之前评审；可以用将来时。
- `implemented/`：已交付；用现在时；路径、名字、默认值变了要跟着改。
- `rejected/`：被否决；只在它还能挡住一个诱人的错误时保留。
- `archived/`：冻结的历史；不再修改；不是现行依据。

| 类别 | 范围 |
|---|---|
| `feature` | 面向用户或 Agent 的新能力 |
| `bug-fix` | 缺陷，或复盘暴露的缺口 |
| `simplification` | 删掉代码或功能面，不增加能力 |
| `architecture` | 已交付源码的结构 |
| `process` | 围绕代码的工具、检查、工作流、策略 |
| `testing` | 测试设施与策略 |

## 格式

第 1 行 `# Agent Note: <标题>`，第 3 行 `Status: proposed | implemented | rejected — <原因>`，正文从 `## Problem` 开始。标题行、章节名和状态行用英文（检查脚本要读），章节正文用中文。每篇都有 `## Alternatives considered`：每个真实的备选方案和它落选的原因；没有备选就写维持现状为什么不够，不要编造。

- proposed：Problem、Proposal、Alternatives considered、Acceptance criteria、Risks
- implemented：Problem、Decision、Alternatives considered、Consequences
- rejected：冻结的提案，结论写在状态行

## 流转

- proposed → implemented：移动文件，状态改为 `Status: implemented`，把 Proposal 改写成现在时的 Decision，Acceptance criteria 和 Risks 并入 Consequences。
- proposed → rejected：移动文件，在状态行写原因，其他不动。
- 推翻一个决定：写一篇新的并互相链接，不把旧记录改成另一个决定。
- implemented → archived：原样移动，在状态行下面加 `Archived: yyyy-mm-dd`，之后不再修改。

`node scripts/governance/verify-agent-notes.mjs`（`make lint-docs` 的一部分）检查目录和格式。
