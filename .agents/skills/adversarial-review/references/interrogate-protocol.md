# Interrogate protocol: fresh-context and multi-model breaking

How to run Mode 1 of `adversarial-review` so independent adversaries uncover real edge-case bugs without flooding the review with style noise or hallucinated risks.

## Why fresh context and model diversity matter

The session that wrote a change shares the exact assumptions that caused its bugs. A fresh read-only subagent — or better, two or three adversaries across distinct model families or separate worker sessions — approaches the diff without sunk-cost bias and probes different failure classes (state races, path canonicalization, error handling, boundary bypasses).

## Preparing isolated scope

- **Committed branch diff:** pass the merge-base comparison (`git diff <base>...HEAD`, or resolve `base_sha=$(git merge-base <base> HEAD)` and inspect `"$base_sha..HEAD"`).
- **Uncommitted working-tree changes:** if spawning parallel workers in separate worktrees, copy staged, unstaged, and untracked diff artifacts into each throwaway worktree so adversaries test the exact code under review; otherwise run read-only adversaries that keep temporary probe scripts in `mktemp -d` outside the repository.
- **Designs and plans (before code exists):** adversaries probe the *current* codebase with small scripts or throwaway prototypes to falsify assumptions in the proposal (for example, proving an API does not preserve ordering under concurrency).

## Exact brief for each adversary

Give each adversary the scope, the restated intent, relevant `AGENTS.md` / `docs/` / `.agents/notes/` paths, and this brief:

> Break this change against its stated intent and repository contracts. Do not edit tracked repository files; put any probe scripts in a temporary directory and clean them up. Prove every finding by running real code — a failing test, a reproduction script importing the shipped module, or a CLI command whose output violates the contract. Report each finding with:
> 1. Title and `file:line`
> 2. Exact command run
> 3. Actual output observed vs. output required by the intent
>
> Omit anything you did not execute: style preferences, naming critiques, structural opinions, and hypothetical risks that require future code changes to fail. Zero findings is a valid result.

## Verification and triage by the coordinator

Never forward raw subagent claims unverified:

1. **Re-run every command** in a clean environment against the current tree.
2. **Filter ruthlessly:**
   - Output reproduces the failure and violates intent or a standing repository rule → keep as **`reproduced`** (blocking).
   - Executed check proves a structural or contract mismatch (such as a broken flag, exit code, or schema) → keep as **`verified`**.
   - Adversary could not run the target only because a required external service/OS/credential is absent, and traced a concrete `file:line` path → downgrade to a separate, non-blocking **`static lead`** section with exact reproduction instructions for the human.
   - Everything else (unrun guesses, style nits, refuted claims, or flags blaming intentional documented behavior) → **drop** and increment the dropped counter.
3. **Deduplicate by root cause:** when two adversaries hit different symptoms of the same defect, merge them into one finding crediting the strongest reproduction command.
4. **Verify worktree cleanliness:** run `git status --porcelain` to guarantee zero leftover probe files before returning the verdict.

## Provenance

Adapted from [Lauren Tan (`@poteto`) / pstack](https://github.com/cursor/plugins/tree/main/pstack) (`interrogate`, MIT), integrated with evidence grading and repository decision-memory checks.
