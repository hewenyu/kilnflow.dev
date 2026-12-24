# Stewardship workflows: incremental sync and periodic pruning

Procedures for operating `doc-stewardship` continuously on repositories with frequent small PRs, parallel agents, and mixed model sizes.

## Incremental post-PR sync

### Bounded dispatch envelope

Every incremental steward run starts from an explicit, finite input:

- **Comparison target:** base ref (`origin/main`) or commit range, plus the working tree or PR head.
- **Allowed edit surface:** typically `docs/`, module `README.md`, and ownership manifests (not production source code unless explicitly authorized).
- **Role:** optional `--role` name from the ownership manifest (for example `doc-steward`).

If a run receives no scope ("check all docs in the repo"), narrow it to a single subsystem or switch to a finite periodic pruning slice.

### Execution sequence

1. **Generate the declared reading list** with `docs-context.mjs --base <ref>` (or `--context <paths...>` for pre-implementation work).
2. **Load mandatory files in order:** root-to-leaf `AGENTS.md`, owning docs, role docs, then pinned rationale notes. Never skip standing instructions to save tokens.
3. **Inspect changed code alongside review candidates:**
   - **Touched docs stay review candidates.** A whitespace or typo edit does not prove the doc reflects changed flags, defaults, error codes, or behavior.
   - **Untouched docs are reminders, not automatic failures.** Internal refactors inside a mapped directory often need no doc change; confirm by reading the diff rather than making noise edits.
   - **Unmapped paths need judgment.** "Unmapped" means no manifest rule covers that path; if a new public package or CLI entry was added, flag it for ownership mapping as well.
4. **Edit for current state and single mode:**
   - State how the system works now in present tense; delete "previously", "we decided", "TODO", plan language, AI filler ("serves as", "not just X, but Y", vague metaphors), and literal machine-translation calques in touched paragraphs (matching the repository's established terms and keeping code symbols literal; mark uncertain domain terms for confirmation instead of guessing).
   - Keep one Diátaxis mode per document (Reference, How-to, Explanation, or Tutorial); when source diffs introduce long contract comments across files, consolidate that contract into its owning `docs/` file instead of leaving duplicate prose in code comments.
   - Name exact files, commands, fields, and error codes; convert real file references into relative Markdown links so the repository's link checker verifies them.
   - If new paths encountered during reading reveal another owning subsystem, rerun `docs-context.mjs --context <new-paths>` and note the scope expansion.
5. **Run configured repository gates:** execute whichever checks exist in the repository (`verify-doc-budgets.mjs`, `verify-md-links.mjs`, `verify-agent-notes.mjs`, `docs-context.mjs --check`, generator `--check` commands). Report exact commands and exit status.
6. **Hand off honestly:** list modified docs, commands run, and any unverified leads labeled `static lead` (file, line, hypothesis). Small models must never claim runtime bugs or test failures they did not execute and observe.

## Periodic pruning

Schedule periodic pruning by external cadence (for example weekly or every 20 merged PRs). Never wait for a cadence window to fix a broken public contract doc.

### Selecting one finite slice

Pick one bounded target per pruning PR so review remains fast and reversible:

- **Oversized or contended docs:** split a document nearing its word ceiling when it serves distinct consumers, has separate owners, or suffers repeated concurrent edits across PRs.
- **Hand-maintained catalogs:** replace drifted CLI tables, error lists, config catalogs, or organization/role diagrams with a generator + `--check`, or delete the duplicate and link the authoritative source file.
- **Decision-note hygiene (only if the repository uses note lifecycles):**
  - Propose archiving an `implemented/` note only when the decision is complete **and no longer guides active design**. A completed note explaining an active architectural constraint stays in `implemented/`.
  - Propose deleting a `rejected/` note only when the rejected option is no longer plausible or tempting.
  - Flag oversized live notes that have turned into running logs or task checklists for splitting into the issue tracker while preserving unique decision rationale.
- **Stale ownership mappings:** run `docs-context.mjs --check` to catch dead doc targets or empty owner globs.

### Splitting a hot document safely

Split by **contract, consumer, or owner** — never into arbitrary equal word chunks:

1. Identify coherent sub-contracts inside the hot doc (for example separating CLI flags from server wire protocol).
2. Extract each sub-contract into its own doc under the owning directory or `docs/`.
3. Keep the original path as a thin navigable overview linking its direct children by purpose.
4. Update every inbound Markdown link and heading anchor across the repository (including ownership manifests).
5. Run the repository's link checker and doc-budget check; verify every split file stays comfortably below its ceiling (roughly 5% headroom).

### Cadence state stays outside notes

Track last-pruned commit SHA, schedule timestamps, and backlog queues in CI, scheduled automations, or the issue tracker. Never append pruning journals to a decision note.
