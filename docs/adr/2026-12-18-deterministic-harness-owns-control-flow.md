---
title: Deterministic Harness Owns Control Flow
status: implemented
date: 2026-12-18
approved_at: 2026-12-18T18:15:55Z
implemented_at: 2026-12-18T18:15:55Z
---

# Deterministic Harness Owns Control Flow

## Context

Language models and coding agents are effective at localized code generation and
transformation, yet unreliable as long-running workflow managers. In a typical open-ended
coding agent loop, exploration, planning, editing, test interpretation, retry decisions,
and stopping all share a single probabilistic stream. When a model owns control flow,
edits drift beyond the intended scope, intermediate mistakes compound across turns, the
agent effectively grades its own work, and interrupted or partially failed runs cannot be
replayed or resumed from a verifiable state.

`cart` exists to invert that relationship. Deterministic host code must take the manager
role away from language models so that every automated workflow has inspectable structure,
enforced write boundaries, objective external acceptance checks, and explicit human
checkpoints before side effects accumulate.

## Decision

Deterministic code in `cartd` owns all control flow, task shape, step ordering, input
assembly, boundary enforcement, state transitions, and acceptance decisions. A language
model or external coding agent acts strictly as an untrusted Executor filling a single
declared slot in an already-approved graph and never steers the route.

- **Pure state machine separated from external effects:** Run progression is governed by
  a pure deterministic reducer (`Reduce`) that performs zero I/O, reads no wall clocks,
  folds durable domain events from the append-only run log into `RunState`, and emits
  impure work solely as explicit commands (`run_executor`, `run_join`, `accept_gate`).
  An imperative `Orchestrator` executes those commands, appends deduplicated outcome
  events, and dispatches any newly emitted commands.
- **Frozen execution graph authority:** Before execution starts, a human reviews and
  approves an evaluated, content-hashed execution graph
  (`2026-12-18-starlark-plan-frozen-graph`). Once frozen, the Harness has zero authority
  to add, remove, reorder, or widen nodes autonomously, and no Executor can mutate the
  graph or spawn subtasks.
- **Deterministic pre-run and pre-dispatch checks:** Before freezing a run, the
  Orchestrator validates harness risk acknowledgment and adapter registration, captures
  the root Snapshot (`2026-12-18-git-snapshot-backend`), validates `docs/adr/` structure
  and node ADR access rules (`2026-12-18-adr-lifecycle-and-enforcement`), and performs
  DAG-aware preflight validation of declared focus `inputs`. Before launching any attempt,
  the Harness also verifies that declared focus `inputs` exist in the node's base
  Snapshot.
- **Deterministic scheduling and bounded concurrency:** The reducer schedules pending nodes
  in canonical topological order only after every declared upstream dependency reaches
  `passed`. Independent parallel branches execute concurrently through per-harness
  concurrency-bounded work queues (`2026-12-18-embedded-nats-runlog-and-cache`) without
  any model deciding ordering, fan-out, or termination.
- **Clean-slate managed context assembly:** For each `node` or `merge` attempt, the
  Harness provisions an isolated detached worktree from the node's base Snapshot (with
  hidden ADRs filtered out) and constructs a fresh prompt containing only the node goal,
  attempt number, visible ADR directives, focus `inputs`, `allow_write` boundaries,
  read-only candidate diffs (for `merge`), any compressed failure summary from the prior
  attempt, any explicit human hint, and the `CART_BLOCKED:` instruction. Cross-step
  conversational history is never carried across nodes.
- **Untrusted one-shot Executors and external acceptance:** Executors run as bounded
  one-shot subprocesses behind a pluggable `Runner`
  (`2026-12-18-untrusted-executors-and-runners`) and never grade their own work. On exit,
  the Harness captures the candidate Snapshot, enforces host-side `allow_write`,
  symlink-escape, hidden-ADR collision, and ADR trust boundaries, and runs the
  Plan-declared external Oracle in a separate clean worktree
  (`2026-12-18-boundary-checks-and-external-oracles`). Only a passing Oracle records an
  accepted Snapshot and advances the graph.
- **Bounded retries and human-owned escalation:** Boundary or Oracle failures decrement
  the node's declared `retries` budget inside the pure reducer and emit a retry command
  carrying only a compressed failure summary. Once retries are exhausted, when a planned
  `gate` is reached, or when an Executor emits `CART_BLOCKED:` to report an impossible
  premise without burning retries, the reducer pauses the node and returns control to a
  human (`2026-12-18-human-gates-and-intervention`). Humans advance paused runs only via
  explicit actions: approving a gate, retrying with a hint, intervening in a scoped
  worktree and completing by hand (still gated by boundary and Oracle checks for `node`
  and `merge` steps), or rejecting the run to revise the Plan.
- **Deterministic replay and crash recovery:** Because `RunState` is a pure left-fold
  over persisted events, daemon restart recovers active runs by replaying the event log
  through `Reduce` and idempotently re-enqueuing unfinished work. When a revised Plan
  shares identical upstream Snapshots and node contracts, the Harness replays previously
  accepted Snapshots from the replay index instead of invoking an Executor again.

## Consequences

- **Predictable, auditable execution:** Every state transition, boundary verdict, Oracle
  result, and human decision is a deterministic function of recorded events and immutable
  Snapshots, making failures reproducible and inspectable without guessing what an agent
  decided mid-stream.
- **Isolated nondeterminism:** Model entropy is confined to candidate Snapshot generation
  on the forward pass. Control flow, scheduling, verification, prefix replay, and crash
  recovery remain strictly deterministic.
- **Executor substitutability:** Because orchestration interacts with Executors solely
  through managed prompts and Snapshot trees rather than provider-specific agent loops,
  different nodes in the same graph can use different harnesses without changing control
  logic.
- **Upfront planning requirement:** Work must be decomposed into explicit nodes,
  `allow_write` scopes, and objective Oracles before automated execution starts. Ambiguous
  tasks require interactive analysis/planning or human `gate` checkpoints rather than
  autonomous exploration inside a run.
- **Architectural discipline on future work:** New daemon features, node kinds, or
  recovery paths must preserve the pure reducer boundary—control transitions belong in
  `Reduce`, while I/O, Git operations, and subprocess execution remain in the Orchestrator
  and its adapters.

## Alternatives Considered

- **Open-ended self-steering agent loop (model as manager):** Letting a single agent
  iteratively explore, plan, edit, run tests, retry, and decide when to stop. Rejected
  because it merges control flow with probabilistic generation, lets models silently widen
  scope or rationalize failing checks, and prevents deterministic replay or safe crash
  recovery.
- **Runtime graph mutation by Executors:** Allowing a running Executor to dynamically
  insert nodes, widen `allow_write` boundaries, or reroute downstream dependencies when
  encountering unexpected repository state. Rejected because it breaks human approval of
  the frozen graph, invalidates static guarantees such as disjoint parallel write scopes,
  and reintroduces unreviewed autonomous steering. Impossible premises are instead
  surfaced via `CART_BLOCKED:` for explicit human recovery or replanning.
- **Imperative orchestration without a pure reducer:** Embedding scheduling, retry
  accounting, and pause transitions directly inside imperative worker handlers alongside
  Git and subprocess calls. Rejected because interleaving side effects with state
  transitions obscures concurrency behavior and prevents clean event-log replay across
  daemon restarts.
- **Persistent multi-turn chat across steps:** Forwarding an accumulated conversation
  transcript from upstream nodes to downstream nodes. Rejected because stale reasoning
  and failed attempts pollute later steps, bloat context, and couple orchestration to a
  single vendor's session model rather than the immutable Snapshot contract.

## References

- `AGENTS.md` — project identity, core vocabulary, and non-negotiable architectural invariants
- `README.md` — user-facing architecture overview and workflow reference
- `cartd/internal/engine/reducer.go` — pure deterministic `Reduce` state transition function and ready-node scheduler
- `cartd/internal/engine/orchestrator.go` — imperative Orchestrator bridging `Reduce` with JetStream, Snapshots, managed prompts, and runners
- `cartd/internal/engine/types.go` — domain events, `RunState`, `NodeRuntimeState`, and emitted `Command` definitions
- `cartd/internal/engine/preflight.go` — DAG-aware pre-run and pre-dispatch focus `inputs` validation
- `cartd/internal/plan/ir.go` — frozen `GraphIR` and `NodeIR` definitions and canonical digest computation
- `cartd/internal/snapshot/boundary.go` — host-side `allow_write`, symlink-escape, and ADR trust boundary enforcement
- `cartd/internal/runner/harness.go` — `HarnessAdapter` interface, registry, and `CART_BLOCKED:` marker detection
- `proto/cart/v1/cart.proto` — transport-agnostic control protocol exposing evaluation, approval, run state, and human actions
