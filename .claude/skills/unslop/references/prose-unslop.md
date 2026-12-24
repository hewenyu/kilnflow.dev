# Prose unslop, Diátaxis modes, and unambiguous writing

Rules for Pass 2 of `unslop`: stripping AI-generated filler and structural muddiness from documentation, decision notes, READMEs, commit messages, and pull request descriptions.

## Cut AI tells on sight

Scan prose for these patterns and rewrite directly while preserving every concrete fact:

1. **AI buzzwords:** delete or replace `additionally`, `crucial`, `delve`, `enhance`, `foster`, `landscape`, `pivotal`, `robust`, `seamless`, `showcase`, `testament`, `underscore`, `vibrant`.
2. **Empty metaphor nouns:** replace `surface`, `substrate`, `wedge`, `vector`, `nexus`, `primitive`, `scaffolding`, `paradigm`, `north star`, `flywheel` with the concrete thing (`CLI`, `HTTP route`, `SQLite table`, `config file`, `CI check`).
3. **Puffed verbs:** say `is` or `has`, never `serves as`, `stands as`, `boasts`, or `features`.
4. **Rhetorical crutches:** replace `"not just X, but Y"` and `"from X to Y"` (unless X and Y sit on a real numeric or ordered scale) with a plain statement.
5. **Trailing `-ing` commentary:** cut clauses like `", ensuring reliability"` or `", highlighting its flexibility"` that add no verifiable fact.
6. **Throat-clearing and hedges:** delete `"it is important to note that"`, `"in order to"` (`to`), `"worth mentioning"`, chatbot sign-offs (`"Let me know if..."`), and stacked hedges (at most one `may` when uncertainty is real).
7. **Formatting tells:**
   - Do not bold every proper noun or acronym.
   - Replace `"**Performance:** Performance improved..."` with a bold lead-in carrying new content (`**Latency dropped 40%.** Query batching removed...`).
   - Avoid decorative emojis unless matching an established root `README.md` style.
   - Cut any sentence that could appear unchanged in another project's documentation.

## Pick one Diátaxis mode per document

Never mix modes in one file. When a document grows a second mode, split it and link (if caller scope restricts edits to specific named files, propose the split in the handoff instead of creating unauthorized files):

| Mode | Job | Style | Typical repository home |
|---|---|---|---|
| **Reference** | Facts for lookup: architecture, contracts, flags, error codes | Dry, exact, present tense; mirrors code structure | `docs/architecture.md`, module `README.md` |
| **How-to** | Steps to accomplish a specific task | Imperative commands, condition before action, verify step | `docs/cookbook/` |
| **Explanation** | Why the system is shaped this way and what lost | Bounded topic, trade-offs, rejected options, timeline | `.agents/notes/`, `docs/postmortem/` |
| **Tutorial** | Learning by building a first working example | Guided sequence where each step shows an observable result | `docs/getting-started.md` |

## Write sentences that parse on the first read

- **Name exact things where readers verify or act.** Write `verify-doc-budgets.mjs --base`, `ENOSPC`, or `owners[].paths` in reference sections and verification layers — never a vague metaphor. In human-facing summaries or localized prose, lead with plain cause-and-effect first and tuck exact identifiers right behind ([plain-and-idiomatic.md](plain-and-idiomatic.md)). Use one term per concept everywhere.
- **Active voice, present tense.** Name who acts (`The loader rejects...`, `Run...`). Use passive voice only when the actor is irrelevant.
- **Condition before instruction.** Write `"When --base is set, fail on raised ceilings"`, not `"Fail on raised ceilings if --base was set"`.
- **One thought per sentence.** Split instructions longer than ~20 words and prose sentences longer than ~25 words when they carry two clauses.
- **Unambiguous pronouns.** Every `it`, `this`, or `they` must point at one noun; never use `this` or `which` to refer to an entire preceding clause. Keep `only` and `not` immediately beside the word they modify.
- **Verify every count and path.** Any file count, command flag, or directory tree in prose must match the commit that lands it.

## Pull request descriptions and commits

PR bodies and commit messages are technical writing:

- Keep a PR description readable in **under one minute**: what changes for callers, why, how it was verified (exact commands run), and links to notes or issues.
- Never paste raw agent transcripts, swarm logs, long SHA lists, or unverified checklists into a PR body; link artifacts instead.

## Provenance

Adapted from [Lauren Tan (`@poteto`) / pstack](https://github.com/cursor/plugins/tree/main/pstack) (`unslop` and `technical-writing`, MIT) and [DeepSeek Harness](https://github.com/deepseek-ai/deepseek-harness) documentation standards.
