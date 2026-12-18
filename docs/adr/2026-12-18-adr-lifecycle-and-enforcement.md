---
title: ADR Lifecycle and Deterministic Enforcement
status: implemented
date: 2026-12-18
approved_at: 2026-12-18T18:15:55Z
implemented_at: 2026-12-18T18:15:55Z
---

# ADR Lifecycle and Deterministic Enforcement

## Context

`cart` separates human-owned architecture from untrusted Executor work (`2026-12-18-deterministic-harness-owns-control-flow`). Without a first-class, deterministically enforced Architecture Decision Record (ADR) mechanism, architectural context faces three failure modes:

- Unapproved draft proposals sitting in the repository can silently leak into Executor context or be treated as binding design.
- Approved-but-unimplemented decisions cannot be scoped to the specific tasks implementing them without either polluting every unrelated task or relying on manual copy-paste into prompts.
- Untrusted Executors given write access to documentation could promote their own proposals, overwrite accepted architectural decisions, or introduce malformed metadata.

`cart` therefore requires an ADR storage contract, a human-owned lifecycle state machine, and host-side enforcement integrated into plans, snapshots, prompts, and the daemon protocol.

## Decision

ADRs live at the repository root under `docs/adr/` and are enforced deterministically by `cartd` across planning, interactive workflows, snapshot provisioning, and boundary verification.

**Storage, naming, and immutability.**
- Each ADR is stored as a regular file at `docs/adr/YYYY-MM-DD-<slug>.md`, where `YYYY-MM-DD` is a valid calendar date and `<slug>` is lowercase ASCII alphanumeric segments separated by single hyphens. The filename stem (`YYYY-MM-DD-<slug>`) is the canonical ADR ID; callers may pass either the canonical ID or `docs/adr/<id>.md`, both of which normalize to the canonical ID.
- Every ADR begins at byte 0 with a `---` frontmatter block parsed by a pure-Go standard-library parser (`2026-12-18-self-contained-pure-go-stack`), requiring `title`, `status`, and `date`, optionally carrying `id` (which must match the filename stem) plus managed RFC3339 UTC timestamps (`approved_at`, `implemented_at`) and custom single-line `key: value` pairs, followed by a non-whitespace Markdown body.
- Subdirectories, symlinks, non-regular files, malformed frontmatter, and non-matching filenames under `docs/adr/` fail validation immediately. A missing `docs/adr/` directory is valid and represents zero ADRs. At the storage layer, a regular `docs/adr/README.md` file is permitted as a non-ADR file and never hidden, though repository convention omits it (`2026-12-18-documentation-conventions`).
- **ADRs are immutable: every architectural change is a new ADR.** Once promoted past `proposed`, an ADR's content is not edited in place; only the `status` field and its managed transition timestamps (`approved_at`, `implemented_at`) change through the human-owned lifecycle.

**Three-status human-only lifecycle.**
- ADRs move strictly through `proposed -> approved -> implemented`. Skipping approval (`proposed -> implemented`) and backward or self transitions are rejected.
- All status transitions are human-only and owned by `cartd` over the gRPC control protocol (`2026-12-18-daemon-client-grpc-protocol`), exposed through `cart adr approve|implement` and the TUI `A:ADRs` manager (`2026-12-18-interactive-pty-workflows-and-tui`). Transitions atomically rewrite the ADR file with LF line endings while preserving custom frontmatter keys and body text, and support opt-in single-file Git commits (`git commit --only -- <path>`) without touching unrelated staged or working-tree changes.
- Authoring a `proposed` ADR happens via the dedicated `cart adr propose` interactive PTY workflow, inside an execution `node` whose `allow_write` includes `docs/adr/...`, or by manual editing.

**Deterministic visibility and per-task selection.**
- `implemented` ADRs are automatically included in every task without explicit selection.
- `approved` ADRs are visible to a task only when explicitly selected via per-node `adrs=[...]` on `node` and `merge` in `plan.star` (`2026-12-18-starlark-plan-frozen-graph`), via repeatable `--adr` flags on `cart analyze`, `cart plan`, and `cart adr propose`, or via the TUI ADR picker. Selecting an already-`implemented` ADR is idempotent and deduplicated.
- `proposed` ADRs are never selectable and never visible during automated execution. Starting a run or interactive PTY session fails fast if `docs/adr/` contains validation errors or if any node or request selects an unknown or `proposed` ADR.
- Managed prompts inject a deterministic structured ADR index (ID, status, title, path) pointing to files in the workspace rather than inlining full ADR bodies.
- Normalized, deduplicated, sorted `adrs` lists are included in `GraphIR` digests and prefix-replay keys, so changes to selected ADRs or to `docs/adr/` in a node's base snapshot deterministically invalidate stale replays.

**Hard worktree filtering and host-side ADR trust boundaries.**
- Before provisioning an isolated worktree for a `node` or `merge` attempt (or a paused `node`/`merge` intervention), `cartd` resolves ADRs directly from the node's input `baseTree` snapshot in the private bare store (`2026-12-18-git-snapshot-backend`) and constructs a filtered Git tree omitting all `proposed` and unselected `approved` ADRs. Because the orphan base commit itself excludes hidden paths, neither filesystem scans nor Git commands inside the worktree expose hidden ADRs.
- When capturing the candidate workspace, `cartd` probes for any file, symlink, or directory colliding with a hidden ADR path—immediately failing boundary checks if a collision occurred—and transparently restores all non-colliding hidden ADR entries byte-for-byte from `baseTree` before writing the candidate tree. The external Oracle then executes against a clean, unfiltered checkout of the complete candidate snapshot (`2026-12-18-boundary-checks-and-external-oracles`).
- Alongside `allow_write` and symlink-escape verification, host-side ADR trust checks inspect every change under `docs/adr/` against immutable base and candidate trees. Untrusted Executors (and paused `node`/`merge` interventions) are forbidden from creating `approved` or `implemented` ADRs, promoting `proposed` ADRs, modifying or deleting existing `approved` or `implemented` ADRs, or writing malformed/nested/symlinked entries under `docs/adr/`. Only valid `proposed` ADR edits matching `allow_write` are accepted.
- Human `gate` interventions (`2026-12-18-human-gates-and-intervention`) check out the full unfiltered `baseTree` and may modify `docs/adr/` freely, subject to structural validation of `docs/adr/` on capture.

## Consequences

- **Enforcement without trusting the Executor:** Hidden ADRs are physically absent from execution worktrees, and trust rules are checked on the host against Git trees rather than relying on prompt compliance.
- **Safe mid-run proposals:** An upstream node can draft a `proposed` ADR without exposing it to downstream nodes in the same run, while the draft is still preserved intact in the final run snapshot for human review at a `gate`.
- **Clean human accountability:** Every architectural promotion requires an explicit human action (`approve`, `implement`, or a deliberate `gate`/manual edit), keeping `cart` out of autonomous governance.
- **No external dependencies:** Frontmatter parsing and rewriting rely solely on the Go standard library, preserving `CGO_ENABLED=0` static binaries.
- **Operational constraints:** Because `cart run` snapshots Git `HEAD` unless `--include-dirty` is passed, transitions made without `--commit` require either committing the ADR file or passing `--include-dirty` before starting a run. Strict validation also means any stray or malformed file under `docs/adr/` blocks runs and PTY sessions until fixed.
- **Prompt scoping in interactive sessions:** Interactive `analyze`, `plan`, and `adr propose` PTY sessions run in the repository directory with prompt-level ADR scoping rather than filtered worktrees; hard filesystem filtering applies to execution `node`/`merge` worktrees.

## Alternatives Considered

- **Prompt-only ADR filtering:** Leaving hidden ADRs on disk and asking Executors to ignore them was rejected because Executors are untrusted and can read or grep any file present in the worktree.
- **Hiding only `proposed` ADRs (auto-including all `approved` ADRs):** Rejected because unimplemented future decisions would bloat unrelated tasks with irrelevant architecture while incurring the same filtered-snapshot machinery.
- **Run-level `--adr` flags instead of per-node `adrs=[...]`:** Rejected because external run flags violate the self-contained frozen `GraphIR` invariant (`2026-12-18-starlark-plan-frozen-graph`) and over-share ADRs across unrelated parallel tracks.
- **Automatic `approved -> implemented` promotion on node pass or `cart apply`:** Rejected because multi-run or multi-node ADRs require explicit human sign-off that an architectural decision is completely implemented.
- **Sequential numeric prefixes (`0001-...`) and in-body Markdown metadata:** Rejected because sequential numbers collide across parallel branches and worktrees, and Markdown body headers (`**Status:**`) are more fragile to rewrite deterministically than `---` frontmatter.
- **Inlining full ADR bodies into CLI prompts:** Rejected because large ADR sets risk hitting OS argument length limits (`MAX_ARG_STRLEN`) in vendor CLI adapters and unnecessarily bloat context.
- **Additional statuses (`rejected`, `deprecated`, `superseded`) or editing ADRs in place:** Rejected to keep the initial state machine minimal and preserve decision history; unwanted `proposed` drafts are edited or deleted before approval, and architectural changes are captured as new ADRs.
- **Auto-committing transitions by default or keeping ADR logic CLI-only:** Auto-commit by default can surprise users or fail on signing/hooks, while CLI-only logic would duplicate validation and break remote gRPC clients (`CART_REMOTE`).

## References

- `docs/cart/2026-12-17-let-add-adr-support-adr-has-3-statuses-proposed-spec.md` — Approved specification for ADR lifecycle, enforcement, CLI, RPC, and TUI support.
- `cartd/internal/adr/types.go` — ADR status state machine, domain types, and sentinel errors.
- `cartd/internal/adr/path.go` — Canonical filename validation, reference normalization, and collision-free path generation.
- `cartd/internal/adr/parse.go` — Pure-Go frontmatter parser, schema validation, and deterministic LF rewriting.
- `cartd/internal/adr/load.go` — Filesystem and pure Git-tree ADR loaders with strict structural validation.
- `cartd/internal/adr/access.go` — Deterministic visibility resolution (`implemented`, selected `approved`, hidden paths) and structured prompt index formatting.
- `cartd/internal/adr/transition.go` — Human-initiated status transition enforcement, atomic writes, and opt-in single-file Git commits.
- `cartd/internal/snapshot/store.go` — Bare-store subtree reads, filtered tree creation, collision detection, and transparent hidden-path restoration on capture.
- `cartd/internal/snapshot/boundary.go` — Host-side ADR trust boundary enforcement (`VerifyADRBoundaries`) on base vs. candidate Git trees.
- `cartd/internal/engine/orchestrator.go` — Fail-fast run validation, per-node base-snapshot ADR resolution, filtered worktree execution, gate handling, and replay-key integration.
- `cartd/internal/plan/eval.go` — Starlark `adrs=[...]` parsing, normalization, deduplication, and sorting on `node` and `merge`.
- `proto/cart/v1/cart.proto` — Protobuf/gRPC contract for ADR RPCs, `PTY_KIND_ADR_PROPOSE`, and `NodeSpec.adrs`.
