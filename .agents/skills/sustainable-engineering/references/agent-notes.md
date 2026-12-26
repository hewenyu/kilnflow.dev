# Agent Notes: decision memory

An Agent Note records one decision: the problem, what was chosen, what was rejected and why, and what it costs. Without it, a new session reconstructs intent from code and re-proposes rejected options.

## When to write one

Write or update a note in the same change only for lasting rationale that code, tests, and `docs/` do not explain.

| Non-trivial: write or update a note | Trivial: no note |
|---|---|
| New capability, module, dependency, or public interface | Typos, formatting, renames with no behavior change |
| Data format, wire protocol, persistence, or migration | A local bug fix whose cause is evident from the diff |
| Choosing between genuine alternatives | Local UI or copy tweaks |
| Rejecting a tempting proposal | Version bumps that change nothing observable |
| New gate, workflow, or policy | Work that follows an existing note's decision |
| An agent repeatedly "corrects" the same thing the wrong way | |

DeepSeek Harness wrote `2026-07-26-dependencies-over-hand-rolling.md` because agents kept hand-rolling libraries under an imagined "no dependencies" rule; one note with rejected alternatives ended it.

Updating the owning note satisfies the rule. Never create a second note for the same decision.

## Layout: the path is the index

```
.agents/notes/
  README.md                      format and rules (template: templates/agent-notes-README.md)
  proposed/{class}/yyyy-mm-dd-topic.md
  implemented/{class}/yyyy-mm-dd-topic.md
  rejected/{class}/yyyy-mm-dd-topic.md
  archived/{class}/yyyy-mm-dd-topic.md
```

- **Lifecycle** is the top folder; notes move as status changes. Chosen designs (with what they beat) live in `implemented/`. Standalone `rejected/` notes record declined proposals when the status quo stayed; never write both for one decision.
- **Class** is a closed set: `feature`, `bug-fix`, `simplification`, `architecture` (shipped source structure), `process` (tooling and policy), `testing`. `refactor` is absent: "does observable behavior change?" sorts it. Fixes introducing a new seam or owner are `architecture`; `bug-fix` stays inside existing structure.
- **Date** is the initial proposal date and never changes on move. For older decisions whose date Git cannot recover, use today's date and note the reconstruction in `## Problem`.
- **Title** names the chosen option and the one it beat ("SQLite, not Redis, for local job state"), so a search for either finds it.
- **No `INDEX.md`.** A central index duplicates what paths already encode, and every branch that adds a note edits the same file, so parallel branches and parallel agents conflict on it. Browse the folders, or `grep -r` / `rg`.
- Cross-references are relative Markdown links, never prose like "see the caching note", so a link checker can verify them.

## Format

Line 1 is `# Agent Note: <title>`, line 2 is blank, line 3 is the status, and the body opens with `## Problem` written so it stands without the solution. Headings and the Status line stay in English so the verifier can read them; section bodies may use any language. Every required section needs visible content: an HTML comment or a bare `TODO`/`TBD` fails.

| Lifecycle | Status line | Required sections |
|---|---|---|
| proposed | `Status: proposed` | Problem, Proposal, Alternatives considered, Acceptance criteria, Risks |
| implemented | `Status: implemented` | Problem, Decision, Alternatives considered, Consequences |
| rejected | `Status: rejected — <one-line reason>` | Problem, Proposal, Alternatives considered |
| archived | `Status: implemented` + `Archived: yyyy-mm-dd` | as implemented, frozen |

Templates: [proposed](../templates/agent-note-proposed.md), [implemented](../templates/agent-note-implemented.md), [rejected](../templates/agent-note-rejected.md). [`verify-agent-notes.mjs`](../scripts/verify-agent-notes.mjs) enforces all of the above.

### Alternatives considered is mandatory

Each genuine alternative gets one bold-led line and why it lost. Decisions without what they beat invite re-litigation. Never invent alternatives: if none existed, record the status quo and why it fell short.

### Status lines carry no dates

The filename holds the proposal date; Git holds the rest. Only `rejected` carries status text, because the verdict is what readers need.

## Lifecycle transitions

| Transition | What changes |
|---|---|
| proposed → implemented | Move the file. Set `Status: implemented`. Rewrite `## Proposal` as a present-tense `## Decision` describing what shipped. Fold Acceptance criteria and Risks into `## Consequences` or a present-tense `## Verification`. Delete plans. |
| proposed → rejected | Move the file. Add the reason to the Status line. Change nothing else; the proposal is frozen, and `--base` fails later edits. |
| implemented, facts drift | Update paths, names, defaults, and mechanisms in place in the same change that moves them. No change-history paragraphs. |
| implemented, decision reversed | Write a new note; cross-link both. Never edit a note into a different decision. |
| implemented → archived | When complete and unlikely to guide future work but historically valuable: move unchanged, add `Archived: yyyy-mm-dd` below Status, and freeze. `verify-agent-notes --base <ref>` fails later edits or deletions (`--allow-frozen-change` waives only under reviewed `governance-override` PRs). |
| rejected, no longer tempting | Delete it. A rejected note earns its place only while it prevents a plausible mistake. |

Plan language ("should", "will", `## Plan`, `## Migration plan`, `## Acceptance criteria`) in an implemented note means the proposed → implemented rewrite was skipped; the verifier rejects those headings.

### Multi-PR decisions and bounded size

A note records one decision, not one pull request or a task tracker. A large proposal may ship across several small PRs: keep it in `proposed/` until its stated acceptance criteria ship, update `docs/` for each merged slice's live behavior, and skip extra notes unless a slice makes a separate lasting decision (which links the proposal). Keep PR tables, checklists, and refactor logs in the issue tracker. If a shipped scope narrows, review that change explicitly, move the shipped decision to `implemented/`, and record dropped scope in `## Alternatives considered` or a separate `rejected/` note.

Bound note growth with `verify-agent-notes.mjs --warn-words <n>` for early warnings on live notes (`proposed/`, `implemented/`), and glob ceilings in [`verify-doc-budgets.mjs`](../scripts/verify-doc-budgets.mjs) (with exact exceptions for legacy brownfield notes) for hard caps that leave frozen `archived/` and `rejected/` untouched.

### Consolidation

A superseded implemented note may merge into its current owner only when the owner keeps every unique rationale, alternative, consequence, and verification, and inbound links are repaired. Partial supersession keeps both notes cross-linked.

## Workflow inside a change

1. Search live lifecycles before designing (`rg -l -i "<term>" .agents/notes/{implemented,rejected,proposed} | xargs head -n 3`); open matches and never re-propose a rejected option without stronger evidence. Answer "why was X built this way?" from notes, commits, and PR records — never by guessing from code — marking inferences and unanswered gaps explicitly.
2. Open a `proposed/` note for substantial work and review it before building.
3. Move it to `implemented/` in present tense once its stated scope ships, and link it from the `AGENTS.md` rule or module README that states the resulting rule.

## Provenance

[DeepSeek Harness](https://github.com/deepseek-ai/deepseek-harness) `.agents/notes/README.md`, `.agents/notes/implemented/AGENTS.md`, and `scripts/verify-agent-note-format.ts` (over a thousand bilingual notes without an index), complemented by rationale-from-record rules adapted from [pstack](https://github.com/cursor/plugins/tree/main/pstack).
