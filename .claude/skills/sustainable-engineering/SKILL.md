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

1. **One home per fact.** Before writing a rule or fact, search for it; if it exists, link it. Two copies drift. [Details](references/information-architecture.md).
2. **Docs state current facts outside `docs/postmortem/` and changelogs; notes state why.** Keep "previously", "we decided", and plans out of current-state docs.
3. **Write an Agent Note only for non-trivial decisions** (new capability, dependency, interface, data format, process rule, or choosing between real alternatives). Typos, renames, and local fixes are exempt. [Threshold and format](references/agent-notes.md).
4. **Every note has `## Alternatives considered`.** A decision without what it beat gets re-proposed.
5. **No central `INDEX.md` for notes.** The path is the index; a shared index file conflicts across parallel branches.
6. **Budget always-loaded text.** Standing documents have word ceilings; when over, relocate first, condense second, raise last with a justification.
7. **Promote the second identical review comment to a check**, and freeze legacy violations with a ratchet: new findings fail, the baseline only shrinks, and `--base` fails any loosening. [Details](references/mechanical-enforcement.md).
8. **Prove every guard fails.** Introduce the regression, watch the check go red, revert.
9. **Apply the five defensive habits:** explicit correctness over timing; one source of truth and named owners; extension through registered seams; change face equals review face; falsifiable evidence through the real entry path. [Details](references/defensive-habits.md).
10. **Released external formats are append-only; dead internal shims are deleted.** Ship adjacent migrations for external data/wire contracts; delete obsolete internal helpers when migrating callers. [Details](references/evolution-and-incidents.md).
11. **Default to no comments; route prose to its home.** Reshape confusing code; encode warning comments into types, tests, or ratchets; put contracts in `docs/` and rationale in `.agents/notes/`; keep only external quirks, public SDK docstrings, formatter or explained directives, license headers, and one-line note/issue links. Write exact names without reasoning transcripts or AI filler.

## Workflow A: bootstrap governance

Use when a repository lacks `AGENTS.md`, or has one that grew into a wall. Most future sessions never load this skill: put every standing behavior into `AGENTS.md`.

1. Audit first: run the health table in [review-and-audit.md](references/review-and-audit.md) to pick the starting rung. **Risk overrides rung:** active incidents run Workflow D now; active defect classes get a Day 1 ratchet.
2. Follow [adoption-ladder.md](references/adoption-ladder.md). Day 1 (15 min): `AGENTS.md` from [templates/AGENTS.md](templates/AGENTS.md), `CLAUDE.md` containing `@AGENTS.md`, `.agents/notes/` with [the notes README](templates/agent-notes-README.md), and one note for the decision most likely to be undone.
3. Brownfield: never rewrite everything. Move rationale into notes, rewrite history as current state, link instead of duplicating rules, and `--init` a ratchet baseline instead of fixing all legacy violations first.
4. Fill templates only with verified repository facts; delete unused placeholders.
5. Wire scripts into CI and make each fail once on purpose.

## Workflow B: ship a non-trivial change without adding entropy

1. **Load context.** Read root and subtree `AGENTS.md` for the paths you will touch. Search notes: `rg -l -i "<term>" .agents/notes/{implemented,rejected,proposed} | xargs head -n 3`, then open the matches. Do not re-propose a rejected option without new evidence that beats its recorded reason.
2. **Decide where it lives.** New behavior registers at an existing extension point near its owner; state has one named owner. If the change needs a new seam, format version, or dependency, that is a decision: open or update a note.
3. **Separate faces.** Moves, renames, and formatting go in their own commit or PR; behavior changes go in the next.
4. **Write evidence first where possible.** Sharpen ambiguous goals into observable entry-path outcomes first; mock only network, clock, or model boundaries.
5. **Implement.** Prefer self-explanatory names and types over comments; when two fixes fail the same gate, test their shared premise before trying a third.
6. **Update in the same change:** module README or `docs/` for changed behavior; the owning note (move a `proposed/` note to `implemented/` in present tense once its stated scope ships); the `AGENTS.md` line if a standing rule changed.
7. **Verify narrowly, report honestly.** Run the narrowest checks covering the changed paths plus governance scripts; prove each new guard fails on an invalid case; report only commands actually run. CI owns the exhaustive matrix.

## Workflow C: review a change or audit a repository

1. Review from a fresh, read-only context when possible, reading requirements before the diff: map changed paths to `AGENTS.md`, guidelines, and notes.
2. Apply the blocking checks in [review-and-audit.md](references/review-and-audit.md), trace beyond `grep`, and prove key safety claims by running code.
3. For a repository audit, score the twelve health signals and report each finding with its evidence command, grade, owning rule, and smallest adoption rung.

## Workflow D: turn an escaped bug into a permanent guardrail

1. Reproduce and fix the root cause with a real-entry regression test; confirm it fails with the bug restored.
2. If subtle, systemic, and costly to rediscover, write `docs/postmortem/yyyy-mm-dd-slug.md` from [the template](templates/postmortem.md): summary, timeline with wrong hypotheses, root cause, why each safety net missed it.
3. Add class-level guardrails at the highest level that works (architecture, types, lint/ratchet, test, prose rule last linking the postmortem), and prove each fails on the bug.
4. If the fix changes a design decision, update or supersede the owning note.

## Tools

Zero-dependency Node.js (>= 18) scripts. Run from this skill's directory with `--root <repo>`, or copy into `scripts/governance/`. Each supports `--help` and `--version`; exit 0 ok, 1 violation, 2 usage/config error.

| Script | Enforces |
|---|---|
| [verify-doc-budgets.mjs](scripts/verify-doc-budgets.mjs) | Word ceilings (exact & glob defaults, CJK-aware); `--base` fails raised or loosened effective ceilings |
| [verify-agent-notes.mjs](scripts/verify-agent-notes.mjs) | Note paths, status, non-empty sections, no index, optional `--warn-words`; `--base` freezes `archived/` and `rejected/` |
| [ratchet-baseline.mjs](scripts/ratchet-baseline.mjs) | Fingerprinted legacy baseline for regex or linter findings; `--base` fails loosening; no add command |
| [verify-md-links.mjs](scripts/verify-md-links.mjs) | Relative Markdown links and heading anchors resolve (default-skips packaged starter templates) |

Templates in [templates/](templates/): root and docs `AGENTS.md`, notes README, note lifecycles, postmortem, budget manifest, ratchet config, hooks, CI workflow, CODEOWNERS, PR template. Optional companion skills in this suite: `doc-stewardship` (small-model doc sync and `docs-context.mjs`), `unslop` (plain briefings, anti-calque prose, comment routing), and `adversarial-review` (read-only breaker and blast-radius proof).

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
