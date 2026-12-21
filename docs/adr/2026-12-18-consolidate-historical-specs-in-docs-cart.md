---
title: Consolidate Historical Specifications Under docs/cart/ and Retire docs/superpowers/
status: implemented
date: 2026-12-18
approved_at: 2026-12-19T20:13:47Z
implemented_at: 2026-12-19T20:13:51Z
---

# Consolidate Historical Specifications Under docs/cart/ and Retire docs/superpowers/

## Context

Before `cart` reached self-hosting (Milestones 1 and 2), early architectural design
specifications and prototype implementation checklists were authored under `docs/superpowers/`
(`docs/superpowers/specs/` and `docs/superpowers/plans/`). Now that `cart` owns its full
documentation and planning workflow—feature specifications under flat `docs/cart/`, executable
plans as Starlark `plan.star` programs (`2026-12-18-starlark-plan-frozen-graph`), and
authoritative architecture records under `docs/adr/` (`2026-12-18-adr-lifecycle-and-enforcement`)—
keeping a second legacy specification directory under `docs/superpowers/` splits design history
across two roots and leaves superseded Markdown implementation checklists in the working tree.

Because `2026-12-18-documentation-conventions` is an `implemented` ADR and therefore immutable,
this ADR amends the repository's documentation layout conventions to consolidate all historical
design specifications under flat `docs/cart/` and retire `docs/superpowers/`.

## Decision

Amend `2026-12-18-documentation-conventions` with the following documentation layout rules:

- **Retire `docs/superpowers/` completely:** Remove all files under `docs/superpowers/`
  (`docs/superpowers/specs/` and `docs/superpowers/plans/`) so the directory no longer exists in
  the working tree.

- **Consolidate historical design specifications in flat `docs/cart/`:** Move the 9 historical
  design specifications into flat `docs/cart/YYYY-MM-DD-<slug>-spec.md` paths, preserving each
  document's original `YYYY-MM-DD` date and verbatim post-divider body prose while normalizing
  only the top metadata header to `docs/cart/` conventions and updating relative links to match
  the new directory depth and `-spec.md` filenames. Once migrated, these historical
  specifications remain immutable like all other `docs/cart/` documents and are never edited in
  place.

- **Drop legacy Markdown implementation plans from the working tree:** Remove the retired
  Milestone 1 and Milestone 2 Markdown implementation checklists formerly under
  `docs/superpowers/plans/`. Their full content remains preserved in Git history; active
  implementation plans are expressed as Starlark `plan.star` files rather than Markdown checklists
  in `docs/`.

- **Preserve immutability of prior ADRs and prior `docs/cart/` documents:** Leave all existing
  promoted ADRs in `docs/adr/` and all previously created documents in `docs/cart/` byte-for-byte
  unchanged. Existing `docs/superpowers/...` citations inside those records remain intact as
  immutable historical citations rather than being rewritten in place.

- **Update living repository entrypoints:** Update `AGENTS.md` and `README.md` to remove
  `docs/superpowers/` from working conventions, the documentation map, and the repository layout,
  pointing readers to `docs/cart/` for feature specifications, historical design specs, and
  roadmap records.

## Consequences

- **Single specification directory (`docs/cart/`):** All feature specifications, historical design
  specifications, and roadmap records live together under flat `docs/cart/` matching the naming
  convention produced by `cart analyze` and `cart tui`, with `docs/adr/` remaining the sole
  authoritative source of current and planned architecture.
- **Preserved chronology and Git history:** Keeping original `YYYY-MM-DD` dates and verbatim
  body prose preserves the pre-dogfooding design timeline without prose drift, while the retired
  Markdown checklists remain auditable in Git history.
- **Strict immutability upheld:** Zero promoted ADRs and zero prior `docs/cart/` specifications
  are mutated, remaining fully compatible with host-side ADR boundary enforcement
  (`VerifyADRBoundaries`).
- **Historical citations in older records:** Earlier promoted ADRs and prior `docs/cart/`
  documents continue to cite `docs/superpowers/...` paths in their `References` or body text;
  readers should treat those paths as historical citations corresponding to the migrated
  `docs/cart/2026-12-1*-spec.md` files (or Git history for the dropped Markdown plans).

## Alternatives Considered

- **Keep `docs/superpowers/` as a duplicate archive:** Rejected because retaining both
  `docs/superpowers/` and `docs/cart/` duplicates specifications across two roots, clutters the
  repository layout, and keeps obsolete Markdown plans in the working tree.
- **Create `docs/cart/{specs,plans}` subdirectories:** Rejected because nested subdirectories
  diverge from the flat `docs/cart/YYYY-MM-DD-<slug>-spec.md` convention enforced by `cart`
  workflows and invite preserving superseded Markdown plans alongside Starlark `plan.star`.
- **Rewrite `docs/superpowers/...` citations inside existing promoted ADRs:** Rejected because
  promoted ADRs are immutable (`2026-12-18-adr-lifecycle-and-enforcement`,
  `2026-12-18-documentation-conventions`) and host-side boundary checks block Executors from
  modifying existing `approved` or `implemented` ADRs; recording the relocation in a new ADR
  preserves both audit integrity and traceability.

## References

- `docs/adr/2026-12-18-documentation-conventions.md` — prior documentation conventions ADR amended by this decision
- `docs/cart/2026-12-18-lets-convert-old-specs-from-docs-superpowers-spec.md` — approved migration specification defining the exact file mapping, header normalization, link rewrites, and verification criteria
- `AGENTS.md` — standing repository conventions and documentation map updated to drop `docs/superpowers/`
- `README.md` — user-facing repository layout updated to drop `docs/superpowers/`
- Migrated historical specifications: the 9 `docs/cart/2026-12-1*-spec.md` files relocated from `docs/superpowers/specs/` with original dates and body prose preserved
