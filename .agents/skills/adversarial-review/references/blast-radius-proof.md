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

Step 4 usually takes ten lines in a temp directory: import the actual module or spawn the actual CLI binary with adversarial inputs (spaces, `./` aliases, missing files, concurrent calls, partial state) and print the outcome. Encode the claim in `claims.json` under `safetyFact` and run [`../scripts/verify-review-proof.mjs`](../scripts/verify-review-proof.mjs) — `proofStep >= 4` fails schema validation without a runnable `command`, and any failed execution exits `1`.

## Step 4: structured handoff

Follow the two-layer output contract in [SKILL.md](../SKILL.md#output-contract): open with 1–3 plain sentences stating whether the change can merge and who is affected under what trigger, then separate confirmed risks from cleared checks (`What changed`, `The safety fact (Step N/5)`, `Confirmed risks` with `file:line` and executed output, `Cleared checks`, and `Cheapest regression guard`).

## Provenance

Adapted from [Lauren Tan (`@poteto`) / pstack](https://github.com/cursor/plugins/tree/main/pstack) (`blast-radius` and `prove-it-works`, MIT).
