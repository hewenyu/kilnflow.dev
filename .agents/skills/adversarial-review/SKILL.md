---
name: adversarial-review
description: >-
  Use for adversarial PR or design reviews, multi-model interrogation ("break this diff",
  "challenge this", "find blind spots"), or blast-radius analysis ("what else could this break").
  Strictly read-only: keeps only findings proven by running code and proves the core safety fact
  beyond grep. Independently installable skill.
---

# Adversarial Review: Interrogate and Blast Radius

Try to break a change or design from a fresh perspective, trace failures where symbol search stops, and report only what execution proves. A plausible-sounding review writeup without executed proof creates false confidence or false alarms.

## Hard read-only contract

- **Never edit repository files.** Do not modify, create, or delete tracked files, and do not commit or push.
- **Snapshot and verify via code:** run [`scripts/verify-review-proof.mjs`](scripts/verify-review-proof.mjs) (`--snapshot <tmp>/pre.json` before probes, `--verify <tmp>/claims.json --check-snapshot <tmp>/pre.json` after). It executes commands in an isolated external `TMPDIR`, checks every `file:line`, and exits `1` if the worktree drifts.

## Frame before attacking

1. **Establish scope:** caller-named files/commits, otherwise `git merge-base <base> HEAD` through the working tree.
2. **Load contracts first:** read root and ancestor `AGENTS.md`, touched `docs/`, and matching `.agents/notes/` (`rg -l -i "<term>" .agents/notes/{implemented,rejected,proposed}`).
3. **Restate intent** in 2–4 plain sentences. Ask only when intended behavior is ambiguous.

## Mode 1: interrogate (adversarial breaker)

Use on PRs, branches, or designs ([protocol](references/interrogate-protocol.md)):

1. **Fresh context:** spawn 1–3 independent read-only adversaries (distinct models or clean subagents), passing only scope, intent, and repository contracts.
2. **Structured claims, executed proof:** adversaries submit JSON claims (`title`, `grade`, `file`, `line`, `command`, `expectExit`, `expectOutput`, or `blockedBy` for `static lead`). Discard style opinions and unrun guesses.
3. **Mechanically verify and deduplicate:** pass candidate claims through `verify-review-proof.mjs --verify <claims.json> --check-snapshot <pre.json> --drop-refuted --json`. Keep only proven failures; merge duplicates by root cause. Zero verified findings is valid.

## Mode 2: blast radius (prove the safety fact)

Use when a small diff touches shared contracts, state, teardown, or persistence ([checklist](references/blast-radius-proof.md)):

1. **Isolate the one invariant safety depends on** and prove or falsify it first.
2. **Trace beyond `grep`:** wire/JSON schemas, DB columns, cross-language consumers, teardown/microtask ordering, pinned dependencies, flags, and multi-hop callers.
3. **Climb the 5-step ladder:** (1) assertion → (2) `file:line` → (3) walkthrough → (4) **executed module/CLI probe** → (5) **running-app repro**. `verify-review-proof.mjs` enforces a runnable `command` whenever `proofStep >= 4`; otherwise label `unproven` (`static lead`).

## Output contract

Lead with **plain verdict** (1–3 sentences: `APPROVE` vs `REQUEST_CHANGES`, affected caller/condition, next action), then emit verified output from `verify-review-proof.mjs`:

- **Intent:** restated contract.
- **Safety fact:** invariant, step reached (1–5), command output (or `blockedBy`).
- **Verified findings:** `reproduced` or `verified`, `file:line`, command, actual vs expected output, minimal fix. List environment-blocked items separately as `static lead`.
- **Cleared & dropped:** safe paths checked and refuted claim count.
- **Cheapest regression guard:** smallest permanent test or check to commit.

## Tool

[`scripts/verify-review-proof.mjs`](scripts/verify-review-proof.mjs) is a standalone zero-dependency Node.js (>= 24) script (`--help` and `--version`). Run it from this skill's directory with `--root <repo>`:

- `--snapshot <out>`: save a pre-review worktree snapshot outside `--root`.
- `--verify <claims.json>`: check every `file:line`, execute `safetyFact` (`proofStep >= 4`) and `reproduced`/`verified` commands in an isolated external `TMPDIR`, and compare against `--check-snapshot <file>`. Add `--require-clean`, `--drop-refuted`, `--out <file>`, `--timeout-ms <n>`, or `--json`.
- `--verify-clean <file>`: verify the worktree still matches the snapshot.

Exit codes: `0` verified clean, `1` citation/proof/safety-fact/worktree failure (or refuted claim without `--drop-refuted`), `2` usage or schema error.

## References

| Load | When |
|---|---|
| [interrogate-protocol.md](references/interrogate-protocol.md) | Fresh/multi-model adversary briefs, `claims.json` schema, and coordinator triage |
| [blast-radius-proof.md](references/blast-radius-proof.md) | Beyond-`grep` boundaries and the 5-step safety-proof ladder |
