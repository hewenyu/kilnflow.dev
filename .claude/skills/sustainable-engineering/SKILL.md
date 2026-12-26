---
name: sustainable-engineering
description: Use when a repository changed by humans and AI agents must stay maintainable for years. Covers bootstrapping AGENTS.md, docs/, and .agents/notes/ in a new or messy repo; recording design decisions with rejected alternatives; adding word budgets, ratchet baselines, and CI gates; shipping a non-trivial feature or refactor without adding entropy; reviewing a PR or auditing repo health for decay; and turning an escaped bug into a permanent guardrail. Works with any language or stack.
---

# Sustainable Engineering

Keep a long-lived repository maintainable across many human and agent sessions. The method separates current facts from rationale, gives each fact one home, keeps standing instructions small, and turns recurring lessons into executed checks. Adapted from [DeepSeek Harness](https://github.com/deepseek-ai/deepseek-harness) and [pstack](https://github.com/cursor/plugins/tree/main/pstack) without stack assumptions.

## Why repositories collapse

1. A new session lacks past context, so it infers intent from code.
2. It optimizes locally, bypassing conventions it cannot see.
3. Unaware of failed approaches, it reintroduces them.
4. Each patch adds a branch, copy, or global; nobody dares refactor; the next session infers worse intent from worse code.

The loop breaks only when context lives in a place every session reads and violations fail an executed check. Checks enforce what is mechanically checkable; architecture boundaries and test strength still rely on review and project-specific gates.

## The model

| Home | Holds | Never holds |
|---|---|---|
| `AGENTS.md` (root and subtrees; `CLAUDE.md` imports `@AGENTS.md`) | Standing orders, one to three lines each, each linking its home | Stories, examples, procedures, restated detail |
| `docs/` | How the system works now: architecture, module contracts, guidelines, cookbooks, postmortems | History, rationale, plans, status annotations |
| `.agents/notes/{lifecycle}/{class}/yyyy-mm-dd-topic.md` | Why a decision was made, and what was rejected | Current-state reference |
| Checks (scripts, linters, tests, CI) | Every rule that can be checked mechanically | Rules nobody runs |

Tests guard the present. Notes guard the future. Postmortems turn each escape into both.

## Rules

1. **One home per fact.** Search before writing; link instead of copying. [Details](references/information-architecture.md).
2. **Current facts in `docs/` (outside `postmortem/` and changelogs); why in notes.** Strip history phrases and plans from live docs.
3. **Write an Agent Note only for non-trivial decisions** (new capability, dependency, interface, data format, process rule, or real trade-off). Typos, renames, and local fixes are exempt; `verify-governance-tree.mjs --base` enforces notes on new direct dependencies. [Threshold](references/agent-notes.md).
4. **Every note has `## Alternatives considered`.** No central `INDEX.md`; the path is the index.
5. **Budget always-loaded text.** Standing documents have word ceilings; relocate first, condense second, raise last with justification.
6. **Promote the second identical review comment to a check**, and freeze legacy debt with a ratchet (`--base` blocks loosening). [Details](references/mechanical-enforcement.md).
7. **Prove every guard fails.** Break it, watch it go red, revert.
8. **Apply the five defensive habits:** explicit correctness over timing; one source of truth; registered seams; change face equals review face; falsifiable real-entry evidence. [Details](references/defensive-habits.md).
9. **Released external formats are append-only; delete dead internal shims.** `verify-governance-tree.mjs --append-only` blocks edits and duplicate prefixes. [Details](references/evolution-and-incidents.md).
10. **Default to no comments; route prose to its home.** Reshape confusing code; encode warnings in types, tests, or ratchets; put contracts in `docs/` and rationale in `.agents/notes/`. Keep only external quirks, public SDK docstrings, formatter or explained directives, license headers, and one-line note/issue links. Use exact names without AI filler or reasoning transcripts.

## Workflow A: bootstrap governance

Use when a repository lacks `AGENTS.md`, or has one that grew into a wall. Most sessions never load this skill: put standing behavior in `AGENTS.md`.

1. Audit first via [review-and-audit.md](references/review-and-audit.md). **Risk overrides rung:** active incidents run Workflow D now; active defect classes get a Day 1 ratchet.
2. Follow [adoption-ladder.md](references/adoption-ladder.md). Day 1 (15 min): root `AGENTS.md` from [templates/AGENTS.md](templates/AGENTS.md), `CLAUDE.md` containing `@AGENTS.md`, `.agents/notes/` with [the notes README](templates/agent-notes-README.md), and one note for the decision most likely to be undone.
3. Brownfield: never rewrite everything. Move rationale into notes, rewrite history as current state, link instead of duplicating rules, and `--init` a ratchet baseline instead of fixing all legacy debt first.
4. Fill templates only with verified facts; wire scripts into CI and make each fail once on purpose.

## Workflow B: ship a non-trivial change without adding entropy

1. **Load context.** Read root and subtree `AGENTS.md`. Search notes: `rg -l -i "<term>" .agents/notes/{implemented,rejected,proposed} | xargs head -n 3`, then open matches. Never re-propose a rejected option without stronger evidence.
2. **Decide where it lives.** Register new behavior at an existing extension point; give state one named owner. Open or update a note for new seams, format versions, or dependencies.
3. **Separate faces.** Land moves, renames, and formatting separately from behavior (`--check-change-face` checks renames).
4. **Write evidence first where possible.** Sharpen ambiguous goals into observable entry-path outcomes; mock only network, clock, or model boundaries.
5. **Implement.** Prefer clear names and types over comments; after two failed fixes on the same gate, test their shared premise before a third.
6. **Update in the same change:** module README or `docs/`, the owning note (move `proposed/` to `implemented/` in present tense once shipped), and `AGENTS.md` if a standing rule changed.
7. **Verify narrowly, report honestly.** Run focused tests plus governance scripts; prove each new guard fails on an invalid case; report only commands actually run. CI owns the exhaustive matrix.

## Workflow C: review a change or audit a repository

1. Review from a fresh, read-only context, mapping changed paths to `AGENTS.md`, guidelines, and notes before reading the diff.
2. Apply [review-and-audit.md](references/review-and-audit.md), trace beyond `grep`, and prove key safety claims by running code.
3. For audits, score the twelve health signals and report each finding with command, grade, owning rule, and smallest rung.

## Workflow D: turn an escaped bug into a permanent guardrail

1. Reproduce and fix the root cause with a real-entry regression test; confirm it fails with the bug restored.
2. If subtle, systemic, and costly to rediscover, write `docs/postmortem/yyyy-mm-dd-slug.md` from [the template](templates/postmortem.md) (`verify-governance-tree.mjs` checks sections, guardrail links, and inbound refs).
3. Add class-level guardrails at the highest level that works (architecture, types, lint/ratchet, test, prose rule linking the postmortem), and prove each fails on the bug.
4. Update or supersede the owning note if a design decision changed.

## Tools

Zero-dependency Node.js (>= 24) scripts. Run from `scripts/` with `--root <repo>`, or copy into `scripts/governance/`. Each supports `--help` and `--version`; exit `0` ok, `1` violation, `2` usage/config error.

| Script | Enforces |
|---|---|
| [verify-doc-budgets.mjs](scripts/verify-doc-budgets.mjs) | Word ceilings (exact & glob defaults, CJK-aware); `--base` guards ceilings |
| [verify-agent-notes.mjs](scripts/verify-agent-notes.mjs) | Note paths, status, non-empty sections, no index, `--warn-words`; `--base` freezes `archived/` and `rejected/` (`--allow-frozen-change` override) |
| [ratchet-baseline.mjs](scripts/ratchet-baseline.mjs) | Fingerprinted baseline (`line`/`match`), `--findings`, `--sarif` (`sourceRule`); `--base` blocks loosening (`--allow-loosening` override); `--prune --base --carry-existing` |
| [verify-md-links.mjs](scripts/verify-md-links.mjs) | Relative Markdown links and heading anchors (default-skips packaged starter templates) |
| [verify-governance-tree.mjs](scripts/verify-governance-tree.mjs) | `AGENTS.md`/`CLAUDE.md` delegation, postmortems, `--append-only`, `--bilingual`, dep-note coupling, `--check-change-face` |
| [sync-governance.mjs](scripts/sync-governance.mjs) | Detects version/SHA-256 drift (`--check`) and upgrades (`--apply`) vendored `scripts/governance/` copies |

Templates in [templates/](templates/): root and docs `AGENTS.md`, notes README, note lifecycles, postmortem, budget manifest, ratchet config, hooks, CI workflow, CODEOWNERS, PR template. Optional companion skills: `doc-stewardship`, `unslop`, and `adversarial-review`.

## References

Load only the one the task needs.

| Load | When |
|---|---|
| [information-architecture.md](references/information-architecture.md) | Writing or restructuring `AGENTS.md` or `docs/`; doc review; budgets |
| [agent-notes.md](references/agent-notes.md) | Writing, moving, archiving, or reviewing a decision note |
| [mechanical-enforcement.md](references/mechanical-enforcement.md) | Adding a gate, ratchet, hook, CI job, or generated artifact |
| [defensive-habits.md](references/defensive-habits.md) | Designing or reviewing code structure, state, extension, tests |
| [evolution-and-incidents.md](references/evolution-and-incidents.md) | Versioning formats or migrations; writing a postmortem |
| [adoption-ladder.md](references/adoption-ladder.md) | Choosing how much governance to install |
| [review-and-audit.md](references/review-and-audit.md) | Reviewing a PR or auditing repository health |
