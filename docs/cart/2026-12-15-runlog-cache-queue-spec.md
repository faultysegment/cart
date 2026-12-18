# Specification: Run Log, Effect Cache & Queue

- **Date:** 2026-12-15
- **Status:** Approved
- **Target File:** `docs/cart/2026-12-15-runlog-cache-queue-spec.md`
- **Scope:** Event-sourced Run Log, lightweight embedded work queues, Effect Cache, prefix-replay indexing, and blob storage inside `cartd` using Embedded NATS JetStream (`CGO_ENABLED=0`).
- **Origin:** Migrated from historical `docs/superpowers/specs/2026-12-15-runlog-cache-queue-design.md` (original date and body prose preserved).
- **Related ADRs:** `2026-12-18-embedded-nats-runlog-and-cache` (see `docs/adr/` via `cart adr list` for current architecture and planned changes).

---

## Intent & Why

Invariant 1 and Invariant 3 in [AGENTS.md](../../AGENTS.md) require:
1. A strict functional boundary between pure deterministic control logic and external effects.
2. An append-only **Run Log** so crash recovery, debugging, live UI streaming, and downstream reruns replay recorded decisions instead of rolling the dice again.
3. Memoized **Effect Caching** keyed by call arguments + exact Snapshot + environment, and deduplicated non-repeatable external actions tagged by step and attempt identity.

Because `cart` is primarily a local developer tool following the **self-contained binaries** principle, `cartd` must not require any external broker (Redis, Kafka, Redpanda, Postgres). Embedding **NATS JetStream** directly inside the Go `cartd` binary (in-process, `CGO_ENABLED=0`) gives us Redpanda/Kafka-grade durable event streams, lightweight work queues, live fan-out for `cart-gui` subscribers, and KV stores—with zero external infrastructure and a clean growth path if distributed workers are ever needed later.

---

## Goals, Non-Goals & Anti-Goals

### Goals
- Model every Run's state as a **pure functional left fold** (`state = fold(events)`) over an append-only durable Event Stream.
- Embed **NATS JetStream** strictly in-process inside `cartd` (`InProcessServer`, no external NATS TCP port opened by default) with durable disk persistence (Atomicity + Durability).
- Drive Node execution (`executor`, `oracle`, `join`) through lightweight durable JetStream WorkQueues honoring per-harness `max_concurrency`.
- Provide O(1) Effect Cache lookups for repeatable hermetic checks and Prefix-Replay lookups when `plan.star` is edited and re-frozen.
- Guarantee non-repeatable external actions are tagged with `(run_id, node_id, attempt_id)` so replays never fire them twice.
- Stream Run Log events directly from JetStream to `cart-gui` and CLI clients over gRPC from any `seq` offset, with JSONL export (`cart logs --jsonl`) for `jq`/debugging.

### Non-Goals
- Requiring or clustering an external NATS/Redpanda server in v1 (embedded single-node JetStream only; multi-node/distributed workers remain a future option).
- Full relational ACID / SQL querying (single-process `cartd` needs Atomicity and Durability, not multi-writer SQL MVCC or joins).
- Deciding non-hermetic check semantics and retry summary formatting (covered in a separate spec).

### Anti-Goals
- **No external infrastructure daemons:** Users must never install or operate a separate message broker, database, or container daemon to run `cart`.
- **No large blobs inside JetStream messages:** Process stdout/stderr logs, full diffs, and Oracle outputs live as content-addressed files on disk (`blobs/<sha256>`), referenced by SHA-256 from small event payloads.
- **No impure logic inside the state reducer:** The DAG/Run state machine must remain pure Go code testable without NATS, subprocesses, or filesystem I/O.

---

## Constraints

- Must keep `cartd` 100% pure Go (`CGO_ENABLED=0`).
- Must uphold [AGENTS.md](../../AGENTS.md) Invariants 1, 3, and 4 and the **self-contained binaries** convention.
- Must compose cleanly with [Human Intervention & Gates](./2026-12-15-human-intervention-and-gates-spec.md) (prefix replay after `plan.star` edits, `gate` pauses, `paused:failed` / `paused:blocked` transitions) and [Snapshot Backend](./2026-12-15-snapshot-backend-spec.md) (`Snapshot ID = Git tree SHA`).

---

## Approaches Considered

### Approach 1: Embedded NATS JetStream (`InProcessServer`) + Content-Addressed `blobs/<sha256>` *(Selected)*
Embed `github.com/nats-io/nats-server/v2/server` directly inside `cartd` with JetStream file storage. Use Streams for the append-only Run Log and live fan-out, WorkQueue streams for scheduling, KV buckets for Effect Cache and Prefix Replay, and atomic files on disk for large blobs.

- **Trade-offs:** Adds ~15–25 MB to the `cartd` binary and uses idempotent event-driven consumers rather than single cross-bucket SQL/B+tree transactions.
- **Why selected:** Delivers durable streams, consumer ack/redelivery, live `cart-gui` pub/sub fan-out, and KV stores out of the box in pure Go (`CGO_ENABLED=0`), keeps `cartd` completely self-contained, and naturally leaves the door open to distributed workers later without rewriting the event/queue model.

### Approach 2: Embedded `bbolt` + Custom Go Queue/Pub-Sub + `blobs/<sha256>` *(Rejected)*
Single-file CoW B+tree (`go.etcd.io/bbolt`) providing atomic multi-bucket commits (`events` + `queue` + `effects` + `replay`) with custom Go fan-out channels.

- **Trade-offs:** Tiny (~200 KB) footprint and single-commit atomicity across buckets, but requires hand-building consumer redelivery/ack, replay cursors, and live subscriber fan-out, and stays strictly locked to a single local process.

### Approach 3: Pure-Go SQLite (`modernc.org/sqlite`, WAL) + Transactional Outbox *(Rejected)*
Relational SQLite database in WAL mode storing events, queue rows, and caches.

- **Trade-offs:** Strong relational ACID, but `cartd` only requires Atomicity + Durability over key/prefix and stream access patterns—making a transpiled SQL engine and schema migrations unnecessary overhead.

---

## Design Decisions

### 1. Embedded In-Process NATS JetStream *(User Decision)*
- `cartd` starts an embedded `nats-server` configured with `DontListen: true` (in-process connections via `nats.InProcessServer`—no external network listener opened) and JetStream file storage under `cartd`'s local state directory.
- Zero external broker processes; respects the self-contained binaries principle in [AGENTS.md](../../AGENTS.md).

### 2. Pure Functional Core ↔ Side-Effect Shell
- All Run state transitions live in a pure reducer:
  `Reduce(state RunState, event Event) -> (nextState RunState, commands []Command)`
- On startup / crash recovery, `cartd` replays a Run's event stream from `seq = 1` through `Reduce` to reconstruct exact DAG state, reconciles any in-flight `AttemptStarted` events whose child processes were terminated on restart, and re-dispatches unfinished work idempotently.

### 3. Streams, Queues, KV Buckets & Blobs *(Proposed Layout)*
1. **Run Event Stream (`CART_EVENTS`, subject `runs.<run_id>.events`):**
   - Durable, strictly ordered append-only log with monotonic `seq` per stream:
     `PlanFrozen`, `NodeScheduled`, `AttemptStarted`, `CandidateCaptured`, `BoundaryChecked`, `OracleChecked`, `NodeAccepted`, `NodePaused`, `HumanActed`, `RunFinished`.
   - `cart-gui` and CLI clients subscribe via JetStream ordered consumers starting from any `seq` (instant historical catch-up + live streaming).
   - `cart logs <run-id> --jsonl` streams events out as newline-delimited JSON for `jq` and bug reports.
2. **Work Queues (`CART_WORK`, WorkQueue retention):**
   - `work.executor.<harness>`: one durable consumer per harness with `MaxAckPending` bounded by that harness's configured `max_concurrency`.
   - `work.oracle`: bounded local worker pool for external Oracle checks.
   - `work.join`: fast host-side deterministic Git tree `join` jobs.
   - Consumers use JetStream `Nats-Msg-Id` deduplication keyed by `(run_id, node_id, attempt_id)` so redeliveries and replays never double-execute non-repeatable actions.
3. **KV Buckets (`CART_EFFECT_CACHE`, `CART_REPLAY_INDEX`):**
   - `CART_EFFECT_CACHE`: key = `sha256(oracle_def + snapshot_tree_sha + env_fingerprint)` → cached Oracle outcome + summary blob SHA (used **only** for hermetic repeatable checks; non-hermetic checks bypass cache and record outcomes solely in `CART_EVENTS`).
   - `CART_REPLAY_INDEX`: key = `sha256(input_snapshot_sha + node_id + goal + inputs + allow_write + executor + oracle_def)` → accepted `snapshot_tree_sha` + step commit SHA (powers zero-LLM prefix replay when `plan.star` is edited and re-frozen).
4. **Content-Addressed Blobs (`blobs/<sha256>`):**
   - Large artifacts (process stdout/stderr logs, unified diffs, Oracle output, compressed failure summaries) are written atomically (`write temp -> fsync -> rename`) as immutable files keyed by SHA-256 and referenced by digest inside JetStream events.

---

## Left to the Builder

- Exact JetStream stream limits, retention/compaction policies, and `cart clean` garbage collection across streams, KV buckets, and `blobs/<sha256>`.
- Exact crash-recovery reconciliation policy when `cartd` restarts after an unclean shutdown with orphaned attempt worktrees or child processes.
- Exact `Nats-Msg-Id` deduplication window sizing and JetStream `AckWait` / heartbeat (`InProgress()`) intervals for long-running Executor processes.
