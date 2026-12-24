---
name: doc-stewardship
description: Use when maintaining repository documentation after small PRs, running a dedicated doc-steward agent, building path-to-doc ownership maps for minimal small-model context, or performing periodic doc and note pruning. Independently installable companion skill.
---

# Doc Stewardship

Keep repository documentation accurate across frequent small PRs without loading full engineering manuals into every session. This skill is designed for dedicated documentation-maintenance agents (including small or local models) and bounded incremental work.

## Core boundary

- **Follow the repository's own rules first.** Read root and ancestor `AGENTS.md` plus any documentation or note README already in the repository. If the repository has no note-archiving policy, report archival candidates instead of inventing a lifecycle protocol.
- **Feature PRs still own their contract docs.** A post-PR steward catches omissions and drift; it never excuses feature PRs from updating CLI flags, errors, or configs in the same change.
- **Never overclaim.** `docs-context.mjs` reports **declared minimum context** and **advisory review candidates**, never a semantic proof that documentation matches code. Label every finding honestly: `reproduced`, `verified`, or `static lead`. Never promote a static code-reading guess into a confirmed runtime bug.
- **Stop instead of truncating.** If a dispatch exceeds your context window or reveals an unmapped cross-cutting subsystem, request a narrower slice or scope expansion rather than dropping mandatory `AGENTS.md` instructions.

## Mode 1: incremental post-PR doc sync

Use after a PR merges (or on a PR branch before merge) to verify and repair documentation drift within a bounded diff.

1. **Require a bounded dispatch:** base ref or commit range, changed paths, allowed edit areas, and role (if configured).
2. **Compute declared context first:** run `node scripts/governance/docs-context.mjs --base <ref> --role doc-steward` (or from this skill's `scripts/` directory with `--root <repo>`). Read every listed `AGENTS.md`, owning doc, role doc, and pinned rationale note before editing.
3. **Check unmapped paths:** an unmapped path means "no declared owner", not "no docs affected." Inspect it briefly when it changes a public CLI, API, config, or error contract.
4. **Verify against real code:** compare every touched and untouched review candidate against the actual diff. Update current-state docs in present tense, relocate misplaced module/public contract prose out of source comments into `docs/` (flagging historical rationale walls for `.agents/notes/`), replace drifted hand-copied catalogs with links or generator updates, strip history phrases ("previously", "we decided") and AI filler, and replace machine-translated calques in touched paragraphs with idiomatic project terminology (flagging uncertain domain terms for human confirmation).
5. **Run repository checks:** run the repository's existing doc budget, link, note, and generator `--check` commands (only what the repository configures). Report only commands actually run.
6. **Return a bounded handoff:** lead with 1–2 plain sentences stating what docs changed and what needs human attention, followed by exact changed paths, commands run, and any `static lead` or terminology questions.

[Detailed incremental and periodic SOP](references/stewardship-workflows.md)

## Mode 2: periodic pruning

Use on a fixed cadence (for example weekly or every 20 merged PRs) over a finite maintenance slice — never open-ended repo rewrites.

1. **Pick one finite slice** (one directory or one maintenance category per PR):
   - Split an oversized or high-conflict doc by contract/owner, leaving a thin navigable parent and repairing inbound links.
   - Replace hand-maintained tables (CLI flags, error codes, org/role diagrams) with a generator plus `--check`, or delete duplicates and link the source file.
   - Archive completed decision notes that **no longer guide active architecture** (keep implemented notes that still explain current constraints) and delete `rejected/` proposals that are no longer tempting — only when the repository defines those lifecycles.
2. **Repair every inbound link** before moving or deleting any doc or note, then run the repository's link, budget, and note checks.
3. **Store cadence state outside notes.** Keep schedules and checkpoints in CI, issues, or the task tracker — never in a growing decision note.

## Tool and template

- [`scripts/docs-context.mjs`](scripts/docs-context.mjs): zero-dependency Node.js (>= 18) script. Modes: `--context <paths...>`, `--base <git-ref>`, `--check`. Supports repeatable `--manifest <file-or-glob>` fragments so teams do not collide on one central ownership file.
- [`templates/docs-ownership.manifest.json`](templates/docs-ownership.manifest.json): starter ownership manifest (version 1).

## References

| Load | When |
|---|---|
| [stewardship-workflows.md](references/stewardship-workflows.md) | Running incremental sync, periodic pruning, or splitting hot docs |
| [ownership-routing.md](references/ownership-routing.md) | Authoring or fragmenting ownership manifests and interpreting routing output |
