# 文档规范

本文件规定每类事实放在哪里、文档怎么写，适用于 `docs/`、各目录的 README 和根目录的 `AGENTS.md`。[决策记录](../.agents/notes/README.md)有自己的格式。

## 一个事实只有一个归属

| 位置 | 放什么 | 不放什么 |
|---|---|---|
| 根 [AGENTS.md](../AGENTS.md) | 每次会话都要遵守的规则，每条一到三行并链接归属 | 故事、示例、步骤、从别处抄来的细节 |
| [decisions.md](decisions.md) | 已确认的决定 `C1–C23`、`D1–D12` 的唯一正文 | 实现细节 |
| [PLAN.md](PLAN.md) | 规格目录、`PLAN #x.y` 到规格的映射 | 设计正文 |
| [spec/](PLAN.md) | 系统现在怎么运转：架构、领域边界、状态机、协议语义，每个领域一篇 | 决策理由、计划、历史、字段清单（以 `proto/`、`migrations/` 为准） |
| [DEPLOY.md](DEPLOY.md)、[WORKFLOW.md](WORKFLOW.md)、[UPLOAD-PROTOCOL.md](UPLOAD-PROTOCOL.md)、[I18N.md](I18N.md) | 面向使用者的手册和契约 | 设计理由 |
| [PRODUCT.md](../PRODUCT.md)、[DESIGN.md](../DESIGN.md) | Dashboard 的产品定位、视觉与组件契约 | 后端设计 |
| `.kiln/agent/*.md` | 审计标准、AI 开发任务说明 | 项目通用约定（在根 `AGENTS.md`） |
| `docs/postmortem/` | 事故复盘：唯一可以讲经过的地方 | — |
| [.agents/notes/](../.agents/notes/README.md) | 决策的原因和被否决的方案 | 现状说明 |

规格之间：一篇规格详细写自己的主题，对别的领域只写用途并链接过去。

## 写法

- **写现状。** 复盘和决策记录之外不写"原来""现在改为""不再"，不写"已实现""计划中"之类的状态批注，不引用已关闭的 issue。
- **链接，不重述。** 加规则之前先搜一个有辨识度的短语，已有就链接。
- **不手抄源码拥有的清单**（RPC 字段、表结构、配置项全集）；写语义，清单链接到源文件。
- **不写推导过程。** 留下结论性的契约，删掉得到它的过程。
- **写准确的名字。** 函数、文件、字段、命令、错误码，不用比喻；中文用地道表达，不直译术语（如 `fixture` 写测试样本，不写"夹具"），汇报先说结论再附依据。
- **强调只给改变行为的那一句。**
- **一篇文档一种用途**：参考（规格、契约）、操作步骤（手册）、解释（决策记录、复盘）分开写，互相链接。

## 字数预算与门禁

上限见 `scripts/governance/doc-budgets.manifest.json`，棘轮规则见 `scripts/governance/ratchet.config.json`，`make lint-docs` 一并检查。超预算时依次：搬到归属并留链接、按契约拆分、精简，最后才在 PR 中说明理由提上限。

## 归属配置

`scripts/governance/docs-ownership.manifest.json` 记录"改哪些路径要看哪些文档"。新增顶层目录或规格时在同一个改动里更新它；`node scripts/governance/docs-context.mjs --check` 检查配置里的文件都存在。
