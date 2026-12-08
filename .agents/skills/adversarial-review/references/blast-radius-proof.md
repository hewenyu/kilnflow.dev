# Blast-radius proof: beyond grep and the 5-step ladder

How to run Mode 2 of `adversarial-review` on changes whose risk lives outside the immediate diff.

## Listing callers is not blast-radius analysis

Anyone can run `rg` for a function name in two seconds. Real post-merge incidents happen where symbol search goes blind: serialized data shapes, implicit lifecycle ordering, shared state, and third-party boundary assumptions.

## Step 1: isolate the one fact safety depends on

Most changes that look dangerous are safe if — and only if — one specific invariant holds:

- *"This cleanup deletes only cache entries whose lease timestamp has already expired."*
- *"Every manifest key is canonicalized to forward slashes without leading `./` before lookup."*
- *"Old readers ignore unknown JSON keys instead of rejecting the payload."*

Name that exact fact up front. If it holds, whole categories of downstream risk vanish at once; if it fails, you have an immediate concrete bug.

## Step 2: trace where `grep` stops

Check every implicit boundary touched by the diff:

1. **Serialized bytes and schemas:** JSON payloads, wire frames, CLI stdout/exit codes parsed by callers, database columns, persisted caches, URL query parameters, environment variables. Check whether another language, service, or older client reads the same bytes.
2. **Lifecycle and timing:** microtasks, async cancellation, process teardown (`kill` without awaiting exit), unmount order, retry idempotency on partial failure, file-lock or temp-dir cleanup order.
3. **Pinned dependencies and patches:** read the installed or pinned source of libraries called on the changed path (including local `patches/`), not what you assume the library does from its name.
4. **Multi-hop propagation:** trace return values, error codes, `null`/empty distinctions, and mutated inputs two to three hops upstream and downstream.
5. **Configuration and flags:** default values when a config key is absent, empty, or overridden in CI vs. production.

## Step 3: climb the 5-step safety-proof ladder

Push the core safety fact — and each high-impact risk — as far up this ladder as is cheap, and state explicitly where you stopped:

| Step | Level | Value |
|---|---|---|
| 1 | *"It should be safe"* (verbal assertion) | Zero value alone — never stop here |
| 2 | Exact `file:line` in this repo or pinned dependency source | Establishes code structure, not runtime behavior |
| 3 | Step-by-step trace showing the bad state is unreachable | Useful when execution requires unavailable hardware/prod state |
| 4 | **Small script or test calling the real shipped module/CLI** | **Standard bar:** fails loudly if your assumption is wrong |
| 5 | **Reproduced end-to-end in the running application** | Highest bar for UI, server, and multi-process interactions |

Step 4 usually takes ten lines in a temp directory: import the actual module or spawn the actual CLI binary with adversarial inputs (spaces, `./` aliases, missing files, concurrent calls, partial state) and print the outcome.

## Step 4: structured handoff

Keep confirmed risks separate from cleared checks so reviewers can decide in under a minute:

- **What changed (including implicit behavior):** concise summary of observable differences.
- **The safety fact (Step N/5):** the invariant, exact command run, and output (or `unproven` + blocker).
- **Confirmed risks:** `file:line`, failure mechanism, likelihood/impact, and executed proof.
- **Cleared checks:** boundaries inspected and why they hold (citing `file:line` or probe output; a search returning zero matches is valid evidence when cited).
- **Before merge:** the cheapest test or gate that permanently pins the safety fact in CI.

## Provenance

Adapted from [Lauren Tan (`@poteto`) / pstack](https://github.com/cursor/plugins/tree/main/pstack) (`blast-radius` and `prove-it-works`, MIT).
