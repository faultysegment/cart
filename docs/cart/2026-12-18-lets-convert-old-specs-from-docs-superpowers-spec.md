# Specification: Convert Historical Specs from `docs/superpowers/` to `docs/cart/`

- **Date:** 2026-12-18
- **Status:** Approved
- **Target File:** `docs/cart/2026-12-18-lets-convert-old-specs-from-docs-superpowers-spec.md`

---

## 1. Goal & Motivation

Consolidate the project's historical design specifications under `docs/cart/` and retire the legacy `docs/superpowers/` directory:

- Move and convert all **9 historical design specifications** from `docs/superpowers/specs/YYYY-MM-DD-<slug>-design.md` into flat `docs/cart/YYYY-MM-DD-<slug>-spec.md`, **preserving their original `YYYY-MM-DD` dates** and verbatim historical body prose while normalizing headers to `docs/cart/` conventions and fixing relative links.
- Drop the **2 historical Markdown implementation plans** under `docs/superpowers/plans/` (Milestone 1 and Milestone 2 are already implemented, `cart` uses Starlark `plan.star` for execution plans, and the original checklists remain preserved in Git history).
- Remove `docs/superpowers/` completely.
- Record this documentation-convention update via a **new `proposed` ADR** in `docs/adr/` (leaving all 15 existing promoted ADRs and all prior `docs/cart/` files strictly immutable) and update the living repository entrypoints (`AGENTS.md` and `README.md`).

---

## 2. Decisions & Approaches

### 2.1 Requirements & Design Decisions (Agreed During Analysis)

| Decision Area | Selected | Alternatives Rejected & Why |
| --- | --- | --- |
| **Conversion model** | Relocate, normalize headers/links to `docs/cart/` conventions, keep original `YYYY-MM-DD` dates, and retire `docs/superpowers/`. | Keeping `docs/superpowers/` as a duplicate archive duplicates 11 files across two directories; changing dates to `2026-12-18` erases original chronological history. |
| **Target layout & plans** | **Flat `docs/cart/`**: convert the 9 specs to `docs/cart/YYYY-MM-DD-<slug>-spec.md`; **drop** the 2 Markdown plans (`docs/superpowers/plans/*`) and remove `docs/superpowers/`. | Subdirectories (`docs/cart/{specs,plans}`) diverge from the flat `docs/cart/YYYY-MM-DD-<slug>-spec.md` path written by `cart analyze` / `cart tui`; keeping `-plan.md` files keeps superseded superpowers checklists in the working tree when `cart` uses `plan.star`. |
| **Reformatting depth** | **Header & relative-link normalization only**; preserve body sections and historical prose verbatim. | Structural rewrites of ~1,200 lines add large review surface and prose-drift risk; modernizing outdated facts duplicates `docs/adr/` (already the single source of architectural truth) and erases historical context. |
| **ADR & historical immutability** | Leave all **15 existing promoted ADRs** and all **prior `docs/cart/` files** untouched; author **1 new `proposed` ADR** (`docs/adr/2026-12-18-consolidate-historical-specs-in-docs-cart.md`) updating `2026-12-18-documentation-conventions`; update `AGENTS.md` and `README.md`. | Skipping a new ADR leaves `2026-12-18-documentation-conventions` (`implemented`) contradicting the repository state; editing existing promoted ADRs violates ADR immutability and is blocked by host-side `VerifyADRBoundaries`. |
| **Minor scope boundaries** | Leave `.gitignore` (`.superpowers/` local tool directory) and `cartd/docs/cart/2026-12-18-plan-review-plan-star-evaluation-failed-rpc-spec.md` untouched; reference only `implemented` ADR IDs in the converted spec `Related ADRs` metadata line. | Editing `.gitignore` or unrelated `cartd/docs/cart/` files widens scope unnecessarily; linking `approved` ADRs from converted specs risks pointing to ADRs hidden inside Executor worktrees. |

### 2.2 Execution Approaches Considered (For Downstream `plan.star`)

| Approach | Summary | Trade-offs | Decision |
| --- | --- | --- | --- |
| **Approach 1: Disjoint parallel tracks in `cart run` + strict fidelity Oracles + human `gate`** | Split work into three statically disjoint parallel tracks—(1) convert 9 specs + remove `docs/superpowers/**`, (2) update `AGENTS.md` and `README.md`, (3) draft the new `proposed` ADR—recombined via `join(...)`, verified by deterministic Oracles (including exact post-divider body SHA-256 checks and `cart adr validate`), and paused at a human `gate` before `cart apply` and manual ADR promotion. | Clean `allow_write` isolation, fast parallel execution, zero risk of silent prose drift, and 100% compatible with `VerifyADRBoundaries`. Requires a 2-command human promotion step (`cart adr approve` + `cart adr implement`) after `cart apply`. | **Selected** |
| **Approach 2: Single sequential node + human `gate`** | Perform spec migration, living-doc updates, and ADR drafting inside one node with a combined `allow_write` boundary. | Simpler 1-node `plan.star`, but mixes mechanical spec migration with ADR authoring and entrypoint edits under one broader write boundary. | Rejected |

---

## 3. Scope

### 3.1 In Scope

1. **Create 9 converted specification files under `docs/cart/`** using the exact mapping, normalized headers, and relative-link rewrites in Section 4.
2. **Delete all 11 files under `docs/superpowers/`** (the 9 files in `docs/superpowers/specs/` and the 2 files in `docs/superpowers/plans/`), removing `docs/superpowers/` from the repository tree.
3. **Update living documentation entrypoints:**
   - `AGENTS.md` (Section 6.1)
   - `README.md` (Section 6.2)
4. **Create 1 new `proposed` ADR** at `docs/adr/2026-12-18-consolidate-historical-specs-in-docs-cart.md` (Section 7).

### 3.2 Non-Goals & Anti-Goals

- **No edits to existing promoted ADRs:** All 15 existing files in `docs/adr/` MUST remain byte-for-byte unchanged. Their existing references to `docs/superpowers/specs/...` remain as immutable historical citations.
- **No status transitions inside `cart run`:** The new ADR MUST be written with `status: proposed`. Promotion (`approved` → `implemented`) is a human-owned post-run step via `cart adr approve` and `cart adr implement`.
- **No edits to prior `docs/cart/` files:** All existing files in `docs/cart/` (including `docs/cart/2026-12-17-milestone-roadmap-update.md` and this specification file) MUST remain unchanged.
- **No edits to `cartd/docs/cart/2026-12-18-plan-review-plan-star-evaluation-failed-rpc-spec.md`** or **`.gitignore`**.
- **No Go code, Protobuf, test, `go.mod`/`go.sum`, or build changes:** Nothing under `cartd/` or `proto/` is modified.
- **No rewrites of historical prose or outdated facts** inside the 9 converted specs (e.g., old Milestone 3 roadmap notes or historical Open Question numbers stay verbatim as originally written on Dec 14–16, 2026).
- **No `docs/adr/README.md`** file creation.

---

## 4. Exact Conversion Specification for the 9 Historical Specs

### 4.1 Source-to-Target File Mapping & Verbatim Body Checksums

Every source file under `docs/superpowers/specs/` uses LF line endings and has an identical 7-line top header block ending with `---` on line 7, followed by the document body starting on line 8.

Each converted file MUST use the exact target path, normalized title, original date, preserved status, related `implemented` ADR IDs, and MUST produce the exact post-divider body line count and SHA-256 digest (bytes after the first `---\n` line, after applying the link rewrites in Section 4.3):

| # | Source (`docs/superpowers/specs/`) | Target (`docs/cart/`) | Original Date | Normalized H1 Title | Preserved Status | Related `implemented` ADRs | Body Lines | Expected Body SHA-256 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | `2026-12-14-executor-harnesses-design.md` | `2026-12-14-executor-harnesses-spec.md` | `2026-12-14` | `# Specification: Executor Harnesses & EULA Boundary` | `Approved (updated: v1 local subprocess runner, no container daemon)` | `2026-12-18-untrusted-executors-and-runners` | `104` | `97bb732bd0faf5a6a7413ad41d7acd59a4a4f6ce2722f67149ab21d0f04ca1c5` |
| 2 | `2026-12-15-daemon-client-architecture-design.md` | `2026-12-15-daemon-client-architecture-spec.md` | `2026-12-15` | `# Specification: Daemon & Client Control Plane Architecture` | `Approved` | `2026-12-18-daemon-client-grpc-protocol`, `2026-12-18-interactive-pty-workflows-and-tui` | `114` | `8380a46409fd63d83cc0d369ef8dc80993611d78a917d801d0cb617582d2ba15` |
| 3 | `2026-12-15-human-intervention-and-gates-design.md` | `2026-12-15-human-intervention-and-gates-spec.md` | `2026-12-15` | `# Specification: Human Intervention, Plan Flaws & Human Gates` | `Approved` | `2026-12-18-human-gates-and-intervention` | `103` | `0346aa7fe527d50667d7a2ada47f40f54775e094ad2f59a20683a8c5632d04e0` |
| 4 | `2026-12-15-plan-dsl-design.md` | `2026-12-15-plan-dsl-spec.md` | `2026-12-15` | `# Specification: Plan DSL & Execution Graph Compilation` | `Approved` | `2026-12-18-starlark-plan-frozen-graph` | `171` | `d7b0e460209481d778ce8bf4c59395a79a64aa127133d2fbb6ed3fc746c6ac46` |
| 5 | `2026-12-15-runlog-cache-queue-design.md` | `2026-12-15-runlog-cache-queue-spec.md` | `2026-12-15` | `# Specification: Run Log, Effect Cache & Queue` | `Approved` | `2026-12-18-embedded-nats-runlog-and-cache` | `97` | `cc55ac60ff59e8bb24f39dbbcdb5e83cdc731f5db4482c6c7dc64d1601830271` |
| 6 | `2026-12-15-snapshot-backend-design.md` | `2026-12-15-snapshot-backend-spec.md` | `2026-12-15` | `# Specification: Snapshot Backend & Workspace Isolation` | `Approved (updated: v1 isolated \`git worktree\` from \`cartd\` private bare store, no container daemon)` | `2026-12-18-git-snapshot-backend` | `94` | `b472693da414da86e6badbd680e7e4cf45dd8046eb71dd07047f65a1e3c7159d` |
| 7 | `2026-12-15-tech-stack-design.md` | `2026-12-15-tech-stack-spec.md` | `2026-12-15` | `# Specification: Tech Stack & Language Split` | `Approved` | `2026-12-18-self-contained-pure-go-stack`, `2026-12-18-daemon-client-grpc-protocol` | `89` | `c0a553f9009d7cfeed4d151d0bc74fc9410f0ca94f5c5be6adb630941ec3ac07` |
| 8 | `2026-12-16-dogfooding-tui-design.md` | `2026-12-16-dogfooding-tui-spec.md` | `2026-12-16` | `# Specification: Dogfooding TUI (\`cart tui\`) — Milestone 2` | `Approved` | `2026-12-18-interactive-pty-workflows-and-tui` | `210` | `669ceed6ae504920df799d3dbdbf3818d64924709864bb40ff476eb6ae8f72e4` |
| 9 | `2026-12-16-oracle-hermeticity-and-prototype-scope-design.md` | `2026-12-16-oracle-hermeticity-and-prototype-scope-spec.md` | `2026-12-16` | `# Specification: Oracle Execution, Non-Hermetic Checks & Prototype Scope` | `Approved` | `2026-12-18-boundary-checks-and-external-oracles` | `84` | `15a393b25d240de9d471248deaddb76448a5efaacb39380fe0404d9a45ff8042` |

### 4.2 Normalized Header Template

Replace lines 1–7 of each source file with this exact structure (LF line endings, no trailing spaces):

```markdown
<Normalized H1 Title>

- **Date:** <Original Date>
- **Status:** <Preserved Status>
- **Target File:** `docs/cart/<target-filename>`
- **Scope:** <Original Scope text, with `](../../../AGENTS.md)` rewritten to `](../../AGENTS.md)` if present>
- **Origin:** Migrated from historical `docs/superpowers/specs/<source-filename>` (original date and body prose preserved).
- **Related ADRs:** `<adr-id-1>`[, `<adr-id-2>`] (see `docs/adr/` via `cart adr list` for current architecture and planned changes).

---
```

Notes:
- Preserve exact backticks and punctuation in `<Preserved Status>` and `<Original Scope text>`.
- Two source files (`2026-12-15-human-intervention-and-gates-design.md` and `2026-12-16-oracle-hermeticity-and-prototype-scope-design.md`) contain `[AGENTS.md](../../../AGENTS.md)` inside their `**Scope:**` line; this link MUST be updated to `[AGENTS.md](../../AGENTS.md)`.
- Strip any trailing two-space hard line breaks (`  `) that existed on the old `**Date:**` and `**Status:**` lines.

### 4.3 Exact Relative-Link Rewrite Rules

Apply ONLY these two deterministic rewrites to the `**Scope:**` line and to the post-divider body (lines 8–EOF of the source file):

1. `](../../../AGENTS.md)` → `](../../AGENTS.md)`
2. `](./<YYYY-MM-DD-slug>-design.md)` → `](./<YYYY-MM-DD-slug>-spec.md)` for all cross-spec links (specifically:
   - `./2026-12-14-executor-harnesses-design.md` → `./2026-12-14-executor-harnesses-spec.md`
   - `./2026-12-15-daemon-client-architecture-design.md` → `./2026-12-15-daemon-client-architecture-spec.md`
   - `./2026-12-15-human-intervention-and-gates-design.md` → `./2026-12-15-human-intervention-and-gates-spec.md`
   - `./2026-12-15-plan-dsl-design.md` → `./2026-12-15-plan-dsl-spec.md`
   - `./2026-12-15-snapshot-backend-design.md` → `./2026-12-15-snapshot-backend-spec.md`
   - `./2026-12-15-tech-stack-design.md` → `./2026-12-15-tech-stack-spec.md`
   - `./2026-12-16-oracle-hermeticity-and-prototype-scope-design.md` → `./2026-12-16-oracle-hermeticity-and-prototype-scope-spec.md`)

All other bytes after the first `---\n` line MUST remain byte-for-byte identical to the original source file.

---

## 5. Dropped Historical Plans & Directory Retirement

Delete all 11 files under `docs/superpowers/`:

- All 9 converted files under `docs/superpowers/specs/`
- Both retired Markdown implementation plans under `docs/superpowers/plans/`:
  - `docs/superpowers/plans/2026-12-16-prototype-milestone1-cartd-cli.md`
  - `docs/superpowers/plans/2026-12-16-dogfooding-tui-milestone2.md`

After deletion, `docs/superpowers/` MUST NOT exist in the repository tree (zero files under `docs/superpowers/`).

---

## 6. Living Documentation Updates

### 6.1 `AGENTS.md`

Make only these two surgical updates in `AGENTS.md` (leave all invariants, vocabulary, and open architectural questions unchanged):

1. In `## Repository & Working Conventions`, update the `Specification & roadmap documents` bullet (currently line 17) to remove `docs/superpowers/specs/` and state that specifications and roadmap records under `docs/cart/` (including migrated historical specifications) are immutable once created:
   - Example wording:
     > - **Specification & roadmap documents:** `cart` creates specifications, design documents, and roadmap updates under `docs/cart/` (e.g., `docs/cart/YYYY-MM-DD-<slug>-spec.md`). Existing specifications under `docs/cart/` (including migrated historical specifications) are immutable and MUST NOT be edited in place; record changes or superseding decisions by creating a new document under `docs/cart/` or a new ADR under `docs/adr/`.
2. In `## Documentation Map`, remove the bullet `- \`docs/superpowers/\` — Immutable historical specifications and plans.` (currently line 25), and optionally clarify the `docs/cart/` bullet to mention historical specifications (e.g., `- \`docs/cart/\` — Feature specifications, historical design documents, and roadmap records.`).

### 6.2 `README.md`

In `## Repository Layout` (currently lines 303–306), remove the `docs/superpowers/` subtree and make `docs/cart/` the final leaf entry:

```text
└── docs/cart/                       # Feature specifications, historical design specs, and roadmap updates
```

Leave all other sections of `README.md` unchanged.

---

## 7. New Architecture Decision Record

Create exactly one new ADR file at:

- `docs/adr/2026-12-18-consolidate-historical-specs-in-docs-cart.md`

### 7.1 Required Frontmatter & Structure

```yaml
---
title: Consolidate Historical Specifications Under docs/cart/ and Retire docs/superpowers/
status: proposed
date: 2026-12-18
---
```

- **Status MUST be `proposed`** when written by the Executor (host-side `VerifyADRBoundaries` rejects `approved` or `implemented`).
- Follow the concise, decision-focused ADR format established by `2026-12-18-documentation-conventions` (~60–120 lines) with sections:
  - `## Context` — Explain why `docs/superpowers/` existed historically (pre-dogfooding design specs and Markdown plans) and why consolidating specs into flat `docs/cart/` simplifies repository layout now that `cart` owns specifications (`docs/cart/`), Starlark plans (`plan.star`), and architecture records (`docs/adr/`).
  - `## Decision` — Record the amendment to `2026-12-18-documentation-conventions`:
    - Retire `docs/superpowers/` completely.
    - Keep all historical design specifications in flat `docs/cart/YYYY-MM-DD-<slug>-spec.md` with original dates and body prose preserved; once migrated, they remain immutable like all other `docs/cart/` specs.
    - Drop the legacy Milestone 1 and Milestone 2 Markdown implementation plans from the working tree (preserved in Git history); active implementation plans are expressed as Starlark `plan.star` files.
    - Keep all prior promoted ADRs and prior `docs/cart/` documents immutable; their earlier `docs/superpowers/...` references remain intact as historical citations rather than being rewritten in place.
    - Update `AGENTS.md` and `README.md` to drop `docs/superpowers/`.
  - `## Consequences` — Single spec directory (`docs/cart/`), preserved Git history and chronological dates, zero mutation of promoted ADRs or prior `docs/cart/` specs, and explicit note that older ADR/spec `References` citing `docs/superpowers/...` are historical citations.
  - `## Alternatives Considered` — Keeping `docs/superpowers/` as a duplicate archive; creating `docs/cart/{specs,plans}` subdirectories; rewriting historical citations inside existing promoted ADRs.
  - `## References` — Cite `docs/adr/2026-12-18-documentation-conventions.md`, `docs/cart/2026-12-18-lets-convert-old-specs-from-docs-superpowers-spec.md`, `AGENTS.md`, and `README.md` (and note the 9 migrated `docs/cart/2026-12-1*-spec.md` specs).

### 7.2 Human Post-Run Promotion (Outside `cart run`)

After the `cart run` passes its final `gate` and the human integrates the final branch via `cart apply`, the human promotes the new ADR manually:

```bash
cart adr approve 2026-12-18-consolidate-historical-specs-in-docs-cart
cart adr implement 2026-12-18-consolidate-historical-specs-in-docs-cart
```

(Passing `--commit` or committing manually as preferred.)

---

## 8. Affected Files, Write Boundaries & Execution Graph Shape

Per Approach 1, the downstream `plan.star` SHOULD use three statically disjoint parallel tracks joined via `join(...)`, followed by a human `gate`:

| Track / Node | `allow_write` (Statically Disjoint) | Purpose |
| --- | --- | --- |
| `migrate-specs` | The exact 9 new paths (`docs/cart/2026-12-14-executor-harnesses-spec.md`, `docs/cart/2026-12-15-daemon-client-architecture-spec.md`, `docs/cart/2026-12-15-human-intervention-and-gates-spec.md`, `docs/cart/2026-12-15-plan-dsl-spec.md`, `docs/cart/2026-12-15-runlog-cache-queue-spec.md`, `docs/cart/2026-12-15-snapshot-backend-spec.md`, `docs/cart/2026-12-15-tech-stack-spec.md`, `docs/cart/2026-12-16-dogfooding-tui-spec.md`, `docs/cart/2026-12-16-oracle-hermeticity-and-prototype-scope-spec.md`) + `docs/superpowers/**` | Convert the 9 specs with normalized headers and rewritten links; delete all 11 files under `docs/superpowers/`. Listing exact target paths ensures prior `docs/cart/` files are host-enforced read-only. |
| `update-living-docs` | `AGENTS.md`, `README.md` | Remove `docs/superpowers/` references from `AGENTS.md` and `README.md`. |
| `propose-adr` | `docs/adr/2026-12-18-consolidate-historical-specs-in-docs-cart.md` | Author the new `proposed` ADR updating `2026-12-18-documentation-conventions`. |
| `join` | *(deterministic tree join)* | Combine all three disjoint tracks cleanly. |
| `review-migration` (`gate`) | *(human approval gate)* | Human inspects migrated specs, `AGENTS.md`, `README.md`, and the new `proposed` ADR before `cart apply` and ADR promotion. |

---

## 9. Edge Cases & Constraints

1. **Orphan 1-commit Oracle checkout:** `cartd` executes Oracles in a clean orphan 1-commit worktree derived from the candidate Snapshot (no parent Git history). Oracles MUST NOT depend on `git show HEAD~1:...` or `git diff HEAD~1`; they MUST validate self-contained properties of the candidate snapshot (such as the expected body SHA-256 digests in Section 4.1).
2. **Host-side ADR trust boundaries (`VerifyADRBoundaries`):** Any attempt by an Executor to touch the 15 existing promoted ADRs or to write `status: approved` / `status: implemented` on the new ADR fails host-side boundary checks immediately.
3. **Header `Scope` links:** Two source files contain `[AGENTS.md](../../../AGENTS.md)` inside the `**Scope:**` metadata line itself (above `---`). Both MUST be rewritten to `[AGENTS.md](../../AGENTS.md)` so zero broken links remain anywhere in the 9 files.
4. **Pure LF endings & no trailing spaces in normalized headers:** Source files use LF endings (`\n`); the old `**Date:**` and `**Status:**` lines had trailing double spaces which MUST be stripped in the bulleted metadata header, while lines after `---` keep exact byte-for-byte fidelity (matching the SHA-256 digests in Section 4.1).
5. **No hidden `approved` ADR leaks:** The `Related ADRs` metadata lines in the 9 converted specs list only `implemented` ADR IDs (plain backticked IDs, no relative links to hidden `approved` ADRs).
6. **English-only artifacts:** All converted specs, `AGENTS.md`/`README.md` edits, and the new ADR MUST remain strictly in English.
7. **Binary availability in Oracle checkout:** `bin/cart` is not tracked in Git and does not exist inside an orphan Oracle checkout; ADR validation in Oracles MUST invoke `cd cartd && CGO_ENABLED=0 go run ./cmd/cart adr validate --repo ..` (or `go test ./internal/adr/...`).

---

## 10. Objective Verification & Oracle Criteria

All Oracles MUST be self-contained inside the candidate Snapshot checkout:

1. **Track 1 (`migrate-specs`) Oracle:**
   - `test ! -e docs/superpowers` (zero files or directories remain under `docs/superpowers`).
   - All 9 target files in Section 4.1 exist as regular files (not symlinks) and contain zero `\r` (CR) bytes.
   - For each of the 9 files:
     - Line 1 equals the exact Normalized H1 Title in Section 4.1.
     - Header lines above the first `---` contain exact `- **Date:** <Original Date>`, `- **Status:** <Preserved Status>`, `- **Target File:** \`docs/cart/<target-filename>\``, `- **Scope:** ...`, `- **Origin:** ...`, and `- **Related ADRs:** ...` (with every listed `implemented` ADR ID present as `docs/adr/<id>.md`).
     - Zero occurrences of `../../../AGENTS.md` or `-design.md` anywhere in the file.
     - Every relative Markdown link `[...](...)` in the file resolves to an existing regular file relative to `docs/cart/`.
     - Bytes strictly after the first `---\n` divider match the exact `Body Lines` count and `Expected Body SHA-256` digest in Section 4.1.
2. **Track 2 (`update-living-docs`) Oracle:**
   - `AGENTS.md` contains zero occurrences of `docs/superpowers`, retains `## Documentation Map`, `docs/adr/`, `docs/cart/`, `cart adr list`, and retains all 5 `## Non-Negotiable Architectural Invariants` headings.
   - `README.md` contains zero occurrences of `docs/superpowers`, retains `## Repository Layout`, and lists `docs/cart/`.
3. **Track 3 (`propose-adr`) Oracle:**
   - `docs/adr/2026-12-18-consolidate-historical-specs-in-docs-cart.md` exists as a regular file with `status: proposed`, `date: 2026-12-18`, and all required sections (`## Context`, `## Decision`, `## Consequences`, `## Alternatives Considered`, `## References`).
   - `cd cartd && CGO_ENABLED=0 go run ./cmd/cart adr validate --repo ..` exits `0` and reports `16 ADRs validated`.
4. **Boundary / No-Unrelated-Changes Enforcement:**
   - Enforced deterministically on the host by `cartd`'s `VerifyBoundaries` and `VerifyADRBoundaries` via each track's narrowed `allow_write` list (guaranteeing zero edits to the 15 existing promoted ADRs, all prior `docs/cart/` files, `cartd/docs/cart/**`, `.gitignore`, `cartd/**`, and `proto/**`).
