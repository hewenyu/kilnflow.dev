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
- **Isolate probes:** write temporary reproduction scripts or harnesses in an external temp directory (or an isolated throwaway worktree) and remove them before finishing. Confirm `git status --porcelain` matches its starting state.

## Frame before attacking

1. **Establish exact scope:** caller-named files/commits, otherwise `git merge-base <base> HEAD` through the working tree (staged, unstaged, and unignored untracked files).
2. **Read standing contracts first:** load root and ancestor `AGENTS.md`, touched `docs/`, and matching `.agents/notes/` (`rg -l -i "<term>" .agents/notes/{implemented,rejected,proposed}`) so you judge against real repository invariants rather than personal taste.
3. **Restate the intent** in two to four plain sentences from the prompt, commits, and PR description. Ask the caller only if the intended behavior itself is ambiguous.

## Mode 1: interrogate (adversarial breaker)

Use on PRs, branches, or designs to uncover real regressions and bypasses ([protocol](references/interrogate-protocol.md)):

1. **Use fresh context:** never rely on the authoring session's memory. Spawn one to three independent read-only adversaries (across distinct models or clean subagents when available), passing only the scope, restated intent, and repository contracts.
2. **Demand executed proof:** instruct every adversary to break the change with a runnable test, small script importing the real module, or CLI invocation. Style preferences, naming opinions, and unexecuted "what ifs" are discarded.
3. **Verify and deduplicate:** re-run every candidate command yourself. Keep a finding only when the output demonstrates a real contract or intent violation; merge findings sharing one root cause. "No verified findings" is a valid, high-signal outcome.

## Mode 2: blast radius (prove the safety fact)

Use when a small-looking diff touches shared contracts, state, teardown, or persistence ([checklist and ladder](references/blast-radius-proof.md)):

1. **Find the one fact safety depends on.** Most risky-looking changes are safe only if one invariant holds (for example, *"every caller passes a normalized relative path before reaching this map"*). Spend effort proving or falsifying that invariant rather than listing dozens of speculative callers.
2. **Look where `grep` stops:** inspect JSON/wire payloads, database columns and migrations, cross-language consumers, microtask/unmount/teardown ordering, pinned dependency source code, feature flags, and callers two or three hops downstream.
3. **Climb the 5-step proof ladder:** (1) assertion → (2) `file:line` citation → (3) step-by-step path walkthrough → (4) **executed script or test against the real code** → (5) **reproduced in the running app**. Push every critical claim to step 4 or 5; mark anything you could not execute as `unproven` (`static lead`).

## Output contract

Return a concise, two-layer report (never promote prose style or phrasing preferences into blocking code findings):

- **Plain verdict (1–3 plain sentences first):** whether the change is safe to merge (`APPROVE` vs `REQUEST_CHANGES`), who is affected under what condition if a bug exists, and the recommended next action.
- **Intent:** restated behavior contract.
- **Safety fact:** the core invariant, the proof step reached (1–5), and exact command output (or `unproven` with what blocked execution).
- **Verified findings:** each with evidence grade (`reproduced` or `verified`), `file:line`, exact command, observed vs expected output, and minimal fix direction. List any unexecuted environment-blocked items separately as `static lead` — never as confirmed bugs.
- **Cleared & dropped:** risky paths checked and proven safe, plus count of dropped unverified adversary claims.
- **Cheapest regression guard:** the smallest permanent test or gate to commit before merge.

## References

| Load | When |
|---|---|
| [interrogate-protocol.md](references/interrogate-protocol.md) | Spawning fresh/multi-model adversaries, reviewing designs, or filtering findings |
| [blast-radius-proof.md](references/blast-radius-proof.md) | Tracing non-grep boundaries and proving the core safety invariant |
