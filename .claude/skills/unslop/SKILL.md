---
name: unslop
description: Use before opening or merging a PR to strip unnecessary code comments, reshape confusing code instead of explaining it, route misplaced contracts to docs/ and rationale to decision notes, audit lint or type suppressions, and cut AI prose tells from documentation, READMEs, and PR descriptions. Independently installable skill.
---

# Unslop: Comment Routing and Prose Hygiene

Eliminate dead-weight code commentary and AI prose filler without losing real constraints, public contracts, or decision history. Code is checked by compilers and tests; comments are checked by nothing, so stale comments mislead future sessions and excuse unclear code.

## Scope and boundaries

- **Scope:** use the files, docs, or text named by the caller; otherwise inspect the diff from `git merge-base <base> HEAD` through the working tree (default base: `main` or `master`).
- **Follow repository rules first:** read root and ancestor `AGENTS.md` (plus `docs/AGENTS.md` and `.agents/notes/README.md` when present) before relocating prose.
- **Stay inside the fence:** reshape local names, types, and small helpers in scope, but never widen into cross-repo rewrites or delete intentional runtime safety checks.

## Pass 1: code comment hygiene and four-way routing

On non-trivial diffs, audit comments from a fresh, skeptical perspective (spawn a read-only comment-auditor subagent when available; see [comment-hygiene.md](references/comment-hygiene.md)). Judge every added or modified comment — and every lint or type suppression — against one question: *why wasn't this expressed in code, a check, or its owning document?*

Route every unjustified comment four ways instead of leaving or shortening it:

1. **Explains confusing own code** (`// loop through items to filter active`, workaround sermons, commented-out code) → **Reshape the code** (rename the symbol, extract a named helper, narrow the type, delete dead branches) so the code explains itself, then delete the comment. Never move line-by-line code narration into `docs/`.
2. **States an operational warning** (`// IMPORTANT: do not remove`, `// caller must invoke init() first`) → trace the symbol in callers and history first. Encode the constraint at the cheapest reliable level in scope — **type system → state/constructor shape → real-entry test → lint or ratchet rule** — then delete the comment. If encoding is out of scope or needs human approval, report the unenforced constraint explicitly rather than silently dropping the warning.
3. **Describes a module boundary or public behavior contract** (CLI flags, wire formats, config semantics, error guarantees repeated across source headers) → **Consolidate into the owning `docs/` file** (or module `README.md`) as current-state reference, leaving one home for the contract.
4. **Records historical why or rejected alternatives** (`// we tried Redis here in v1...`, reasoning transcripts) → **Relocate to `.agents/notes/`** when the repository tracks decision notes (or strip derivation chatter and cite the commit/PR).

### What survives in code (strict allowlist)

Keep a comment only when proven true on a live path today:

- Legal or license headers.
- Non-obvious behavior forced by an external vendor, OS, hardware, or protocol you cannot change (cite the upstream issue, spec, or reproduction).
- Formatter directives, or lint/type suppressions on genuinely faulty/style-only rules — **never** suppressions hiding real type, safety, or error-handling bugs (`@ts-ignore`, `eslint-disable`, `# noqa`, `#[allow]` on correctness rules are `MUST KILL` refactor targets).
- Concise docstrings on exported public SDK/library signatures where docstrings are the language's contract surface.
- A one-line link to an issue, RFC, postmortem, or decision note for a constraint code cannot express.

## Pass 2: prose unslop and single-mode docs

Run [prose-unslop.md](references/prose-unslop.md) across every touched Markdown file, docstring, commit message, and PR description:

- Cut AI vocabulary (`delve`, `pivotal`, `crucial`, `underscore`, `showcase`), empty metaphor nouns (`surface`, `substrate`, `landscape`, `vector`), throat-clearing (`it is important to note`), `"serves as"` / `"not just X, but Y"`, trailing `-ing` filler, and bold-every-noun inflation.
- Name exact symbols, files, flags, commands, and numbers; write in active voice and present tense, one thought per sentence.
- Keep **one Diátaxis mode per document** (Reference, How-to, Explanation, or Tutorial); split and link mixed documents.

## Verify and report

Re-run affected tests, typechecks, linters, link checks, and doc budgets after any reshape or relocation. Report only commands actually run, listing: comments deleted, symbols reshaped, contracts/notes relocated, constraints encoded (or open for approval), and suppressions removed.

## References

| Load | When |
|---|---|
| [comment-hygiene.md](references/comment-hygiene.md) | Auditing code comments, suppressions, warning comments, or spawning a fresh comment-hunter pass |
| [prose-unslop.md](references/prose-unslop.md) | Cleaning docs, notes, READMEs, commit messages, or PR descriptions |
