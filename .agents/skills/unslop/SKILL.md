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

1. **Reply-only explanation, briefing, or pasted-text rewrite:** stay strictly read-only. Load [plain-and-idiomatic.md](references/plain-and-idiomatic.md), reply directly, run no diff/audit, edit no files, and claim no unrun checks. When executing tools, confirm cleanliness with `verify-diff-hygiene.mjs --snapshot` / `--verify-clean` in a temp path outside `--root`.
2. **Named document edit:** edit **only** those files using Pass 2 and [plain-and-idiomatic.md](references/plain-and-idiomatic.md), honoring ancestor `AGENTS.md`, then run link/budget checks.
3. **Code or PR cleanup:** inspect named files or `merge-base <base> HEAD` through the working tree, read ancestor `AGENTS.md`, run Pass 1 and Pass 2 in scope, and preserve intentional safety checks.

## Pass 1: mechanical pre-scan and four-way comment routing

Run [`scripts/verify-diff-hygiene.mjs`](scripts/verify-diff-hygiene.mjs) first instead of hunting suppressions by prompt:

```sh
node scripts/verify-diff-hygiene.mjs --base <base> --json   # or --files <path>...
```

- **Blocking (exit `1`):** `@ts-ignore`, unexplained suppressions (`@ts-expect-error`, `eslint-disable`, `# type: ignore`, `# noqa`, `//nolint`, `#[allow]`), section banners, and unlinked task markers. Fix root types/bugs or reshape code; never silence them.
- **Advisory triage (`triage[]`):** operational warnings and commented-out code. Pass `--strict-warnings` to gate CI.

For remaining suspicious comments on non-trivial diffs, run a fresh read-only review ([comment-hygiene.md](references/comment-hygiene.md)) and route four ways:

1. **Confusing own code** → reshape names, helpers, or types and delete the comment.
2. **Operational warning** → encode as type, runtime invariant, real-entry test, or ratchet, then delete the comment.
3. **Module/public contract** → consolidate into owning `docs/` or module `README.md`.
4. **Historical rationale / rejected options** → relocate to `.agents/notes/` when used.

**Allowlist (keep only when proven live):** license headers, non-obvious external quirks (with link/repro), formatter or explained style-only directives, public SDK signature docstrings, and one-line issue/RFC/postmortem/note links.

## Pass 2: prose unslop, plain briefings, and idiomatic localization

Apply [prose-unslop.md](references/prose-unslop.md) and [plain-and-idiomatic.md](references/plain-and-idiomatic.md):

- **Lead with plain cause-and-effect** (what changed, who is affected, next step) before `file:line` and command output.
- **Use idiomatic domain terms over dictionary calques** (software `fixture` → test data/setup, not `"夹具"`; keep symbols like `pytest.fixture` literal). Cut AI filler and vague metaphors.
- Keep **one Diátaxis mode per document** (Reference, How-to, Explanation, or Tutorial).

## Verify and report

Re-run affected tests, typechecks, linters, link/budget checks, and `verify-diff-hygiene.mjs`. Report only commands actually run plus comments deleted, symbols reshaped, contracts/notes relocated, constraints encoded (or open), and suppressions removed.

## References

| Load | When |
|---|---|
| [plain-and-idiomatic.md](references/plain-and-idiomatic.md) | Plain human briefings or anti-calque localized technical prose |
| [comment-hygiene.md](references/comment-hygiene.md) | Triage workflows, constraint encoding, or fresh comment-audit passes |
| [prose-unslop.md](references/prose-unslop.md) | Cutting AI tells, Diátaxis modes, and tightening PR/doc prose |
