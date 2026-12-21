---
title: Minimal Human-Readable README and Compact AI Navigation Guide in AGENTS.md
status: proposed
date: 2026-12-21
---

# Minimal Human-Readable README and Compact AI Navigation Guide in AGENTS.md

## Context

Under `2026-12-18-documentation-conventions`, `README.md` was assigned the role of user-facing
overview, quickstart, and CLI/TUI reference while `AGENTS.md` remained an invariant-only
briefing. As `cart` implemented Milestones 1, 2, and 3—adding the interactive TUI, ADR
lifecycle, two-mode OCI container isolation (`2026-12-19-agent-isolated-run`), and unified
single-task runs—`README.md` grew to roughly 460 lines (~35 KB) blending two incompatible
audiences into a single dense document:

- First-time human readers trying to understand what `cart` is, why it exists, and how to build
  and launch it were confronted with internal Go subsystem descriptions, ASCII architecture
  diagrams, a full repository tree, Starlark builtin signatures, duplicated
  `~/.config/cart/config.json` snippets, and exhaustive CLI flag and TUI hotkey tables.
- Coding agents and contributors starting from `AGENTS.md` lacked a compact map of repository
  layout, build and verification commands, runtime subsystems, and the Starlark Plan DSL and CLI
  surface, while `AGENTS.md` itself still carried pre-Milestone-3 statements that lagged behind
  the implemented two-mode OCI execution model.

Because `2026-12-18-documentation-conventions` is an `implemented` ADR and therefore immutable
(`2026-12-18-adr-lifecycle-and-enforcement`), updating the repository's document-role rules
requires recording this amendment in a new ADR rather than editing the earlier record in place.

## Decision

Amend the `README.md` and `AGENTS.md` document-role paragraph of
`2026-12-18-documentation-conventions` with the following split across living root documents:

- **Minimal human-readable landing page in `README.md`:** `README.md` serves strictly as a
  concise, plain-English entry point for humans encountering `cart` for the first time. It
  covers the project pitch, a brief conceptual explanation of how `cart` works, a `cart tui`-first
  quickstart (prerequisites, static build, sandbox image one-liner linking to `sandbox/README.md`,
  setup/login, and launching `cart tui` with a pointer to `cart --help` for headless CLI usage),
  a compact milestone roadmap, and links to deeper documentation. Internal implementation jargon
  (Go package/struct names, Protobuf enums, Git plumbing flags, JetStream cache formulas),
  repository trees, ASCII diagrams, duplicated sandbox configuration blocks, and exhaustive
  CLI/TUI reference matrices are kept out of `README.md`.

- **Compact AI briefing and repository navigation guide in `AGENTS.md`:** `AGENTS.md` remains
  the concise, invariant-driven briefing for coding agents and contributors—preserving project
  identity, standing working conventions, the documentation map, core vocabulary, non-negotiable
  architectural invariants (kept synchronized with implemented architecture such as Milestone 3
  two-mode execution), and open architectural questions—while also absorbing compact, high-signal
  navigation sections moved and condensed from `README.md`: build and verification commands,
  repository layout, runtime architecture summary, and the Starlark Plan DSL and grouped CLI
  surface. `AGENTS.md` stays deliberately compact and MUST NOT duplicate `sandbox/README.md`
  configuration or Containerfile blocks, volatile per-flag or TUI hotkey matrices, or full ADR
  rationale.

- **Unchanged canonical roles for supporting documentation:**
  - `sandbox/README.md` remains the canonical home for default `Containerfile` build arguments,
    layering vendor CLIs and project toolchains, and `~/.config/cart/config.json` reference.
  - `docs/adr/` remains the sole authoritative record of current (`implemented`) and planned
    (`approved`) architecture, governed by immutable bodies and human-owned transitions.
  - `docs/cart/` remains the immutable archive for feature specifications, historical design
    specifications (`2026-12-18-consolidate-historical-specs-in-docs-cart`), and roadmap records.
  - `docs/adr/README.md` remains intentionally omitted; ADRs continue to be indexed dynamically
    through `cart adr list` and `cart tui` (`A:ADRs`).

## Consequences

- **Faster human onboarding:** First-time readers get an immediately scannable, plain-English
  overview and a direct path to running `cart tui` without wading through internal architecture
  jargon or exhaustive flag tables.
- **Clearer agent orientation:** Coding agents receive invariants alongside concise build,
  layout, runtime subsystem, and DSL/CLI orientation in a single living briefing file,
  synchronized with Milestone 3 execution semantics.
- **No reference-document proliferation:** Rebalancing content between `README.md` and
  `AGENTS.md` avoids creating new mutable manuals under `docs/` that would require parallel
  maintenance.
- **Lower documentation drift:** Dropping volatile per-flag CLI tables, TUI hotkey matrices,
  and duplicated sandbox JSON blocks in favor of `cart --help`, `sandbox/README.md`, and
  `docs/adr/` reduces the surface area that goes stale as flags and keybindings evolve.
- **Trade-offs:** `AGENTS.md` carries a modestly larger per-session context footprint than an
  invariant-only file; this growth is bounded by keeping moved sections strictly condensed.
  Humans looking for exact CLI flags or DSL signatures consult `cart --help` or `AGENTS.md`
  rather than `README.md`.

## Alternatives Considered

- **Keep a ~460-line all-in-one `README.md`:** Rejected because mixing introductory onboarding
  with internal daemon architecture, repository trees, and exhaustive CLI/TUI tables overwhelms
  new human readers while still leaving `AGENTS.md` without quick structural orientation for
  agents.
- **Introduce separate CLI and Starlark DSL reference files under `docs/`:** Rejected because
  additional mutable reference documents proliferate maintenance surfaces, duplicate `cart --help`
  and `docs/adr/`, and break the clean separation between living root entrypoints, immutable
  `docs/cart/` specs, and authoritative `docs/adr/` decisions.
- **Move full verbatim CLI, TUI, and subsystem reference tables into `AGENTS.md`:** Rejected
  because dumping hundreds of lines of volatile flag tables, keybinding matrices, and duplicated
  sandbox JSON into `AGENTS.md` inflates every agent session's context window and rapidly rots
  as CLI flags and TUI bindings change.
- **Edit `docs/adr/2026-12-18-documentation-conventions.md` in place:** Rejected because
  promoted ADRs are immutable (`2026-12-18-adr-lifecycle-and-enforcement`,
  `2026-12-18-documentation-conventions`) and host-side `VerifyADRBoundaries` checks block
  Executors from modifying existing `approved` or `implemented` ADRs; authoring a new ADR
  preserves auditability and decision history.

## References

- `docs/adr/2026-12-18-documentation-conventions.md` — prior documentation conventions ADR whose `README.md` and `AGENTS.md` document-role paragraph is amended by this decision
- `docs/adr/2026-12-18-consolidate-historical-specs-in-docs-cart.md` — prior amendment establishing flat `docs/cart/` as the immutable specification archive
- `docs/adr/2026-12-19-agent-isolated-run.md` — Milestone 3 two-mode OCI container isolation architecture reflected in the updated living documentation
- `docs/cart/2026-12-21-update-readme-to-make-it-human-readable-move-spec.md` — approved specification defining the `README.md` rewrite, `AGENTS.md` guide structure, and this ADR
- `README.md` — minimal human-readable project landing page, quickstart, and roadmap
- `AGENTS.md` — compact AI agent briefing, invariants, and repository/DSL/CLI navigation guide
- `sandbox/README.md` — canonical OCI `Containerfile` build args, vendor CLI layering, and `~/.config/cart/config.json` reference
