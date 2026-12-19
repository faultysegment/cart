# Specification: Human Intervention, Plan Flaws & Human Gates

- **Date:** 2026-12-15
- **Status:** Approved
- **Target File:** `docs/cart/2026-12-15-human-intervention-and-gates-spec.md`
- **Scope:** Resolving Open Architectural Questions #2 (mid-run plan flaws) and #5 (human-intervention UX) from [AGENTS.md](../../AGENTS.md), plus explicit human-approval gate steps (`gate`) in the Execution Graph.
- **Origin:** Migrated from historical `docs/superpowers/specs/2026-12-15-human-intervention-and-gates-design.md` (original date and body prose preserved).
- **Related ADRs:** `2026-12-18-human-gates-and-intervention` (see `docs/adr/` via `cart adr list` for current architecture and planned changes).

---

## Intent & Why

Deterministic orchestration cannot silently guess when a Node exhausts retries, encounters an impossible Plan premise, or reaches a high-impact checkpoint (such as a schema migration or public API change) where human sign-off is required before downstream work proceeds.

Because `cart` already treats `plan.star` as the single source of truth, records every accepted step as an immutable Snapshot branch (`cart/<run-id>/<node-id>`), and replays unchanged upstream Nodes from the Run Log, both **unplanned pauses** (failures / plan flaws) and **planned checkpoints** (`gate` steps) can share one clean, non-mutating control model without ever allowing ad-hoc surgery on a frozen graph.

---

## Goals, Non-Goals & Anti-Goals

### Goals
- Define exact pause triggers (bounded retry exhaustion, early `blocked` signal from an Executor, and planned `gate` steps).
- Define a small, unambiguous set of human actions on pause that preserve Invariant 2 (frozen approved graph) and Invariant 5 (objective external Oracles).
- Handle mid-run Plan flaws cleanly via **edit/replan `plan.star` → re-freeze → replay unchanged prefix from Run Log**.
- Support explicit **human gate steps (`gate`)** in the Starlark Plan DSL as first-class Nodes in the Execution Graph.

### Non-Goals
- Letting an Executor autonomously mutate the graph, widen its own `allow_write`, or trigger an unapproved replan.
- Allowing silent bypass of a failing formal `allow_write` boundary check or failing Oracle without an explicit Plan edit.
- Designing the full Run Log / Effect Cache persistence schema (covered in a separate spec).

### Anti-Goals
- **No mutable surgery on a frozen Execution Graph:** Any change to boundaries, goals, dependencies, or checks MUST go through editing `plan.star` and freezing a new graph revision.
- **No wasted LLM quota on replanning:** Re-freezing a revised Plan must replay unchanged upstream Nodes from the Run Log rather than re-running them.
- **No wasted retries on impossible premises:** An Executor may signal `blocked` to trigger an immediate pause to the human without burning remaining retries.

---

## Constraints

- Must uphold [AGENTS.md](../../AGENTS.md) Invariants 1–5 (especially frozen approved graphs, replayable Run Log, immutable Snapshots, and external Oracles).
- Must integrate cleanly with `cartd`'s workflow-scoped PTY sessions ([Daemon & Client Architecture](./2026-12-15-daemon-client-architecture-spec.md)), Starlark primitives ([Plan DSL](./2026-12-15-plan-dsl-spec.md)), and per-step exported Git branches ([Snapshot Backend](./2026-12-15-snapshot-backend-spec.md)).

---

## Approaches Considered

### Approach 1: Non-Mutating Pause Actions + Plan Re-Freeze with Prefix Replay + Explicit `gate` Primitive *(Selected)*
Keep the frozen graph strictly immutable. On an unplanned pause, the human chooses from three actions (`retry with hint`, `finish by hand in PTY + re-run Oracle`, or `edit/replan plan.star → re-freeze with prefix replay`). Planned human checkpoints are declared explicitly in `plan.star` via `gate(...)`.

- **Trade-offs:** Widening `allow_write` or changing a step's `goal` requires editing `plan.star` and creating a new frozen run revision rather than clicking "edit node in place."
- **Why selected:** Preserves `plan.star` as the single source of truth, prevents graph/plan drift, unifies rollback + boundary widening + mid-run tail replanning into one mechanism backed by Run Log prefix replay, and keeps human sign-off checkpoints explicit and auditable in the Plan itself.

### Approach 2: In-Place Live Graph Mutation on Pause *(Rejected)*
Allow humans to mutate a running frozen graph directly (widening `allow_write`, swapping Oracles, deleting downstream nodes) without editing `plan.star`.

- **Trade-offs:** Faster for one-off tweaks, but immediately breaks `plan.star` as the single source of truth and violates Invariant 2 (frozen graph).

### Approach 3: Autonomous Agent-Initiated Tail Replanning *(Rejected)*
Allow a failing Executor to propose and execute a revised tail graph automatically.

- **Trade-offs:** Violates Core Thesis and Invariant 2 ("the Harness has zero authority to deviate from it autonomously").

---

## Design Decisions

### 1. Pause Triggers & Parallel Branch Behavior *(User Decision + Proposed Default)*
A Node enters a human-waiting state under three conditions:
1. **Retry exhaustion (`paused:failed`):** Formal `allow_write` check or external Oracle fails and bounded `retries` reach `0`.
2. **Early premise-flaw signal (`paused:blocked`):** The Executor signals that the step's premise/constraints cannot be satisfied (e.g., missing required dependency outside `allow_write`). `cartd` pauses immediately without burning remaining retries; the Executor has zero authority to alter the graph.
3. **Planned human gate (`awaiting_human`):** Execution reaches a `gate(...)` step declared in `plan.star`.

*Sibling concurrency default:* When one branch pauses, already-running independent sibling branches finish their current Node cleanly (preserving completed work and exporting their step branches), while all downstream Nodes depending on the paused Node remain blocked until the human acts.

### 2. Unplanned Pause Actions (Resolving Open Questions #2 & #5) *(User Decision)*
When a Node pauses (`paused:failed` or `paused:blocked`), `cart-gui` and `cart` CLI expose the candidate diff, boundary report, and Oracle failure summary, and offer exactly three actions:

1. **Retry with hint:** Grant additional bounded attempt(s) on the exact same frozen Node with an explicit human note appended to the compressed failure summary. Frozen graph is unchanged.
2. **Finish by hand (PTY shell):** Attach to `cartd`'s workflow-scoped PTY shell inside that Node's isolated Snapshot, complete/fix the change manually, and exit. `cartd` enforces the exact same `allow_write` check and runs the declared external **Oracle**; if passing, `cartd` locks in the Snapshot, exports `cart/<run-id>/<node-id>`, and resumes the **same frozen graph**.
3. **Edit / Replan `plan.star` → Re-freeze with prefix replay:** Unified path for widening `allow_write`, revising `goal`, changing Oracles, rolling back to an earlier fork, or fixing an honest mid-run flaw in the Plan's remaining tail:
   - The paused run is cleanly stopped/archived.
   - The human edits `plan.star` directly **or** opens `cartd`'s read-only **Planning PTY session** pre-populated with the failure summary and current accepted Snapshot context to draft a revised `plan.star`.
   - Upon `Approve & Freeze` of the revised graph, `cartd` **replays every unchanged upstream Node from the Run Log** (matching node contract + input Snapshot digest; zero redundant LLM calls) and executes only from the first diverged Node onward.

### 3. Explicit Human Gate Steps (`gate`) *(User Decision)*
Add a fourth pure functional primitive to the Starlark Plan DSL ([Plan DSL design](./2026-12-15-plan-dsl-spec.md)):

```python
reviewed = gate(
    id = "approve-migration",
    base = migration_snap,
    prompt = "Verify generated SQL migration before wiring application code",
    inspect = ["migrations/**"],  # optional focus paths highlighted in UI/CLI
)
```

- **Type signature:** `gate(id, base, prompt, inspect=[...]) -> Snapshot`.
- **Zero LLM / zero Executor:** Evaluates purely as a declarative human checkpoint in the frozen DAG (visible in the pre-run DAG preview).
- **Behavior when reached:** `cartd` transitions the Node to `awaiting_human`, surfaces `prompt`, the diff against the previous checkpoint/`root` (highlighting `inspect` paths), and the branch reference `cart/<run-id>/<prev-node-id>` in `cart-gui` and CLI.
- **Human actions at a `gate`:**
  1. **Approve:** Accepts `base` unchanged, exports/links `cart/<run-id>/<gate-id>`, and unblocks downstream Nodes.
  2. **Edit in PTY & Approve *(optional manual touch-up)*:** Opens a scoped PTY shell on `base` so the human can make small manual edits before approving; `cartd` records the human-edited tree as a distinct immutable commit on `cart/<run-id>/<gate-id>` (marked `author=human` in the Run Log) and unblocks downstream Nodes.
  3. **Reject → Edit / Replan `plan.star`:** Stops the run and transitions into the same Plan-edit + prefix-replay flow above.

---

## Left to the Builder

- Exact structured mechanism for an Executor to emit an optional early `blocked` signal (e.g., structured marker in stdout JSON / sentinel file checked by `cartd`, falling back cleanly to normal retry exhaustion if an unmodified vendor CLI doesn't emit it).
- Exact cache/replay equivalence key for prefix replay across revised Plan runs (coordinated with the upcoming Run Log & Effect Cache spec).
- Notification UX in `cart-gui` and CLI when a Node pauses or reaches a `gate` (desktop notification / sound / CLI exit code for `cart wait`).
