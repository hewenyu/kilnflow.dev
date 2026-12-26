# Interrogate protocol: fresh-context and multi-model breaking

How to run Mode 1 of `adversarial-review` so independent adversaries uncover real edge-case bugs without flooding the review with style noise or hallucinated risks.

## Why fresh context and model diversity matter

The session that wrote a change shares the exact assumptions that caused its bugs. A fresh read-only subagent — or better, two or three adversaries across distinct model families or separate worker sessions — approaches the diff without sunk-cost bias and probes different failure classes (state races, path canonicalization, error handling, boundary bypasses).

## Preparing isolated scope

- **Committed branch diff:** pass the merge-base comparison (`git diff <base>...HEAD`, or resolve `base_sha=$(git merge-base <base> HEAD)` and inspect `"$base_sha..HEAD"`).
- **Uncommitted working-tree changes:** if spawning parallel workers in separate worktrees, copy staged, unstaged, and untracked diff artifacts into each throwaway worktree so adversaries test the exact code under review; otherwise run read-only adversaries that keep temporary probe scripts in `mktemp -d` outside the repository.
- **Designs and plans (before code exists):** adversaries probe the *current* codebase with small scripts or throwaway prototypes to falsify assumptions in the proposal (for example, proving an API does not preserve ordering under concurrency).

## Structured claims brief (`claims.json`)

Capture a pre-review snapshot outside the repository (`node scripts/verify-review-proof.mjs --snapshot <tmp>/pre.json`), then give each adversary scope, restated intent, relevant `AGENTS.md` / `docs/` / `.agents/notes/` paths, and this brief:

> Break this change against its stated intent and repository contracts. Do not edit tracked repository files; put any probe scripts in a temporary directory and clean them up. Emit candidate findings as JSON matching `claims.json` (`intent`, optional `safetyFact`, `findings[]`):
> - `reproduced` / `verified`: require `title`, `grade`, `file` (repo-relative), `line` (1-based), runnable `command`, optional `expectExit` (integer or `"nonzero"`; defaults to `"nonzero"` for `reproduced`, `0` for `verified`), and optional `expectOutput` (substring or `/regex/flags`).
> - `static lead`: omit `command` and state `blockedBy` (only when a required external service, OS, or credential is absent).
>
> Omit style preferences, naming critiques, and unexecuted guesses. Zero findings is a valid result.

## Verification and triage by code

Never forward raw subagent claims unverified. Execute the merged `claims.json` via [`../scripts/verify-review-proof.mjs`](../scripts/verify-review-proof.mjs):

```sh
node scripts/verify-review-proof.mjs --verify <tmp>/claims.json --check-snapshot <tmp>/pre.json --drop-refuted --json
```

1. Any invalid `file:line`, failed `safetyFact`, or dirtied worktree exits `1`.
2. Refuted commands (wrong exit status, timeout, or missing `expectOutput`) land in `dropped[]` automatically; keep only `verified[]` (`reproduced` blocking, `verified` proven) and list environment-blocked items under `staticLeads[]`.
3. Deduplicate `verified[]` entries sharing one root cause, crediting the strongest reproduction command.

## Provenance

Adapted from [Lauren Tan (`@poteto`) / pstack](https://github.com/cursor/plugins/tree/main/pstack) (`interrogate`, MIT), integrated with evidence grading and repository decision-memory checks.
