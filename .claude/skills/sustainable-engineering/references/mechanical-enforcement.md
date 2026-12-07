# Mechanical enforcement: gates, ratchets, and negative controls

A rule that only lives in prose is followed until the first busy week or the first agent that did not load it. A rule wired into an executed check holds regardless of who or what writes the code.

## From recurring mistake to structural gate

Assume every future contributor is an agent that sees only the file it opened, copies the nearest example, and takes the shortest path that compiles. When a review comment or mistake class appears a second time — or when someone writes a warning comment (`do not remove`, `must call X first`) — fix it at the **highest level that works**:

1. **Eliminate it with architecture.** Give state one owner, hide internals so forbidden imports fail to compile, and delete dead internal ways an agent would copy.
2. **Enforce it with types or a lint/ratchet** whose error message names the exact replacement file, type, or function. Freeze legacy findings with a ratchet (below) instead of exempting directories.
3. **Prove observable behavior** through a real-entry test; delete tests that stay green when behavior breaks.
4. **Write prose in `AGENTS.md` or guidelines last**, only for judgment calls, pairing each rule with what enforces it. If a prose rule is broken again, promote it to a check in the same change.
5. **Wire every check into CI** and prove it fails with a negative control (below); allow only narrow, explained, owner-approved exceptions.

### Semantic bug classes: one owner, ratchet the raw call

A regex cannot prove that a `kill()` is followed by an awaited exit. Make the class structural: one named owner performs the operation correctly (`terminateProcessAndWait(child, deadline)`), its tests prove the semantics through the real entry path, and a ratchet rule bans the raw primitive (`\.kill\(`) outside that owner's file.

## The ratchet baseline

A new rule with 300 existing violations cannot wait for every fix. The ratchet records existing violations exactly, rejects every new one, and lets the record only shrink. [`ratchet-baseline.mjs`](../scripts/ratchet-baseline.mjs) implements it; `--help` lists every option, and [templates/ratchet.config.json](../templates/ratchet.config.json) has TypeScript, Python, Rust, and multi-language examples.

- **Fingerprint each finding**, not each file: path plus a hash of the normalized matched text, with a count. A file with three legacy violations does not get permission for a fourth.
- **Stable under whitespace.** Indentation and whitespace-run changes within a line, and moving lines within a file, keep the fingerprint; other reformatting does not. Editing the violating line makes it a new finding: fix it completely.
- **Moves keep their allowance.** After `git mv`, or extracting legacy lines into a new file, `--prune --base <ref>` carries each allowance to the file the change adds or renames. Per-fingerprint totals never grow, and one extra finding still fails.
- **Stale entries fail** until `--prune` removes them in the same change, so the baseline cannot hide a later regression.
- **Every configured rule is recorded**, even with zero findings, so a rule cannot ship unrecorded and adopt new debt later. A rule that scans zero files is an error unless marked `"allowEmpty": true`. A retired rule stays as a tombstone with its reason.
- **No command adds allowances, and `--base` makes that mechanical.** Against the merge-base, CI fails when a recorded rule grows, leaves the config/baseline, changes its pattern, or widens exclusions. [templates/CODEOWNERS](../templates/CODEOWNERS) puts the checker under owner review.
- **Cleanup stop-loss.** Fix active failures, add real-entry regression tests, and freeze the class. Once active harm is contained and new debt is blocked, return to product work and pay down legacy entries opportunistically when touching a file; never stall product delivery to chase a zero baseline. A flat baseline still blocks new debt; retire a rule only when its invariant is obsolete.

```sh
node scripts/governance/ratchet-baseline.mjs --init                    # once, when adopting
node scripts/governance/ratchet-baseline.mjs --base origin/main        # every CI run and pre-push
node scripts/governance/ratchet-baseline.mjs --prune --base origin/main  # when fixing or moving legacy findings
node scripts/governance/ratchet-baseline.mjs --list                    # remaining debt and scanned-file counts
```

Scanners behind the same contract: `"multiline": true` (whole-file match for multi-line blocks), `mustMatch`/`mustNotMatch` self-tests (exit 2 if a regex stops matching), and `--findings <json>` for `"external": true` parser-based linter rules (prefer over regex when a linter already owns the rule). Per-line regex is the default and also matches inside strings/comments.

## Gates that matter by year two

- **Dependency direction.** Enforce module boundaries with dependency-cruiser or eslint-plugin-boundaries (TypeScript), import-linter (Python), Go `internal/` packages, or Rust crate visibility, each proven with one forbidden import.
- **Split hot baselines.** With many parallel branches, keep one ratchet config and baseline per package (`--config`) so unrelated changes do not conflict on one file.

## Generated artifacts: generate plus `--check`

Anything derivable from source or authoritative specs (API tables, config catalogs, CLI help, schema docs, org/role diagrams and ownership tables) is generated, committed, and freshness-checked:

```sh
<generator> --check            # preferred: render in memory and compare
<generator> && git diff --exit-code -- <out> && test -z "$(git status --porcelain -- <out>)"   # fallback: also catches untracked output
```

## Fast local hooks, exhaustive CI

| Layer | Runs | Purpose | Budget |
|---|---|---|---|
| pre-commit | Staged-file lint/format, whitespace | Keep commits clean | Seconds |
| pre-push | One incremental whole-repo check (typecheck, ratchet) | Catch the common break before CI | Under a minute |
| Local, by judgment | The narrowest test that fails on this change's regression | Evidence | Minutes |
| CI | Every gate, full test matrix, coverage, platforms, build | Exhaustive authority | Whatever it takes |

- **Hooks stay fast.** A slow hook gets bypassed with `--no-verify`. Start from [templates/lefthook.yml](../templates/lefthook.yml).
- **Focused local evidence.** Select checks from the changed paths (`git diff --name-only <base>...`). Do not run the full suite by reflex.
- **CI owns exhaustiveness.** [templates/github-actions-governance.yml](../templates/github-actions-governance.yml) wires these scripts with `--base`; add your stack's gates beside them.

## Negative controls: prove the guard fails

A check never seen failing may not check anything: a wrong glob or an always-true assertion looks green. For every new or changed check or test:

1. Introduce the exact regression it exists to catch.
2. Run the real runner and watch it fail for the expected reason.
3. Revert and watch it pass.

Keep a permanent negative-control test where the check is code.

- **Fail on an impossible empty scan.** Assert that a gate found files, so a narrowed glob cannot silently pass. Mandatory regex rules and the Markdown link scan exit 2 when they match no files; an empty notes tree and an empty `--findings []` are allowed, so the linter feeding `--findings` owns its own coverage.
- **Fail loudly on misconfiguration.** A missing config or manifest is exit 2, not a pass.

## Provenance

[DeepSeek Harness](https://github.com/deepseek-ai/deepseek-harness) `scripts/baseline-inventory.ts` (fingerprint inventory, `--prune`, no add command), `scripts/run-gates.ts`, `lefthook.yml`, and `docs/testing.md` ("a guard only guards if the regression fails it").
