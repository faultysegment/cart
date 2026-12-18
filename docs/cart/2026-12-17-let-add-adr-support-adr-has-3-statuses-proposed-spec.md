# Specification: Architecture Decision Record (ADR) Support in `cart`

**Date:** 2026-12-17
**Status:** Approved

---

## 1. Goal & Motivation

Add first-class, deterministically enforced Architecture Decision Record (ADR) support to `cart` so architectural decisions follow `cart`'s core invariant: **humans own architectural approval, while untrusted agents operate inside explicit, verified boundaries.**

ADRs live in `docs/adr/` inside the target repository and follow a strict 3-status lifecycle:

1. **`proposed`** — Written by an agent (or drafted manually) and **not yet approved** by a human. Cannot be included in any task until a human approves it first.
2. **`approved`** — Explicitly approved by a human, **not yet implemented**. Accessible to a task **only when explicitly chosen** as a related ADR.
3. **`implemented`** — Implemented in the codebase and confirmed by a human. **Automatically accessible to every task** without needing explicit selection.

---

## 2. Scope

### In Scope

1. **Pure-Go ADR domain package (`cartd/internal/adr/`)**:
   - Strict `docs/adr/YYYY-MM-DD-<slug>.md` naming, collision-free path generation, pure-Go stdlib `---` frontmatter parsing/rewriting (zero new Go dependencies), strict validation, filesystem and bare-Git-tree loaders, and opt-in single-file Git commit support.
2. **Starlark Plan DSL & `GraphIR` (`cartd/internal/plan/`)**:
   - Optional `adrs=[...]` parameter on `node(...)` and `merge(...)` in `plan.star`.
   - Canonicalized `NodeIR.ADRs` included in `GraphIR.ComputeDigest()`, `GraphIR.Preview()`, and `Orchestrator`'s `replayKey()`.
   - Structured ADR index injection into managed prompts for `cart analyze`, `cart plan`, `cart adr propose`, and execution `node`/`merge` steps.
3. **Hard worktree filtering & host-side ADR trust boundaries (`cartd/internal/snapshot/`, `cartd/internal/engine/`)**:
   - Deterministic hiding of `proposed` and unselected `approved` ADRs from Executor worktrees during `node`/`merge` execution, with collision detection and transparent restoration from `baseTree` on snapshot capture so the external Oracle runs on the complete candidate Snapshot.
   - Host-side ADR trust enforcement in `VerifyBoundaries` preventing untrusted Executors from creating/modifying `approved` or `implemented` ADRs, altering protected ADRs, or writing malformed/nested files under `docs/adr/`.
4. **Protobuf / gRPC contract & workflow-scoped PTY (`proto/cart/v1/cart.proto`, `cartd/gen/proto/go/cart/v1/`, `cartd/internal/ptymgr/`, `cartd/internal/rpc/`)**:
   - `CartService` RPCs: `ListADRs`, `GetADR`, `TransitionADR`, `ValidateADRs`.
   - `PTY_KIND_ADR_PROPOSE` plus `StartPTYRequest.adr_ids` / `adr_path` and `NodeSpec.adrs`.
5. **Headless CLI (`cartd/cmd/cart/main.go`)**:
   - `cart adr list|show|propose|approve|implement|validate` subcommands.
   - Repeatable `--adr <id>` flag on `cart analyze` and `cart plan`.
6. **Dogfooding TUI (`cartd/internal/tui/`)**:
   - `A:ADRs` manager modal (`ModalADRs`), ADR viewer/action modal (`ModalADRReview`), interactive propose modal (`ModalADRPropose`), and `Approved` ADR multi-select in `ModalAnalyze`, `ModalPlan`, and `ModalADRPropose`.
7. **Documentation refresh (`README.md`)**:
   - Document `cart adr` CLI subcommands, `adrs=[...]` in the Starlark Plan DSL summary, and `A:ADRs` in `cart tui` once implemented.

### Non-Goals & Anti-Goals

- **No 4th/5th ADR statuses** (e.g., `rejected`, `deprecated`, `superseded`) in this specification; unwanted `proposed` ADRs are edited or deleted. Additional statuses may be specified later.
- **No external dependencies** (no YAML library, no external database, no CGO — preserve `CGO_ENABLED=0`).
- **No automatic/agent-driven ADR approval or automatic `approved → implemented` flipping** by untrusted Executors or `cart apply`. All status transitions remain explicitly human-owned.
- **No full-body ADR inlining into CLI argv prompts** (prevents `MAX_ARG_STRLEN` / `E2BIG` failures and prompt bloat).
- **No modifications to immutable historical specs** under `docs/superpowers/` or prior documents under `docs/cart/`.
- **No host-agent isolation (Milestone 3) or Skills/MCP provisioning (Milestone 4)** work; interactive `analyze`/`plan`/`adr propose` PTYs remain in `RepoDir` with prompt-level ADR scoping while execution `node`/`merge` worktrees get hard filesystem filtering.

---

## 3. Architectural Decisions & Trade-Offs

| Decision Area | Selected Design | Alternatives Rejected & Why |
| --- | --- | --- |
| **Status access rules** | `implemented` = auto-included for every task; `approved` = explicitly selected per task; `proposed` = never selectable until human-approved. | Allowing `proposed` ADRs in tasks violates human-approval gating; auto-including all `approved` ADRs bloats unrelated tasks with unimplemented future decisions. |
| **Execution enforcement** | **Hard worktree filtering + managed prompt:** hide `proposed` and unselected `approved` ADRs from the Executor's worktree; restore hidden entries from `baseTree` on capture. | Prompt-only filtering relies on untrusted agent compliance; hiding only `proposed` incurs the same snapshot complexity with weaker isolation. |
| **Selection granularity** | Per-node `adrs=[...]` in `plan.star` + `--adr` / TUI picker for `analyze`, `plan`, and `adr propose`. | Run-level `--adr` flags break `cart`'s frozen self-contained `GraphIR` invariant and over-share ADRs across unrelated parallel tracks. |
| **Authoring `Proposed` ADRs** | Dedicated `cart adr propose` interactive PTY (`PTY_KIND_ADR_PROPOSE`) + `Proposed`-only drafting allowed inside execution `node`s when `allow_write` permits `docs/adr/...` + manual editing. | Execution-node-only authoring adds unnecessary `plan.star` ceremony; folding into `cart analyze` conflates feature specs (`docs/cart/`) with standalone ADRs (`docs/adr/`). |
| **Status transitions & trust** | Human-only `proposed → approved` (`cart adr approve`) and `approved → implemented` (`cart adr implement`); `VerifyBoundaries` blocks Executors from setting `approved`/`implemented` or mutating existing `approved`/`implemented` ADRs. | Allowing passing nodes or `cart apply` to flip `approved → implemented` weakens explicit human completion sign-off and complicates multi-run ADRs. |
| **Naming & metadata** | Date-prefixed `docs/adr/YYYY-MM-DD-<slug>.md` (with `-2`, `-3`, … suffix) + pure-Go `---` frontmatter (`title`, `status`, `date`, optional `approved_at`/`implemented_at`); canonical ID is filename stem. | Sequential `0001-...` collides across parallel branches/worktrees; Markdown body metadata (`**Status:**`) is more fragile to rewrite deterministically. |
| **Validation strictness** | Strict 3 statuses, strict fail-fast on malformed/nested files under `docs/adr/` (allowing optional `docs/adr/README.md`); selecting an already-`implemented` ADR is idempotent. | Lenient parsing risks malformed agent drafts silently leaking into worktrees as ordinary files. |
| **Git & gRPC ownership** | `cartd` gRPC owns `ListADRs`, `GetADR`, `TransitionADR`, `ValidateADRs`; transitions edit the working tree by default with opt-in `--commit` (single-file `git commit --only -- <path>`). | Auto-commit by default can surprise users or fail on signing/hooks; local-only CLI logic duplicates state handling and breaks `CART_REMOTE`. |
| **TUI scope** | Full TUI parity (`A:ADRs` manager, review/propose modals, and `Approved` ADR selector in Analyze/Plan/Propose modals). | CLI-only or picker-only breaks `cart tui`'s end-to-end dogfooding workflow. |
| **Prompt representation** | Structured ADR index (`id`, `status`, `title`, `path`) pointing to files in the workspace. | Inlining full Markdown bodies risks hitting Linux 128 KiB per-argument `MAX_ARG_STRLEN` in `agy`/`claude` CLI adapters and bloats context. |

---

## 4. ADR Domain Model & Storage Contract (`docs/adr/`)

### 4.1 Directory & Filename Contract

- **Directory:** `docs/adr/` relative to the repository root. A missing `docs/adr/` directory is valid and represents zero ADRs.
- **ADR filename pattern:** `docs/adr/YYYY-MM-DD-<slug>.md`
  - `YYYY-MM-DD` must be a valid calendar date (`time.Parse("2006-01-02", ...)`).
  - `<slug>` must match `^[a-z0-9]+(?:-[a-z0-9]+)*$` (lowercase ASCII alphanumeric segments separated by single hyphens).
  - When auto-generating a filename from a topic, reuse the `SlugifyTopic` normalization logic (max 48 characters, word-boundary truncation). If topic is empty, default slug to `adr`. On collision, append `-2`, `-3`, … before `.md` (mirroring `cartd/internal/plan/spec_path.go`).
- **Canonical ADR ID:** The filename stem without `.md`, e.g., `2026-12-17-use-embedded-nats`.
- **Accepted reference forms** (in `plan.star` `adrs=[...]`, CLI `--adr`, CLI `<id>`, and RPC requests):
  - Canonical ID: `2026-12-17-use-embedded-nats`
  - Repo-relative path: `docs/adr/2026-12-17-use-embedded-nats.md`
  - Both normalize deterministically to the canonical ID `2026-12-17-use-embedded-nats`. Any path traversal (`..`), leading `/`, backslash, or non-matching pattern is rejected.
- **Permitted non-ADR file:** `docs/adr/README.md` (exact filename) is permitted as general index/documentation. It is never hidden from worktrees, never returned as an ADR, and must be a regular file (never a symlink).
- **Forbidden entries under `docs/adr/`:**
  - Any subdirectory or nested path (`docs/adr/<subdir>/...`).
  - Any symlink under `docs/adr/`.
  - Any file other than `docs/adr/README.md` that does not match `docs/adr/YYYY-MM-DD-<slug>.md`.

### 4.2 Frontmatter Schema (Pure-Go Stdlib Parser)

Every ADR file MUST begin at byte 0 with a `---` frontmatter block terminated by a closing `---` line (supporting both LF and CRLF line endings; rewritten using LF):

```markdown
---
title: Use Embedded NATS JetStream
status: proposed
date: 2026-12-17
---

# Use Embedded NATS JetStream

## Context
...
```

Rules:
- Each line inside `--- ... ---` (ignoring blank lines) must be a single-line `key: value` pair where `key` matches `^[a-z][a-z0-9_]*$`. Duplicate keys or malformed lines fail validation.
- Leading/trailing whitespace around `value` is trimmed; optional matching single or double quotes around simple scalar values are unwrapped on read.
- **Required keys:**
  - `title`: non-empty single-line string.
  - `status`: must equal `proposed`, `approved`, or `implemented` (matched case-insensitively on read; normalized to lowercase on write).
  - `date`: valid `YYYY-MM-DD` date.
- **Optional managed keys:**
  - `id`: optional; if present, MUST equal the filename stem (canonical ID), preventing filename/metadata drift.
  - `approved_at`: optional RFC3339 UTC timestamp; set automatically by `TransitionADR` on `proposed → approved`.
  - `implemented_at`: optional RFC3339 UTC timestamp; set automatically by `TransitionADR` on `approved → implemented`.
- **Unknown keys:** Valid single-line `key: value` custom fields (e.g. `author: alice`) are preserved in their original order when `TransitionADR` rewrites frontmatter.
- **Body:** Content after the closing `---` MUST contain at least one non-whitespace character.

### 4.3 Status State Machine & Access Matrix

| Status | Allowed Transition | Trigger | Visible in Execution Worktree | Included in Managed Prompts | Selectable via `adrs=[...]` / `--adr` |
| --- | --- | --- | --- | --- | --- |
| `proposed` | `proposed → approved` | Human only (`cart adr approve` / TUI / manual edit) | **Never** (omitted from worktree) | **Never** | **Rejected (fail-fast)** |
| `approved` | `approved → implemented` | Human only (`cart adr implement` / TUI / manual edit) | **Only if selected** by the node | **Only if selected** | **Allowed** |
| `implemented` | *(terminal in this spec)* | — | **Always** | **Always** | **Accepted idempotently** (deduplicated with auto-included set) |

Invalid transitions (e.g., `proposed → implemented` skipping human approval, `approved → approved`, `implemented → approved`) MUST be rejected by `TransitionADR` with `codes.FailedPrecondition`.

---

## 5. Subsystem Design

### 5.1 Package `cartd/internal/adr`

Create a new pure-Go package (`CGO_ENABLED=0`, stdlib only) providing:

- **Types:**
  - `Status` (`StatusProposed = "proposed"`, `StatusApproved = "approved"`, `StatusImplemented = "implemented"`)
  - `ADR` (`ID`, `Path`, `Title`, `Status`, `Date`, `ApprovedAt`, `ImplementedAt`, `RawContent`, `Body`)
  - `ValidationError` (`Path`, `Message`)
  - `Index` (ordered slice of `ADR` sorted deterministically by `ID` ascending, plus map lookup by `ID` and `Path`)
- **Core functions:**
  - `NormalizeRef(raw string) (id string, err error)` — normalizes canonical ID or `docs/adr/<id>.md` path; rejects invalid syntax.
  - `GeneratePath(repoDir, topic string, now time.Time) string` — generates collision-free `docs/adr/YYYY-MM-DD-<slug>.md` (reusing slugification rules from `plan.SlugifyTopic` or shared helper).
  - `Parse(relPath string, content []byte) (*ADR, error)` — validates filename, frontmatter, required fields, and non-empty body.
  - `LoadDir(repoDir string) (*Index, []ValidationError, error)` — scans `<repoDir>/docs/adr/` (returning an empty `Index` with no errors if `docs/adr/` does not exist).
  - `LoadFromEntries(entries []TreeEntry) (*Index, []ValidationError)` — pure loader taking `(relPath, mode, content)` entries extracted from a Git `treeSHA` in `snapshot.Store`, so `cartd` validates and resolves ADRs directly from immutable Git Snapshots without touching the user's working tree.
  - `ResolveAccess(idx *Index, selectedIDs []string) (implemented []ADR, selectedApproved []ADR, hiddenPaths []string, err error)`:
    - Validates every ID in `selectedIDs`:
      - Unknown ID → error.
      - `StatusProposed` → error (`ADR <id> is still proposed and must be approved by a human before use`).
      - `StatusApproved` → added to `selectedApproved` (sorted, deduplicated).
      - `StatusImplemented` → accepted idempotently (already in `implemented`).
    - Returns:
      - `implemented`: all ADRs with `StatusImplemented` (sorted by ID).
      - `selectedApproved`: explicitly chosen `StatusApproved` ADRs (sorted by ID).
      - `hiddenPaths`: repo-relative paths of all `StatusProposed` ADRs plus all `StatusApproved` ADRs NOT in `selectedApproved` (sorted ascending).
  - `FormatPromptSection(implemented []ADR, selectedApproved []ADR) string` — renders the deterministic structured ADR index block (Section 5.4).
  - `TransitionFile(repoDir, ref string, target Status, now time.Time, commit bool) (*TransitionResult, error)`:
    - Loads and validates the target ADR, checks legal state transition (`proposed → approved` or `approved → implemented`), updates `status:` and `approved_at:`/`implemented_at:` (UTC RFC3339) while preserving custom frontmatter keys and Markdown body verbatim, writes atomically via temp file + rename in `docs/adr/`.
    - When `commit == true`: first verify `git -C <repoDir> rev-parse --is-inside-work-tree` **before** modifying the file so non-Git directories fail cleanly without partial edits. After the atomic file rewrite, run `git -C <repoDir> add -- <relPath>` and `git -C <repoDir> commit --only -m "<msg>" -- <relPath>` (with `GIT_TERMINAL_PROMPT=0`, where `<msg>` is `adr: approve <id>` or `adr: implement <id>`), leaving unrelated staged or working-tree changes completely untouched. If the commit fails (e.g. missing Git identity or hook rejection), return a clear error noting that the ADR file itself was already updated on disk.

### 5.2 Starlark Plan DSL & `GraphIR` (`cartd/internal/plan/`)

- **`cartd/internal/plan/ir.go`**:
  - Add `ADRs []string `json:"adrs,omitempty"`` to `NodeIR`.
  - `GraphIR.ComputeDigest()` automatically covers `NodeIR.ADRs` because `NodeIR` is serialized into `canonicalGraph`.
  - Update `GraphIR.Preview()` to display `adrs=[...]` on `[node]` and `[merge]` lines when `len(n.ADRs) > 0`.
- **`cartd/internal/plan/eval.go`**:
  - Extend `builtinNode` and `builtinMerge` to accept optional keyword argument `"adrs?"`.
  - Unpack via `unpackADRs`: validates each element is a string, normalizes via `adr.NormalizeRef`, deduplicates, and sorts lexicographically so `GraphIR` digests are order-independent and deterministic.
  - Note: Pure Starlark evaluation (`plan.Eval`) remains 100% side-effect-free and does NOT read the filesystem; existence and status checks (`proposed` vs `approved`) happen deterministically against the captured Snapshot in `Orchestrator.StartRun` and per-node execution!
- **`cartd/internal/plan/planner_prompt.go`**:
  - Add `BuildAnalysisPromptWithADRs(specPath, userGoal, adrSection string) string` (keeping `BuildAnalysisPrompt` as a thin wrapper passing `""` for backwards compatibility).
  - Add `BuildPlannerPromptWithSpecAndADRs(planPath, userGoal, specPath, adrSection string, selectedApprovedIDs []string, availableHarnesses []string) string` (keeping existing wrappers compatible):
    - Documents `adrs=[...]` in the Starlark DSL builtin list (`node(id, base, goal, inputs=[...], allow_write=[...], adrs=[...], executor=..., oracle=..., retries=1)` and `merge(..., adrs=[...])`), noting that all `Implemented` ADRs are auto-included and `adrs=[...]` is for related `Approved` ADRs only.
    - Injects `adrSection` (structured index of all `Implemented` + selected `Approved` ADRs) and explicitly notes the selected `Approved` ADR IDs to wire into relevant nodes.
  - Add `BuildADRProposePrompt(adrPath, userGoal, adrSection string) string` for `PTY_KIND_ADR_PROPOSE`:
    - Instructs the agent to interview/collaborate with the user and write a single English Markdown ADR at `adrPath` (creating `docs/adr/` if needed) using the exact required `---` frontmatter (`title`, `status: proposed`, `date: YYYY-MM-DD`) and clear ADR sections (Context, Decision, Consequences, Alternatives Considered).
    - Explicitly forbids setting `status: approved` or `status: implemented` and forbids implementing repository code changes.
    - Injects `adrSection` (all `Implemented` ADRs + any chosen `Approved` ADRs) so the new proposal stays consistent with existing architecture.
    - Instructs the agent that once the user agrees the proposal is ready, if in a Git repo, stage and commit only `adrPath` (mirroring `BuildAnalysisPrompt`).

### 5.3 Hard Worktree Filtering, Snapshot Capture & Trust Boundaries (`cartd/internal/snapshot/`, `cartd/internal/engine/`)

#### Bare-Store Tree Reading (`cartd/internal/snapshot/store.go`)
- Add `ReadSubtreeEntries(ctx context.Context, treeSHA, prefix string) ([]TreeEntry, error)`:
  - Uses `git --git-dir <bareDir> ls-tree -r -z <treeSHA> -- <prefix>` + `cat-file blob` to read all entries under `docs/adr` directly from `treeSHA` (returns empty slice if `docs/adr` does not exist in `treeSHA`).
- Add `CreateFilteredTree(ctx context.Context, baseTreeSHA string, hiddenPaths []string) (string, error)`:
  - When `len(hiddenPaths) == 0`, returns `baseTreeSHA` directly.
  - Otherwise, populates a temporary `GIT_INDEX_FILE` from `baseTreeSHA` (`git read-tree baseTreeSHA`), removes every path in `hiddenPaths` (`git update-index --force-remove -- <hiddenPaths...>`), and writes a new tree via `git write-tree`.
  - `Orchestrator` passes the resulting `filteredTreeSHA` to `CreateOrphanBase` and `ProvisionWorktree`.
  - *Why a filtered orphan tree instead of post-checkout `os.Remove`:* Because the orphan commit's tree itself omits `hiddenPaths`, the Executor's worktree starts with a clean `git status` and neither filesystem scans (`ls`/`rg`/`find`) nor Git commands (`git status`, `git diff`, `git show HEAD`) reveal hidden ADR filenames or contents.
- Add `CaptureFilteredWorkspace(ctx context.Context, attemptDir, baseTreeSHA string, hiddenPaths []string) (candTreeSHA string, collidedHidden []string, err error)`:
  1. Before indexing, check via `os.Lstat(filepath.Join(attemptDir, filepath.FromSlash(p)))` for every `p` in `hiddenPaths`. If any hidden path exists in `attemptDir` (meaning the Executor created a file/symlink colliding with a hidden ADR), record it in `collidedHidden`.
  2. Run the normal temporary-index capture seeded from `filteredTreeSHA` (or `baseTreeSHA` with `hiddenPaths` omitted) so already-tracked `.gitignore`d files outside `hiddenPaths` are preserved, and then restore the exact `(mode, blobSHA)` entries for all non-colliding `hiddenPaths` from `baseTreeSHA` into the temporary index via `git update-index --index-info` before `git write-tree`.
  3. Result:
     - If `len(collidedHidden) > 0`: `Orchestrator` immediately records a failed `EventBoundaryChecked` (`"executor wrote to hidden ADR path(s): ..."`), discarding the attempt without running the Oracle.
     - Otherwise: `candTreeSHA` contains the Executor's workspace changes PLUS all hidden `docs/adr/` files preserved byte-for-byte from `baseTreeSHA`—zero false deletions in `VerifyBoundaries`, and the external Oracle runs in a clean worktree of the complete `candTreeSHA`.

#### Host-Side ADR Trust Enforcement (`cartd/internal/snapshot/boundary.go`)
- Add `VerifyADRBoundaries(ctx context.Context, baseTreeSHA, candidateTreeSHA string, changes []Change) ([]string, error)` invoked right alongside `VerifyBoundaries` for untrusted `node`/`merge` executions (and `CompletePausedNodeByHand` on `node`/`merge`):
  - Only inspects changes where `ch.Path == "docs/adr"` or `strings.HasPrefix(ch.Path, "docs/adr/")`.
  - If there are any such changes:
    1. Load `baseEntries` (`ReadSubtreeEntries(ctx, baseTreeSHA, "docs/adr")`) and parse `baseIdx`.
    2. Load `candEntries` (`ReadSubtreeEntries(ctx, candidateTreeSHA, "docs/adr")`) and parse `candIdx` + `candValErrs`.
    3. If `len(candValErrs) > 0`: add boundary violations for every validation error (rejects malformed frontmatter, missing fields, unknown status, nested files, symlinks, invalid filenames under `docs/adr/`).
    4. For every change under `docs/adr/`:
       - If `ch.Path == "docs/adr/README.md"`: permitted only if `allow_write` matched it and it is a regular file (already checked by `allow_write` + symlink check).
       - Otherwise, look up `ch.Path` in `baseIdx` and `candIdx`:
         - If present in `baseIdx` with status `approved` or `implemented`: **FORBIDDEN** (an untrusted Executor may never modify or delete an existing `approved` or `implemented` ADR).
         - If present in `candIdx` with status `approved` or `implemented`: **FORBIDDEN** (an untrusted Executor may never create an ADR with status `approved` or `implemented`, nor promote a `proposed` ADR).
         - Only creating, editing, or deleting a `proposed` ADR (with valid frontmatter and `status: proposed`) is permitted when `allow_write` matches the path.

#### Orchestrator Integration (`cartd/internal/engine/orchestrator.go`)
- **`StartRun` validation (fail-fast before persisting `EventPlanFrozen`):**
  1. After `CaptureRoot(ctx, opts.IncludeDirty)` produces `rootTree`, read `docs/adr` from `rootTree` and parse via `adr.LoadFromEntries`.
  2. If any `ValidationError` exists under `docs/adr/` in `rootTree`, return a clear error listing all violations and do not start the run.
  3. For every `node` and `merge` in `graph.Order`, call `adr.ResolveAccess(rootIdx, nodeIR.ADRs)` to verify that every referenced ADR exists in `rootTree` and is NOT `proposed`. Fail fast if any node references a missing or `proposed` ADR.
- **`executeNodeCommand` (per-node deterministic resolution on `baseTree`):**
  1. Read `docs/adr` from `baseTree` (not `rootTree` and not the live working tree, so mid-run `Proposed` ADRs created by upstream nodes or human `gate` edits are respected deterministically).
  2. Call `adr.ResolveAccess(baseIdx, nodeIR.ADRs)` to obtain `implemented`, `selectedApproved`, and `hiddenPaths`.
  3. Create `filteredTree` via `CreateFilteredTree(ctx, baseTree, hiddenPaths)`, then `CreateOrphanBase(ctx, filteredTree)` and `ProvisionWorktree(ctx, wtDir, orphan)`.
  4. Build the managed prompt passing `adr.FormatPromptSection(implemented, selectedApproved)`.
  5. Capture with `CaptureFilteredWorkspace(ctx, wtDir, baseTree, hiddenPaths)`. If `len(collidedHidden) > 0`, fail `EventBoundaryChecked` immediately.
  6. Run `VerifyBoundaries` + `VerifyADRBoundaries`. If any violation occurs, fail `EventBoundaryChecked` immediately with compressed summary.
  7. Run the external Oracle in a clean, **unfiltered** worktree of `candTree` (unchanged `runOracleInCleanWorktree`).
- **`CompletePausedNodeByHand`:**
  - For `plan.KindGate`: human-authored edits are allowed to modify `docs/adr/` freely (e.g., human approval/edits), subject only to `docs/adr/` remaining structurally valid (`LoadFromEntries` returns zero validation errors).
  - For `plan.KindNode` / `plan.KindMerge`: enforces both `VerifyBoundaries` and `VerifyADRBoundaries`, matching automated attempt rules. Note: `PreparePausedNodeWorktree` for a paused `node`/`merge` also applies `hiddenPaths` so intervention mirrors the node's ADR scope, and `CompletePausedNodeByHand` uses `CaptureFilteredWorkspace` (whereas for a `gate`, `PreparePausedNodeWorktree` checks out the full `baseTree` so the human can inspect/edit any ADR).
- **Prefix Replay (`replayKey`):**
  - Include `ADRs []string `json:"adrs,omitempty"`` in `replayKey`'s `keyData` struct. Since `BaseTree` is already in `keyData`, any edit to `docs/adr/` or any change to `nodeIR.ADRs` produces a distinct replay key deterministically.

### 5.4 Managed Prompt Representation

Whenever `implemented` or `selectedApproved` is non-empty, `adr.FormatPromptSection` produces a deterministic, bounded text block (sorted by ID ascending):

```text
Implemented ADRs (binding architecture — read before making changes):
- 2026-12-17-use-embedded-nats [implemented] — Use Embedded NATS JetStream (docs/adr/2026-12-17-use-embedded-nats.md)

Selected Approved ADRs (approved, not yet implemented — relevant to this task):
- 2026-12-17-adr-support [approved] — ADR Support & Enforcement (docs/adr/2026-12-17-adr-support.md)
```

If `implemented` is empty, that heading is omitted; if `selectedApproved` is empty, that heading is omitted; if both are empty, `FormatPromptSection` returns `""`.

In `buildManagedPrompt`, this block is inserted right after `Goal:` (before `Focus inputs:` and `Allowed write boundaries:`).

### 5.5 Protobuf & gRPC Contract (`proto/cart/v1/cart.proto`)

Add to `CartService`:
```protobuf
rpc ListADRs(ListADRsRequest) returns (ListADRsResponse);
rpc GetADR(GetADRRequest) returns (GetADRResponse);
rpc TransitionADR(TransitionADRRequest) returns (TransitionADRResponse);
rpc ValidateADRs(ValidateADRsRequest) returns (ValidateADRsResponse);
```

Add enums and messages:
```protobuf
enum ADRStatus {
  ADR_STATUS_UNSPECIFIED = 0;
  ADR_STATUS_PROPOSED = 1;
  ADR_STATUS_APPROVED = 2;
  ADR_STATUS_IMPLEMENTED = 3;
}

message ADRInfo {
  string id = 1;
  string path = 2;
  string title = 3;
  ADRStatus status = 4;
  string date = 5;
  string approved_at = 6;
  string implemented_at = 7;
}

message ADRValidationError {
  string path = 1;
  string message = 2;
}

message ListADRsRequest {
  string repo_dir = 1;
  ADRStatus status_filter = 2; // optional; UNSPECIFIED returns all statuses
}

message ListADRsResponse {
  repeated ADRInfo adrs = 1;
  repeated ADRValidationError validation_errors = 2;
}

message GetADRRequest {
  string repo_dir = 1;
  string id = 2;
}

message GetADRResponse {
  ADRInfo info = 1;
  string content = 2;
}

message TransitionADRRequest {
  string repo_dir = 1;
  string id = 2;
  ADRStatus target_status = 3; // APPROVED or IMPLEMENTED
  bool commit = 4;
}

message TransitionADRResponse {
  ADRInfo info = 1;
  bool committed = 2;
  string commit_sha = 3;
  string detail = 4;
}

message ValidateADRsRequest {
  string repo_dir = 1;
}

message ValidateADRsResponse {
  bool valid = 1;
  repeated ADRInfo adrs = 2;
  repeated ADRValidationError errors = 3;
}
```

Extend existing messages/enums:
- `PTYKind`: add `PTY_KIND_ADR_PROPOSE = 5;` (and matching `ptymgr.KindADRPropose = "adr_propose"` in `cartd/internal/ptymgr/manager.go`).
- `StartPTYRequest`: add:
  - `repeated string adr_ids = 11;` — optional selected `Approved` ADR IDs for `PTY_KIND_ANALYSIS`, `PTY_KIND_PLANNING`, and `PTY_KIND_ADR_PROPOSE`.
  - `string adr_path = 12;` — optional target ADR file path for `PTY_KIND_ADR_PROPOSE` (auto-generated under `docs/adr/YYYY-MM-DD-<slug>.md` if omitted).
- `NodeSpec`: add `repeated string adrs = 14;`.

Server-side validation in `StartPTY` (`cartd/internal/rpc/server.go`):
- For `PTY_KIND_ANALYSIS`, `PTY_KIND_PLANNING`, and `PTY_KIND_ADR_PROPOSE`:
  - Load `docs/adr/` from `req.GetRepoDir()`.
  - If `req.GetAdrIds()` is non-empty, resolve via `adr.ResolveAccess` (fail with `codes.FailedPrecondition` if any requested ADR is `proposed`, unknown, or if `docs/adr/` has validation errors).
  - If `docs/adr/` has validation errors even when `adr_ids` is empty, fail with `codes.FailedPrecondition` so broken ADRs are surfaced immediately.
  - Inject `adr.FormatPromptSection(implemented, selectedApproved)` into the respective prompt builder.
  - For `PTY_KIND_ADR_PROPOSE`, validate `adr_path` (if provided) matches `docs/adr/YYYY-MM-DD-<slug>.md`, otherwise generate via `adr.GeneratePath(req.GetRepoDir(), req.GetPrompt(), time.Now())`.

### 5.6 Headless CLI (`cartd/cmd/cart/main.go`)

Add `cart adr` subcommand group:
- `cart adr list [--status <proposed|approved|implemented>] [--json] [--repo <dir>]`
  - Calls `ListADRs`. Prints aligned table (`ID`, `STATUS`, `DATE`, `TITLE`, `PATH`) or JSON (`--json`). Prints validation errors to stderr and exits non-zero if `validation_errors` is non-empty.
- `cart adr show [--repo <dir>] <id>`
  - Calls `GetADR` and writes the ADR Markdown content to stdout.
- `cart adr propose [--harness <name>] [--adr <id>...] [--adr-path <path>] [--repo <dir>] [topic...]`
  - Calls `StartPTY(PTY_KIND_ADR_PROPOSE)` with repeatable `--adr` flags and attaches interactively (mirroring `cart analyze`).
- `cart adr approve [--commit] [--repo <dir>] <id>`
  - Calls `TransitionADR(target_status=APPROVED, commit=*commit)`.
  - Prints updated status and, when `--commit` is false, prints a short reminder: `Note: updated in working tree; commit it or pass --include-dirty to 'cart run' so HEAD reflects the approved status.`
- `cart adr implement [--commit] [--repo <dir>] <id>`
  - Calls `TransitionADR(target_status=IMPLEMENTED, commit=*commit)`.
  - Prints updated status and the same working-tree reminder when `--commit` is false.
- `cart adr validate [--repo <dir>]`
  - Calls `ValidateADRs`. Prints summary (`OK: N ADRs validated` or each error `<path>: <message>`). Exits `0` if valid, `1` if invalid—making `cart adr validate` directly usable as a `plan.star` Oracle command.

Extend existing CLI commands:
- `cart analyze [--harness <name>] [--spec <path>] [--adr <id>...] [--repo <dir>] [goal...]` — repeatable `--adr` flag forwarded as `StartPTYRequest.adr_ids`.
- `cart plan [--harness <name>] [--plan <path>] [--spec <path>] [--adr <id>...] [--repo <dir>] [goal...]` — repeatable `--adr` flag forwarded as `StartPTYRequest.adr_ids`.

### 5.7 Dogfooding TUI (`cartd/internal/tui/`)

- **Footer & Main Keybinding:** Add `A:ADRs` (`"A"` key in `handleMainKey`). Pressing `A` fetches `ListADRs` and opens `ModalADRs`.
- **`ModalADRs` (ADR Manager):**
  - Lists all ADRs sorted by ID with status badges (`[PROPOSED]`, `[APPROVED]`, `[IMPLEMENTED]`), date, and title; displays validation errors prominently if any exist.
  - Keybindings:
    - `↑`/`↓` (`j`/`k`): move cursor
    - `Enter`: fetch `GetADR` and open `ModalADRReview`
    - `n`: open `ModalADRPropose` (disabled with notice in `CART_REMOTE` mode, matching `s`/`p`)
    - `a`: transition selected `proposed` ADR → `approved` via `TransitionADR` (uses modal commit toggle)
    - `i`: transition selected `approved` ADR → `implemented` via `TransitionADR` (uses modal commit toggle)
    - `c`: toggle `--commit` flag (`commit=false` default)
    - `r`: refresh list via `ListADRs`
    - `Esc`: close modal
- **`ModalADRReview` (ADR Viewer & Actions):**
  - Displays scrollable/clamped ADR preview (matching `ModalSpecReview` layout math).
  - Keybindings:
    - `a`: Approve (when status is `proposed`)
    - `i`: Mark Implemented (when status is `approved`)
    - `c`: toggle `--commit` flag
    - `p`: Proceed to Plan (`ModalPlan`) with this ADR pre-selected in the `Approved ADRs` field (when status is `approved` and not remote)
    - `e`: Edit in `$EDITOR` (local mode only; reloads via `GetADR` on exit)
    - `Esc`: return to `ModalADRs`
- **`ModalADRPropose` (Propose New ADR):**
  - Mirrors `ModalAnalyze`:
    - Field 0: `Topic / title (optional)` (auto-updates ADR path while `adrPathAuto` is true)
    - Field 1: `ADR file path` (auto-generated `docs/adr/YYYY-MM-DD-<slug>.md`)
    - Field 2: `Related Approved ADRs (optional)` (toggleable list of currently `approved` ADRs; note shown: `All Implemented ADRs are automatically included`)
    - Field 3: `Harness` (`←/→`)
  - Launches `StartPTY(PTY_KIND_ADR_PROPOSE)` → attaches PTY → on exit loads the generated ADR into `ModalADRReview`.
- **`ModalAnalyze` & `ModalPlan` updates:**
  - Fetch `ListADRs` when opening the modal and add an optional `Related Approved ADRs` field allowing the user to toggle `approved` ADRs (e.g., `Space` toggles highlighted item, `←/→` moves across available `approved` ADRs, or empty state `(none available — all Implemented ADRs auto-included)`).
  - Pass selected `adr_ids` in `StartPTYRequest`.
- **`CART_REMOTE` behavior:**
  - `A:ADRs`, `ModalADRs` (`list`, `Enter` view, `a: Approve`, `i: Mark Implemented`, `r: Refresh`) work remotely over gRPC.
  - Local-filesystem PTY/editor actions (`n: Propose`, `e: Edit in $EDITOR`, `p: Plan`) show a clear remote-mode notice consistent with existing `s` and `p` guards.

---

## 6. Affected Files & Boundaries

### Expected Write Scope (`allow_write` targets during implementation)

- `proto/cart/v1/cart.proto`
- `cartd/gen/proto/go/cart/v1/cart.pb.go`
- `cartd/gen/proto/go/cart/v1/cart_grpc.pb.go`
- `cartd/internal/adr/**` *(new package + unit tests)*
- `cartd/internal/plan/ir.go`
- `cartd/internal/plan/eval.go`
- `cartd/internal/plan/eval_test.go`
- `cartd/internal/plan/planner_prompt.go`
- `cartd/internal/plan/planner_prompt_test.go`
- `cartd/internal/plan/spec_path.go` *(only if sharing slug/date helpers)*
- `cartd/internal/snapshot/store.go`
- `cartd/internal/snapshot/boundary.go`
- `cartd/internal/snapshot/store_test.go`
- `cartd/internal/engine/orchestrator.go`
- `cartd/internal/engine/orchestrator_test.go`
- `cartd/internal/ptymgr/manager.go`
- `cartd/internal/ptymgr/manager_test.go`
- `cartd/internal/rpc/server.go`
- `cartd/internal/rpc/rpc_test.go`
- `cartd/cmd/cart/main.go`
- `cartd/internal/tui/types.go`
- `cartd/internal/tui/commands.go`
- `cartd/internal/tui/model.go`
- `cartd/internal/tui/view.go`
- `cartd/internal/tui/model_test.go`
- `cartd/e2e_test.go`
- `README.md`

### Read-Only Reference Inputs

- `AGENTS.md` (standing invariants, pure-Go `CGO_ENABLED=0`, English-only, no new deps)
- `cartd/go.mod` & `cartd/go.sum` (MUST remain unchanged — zero new dependencies)
- `proto/buf.yaml` & `proto/buf.gen.yaml`
- `docs/cart/2026-12-17-milestone-roadmap-update.md`
- `docs/superpowers/**` (immutable; MUST NOT be modified)

---

## 7. Constraints & Edge Cases

1. **Zero new dependencies & `CGO_ENABLED=0`:** `cartd/go.mod` and `cartd/go.sum` MUST NOT gain new dependencies; frontmatter parsing/writing is pure Go stdlib.
2. **English-only repository:** All code, comments, prompts, tests, CLI help, and documentation MUST be in English.
3. **Missing `docs/adr/` directory:** Treated as 0 ADRs (valid everywhere: `ListADRs`, `ValidateADRs`, `StartRun`, `StartPTY`, TUI).
4. **Malformed or nested files under `docs/adr/`:** Fail-fast in `ValidateADRs`, `StartRun`, `StartPTY`, and `VerifyADRBoundaries` (never silently guess status or treat an unvalidated ADR as ordinary visible content).
5. **Symlinks under `docs/adr/`:** Rejected both by `adr` validation and by `VerifyBoundaries` symlink checks.
6. **Hidden ADR path collision during execution:** If a `node` with `allow_write=["docs/adr/**"]` attempts to create a file at a path that was hidden from its worktree (an existing `proposed` or unselected `approved` ADR), `CaptureFilteredWorkspace` detects the collision and fails `EventBoundaryChecked` without overwriting the hidden ADR.
7. **Mid-run `Proposed` ADR creation:** If Node A creates a valid `proposed` ADR (with `allow_write=["docs/adr/**"]`), downstream Node B resolves ADRs from its input `baseTree` (which includes Node A's snapshot): the new `proposed` ADR is automatically hidden from Node B's worktree and preserved intact in Node B's output Snapshot.
8. **Working tree vs `HEAD` after `approve`/`implement`:** Because `cart run` captures Git `HEAD` unless `--include-dirty` is passed, `cart adr approve`/`implement` without `--commit` clearly notifies the user to commit or pass `--include-dirty`; with `--commit`, only the single target ADR file is committed (`git commit --only -- <path>`) without staging or committing unrelated files.
9. **Idempotent selection of `Implemented` ADRs:** A `plan.star` referencing an ADR that later transitioned `approved → implemented` continues to work without error; the ADR appears once under `Implemented ADRs` (never duplicated under `Selected Approved ADRs`).
10. **Deterministic digests & replay keys:** `NodeIR.ADRs` is canonicalized (ID-normalized, deduplicated, sorted) so `adrs=["b", "a"]` and `adrs=["docs/adr/a.md", "b"]` yield identical `GraphIR.Digest` and `replayKey`, while changing `adrs` or modifying any ADR file in `baseTree` invalidates replay deterministically.
11. **Protobuf regeneration:** `cartd/gen/proto/go/cart/v1/cart.pb.go` and `cart_grpc.pb.go` MUST be kept in sync with `proto/cart/v1/cart.proto`.

---

## 8. Objective Verification / Oracle Criteria

All of the following objective checks MUST pass before implementation is considered complete:

1. **Pure-Go build (`CGO_ENABLED=0`) & zero dependency drift:**
   - `cd cartd && CGO_ENABLED=0 go build ./cmd/cart ./cmd/cartd`
   - `git diff -- cartd/go.mod cartd/go.sum` produces empty output.
   - `git diff -- docs/superpowers/` produces empty output.
2. **Full Go test suite:**
   - `cd cartd && CGO_ENABLED=0 go test ./...` passes with zero failures (and `cd cartd && go test -race ./...` where cgo is available).
3. **Required automated test coverage (verified via `go test`):**
   - **`cartd/internal/adr` unit tests:**
     - Valid parsing of all 3 statuses (case-insensitive read, normalized lowercase write), optional `id` match/mismatch, custom frontmatter key preservation, CRLF handling, `README.md` allowance, missing `docs/adr/` allowance.
     - Rejection of invalid filenames, invalid dates, missing `title`/`status`/`date`, unknown status, duplicate keys, empty body, nested subdirectories, symlinks.
     - `ResolveAccess`: auto-includes all `implemented`, includes selected `approved`, hides `proposed` and unselected `approved`, fails on `proposed` or unknown ID, deduplicates already-`implemented` ID.
     - `TransitionFile`: `proposed → approved` sets `approved_at`; `approved → implemented` sets `implemented_at`; rejects `proposed → implemented`, `approved → approved`, `implemented → approved`; `--commit` commits *only* the target ADR file while leaving unrelated modified/staged files untouched.
   - **`cartd/internal/plan` unit tests:**
     - `node(..., adrs=[...])` and `merge(..., adrs=[...])` parse, normalize, deduplicate, and sort ADR refs; reject invalid refs; affect `GraphIR.Digest` and `GraphIR.Preview()`.
     - Prompt builders (`BuildAnalysisPromptWithADRs`, `BuildPlannerPromptWithSpecAndADRs`, `BuildADRProposePrompt`) include structured ADR index sections and `adrs=[...]` DSL documentation.
   - **`cartd/internal/snapshot` & `cartd/internal/engine` integration tests:**
     - **Hard worktree hiding:** Mock Executor inspects `docs/adr/` inside its worktree and asserts that `implemented` ADRs, selected `approved` ADRs, and `README.md` exist on disk, while `proposed` ADRs and unselected `approved` ADRs do **not** exist on disk.
     - **Transparent preservation:** After the node succeeds, the accepted Snapshot commit/tree still contains all hidden `proposed` and unselected `approved` ADRs byte-for-byte, and the Oracle worktree sees the complete candidate tree.
     - **Hidden-path collision rejection:** Executor creating a file at a hidden ADR path fails `EventBoundaryChecked`.
     - **Host-side trust boundaries:**
       - Executor creating a valid `proposed` ADR (within `allow_write`) succeeds.
       - Executor creating an `approved` or `implemented` ADR fails `EventBoundaryChecked`.
       - Executor editing or deleting an existing `approved` or `implemented` ADR fails `EventBoundaryChecked`.
       - Executor writing a malformed ADR under `docs/adr/` fails `EventBoundaryChecked`.
     - **Fail-fast `StartRun`:** Starting a run with a node referencing a `proposed` ADR, unknown ADR, or malformed `docs/adr/` file fails before creating a run.
     - **Mid-run propagation:** Node 1 creates a `proposed` ADR; downstream Node 2 cannot see Node 1's `proposed` ADR on disk, yet Node 2's output Snapshot preserves it.
     - **Replay key sensitivity:** Changing `node.adrs` or updating an ADR in `baseTree` triggers re-execution instead of stale prefix replay.
   - **`cartd/internal/rpc` & `cartd/e2e_test.go` tests:**
     - End-to-end gRPC tests for `ListADRs`, `GetADR`, `TransitionADR` (with and without `commit`), `ValidateADRs`, `StartPTY(PTY_KIND_ADR_PROPOSE)`, and `StartPTY` with `adr_ids` rejecting `proposed` ADRs.
   - **`cartd/internal/tui` unit tests:**
     - Opening `ModalADRs` via `A`, viewing an ADR in `ModalADRReview`, approving a `proposed` ADR and marking an `approved` ADR implemented (with commit toggle), proposing via `ModalADRPropose`, selecting `Approved` ADRs in `ModalAnalyze` and `ModalPlan`, and verifying `CART_REMOTE` behavior.
4. **CLI smoke & Oracle verification:**
   - `cart adr validate` returns exit code `0` on valid `docs/adr/` and non-zero on invalid `docs/adr/`.
   - `cart adr list`, `cart adr show`, `cart adr approve`, `cart adr implement`, and `cart eval` work against a live `cartd` daemon.
