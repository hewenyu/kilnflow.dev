# Comment hygiene, suppression triage, and constraint encoding

Detailed rules for Pass 1 of `unslop`: auditing source comments from a fresh perspective, handling lint/type suppressions, and converting fragile text warnings into structural guarantees.

## Mechanical pre-scan before LLM audit

Run [`../scripts/verify-diff-hygiene.mjs`](../scripts/verify-diff-hygiene.mjs) first on `--base <ref>` or `--files <path>...` (`--json`). It lexes strings, templates, regexes, and Rust raw strings/lifetimes so only real comments are inspected:

- Fix every blocking `banned-ts-ignore`, `unexplained-suppression`, `section-banner`, and `unlinked-todo` violation before review.
- Treat `triage[]` (`operational-warning`, `commented-out-code`) as starting leads for encoding or deletion (use `--strict-warnings` in CI to fail on them).

## Fresh-context comment audit

After mechanical violations are cleared, an agent that just wrote a function is still blind to narration excusing messy structure. On multi-file diffs, spawn a **read-only subagent** given only the diff (or target files) and this brief:

> Audit every remaining comment in scope. Touch no files. Allow a comment to survive only if it is (1) a license header, (2) proven non-obvious behavior forced by an external dependency, OS, or protocol we cannot reshape, (3) a formatter directive, or an explained suppression on a genuinely faulty or style-only rule, (4) a public API signature contract docstring, or (5) a one-line link to an issue, RFC, postmortem, or decision note for a constraint code cannot express. Everything else fails:
> - Narration, redundant explanations, and reasoning transcripts → mark `DELETE`.
> - Comments explaining surprising behavior in *our own* code → mark the exact symbol `MUST KILL (reshape)` and state the rename, extraction, or type change that makes it self-evident. Never shorten an alibi into a smaller comment.
> - Module/public contract blocks or historical rationale blocks → mark `RELOCATE` (`docs/` for live contracts; `.agents/notes/` for decision rationale).
> - Operational warnings (`IMPORTANT`, `do not remove`, `must call X before Y`) → trace callers and history (`git log -S`); mark `ENCODE` with the cheapest structural check.

## Vetting auditor flags before editing

The caller vets every flag before changing code:

- **Never break intentional safety code.** Reject any flag that misreads a legitimate guard, teardown step, or external protocol requirement as dead weight.
- **Trace before deleting warnings.** Before removing `IMPORTANT`, `do not remove`, or `hack for X`, trace its callers and check `git log -S` or `.agents/notes/`. If it guards an external quirk still live today, keep a tight one-line citation. If it guards an internal fragility, reshape or encode it.
- **Keep reshapes surgical.** Fix trivial `MUST KILL` flags directly in scope: rename misleading identifiers, extract a predicate with an exact name, replace `any` or loose option bags with discriminated unions, delete unreachable branches. If a fix requires changing cross-module architecture, sketch the design and ask for approval rather than widening the PR unannounced.

## Encoding operational constraints

When a comment warns future readers not to break an invariant (`// do not reorder these fields`, `// talk to auth team before changing`, `// must close stream before deleting temp dir`), prose alone will eventually be skipped. Pick the **highest-leverage in-scope mechanism**:

| Level | Mechanism | Example |
|---|---|---|
| 1. Type / API shape | Make the invalid call unrepresentable | Accept a `VerifiedToken` newtype instead of `string`; return a scoped disposable (`using` / `with`) instead of a "remember to close" comment |
| 2. Runtime invariant | Fail fast at the boundary or constructor | Assert wire field order during schema initialization |
| 3. Behavior test | Real-entry regression test that fails if violated | Test that partial shutdown flushes records before removing temp files |
| 4. Lint / ratchet / CODEOWNERS | Static check naming the replacement, or owner gate | Ratchet banning raw `.kill(` outside the process supervisor; `CODEOWNERS` on auth schemas |

Once encoded and verified failing when broken, delete the warning comment. If unattended mode lacks permission to add a gate outside scope, leave a concise `ENCODE OPEN` item in the final report.

## Provenance

Adapted from [Lauren Tan (`@poteto`) / pstack](https://github.com/cursor/plugins/tree/main/pstack) (`no-comments`, `comment-sicko`, and `encode-lessons-in-structure`, MIT), extended with four-way contract/rationale routing into `docs/` and `.agents/notes/`.
