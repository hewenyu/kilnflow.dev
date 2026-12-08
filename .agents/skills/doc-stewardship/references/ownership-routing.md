# Ownership routing and minimal context manifests

How to structure path-to-doc ownership manifests for [`docs-context.mjs`](../scripts/docs-context.mjs) so small models receive deterministic, minimal starting context and parallel agents avoid merge conflicts.

## Why fragment manifests

Putting every team's path rules into one root `docs-ownership.manifest.json` turns that file into a merge-conflict hotspot whenever parallel branches add modules. `docs-context.mjs` solves this by accepting repeatable `--manifest <file-or-glob>` selectors:

```sh
# Single central manifest (small repositories)
node scripts/governance/docs-context.mjs --check

# Fragmented package-local manifests (parallel multi-agent repositories)
node scripts/governance/docs-context.mjs \
  --manifest 'scripts/governance/docs-ownership.manifest.json' \
  --manifest 'packages/*/docs-ownership.json' \
  --context packages/cli/src/flags.ts --role doc-steward
```

All paths inside every fragment stay relative to `--root`. Merging enforces two invariants:

- **`owners[].id` is globally unique** across all loaded fragments; duplicates fail with exit 2.
- **`roles` with the same name merge by union**, deduplicating file paths cleanly.

## Designing good owner rules

Start from [templates/docs-ownership.manifest.json](../templates/docs-ownership.manifest.json) (version 1) and check exact schema details via `docs-context.mjs --help`.

- **Map contracts, not every internal helper.** Group paths by public contract or module boundary (`cmd/**`, `packages/auth/src/**`), using `exclude` to drop test-only fixtures (`**/*_test.go`, `**/*.test.ts`) when test edits rarely imply doc changes.
- **Keep `docs` and `read` distinct:**
  - `docs`: current-state documentation that describes the area's behavior. Listed as review candidates in `--base` mode.
  - `read`: pinned rationale (such as key architecture decision notes or postmortems) an agent should read before editing. Never satisfies a doc-update obligation.
- **Roles only add context.** `--role doc-steward` appends role-specific guides (such as `docs/AGENTS.md`). It can never strip out root/ancestor `AGENTS.md` or mandatory `owners[].docs`.
- **Keep every declared path real.** Every file in `docs`, `read`, and `roles` is checked on disk; a renamed or moved file exits 1 so manifests cannot rot silently. When a pinned `proposed/` note moves to `implemented/`, updating the manifest in the same change keeps small-model routing accurate.
- **Avoid silent empty scopes.** `--check` exits 2 if an owner's `paths` match zero current files. Set `"allowEmpty": true` only for intentionally optional packages, and inspect the printed coverage summary.

## Interpreting output honestly

### Declared minimum context (`--context`)

- Accepts prospective file paths that do not exist yet, so an agent can compute its reading list before creating a new module.
- Emits **paths, categories, and reasons** (never concatenated file contents), ordered:
  1. `instructions` — root `AGENTS.md` (with a visible warning if absent) plus every existing ancestor `AGENTS.md` for both input paths and selected doc/read targets, root-to-leaf.
  2. `owner-doc` — owning current-state docs from all matching owners (additive when rules overlap).
  3. `role-read` — additional files declared for `--role`.
  4. `rationale` — pinned `read` entries from matching owners.
- **Declared, not complete:** `docs-context.mjs` never crawls every Markdown link recursively. For cross-cutting work, combine its output with targeted decision-note searches (`rg`) using the relevant module or concept terms.
- **`unmappedPaths`:** explicitly lists input paths matching no owner. An unmapped path means "no ownership rule covers this path yet," never "no docs exist."

### Advisory diff report (`--base`)

- Compares `merge-base(<git-ref>, HEAD)` against the working tree (staged, unstaged, and unignored untracked files), including deletions and both sides of renames.
- Consults **both base and current manifests** so deleting or narrowing an owner rule in a PR cannot hide its previous review candidates. Mapping additions, modifications, and removals are surfaced explicitly.
- Exits `0` even when mapped docs are untouched (advisory reminder). Do not wrap `--base` in a hard CI blocker that fails on untouched docs — that encourages dummy whitespace edits that still leave documentation wrong.
