---
title: Self-Contained Pure-Go Stack
status: implemented
date: 2026-12-18
approved_at: 2026-12-18T18:15:55Z
implemented_at: 2026-12-18T18:15:55Z
---

# Self-Contained Pure-Go Stack

## Context

`cart` is primarily a local developer tool whose runtime must coordinate several distinct infrastructure workloads inside one harness:

- Evaluating restricted Starlark plans into frozen, inspectable execution graphs.
- Persisting append-only run logs, work queues, effect caches, and content-addressed blobs.
- Managing isolated per-attempt Git worktrees and exported per-step branches.
- Running concurrent local subprocesses for untrusted executors and external oracles.
- Hosting workflow-scoped interactive PTY sessions and serving local and remote RPC clients.
- Providing both a scriptable headless CLI and an interactive terminal UI for daily dogfooding.

Requiring developers to install and operate external databases, standalone message brokers, container daemons, or host C toolchains before running a local workflow would create high setup friction and fragile cross-platform builds.

At the same time, the daemon's orchestration workload benefits from a single compiled language with fast build cycles, straightforward concurrency, and mature pure-Go implementations of Starlark, embedded JetStream, gRPC, PTY handling, and terminal UI rendering.

## Decision

The `cartd` daemon and the `cart` client—covering both the headless CLI and the interactive `cart tui` dogfooding interface—are implemented in pure Go inside a single Go module (`cartd/`) and built with `CGO_ENABLED=0`.

1. **Zero `cgo` in `cartd` and `cart`:** Neither binary uses `cgo` or links against native C libraries. Both binaries compile statically with `CGO_ENABLED=0`, keeping builds fast, reproducible, and independent of host C compilers or system shared libraries. End-to-end tests verify compilation of both binaries with `CGO_ENABLED=0`.

2. **Maximum runtime infrastructure embedded in-process:** Core runtime services are compiled directly into `cartd` and `cart` rather than delegated to external daemons or interpreters:
   - **Plan evaluation:** `go.starlark.net` evaluates pure Starlark plans in-process with bounded execution limits and no external interpreter (see `2026-12-18-starlark-plan-frozen-graph`).
   - **Event log, queues, and caches:** An embedded in-process NATS JetStream server (`nats-server/v2/server`, configured with `DontListen: true` and in-process client connections) provides durable event streams, work queues, and KV buckets on local disk, paired with an atomic content-addressed filesystem blob store (see `2026-12-18-embedded-nats-runlog-and-cache`).
   - **Control protocol:** Pure-Go Protobuf and gRPC (`google.golang.org/grpc` and `google.golang.org/protobuf`) generated from the shared `proto/` schema handle local Unix sockets and opt-in remote TLS/TCP listeners (see `2026-12-18-daemon-client-grpc-protocol`).
   - **Interactive PTY ownership:** Pure-Go `creack/pty` manages workflow-scoped OS PTYs inside `cartd` with bounded raw output replay buffers, keeping terminal-emulation libraries out of the daemon (see `2026-12-18-interactive-pty-workflows-and-tui`).
   - **Dogfooding TUI:** `cart tui` is compiled directly into the `cart` binary using pure-Go Bubble Tea, Bubbles, and Lip Gloss, requiring no browser engine, WebView, or separate desktop runtime.

3. **Minimal host prerequisites:** Only two categories of external host binaries are required to run `cart`:
   - Standard `git` on `PATH` for private bare snapshot storage, detached per-attempt worktrees, and non-destructive branch export (see `2026-12-18-git-snapshot-backend`).
   - The user's own unmodified vendor CLIs (such as `agy` or `claude`), executed as local OS subprocesses behind the pluggable `Runner` interface while preserving native local CLI authentication (see `2026-12-18-untrusted-executors-and-runners`).

4. **No mandatory auxiliary services:** Running `cart` locally never requires an external database, standalone message broker, container daemon (such as Docker or Podman), or separate background supervisor.

## Consequences

- **Zero-infrastructure local operation:** Developers build or install two binaries (`cartd` and `cart`) and run immediately against any local Git repository without provisioning PostgreSQL, Redis, Docker, or a standalone NATS server.

- **Portable, reproducible builds:** Enforcing `CGO_ENABLED=0` eliminates C compiler toolchain prerequisites, glibc/musl dynamic-linking mismatches across Linux distributions, and native FFI complexity across the daemon and CLI.

- **Clean boundary for separate native clients:** Keeping `cartd` free of `cgo` and terminal-rendering libraries reinforces the language-neutral Protobuf/gRPC boundary (`2026-12-18-daemon-client-grpc-protocol`), allowing future native clients to connect without pulling C libraries or UI toolchains into `cartd` (see `2026-12-18-native-gpu-gui`).

- **Strict dependency discipline going forward:** Every new dependency added to `cartd/`—whether for storage, isolation, or client functionality—must preserve `CGO_ENABLED=0` compilation and must not introduce mandatory external runtime services.

- **Subprocess boundary for host tools:** Shelling out to host `git` avoids `libgit2`/`cgo` coupling at the cost of depending on an installed `git` binary with worktree support. Similarly, executing vendor CLIs as local subprocesses keeps host setup minimal while relying on the pluggable `Runner` boundary for stronger isolation later.

- **Single-daemon local persistence:** Because JetStream and the blob store run in-process inside `cartd`, durability is scoped to `cartd`'s local state directory under single-daemon ownership rather than a distributed multi-node cluster.

## Alternatives Considered

- **All-Rust workspace (daemon, CLI, and client in Rust):** Rejected for `cartd` and `cart` because Rust has no embedded NATS JetStream implementation, `starlark-rust` carries heavier compile times and steeper lifetime friction than `go.starlark.net`, and a Rust daemon would slow iteration on orchestration infrastructure.

- **External databases, standalone message brokers, or container daemons as hard requirements:** Rejected because requiring PostgreSQL, a standalone NATS/Redis server, or Docker/Podman conflicts with `cart`'s local-first developer workflow and shifts auxiliary service management onto the user.

- **Enabling `cgo` inside `cartd` (e.g., C SQLite bindings, `libgit2`, or an embedded C virtual terminal library):** Rejected because `cgo` breaks static `CGO_ENABLED=0` builds, complicates cross-compilation, and introduces C toolchain dependencies when embedded JetStream, filesystem blobs, host `git`, and raw PTY byte streaming via `creack/pty` already satisfy every backend requirement.

- **Zig host implementation:** Rejected because Zig lacks a mature native Starlark engine and embedded NATS JetStream ecosystem and exhibits pre-1.0 standard library churn, making it a poor fit for the orchestration core.

- **Web-tech local UI stack (WebView, Electron, or browser frontend) for initial dogfooding:** Rejected in favor of a pure-Go TUI compiled into `cart`, avoiding WebView/WebKitGTK platform quirks and extra JavaScript or browser build toolchains during core harness development.

## References

- `AGENTS.md` — standing tech-stack and self-contained binary conventions.
- `docs/superpowers/specs/2026-12-15-tech-stack-design.md` — historical tech-stack design record and evaluated language alternatives.
- `cartd/go.mod` — pure-Go module declaring embedded Starlark, NATS JetStream, gRPC/Protobuf, PTY, and TUI dependencies.
- `cartd/cmd/cartd/main.go` — `cartd` daemon entrypoint wiring embedded storage, orchestration, PTY manager, and gRPC listeners.
- `cartd/cmd/cart/main.go` — `cart` CLI and `cart tui` entrypoint.
- `cartd/internal/plan/eval.go` — in-process Starlark plan evaluator (`go.starlark.net`).
- `cartd/internal/store/nats.go` — embedded in-process NATS JetStream server (`DontListen: true`) and KV buckets.
- `cartd/internal/store/blobs.go` — local content-addressed filesystem blob store.
- `cartd/internal/ptymgr/manager.go` — pure-Go OS PTY session manager (`creack/pty`) with bounded replay buffers.
- `cartd/internal/tui/model.go` — pure-Go Bubble Tea and Lip Gloss interactive TUI.
- `cartd/internal/snapshot/store.go` — Git snapshot backend invoking the host `git` binary.
- `cartd/internal/runner/runner.go` — local OS subprocess `Runner` implementation.
- `cartd/e2e_test.go` — end-to-end tests verifying `CGO_ENABLED=0` builds of `cartd` and `cart`.
- `proto/buf.gen.yaml` — Protobuf and gRPC code generation configuration for Go stubs.
