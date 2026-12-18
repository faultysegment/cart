---
title: Documentation Conventions
status: implemented
date: 2026-12-18
approved_at: 2026-12-18T18:15:55Z
implemented_at: 2026-12-18T18:15:55Z
---

# Documentation Conventions

## Context

`cart` treats repository documentation as operational context for both humans and untrusted
Executors. As the project grew from initial design discussions into an implemented pure-Go
daemon, CLI, and TUI, architectural rationale accumulated across `AGENTS.md`, `README.md`,
historical design specifications under `docs/superpowers/`, and feature specifications under
`docs/cart/`. Without explicit rules governing document roles, language, immutability, and
indexing, several failure modes recur:

- Architectural facts duplicated across multiple mutable files silently drift out of sync with
  the codebase and with each other.
- Editing historical specifications in place erases the decision trail explaining why earlier
  milestones took their shape.
- Maintaining a static index file inside `docs/adr/` risks leaking titles or summaries of
  hidden `proposed` or unselected `approved` ADRs into Executor worktrees, defeating the hard
  worktree filtering enforced by `cartd`.
- Allowing `AGENTS.md` to expand into a full architecture manual bloats every agent session
  with detail that belongs in scoped, dedicated records.

This ADR defines the repository-wide conventions for where each class of documentation lives,
how it evolves, and how humans and `cart` discover it.

## Decision

- **English-only repository artifacts:** Every repository artifact—documentation, feature
  specifications, ADRs, source code, comments, commit messages, pull requests, and issues—is
  written in English regardless of the language used in human conversation. Managed interactive
  prompts for requirements analysis (`cart analyze`) and ADR drafting (`cart adr propose`)
  explicitly instruct agents to produce English Markdown outputs.

- **Specifications and roadmap records under `docs/cart/`:** Feature specifications, design
  documents, and roadmap updates created with `cart` live under `docs/cart/`. Interactive
  analysis defaults to deterministic, collision-free paths of the form
  `docs/cart/YYYY-MM-DD-<slug>-spec.md` (appending `-2`, `-3`, and so on upon collision, or
  using `docs/cart/YYYY-MM-DD-spec.md` when no topic slug is supplied).

- **Immutable historical specifications:** Documents under `docs/superpowers/` (historical
  design specifications in `docs/superpowers/specs/` and prototype plans in
  `docs/superpowers/plans/`) as well as previously created documents under `docs/cart/` are
  immutable and are never edited in place. Changes, revisions, or superseding plans are
  recorded by creating a new dated document under `docs/cart/` or a new ADR under `docs/adr/`.

- **Single architecture record in `docs/adr/`:** `docs/adr/` is the single authoritative home
  for both current implemented architecture (`implemented` ADRs, automatically included in
  every managed task) and planned architectural changes (`approved` ADRs, visible only when
  explicitly selected for a task), governed by the lifecycle and enforcement rules in
  `2026-12-18-adr-lifecycle-and-enforcement`.

- **Immutable ADRs:** Each ADR records one focused architectural decision in concise,
  decision-level prose rather than volatile implementation walkthroughs. Once promoted past
  `proposed`, an ADR's body is immutable: only its lifecycle frontmatter (`status` and managed
  `approved_at` / `implemented_at` timestamps) changes through human-owned `cart adr approve`
  and `cart adr implement` transitions, and host-side boundary checks block untrusted Executors
  from modifying or deleting existing `approved` or `implemented` ADRs. Every subsequent
  architectural change is recorded as a new dated ADR.

- **Dynamic ADR indexing (no `docs/adr/README.md`):** Although `cartd`'s ADR loader permits a
  regular `docs/adr/README.md` file outside the ADR index, this repository intentionally does
  not maintain a `docs/adr/README.md`. Instead, ADRs are indexed dynamically via
  `cart adr list` (with status filtering and JSON output) and the `cart tui` `A:ADRs` manager
  modal (`2026-12-18-interactive-pty-workflows-and-tui`), while managed task prompts receive a
  deterministic index listing only the ADRs visible to that specific task.

- **Concise `AGENTS.md` briefing and clear document roles:** `AGENTS.md` stays a concise,
  invariant-driven briefing covering project identity, standing working conventions, core
  vocabulary, non-negotiable architectural invariants, open architectural questions, and
  pointers to detailed documentation (`README.md`, `docs/adr/`, `docs/cart/`, and
  `docs/superpowers/`). It is updated only when invariants, vocabulary, or standing
  conventions change. `README.md` remains the user-facing overview, quickstart, and CLI/TUI
  reference, pointing readers to `docs/adr/` and `cart adr list` for architectural decisions.

## Consequences

- **Single discoverable source of architectural truth:** Humans and agents no longer need to
  reconcile scattered historical specifications to tell what is built from what is planned;
  `implemented` ADRs document current state and `approved` ADRs document planned changes.
- **No accidental leakage of hidden ADRs:** Omitting `docs/adr/README.md` prevents a static
  index from exposing `proposed` or unselected `approved` ADR titles inside filtered Executor
  worktrees.
- **Preserved audit trail:** Treating historical specifications and promoted ADRs as immutable
  keeps milestone context and past rationale intact on disk and in Git history.
- **Disciplined authoring scope:** Because promoted ADRs are immutable, authors must focus on
  stable, decision-level rules rather than fragile line numbers, flag defaults, or exhaustive
  field listings that quickly become stale.
- **Deferred supersession mechanics:** No `supersedes` frontmatter key, `superseded` status,
  or ADR deletion policy is defined in advance; supersession mechanics will be chosen when a
  decision is actually superseded.

## Alternatives Considered

- **Maintain a static `docs/adr/README.md` index:** Rejected because `docs/adr/README.md` is
  exempt from the ADR index and is never filtered out of Executor worktrees. Listing planned or
  draft ADRs there would leak hidden titles into every Executor worktree, while listing only
  `implemented` ADRs would cover only half of `docs/adr/` and silently drift out of date.
- **Edit historical specifications and promoted ADRs in place:** Rejected because mutating
  past specs or promoted ADRs destroys the historical record of why decisions were made and
  blurs newly proposed changes with already-approved architecture.
- **Use a single monolithic architecture ADR (or an overview ADR plus focused ADRs):** Rejected
  because one large file forces every architectural change through a single hot document read
  by all Executors, whereas an overview ADR alongside focused ADRs duplicates facts that drift.
- **Write exhaustive code-level ADRs or ultra-minimal one-paragraph ADRs:** Rejected because
  detailed walkthroughs rot quickly once an ADR becomes immutable, while ultra-minimal notes
  omit rejected alternatives and trade-offs needed to avoid repeating past mistakes.
- **Strip invariants out of `AGENTS.md` in favor of ADRs alone:** Rejected because host coding
  agents rely directly on `AGENTS.md` for standing project guardrails; keeping `AGENTS.md` as
  a concise briefing pointing to `docs/adr/` preserves immediate visibility without duplicating
  full ADR rationale.

## References

- `AGENTS.md` — concise repository briefing, core invariants, and standing working conventions
- `README.md` — user-facing overview, quickstart, and CLI/TUI reference
- `docs/cart/2026-12-18-create-initial-adr-that-describes-implemented-spec.md` — specification establishing `docs/adr/` conventions, immutability rules, and ADR format
- `cartd/internal/plan/spec_path.go` — deterministic collision-free `docs/cart/YYYY-MM-DD-<slug>-spec.md` path generation
- `cartd/internal/plan/planner_prompt.go` — managed English Markdown prompts for interactive analysis specs and ADR proposals
- `cartd/internal/adr/load.go` — `docs/adr/` loader omitting `docs/adr/README.md` from the ADR index
- `cartd/internal/adr/access.go` — deterministic ADR visibility resolution and per-task prompt index formatting
- `cartd/internal/snapshot/boundary.go` — host-side ADR trust checks blocking Executors from modifying or deleting `approved` or `implemented` ADRs
- `cartd/cmd/cart/main.go` — `cart adr list` CLI indexing subcommand
- `cartd/internal/tui/view.go` — `cart tui` `A:ADRs` manager entry point
