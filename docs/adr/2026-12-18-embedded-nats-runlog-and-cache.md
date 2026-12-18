---
title: Embedded NATS JetStream Run Log, Queues, and Effect Cache
status: implemented
date: 2026-12-18
approved_at: 2026-12-18T18:15:55Z
implemented_at: 2026-12-18T18:15:55Z
---

# Embedded NATS JetStream Run Log, Queues, and Effect Cache

## Context

`cart` enforces a strict boundary between pure deterministic orchestration and impure external effects (`2026-12-18-deterministic-harness-owns-control-flow`). Model calls are the sole source of new entropy: once a step's result is verified against immutable Git snapshots (`2026-12-18-git-snapshot-backend`), crash recovery, live inspection, and downstream reruns after plan edits (`2026-12-18-human-gates-and-intervention`) must replay recorded decisions instead of rolling the dice again.

Because `cart` is a local developer tool built as self-contained pure-Go binaries (`2026-12-18-self-contained-pure-go-stack`), `cartd` cannot require users to install or operate an external database or message broker. The daemon needs an embedded persistence and messaging substrate that provides durable event logs, bounded work queues with deduplication, content-addressed caches, and live client fan-out without bloating message streams with large process outputs.

## Decision

`cartd` embeds an in-process NATS JetStream server (`CGO_ENABLED=0`) alongside an atomic, content-addressed file blob store under its local state directory.

### Embedded In-Process NATS JetStream

- `cartd` boots `nats-server` strictly in-process with `DontListen` enabled and connects over `InProcessServer`; no external broker process or NATS network listener is opened.
- All JetStream streams and key-value buckets use file-backed storage under `<state-dir>/jetstream` for durability across restarts.

### Append-Only Run Log and Pure Functional Reducer

- Each run's authoritative history lives in the append-only `CART_EVENTS` stream under `runs.<run_id>.events` with limits retention and a 24-hour `Nats-Msg-Id` deduplication window.
- Every run's in-memory `RunState` is a pure left fold over its event stream via `Reduce(state, event) -> (nextState, commands)`. `Reduce` performs zero I/O, reads no wall clocks, and expresses all side effects as declarative commands.
- The orchestrator serializes event appends per run, drops deduplicated messages, updates compact `RunSummary` entries in the `CART_RUNS` KV bucket for run listing and discovery, and dispatches emitted commands.
- On startup, `cartd` discovers runs from `CART_RUNS`, replays each run's `CART_EVENTS` stream from sequence `1` through `Reduce`, and idempotently re-enqueues any unfinished active nodes onto `CART_WORK`.

### Durable Bounded Work Queues

- Asynchronous node execution is dispatched through the `CART_WORK` stream (`work.>` subjects, `WorkQueuePolicy`, 24-hour message-ID deduplication window).
- `cartd` maintains one durable consumer per configured executor harness (`work.executor.<harness>`) whose `MaxAckPending` enforces that harness's configured `max_concurrency`, plus a bounded durable consumer (`work.join`) for host-side Git tree joins.
- Work messages carry deterministic `Nats-Msg-Id` keys bound to run, node, and attempt identity so retries and recovery re-enqueues do not duplicate active work.
- Consumers use explicit acknowledgments (`AckExplicitPolicy`) with periodic `InProgress` heartbeats while long-running handlers execute, acknowledging on completion and negative-acknowledging on handler errors.

### Opt-In Content-Addressed Effect Cache

- The `CART_EFFECT_CACHE` KV bucket memoizes outcomes strictly for repeatable Oracles declared with `hermetic(...)` (`2026-12-18-boundary-checks-and-external-oracles`).
- Cache keys are SHA-256 digests binding the Oracle command, exact candidate Git tree SHA, host OS/architecture, declared environment variable values, and outputs of declared toolchain probes.
- Bare `cmd(...)` Oracles are non-hermetic by default: they never read from or write to `CART_EFFECT_CACHE` and record outcomes solely in `CART_EVENTS`.

### Prefix Replay Index

- The `CART_REPLAY_INDEX` KV bucket maps a canonical SHA-256 step key to the accepted Git snapshot tree SHA. The key binds the input base tree SHA, node ID and kind, sorted merge candidate snapshot SHAs, goal, focus inputs, write boundaries, selected ADRs, executor name, and Oracle specification.
- On a first attempt with no human hint, a hit in `CART_REPLAY_INDEX` skips Executor and Oracle execution, records a replayed accepted step commit and branch pointing at the cached tree SHA, and appends acceptance directly to `CART_EVENTS`.
- Both automated node acceptances and human-completed interventions populate `CART_REPLAY_INDEX`.
- Starting a run with `--revalidate` bypasses both `CART_REPLAY_INDEX` and `CART_EFFECT_CACHE` lookups.

### Content-Addressed Blob Store

- Large artifacts (executor stdout/stderr and Oracle outputs) are never embedded inside JetStream messages.
- Artifacts are written atomically (temp file, `fsync`, rename) as immutable files at `<state-dir>/blobs/<sha256>` and referenced from run events solely by their hex SHA-256 digest.

### Client Event Streaming and Blob Access

- `CartService.SubscribeRunEvents` creates a JetStream ordered consumer starting from any requested `from_seq` offset, delivering historical catch-up seamlessly followed by live events for `cart logs [--jsonl] [--follow]` and TUI views (`2026-12-18-daemon-client-grpc-protocol`).
- `CartService.GetBlob` retrieves immutable artifact bytes by SHA-256 digest for `cart blob`.

## Consequences

- **Pure, deterministic orchestration core:** Isolating state transitions in `Reduce` allows full unit testing of DAG scheduling, retries, and pause transitions without NATS, Git, or subprocesses, while event replay reconstructs exact state after daemon restarts.
- **Zero-model replay of unchanged prefixes:** Revising a plan and re-running reuses accepted upstream snapshots directly from `CART_REPLAY_INDEX` instead of repeating model calls, with `--revalidate` available when fresh execution is required.
- **Built-in backpressure and duplicate suppression:** JetStream WorkQueue consumers enforce per-harness concurrency limits and guard against duplicate dispatch across retries and crash recovery within the 24-hour deduplication window.
- **Larger binary and cross-store idempotency:** Embedding `nats-server` adds noticeable binary size compared to a minimal embedded KV library, and because `CART_EVENTS`, `CART_WORK`, KV buckets, and disk blobs are distinct stores rather than a single cross-store ACID transaction, every side effect and recovery path must remain idempotent.
- **Unbounded local disk retention:** `cart clean` currently removes only exported Git branches; JetStream streams, KV buckets, and `<state-dir>/blobs/` grow on disk until dedicated retention or garbage collection is added.

## Alternatives Considered

### Embedded `bbolt` with Custom Queues and Pub/Sub

A single-file copy-on-write B+tree (`bbolt`) would have a minimal binary footprint and support atomic multi-bucket commits across events, queues, and caches. Rejected because it would require building and maintaining durable consumer ack/redelivery, replay cursors, and live client fan-out by hand while tying the architecture permanently to single-process in-memory queues.

### Pure-Go SQLite (WAL) with Transactional Outbox

Using `modernc.org/sqlite` in WAL mode would provide relational ACID transactions in one file. Rejected because `cartd` requires append-only streams, work queues, and key lookups rather than relational joins or schema migrations, making a transpiled SQL engine unnecessary complexity.

### External Broker or Database

Running an external broker or database (Redis, Kafka/Redpanda, PostgreSQL, or a standalone NATS server) would offload persistence and queueing. Rejected because requiring users to install and manage external services violates `cart`'s self-contained local binary principle (`2026-12-18-self-contained-pure-go-stack`).

## References

- `cartd/internal/store/nats.go` — embedded in-process NATS JetStream server, `CART_EVENTS`, `CART_WORK`, KV buckets, and work consumers.
- `cartd/internal/store/blobs.go` — atomic SHA-256 content-addressed file blob store.
- `cartd/internal/engine/reducer.go` — pure functional `Reduce` state transition function.
- `cartd/internal/engine/types.go` — durable `Event`, `RunState`, `RunSummary`, and `Command` types.
- `cartd/internal/engine/orchestrator.go` — event persistence, crash recovery, work dispatch, and `CART_REPLAY_INDEX` prefix replay.
- `cartd/internal/runner/oracle.go` — hermetic effect key computation and `CART_EFFECT_CACHE` lookup/write behavior.
- `cartd/internal/rpc/server.go` — gRPC handlers for `SubscribeRunEvents` and `GetBlob`.
- `proto/cart/v1/cart.proto` — `CartService` event streaming, blob retrieval, and `revalidate` contract.
- `docs/superpowers/specs/2026-12-15-runlog-cache-queue-design.md` — original design specification and trade-off analysis.
