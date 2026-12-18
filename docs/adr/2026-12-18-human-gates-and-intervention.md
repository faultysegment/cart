---
title: Human Gates, Pausing, and Non-Mutating Recovery
status: implemented
date: 2026-12-18
approved_at: 2026-12-18T18:15:55Z
implemented_at: 2026-12-18T18:15:55Z
---

# Human Gates, Pausing, and Non-Mutating Recovery

## Context

In `cart`, deterministic code owns control flow (`2026-12-18-deterministic-harness-owns-control-flow`) and executes an immutable Execution Graph compiled from pure Starlark (`2026-12-18-starlark-plan-frozen-graph`). In real repositories, execution still encounters situations that deterministic automation cannot resolve on its own:

- A node exhausts its bounded retries after boundary or external Oracle failures.
- A node's premise or `allow_write` boundary is impossible to satisfy without changing the plan.
- High-impact checkpoints require explicit human sign-off or manual touch-up before downstream work proceeds.
- Focus `inputs` declared in a plan are absent from the captured snapshot (for example, staged or untracked specs omitted from a clean `HEAD` capture), which would otherwise spend Executor turns merely to discover a missing file.

The harness needs a unified pause-and-recovery model covering both planned checkpoints and unplanned failures without mutating a frozen graph, weakening boundary or Oracle enforcement, or discarding completed work.

## Decision

### Pause Triggers and Sibling Concurrency

A node enters a human-waiting state under three conditions:

1. **Planned human gate (`awaiting_human`):** Plans declare explicit checkpoints with the Starlark primitive `gate(id, base, prompt, inspect=[...]) -> Snapshot`. A `gate` runs no Executor and no LLM, appears in the pre-run DAG preview, and surfaces its `prompt` and optional `inspect` hints for human review. Once all upstream dependencies pass, the pure reducer transitions the `gate` directly to `awaiting_human`.
2. **Bounded retry exhaustion (`paused_failed`):** When a `node` or `merge` fails Executor execution, host-side boundary checks, or its external Oracle (`2026-12-18-boundary-checks-and-external-oracles`) and remaining `retries` reach `0`, the node transitions to `paused_failed`.
3. **Early blocked pause (`paused_blocked`):** Execution pauses immediately without burning remaining retries when either:
   - An Executor emits a line starting with `CART_BLOCKED:` indicating an unsatisfiable premise; the Executor has zero authority to widen `allow_write` or alter the graph.
   - Deterministic pre-dispatch checks detect missing focus `inputs` or invalid/inaccessible ADRs in the node's resolved base snapshot before any worktree is provisioned or Executor is spawned.

When one branch pauses, already-running independent sibling branches finish their active nodes cleanly and preserve their accepted Snapshots. Downstream nodes depending on a paused node remain `pending`, and the run enters `paused` once no active (`running`, `verifying`, or `retrying`) nodes remain.

### Non-Mutating Human Actions

A frozen Execution Graph is never mutated in place. All human actions flow through the `HumanAction` gRPC RPC (exposed via CLI and TUI; see `2026-12-18-interactive-pty-workflows-and-tui`):

- **Approve gate:** Accepts a `gate` node's `base` snapshot unchanged, records a human-authored commit, exports its step branch, and unblocks downstream nodes.
- **Retry with hint:** Schedules an additional attempt on a `paused_failed` or `paused_blocked` node within the same frozen graph. The new attempt starts cleanly from the node's base snapshot with the prior compressed failure summary and the human's note appended to the managed prompt.
- **Intervene and complete by hand:** Opens a workflow-scoped PTY shell in a detached worktree checked out from the paused node's base snapshot (with inaccessible ADRs filtered for `node`/`merge` per `2026-12-18-adr-lifecycle-and-enforcement`). On completion:
  - For `node` and `merge`, `cartd` enforces the exact same host-side `allow_write`, symlink, hidden-ADR collision, and ADR trust boundary checks and runs the declared external Oracle in a separate clean worktree. If verification fails, the intervention worktree is preserved so the human can re-enter the shell and iterate without losing edits. Only a passing Oracle locks in the human-authored Snapshot, updates the replay index, exports the step branch, removes the worktree, and resumes the frozen graph.
  - For `gate`, `cartd` captures the human-edited tree, validates structural `docs/adr/` integrity (without imposing `allow_write` or a Plan Oracle), records an explicit human-authored commit, exports the step branch, removes the worktree, and unblocks downstream nodes.
- **Reject to replan with prefix replay:**
  - Marks the paused run `stopped` while preserving its append-only run log, accepted step branches (`2026-12-18-git-snapshot-backend`), and replay index (`2026-12-18-embedded-nats-runlog-and-cache`).
  - To widen `allow_write`, revise goals or Oracles, or reshape remaining steps, the human edits `plan.star` and starts a new frozen run.
  - Unchanged upstream nodes whose replay key (binding the base tree, node contract, and for `merge` the candidate snapshot digests) matches a previously accepted step are replayed from the replay index with zero Executor invocations unless revalidation is requested.

### Pre-Flight Validation of Focus `inputs`

To fail fast before freezing a run or spending Executor turns, `cartd` validates declared `inputs` at two deterministic checkpoints while keeping `EvalPlan` strictly pure (zero repository I/O):

- **DAG-aware pre-flight (`PreflightPlan` and `StartRun`):**
  - Before persisting `PlanFrozen`, `cartd` inspects the target snapshot file set (clean `HEAD` by default, or working tree when `include_dirty` is enabled) and working-tree status without mutating the user's repository, Git index, or private bare store.
  - Missing `inputs` are permitted only when an upstream `allow_write` along the `base` (and `join` parent) ancestor closure may create them or a `gate` ancestor precedes the node.
  - Unresolvable patterns block run start with actionable diagnostics (`directory`, `staged`, `untracked`, `ignored`, `absent`), flagging `.gitignore`/`.cartignore`-excluded files as `ignored` even when `include_dirty` is enabled.
  - Clean-`HEAD` runs emit non-blocking `modified` warnings when matched files have uncommitted local edits, while `gate` `inspect` hints are never treated as blocking prerequisites.
  - Clients surface these findings prior to approval, and the TUI spec-review flow performs a single-file `--only` commit for uncommitted specs before planning so clean-`HEAD` runs do not miss newly authored specs.
- **Pre-dispatch base-tree check:** Immediately before provisioning a worktree for a `node` or `merge`, `cartd` verifies that every declared `inputs` pattern matches at least one path in the resolved base snapshot; otherwise it emits a blocked pause with zero Executor calls.

## Consequences

- **Plan stays the single source of truth:** Widening boundaries, changing goals, or altering dependencies always produces a revised, reviewable `plan.star` and a new frozen graph digest rather than undocumented mid-run mutations.
- **No verification bypass on manual fixes:** Completing a failed `node` or `merge` by hand still passes host-side boundary checks and the external Oracle, preventing ad-hoc edits from silently breaking downstream assumptions.
- **Gate flexibility with structural safety:** Humans may introduce or adjust arbitrary files during `gate` intervention (subject to structural `docs/adr/` validation), so pre-flight defers exact input verification downstream of a `gate` to the post-gate pre-dispatch check.
- **Zero wasted quota on replanning or missing inputs:** Prefix replay skips unchanged upstream nodes after a reject-and-replan, `CART_BLOCKED:` short-circuits impossible steps before burning retries, and pre-flight validation rejects missing focus inputs before freezing a run.
- **Trade-off on mid-run tweaks:** Small scope adjustments (such as adding one path to `allow_write`) require rejecting the run, editing `plan.star`, and starting a new run instead of editing the paused node in place; prefix replay mitigates the cost.

## Alternatives Considered

- **In-place live mutation of a frozen Execution Graph:** Allowing humans to widen `allow_write`, swap Oracles, or edit downstream nodes on a paused run would be faster for one-off tweaks, but breaks `plan.star` as the single source of truth and violates the frozen-graph invariant.
- **Autonomous Executor-driven replanning:** Allowing a failing Executor to propose and run a revised tail graph would violate deterministic harness control over routing and scope.
- **Skipping boundary or Oracle verification for human interventions:** Trusting manual shell edits on `node`/`merge` steps unconditionally would allow accidental out-of-scope changes or failing checks to enter the Snapshot chain unchecked.
- **Checking `inputs` inside `EvalPlan` or defaulting to `include_dirty=true`:** Putting Git inspection in `EvalPlan` would break pure Plan evaluation, while capturing dirty working trees by default would silently drag unrelated local edits into isolated snapshots.

## References

- `cartd/internal/engine/orchestrator.go` — run start pre-flight enforcement, pre-dispatch input/ADR checks, `CART_BLOCKED:` handling, human intervention lifecycle, and prefix replay
- `cartd/internal/engine/reducer.go` — pure state transitions for `gate`, retry exhaustion, blocked pauses, sibling concurrency, and human actions
- `cartd/internal/engine/preflight.go` — DAG-aware ancestor closure and pre-flight `inputs` classification and diagnostics
- `cartd/internal/plan/eval.go` — Starlark `gate` primitive definition and validation
- `cartd/internal/runner/harness.go` — `CART_BLOCKED:` sentinel constant and output detection
- `cartd/internal/rpc/server.go` — `PreflightPlan`, `ApproveAndStartRun`, and `HumanAction` gRPC handlers
- `cartd/internal/snapshot/store.go` — read-only pre-flight working-tree inspection and snapshot tree listing
- `cartd/internal/tui/spec_git.go` — spec Git status inspection and single-file `--only` auto-commit helper
- `proto/cart/v1/cart.proto` — `CartService` RPCs, `HumanActionKind`, `NodeStatus`, `InputIssueKind`, and `PreflightPlan` messages
- `docs/superpowers/specs/2026-12-15-human-intervention-and-gates-design.md` — original human gates and non-mutating intervention design
- `docs/cart/2026-12-17-error-rror-required-focus-input-docs-cart-2026-spec.md` — pre-flight `inputs` validation and dirty-state diagnostics specification
