---
name: unslop
description: >-
  Use to explain technical changes or decisions in plain human language ("说人话"), remove
  machine-translated calques and stiff translationese ("信达雅", "去机翻味") from docs or pasted
  text, or clean a PR before review by stripping unnecessary code comments, routing contracts to
  docs/ and rationale to notes, auditing lint/type suppressions, and cutting AI prose filler.
  Independently installable skill.
---

# Unslop: Plain Language, Comment Routing, and Prose Hygiene

Make technical communication immediately understandable to humans while keeping code free of dead-weight commentary and documentation free of AI filler or machine-translation calques.

## Deliverable and permission gate

Classify the request **before** reading diffs or touching files:

1. **Reply-only explanation, briefing, or pasted-text rewrite** (caller asks for a plain-language explanation, status/decision summary, or pasted-text polish without asking to edit files): **stay strictly read-only**. Load [plain-and-idiomatic.md](references/plain-and-idiomatic.md), reply directly, run no `git diff` or Pass 1 audit, touch no files, and claim no unrun checks.
2. **Named document edit** (caller names specific Markdown/doc files): edit **only** those files using Pass 2 and [plain-and-idiomatic.md](references/plain-and-idiomatic.md), following root/ancestor `AGENTS.md` and `docs/AGENTS.md`, then run configured link and budget checks. Never create extra files without permission.
3. **Code or PR cleanup** (caller asks to clean a branch, diff, or source files before review): inspect named files or `git merge-base <base> HEAD` through the working tree, read root/ancestor `AGENTS.md`, run Pass 1 and Pass 2 in scope, and never delete intentional runtime safety checks.

## Pass 1: code comment hygiene and four-way routing

Compilers and tests check code; nothing checks comments, so stale comments mislead future sessions. On non-trivial code diffs, audit comments with fresh eyes (spawn a read-only subagent when available; see [comment-hygiene.md](references/comment-hygiene.md)) and route every unjustified comment four ways:

1. **Explains confusing own code** (narration, workaround sermons, commented-out code) → **Reshape the code** (rename symbols, extract a helper, narrow types, delete dead branches) so it explains itself, then delete the comment. Never dump line-by-line code narration into `docs/`.
2. **States an operational warning** (`// IMPORTANT: do not remove`, `// call init() first`) → trace callers and history first. Encode the invariant at the cheapest reliable level in scope — **type system → state/constructor shape → real-entry test → lint or ratchet** — then delete the comment. If encoding exceeds scope, report the unenforced constraint.
3. **Describes a module or public behavior contract** (CLI flags, wire formats, config semantics, error guarantees) → **Consolidate into the owning `docs/` file** (or module `README.md`).
4. **Records historical why or rejected options** → **Relocate to `.agents/notes/`** when the repository uses decision notes.

### What survives in code (strict allowlist)

Keep a comment only when proven true on a live path today:

- Legal or license headers.
- Non-obvious external vendor, OS, hardware, or protocol quirks you cannot change (cite the issue, spec, or repro).
- Formatter directives, or lint/type suppressions on faulty/style-only rules — **never** suppressions hiding real type, safety, or error bugs (`@ts-ignore`, `eslint-disable`, `# noqa`, `#[allow]` on correctness rules are `MUST KILL` refactor targets).
- Concise docstrings on exported public SDK/library signatures where docstrings are the contract surface.
- A one-line link to an issue, RFC, postmortem, or decision note for a constraint code cannot express.

## Pass 2: prose unslop, plain briefings, and idiomatic localization

Apply [prose-unslop.md](references/prose-unslop.md) for technical prose and [plain-and-idiomatic.md](references/plain-and-idiomatic.md) for human briefings or non-English localization:

- **Lead with plain cause-and-effect** for human readers (what changed, who is affected under what condition, what decision or next step follows), pairing verifiable `file:line` and command evidence underneath when needed.
- **Use idiomatic domain phrasing over dictionary calques** (`fixture` → test sample/setup, not `"夹具"` in software; keep exact code symbols like `pytest.fixture` literal), and cut AI buzzwords, empty metaphors, throat-clearing, and emphasis inflation.
- Keep **one Diátaxis mode per document** (Reference, How-to, Explanation, or Tutorial); split and link mixed documents when scope allows, or propose the split in your handoff.

## Verify and report

For file edits, re-run affected tests, typechecks, linters, link checks, and doc budgets. Report only commands actually run, listing comments deleted, symbols reshaped, contracts/notes relocated, constraints encoded (or open), and suppressions removed.

## References

| Load | When |
|---|---|
| [plain-and-idiomatic.md](references/plain-and-idiomatic.md) | Explaining changes or decisions in plain human words, or writing/editing Chinese and localized technical text without machine-translation calques |
| [comment-hygiene.md](references/comment-hygiene.md) | Auditing code comments, suppressions, warning comments, or spawning a fresh comment-hunter pass |
| [prose-unslop.md](references/prose-unslop.md) | Cutting AI tells, applying Diátaxis modes, and tightening technical prose or PR descriptions |
