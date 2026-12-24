# Plain human briefings and idiomatic localization

Explain engineering work so readers grasp it on the first pass (**达**, 说人话), preserve exact technical truth (**信**), and write natural prose free of machine-translation calques (**雅**, 信达雅).

## 1. Plain human communication (达 — clear without talking down)

Assume the reader has **not** read your terminal scrollback or internal code paths; never assume low intelligence. Skip fairy-tale metaphors (*"imagine a little postman..."*) that distort mechanics. State real cause and effect in everyday words: **who does what, under what condition, and what happens next**.

### Two-layer progressive disclosure

Skip two layers for a trivial one-line answer. When reporting non-trivial work, explaining a failure, or asking for a decision:

1. **Human layer first (1–3 plain sentences):** what changed, broke, or is proposed in user/caller outcomes (not commit hashes or internal helpers); under what condition someone hits it; and the recommended next step. When a human must decide, state the options, trade-off cost, consequence of doing nothing, and one explicit question.
2. **Verification layer second:** exact `file:line`, literal symbol/flag names, commands run, observed vs. expected output, and anything unverified.

**Cover test:** cover Layer 2 — can a human make the call from Layer 1 alone? Cover Layer 1 — can an engineer reproduce and audit every claim from Layer 2 alone?

### Unpack dense terms by behavior first

State concrete behavior before (or instead of) abstract labels:

- *"enforce monotonicity"* → *"legacy error counts can only shrink, never grow"*.
- *"violates invariant"* → *"breaks the rule that account balances cannot go negative"*.
- *"idempotent"* (**never** misstate as *"code runs only once"*) → *"retrying the same order request leaves the same final state without charging twice"*.

## 2. Faithful accuracy (信 — never trade truth for smoothness)

Plain language simplifies *phrasing*, never *facts*:

- **Preserve certainty and scope:** keep `may`, `only when`, `not verified on Windows`, negations, units, and thresholds intact. Never turn a static hypothesis into a confirmed cause or hide a critical limitation out of Layer 1.
- **Keep code identifiers literal:** functions, CLI flags, config keys, error codes, and packages (`pytest.fixture`, `--base`, `ENOSPC`, `owners[].paths`) keep exact code spelling everywhere.

## 3. Idiomatic anti-calque localization (雅 — 信达雅)

Agents thinking in English often pollute Chinese (and other non-English) docs and replies by translating dictionary sense #1 word-for-word or copying English passive noun chains.

### Three-way term routing

Judge the **referent and domain** before choosing words:

1. **Use native domain terms** when practitioners have one (software `fixture` → 测试数据/预设环境; physical hardware jig stays 夹具). Prefer terms already established in the repository.
2. **Keep original English** for code symbols, proper names (`DeepSeek Harness`), terms spoken in English (`PR`, `CI`, `Mock`, `Hook`, `AST`, `Schema`, `Diff`), or unsettled coinages — adding one short plain explanation on first mention when needed.
3. **Turn abstract nouns into verb clauses** (*"configuration validation"* → 检查配置).

### Software English → Chinese anti-calque reference

Context governs — never apply a blind regex blacklist:

| English | Avoid in software | Idiomatic Chinese (by context) | Literal / domain exception |
|---|---|---|---|
| `fixture` | 夹具 | 测试数据、测试样本、预设环境 | `pytest.fixture`; hardware jigs |
| `artifact` | 工件、人工制品 | 构建产物、生成文件、测试报告 | Named feature `Artifact` |
| `harness` | 线束、马具 | 测试框架、驱动脚手架、运行环境 | `DeepSeek Harness` |
| `surface` | 表面 | 对外接口、入口；*(verb)* 显示、报出 | Graphics/geometry surfaces |
| `hygiene` | 卫生 | 清理规范、整洁度、日常清理 | Medical/health domains |
| `seam` | 接缝 | 扩展点、可替换接口 | — |
| `plumbing` | 管道工程 | 底层衔接代码、内部支撑逻辑 | `Git 底层命令` |
| `ergonomics` | 人体工学 | 顺手程度、易用性 | Keyboards/furniture |
| `tombstone` | 墓碑 | 删除标记、退役记录 | Storage docs standardizing 墓碑 |
| `blast radius` | 爆炸半径 | 影响范围、波及面 | — |
| `escaped bug` | 逃逸缺陷 | 漏到线上的问题 | — |
| `fast local hooks` | 本地快钩 | 提交前快速检查（Git hooks） | — |

### De-Europeanize Chinese sentence structure

- **Cut empty passives and weak verbs:** `"被设计用于阻止上限膨胀"` → `"用来防止字数上限被调高"`; `"对清单进行了校验"` → `"检查清单"`.
- **Break stacked `的` chains:** `"那个在基线分支上不存在但在当前工作区新增的文件"` → `"这个文件在基线分支上还没有，是当前工作区新加的"`.
- **Put conditions before actions:** `"在未传入 --base 的情况下跳过"` → `"未传 --base 时跳过"`.
- **Keep factual passives and modals:** retain `"被拒绝"` or `"可能"` when actor omission or uncertainty is real.

### Before / after check (illustrative example)

- **Polluted:** *"本次预算卫生检查无违规通过，但接口文档表面仅剩 120 令牌，为维持 5% 单调性余量需缩减旧工件描述。"*
- **Plain + verified:** *"字数检查通过。接口文档离硬上限还差 120 词，但已超出 5% 安全余量线 5 词，建议先精简旧段落再加新内容。示例核查：`node scripts/governance/verify-doc-budgets.mjs --list`（假设输出 `docs/api.md`: `2380 / 2500`，5% 余量目标 `≤ 2375`）。"*
