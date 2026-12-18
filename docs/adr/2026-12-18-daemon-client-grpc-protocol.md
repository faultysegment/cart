---
title: Daemon/Client Split over a Protobuf/gRPC Control Protocol
status: implemented
date: 2026-12-18
approved_at: 2026-12-18T18:15:55Z
implemented_at: 2026-12-18T18:15:55Z
---

# Daemon/Client Split over a Protobuf/gRPC Control Protocol

## Context

`cart` orchestrates multi-step Execution Graphs, isolated Git Snapshot worktrees, subprocess
Executors and Oracles, embedded NATS JetStream state, and workflow-scoped interactive PTY
sessions (`2026-12-18-deterministic-harness-owns-control-flow`,
`2026-12-18-embedded-nats-runlog-and-cache`). Coupling that stateful orchestration to a
foreground CLI or TUI process would tie active runs and PTYs to a single terminal's lifetime—
tearing them down on window close, UI crash, or SSH disconnect—and would prevent multiple
clients from inspecting or interacting with the same run concurrently.

At the same time, single-machine developer workflows must work with zero manual daemon or
certificate setup, while remote devbox workflows require an encrypted and authenticated network
transport. The daemon-client wire boundary must also stay language-neutral so future non-Go
clients (`2026-12-18-native-gpu-gui`) can consume it without duplicating protocol structs or
compromising `cartd`'s pure-Go build (`2026-12-18-self-contained-pure-go-stack`).

## Decision

`cart` separates stateful execution from user-facing clients across a long-lived daemon
(`cartd`) and a thin client (`cart`) communicating over a transport-agnostic, versioned
Protobuf/gRPC control protocol.

**Process topology (`cartd` daemon and thin `cart` client):**

- `cartd` is a persistent background Go daemon that owns all orchestration state: the embedded
  NATS JetStream run log and content-addressed blob store, the Orchestrator and worker loops,
  the harness registry and persisted configuration, ADR lifecycle operations, and
  workflow-scoped OS PTY sessions with bounded raw output replay buffers.
- On startup, `cartd` recovers persisted runs from storage and serves until interrupted
  (`SIGINT`/`SIGTERM`), removing its Unix socket on graceful shutdown.
- `cart` is a thin client binary providing both headless CLI subcommands and the interactive
  TUI (`2026-12-18-interactive-pty-workflows-and-tui`). It delegates plan evaluation, preflight
  validation, run control, event tailing, blob reads, human actions, ADR operations, and PTY
  attachment to `cartd` over gRPC.
- Client crashes or disconnects never disrupt active Execution Graphs or PTY sessions, and
  multiple clients may attach to `cartd` concurrently. Direct client-side repository actions—
  such as reading local plan files and non-destructive local branch integration via
  `cart apply` (`2026-12-18-git-snapshot-backend`)—occur only in local mode.

**Versioned Protobuf/gRPC `CartService`:**

- `proto/cart/v1/cart.proto` (`package cart.v1`, service `CartService`) is the single schema
  source of truth, generating typed Go server and client stubs and providing a language-neutral
  contract for future non-Go clients.
- `CartService` unifies three RPC patterns over one transport-agnostic service: unary RPCs
  (plan evaluation/preflight, run approval/start/inspection/cleanup, blob retrieval, harness
  readiness and risk acknowledgment, human actions, PTY creation, and ADR lifecycle management),
  server-side streaming (`SubscribeRunEvents`) for ordered replay and live tailing of run
  events, and bidirectional streaming (`AttachPTY`) for raw PTY byte streams, replay on attach,
  terminal resize frames (`SIGWINCH`), and process exit notifications.

**Local Unix domain socket default and client auto-start:**

- By default, `cartd` listens on a user-local Unix domain socket (`ServeUnix`) created inside a
  `0700` directory with strict `0600` socket file permissions. Single-machine connections
  require no TLS certificates or tokens because OS permissions restrict access to the owning
  user.
- The socket path defaults to `$XDG_RUNTIME_DIR/cart/cartd.sock` (falling back to
  `<state_dir>/cartd.sock`) and may be overridden via `config.json`, `CART_SOCKET`, or
  `--socket`.
- When connecting locally (`CART_REMOTE` unset), `cart` probes the Unix socket and
  automatically starts `cartd` detached in its own session (`Setsid`) if no daemon is
  listening—resolving `CART_DAEMON_BIN`, a sibling `cartd` binary next to `cart`, or `PATH`—and
  waits until the socket accepts connections before dialing. `cartd` can also be run explicitly
  in the foreground under a user service manager.

**Opt-in remote TCP listener with mandatory TLS and bearer token auth:**

- Remote network listening is disabled by default. Opting in via `--remote-listen`,
  `CART_REMOTE_LISTEN`, or `remote.listen_addr` in `config.json` starts a remote TCP gRPC
  listener (`ServeTLS`) alongside the local Unix socket.
- Plaintext or unauthenticated TCP listeners are disallowed: `ServeTLS` refuses to start unless
  a listen address, TLS certificate file, TLS private key file, and non-empty static bearer
  token are all configured. Both unary and streaming RPCs on the TCP listener enforce
  `authorization: Bearer <token>` via gRPC interceptors using constant-time comparison
  (`crypto/subtle.ConstantTimeCompare`).
- Clients target a remote daemon by setting `CART_REMOTE`, which bypasses local socket probing
  and daemon auto-start and dials via `DialTLS` (minimum TLS 1.2, optional custom CA bundle via
  `CART_TLS_CA`) with per-RPC bearer credentials (`CART_BEARER_TOKEN`) that strictly require
  transport security.
- Remote daemon credentials (`CART_BEARER_TOKEN`, `CART_REMOTE`, `CART_TLS_CA`) are scrubbed
  from managed subprocess and PTY environments, and client-side workflows that rely on direct
  local repository access are disabled when `CART_REMOTE` is set.

## Consequences

- **Process and failure isolation:** Active Execution Graphs, Snapshot transitions, and
  workflow-scoped PTYs survive CLI exits, TUI restarts, and SSH or network interruptions, while
  allowing concurrent local or remote attachment.
- **Zero-friction local UX with fail-closed remote access:** Local users get automatic daemon
  startup and `0600` Unix socket isolation with no certificate setup, while remote TCP access
  is explicit opt-in and cannot start without TLS encryption and bearer token authentication.
- **Cross-language extensibility:** Defining `cart.v1.CartService` in Protobuf prevents
  wire-struct drift and lets future non-Go clients (`2026-12-18-native-gpu-gui`) consume the
  same protocol while `cartd` remains a static `CGO_ENABLED=0` Go binary.
- **Operational trade-offs:** Two binaries (`cartd` and `cart`) and generated Protobuf stubs
  must remain compatible; auto-started `cartd` instances stay running until explicitly stopped
  because idle auto-shutdown is not implemented; remote usage requires provisioning a TLS
  certificate/key pair and bearer token and cannot run client-local Git operations such as
  `cart apply`.

## Alternatives Considered

- **Single in-process CLI without a background daemon:** Simpler deployment with no IPC layer,
  but ties run execution and interactive PTYs to one foreground process, loses active sessions
  on disconnect, and prevents concurrent client attachment or remote devbox execution.
- **Unix-socket-only IPC (no remote network transport):** Eliminates TLS and authentication
  code, but locks `cart` to single-host local usage and prevents driving a remote Linux devbox
  `cartd` over LAN, WireGuard, or Tailscale.
- **Plaintext or unauthenticated TCP listener:** Reduces remote setup steps, but exposes an RPC
  surface capable of launching runs, reading blobs, and spawning interactive shells; mandatory
  TLS plus bearer auth prevents accidental exposure.
- **JSON-RPC 2.0 over Unix socket and WebSocket-TLS:** Offers human-readable wire debugging
  without code generation, but lacks native HTTP/2 multiplexed bidirectional streaming for
  `SubscribeRunEvents` and binary `AttachPTY` byte streams and increases the risk of schema
  drift across languages.
- **Mutual TLS (mTLS) for remote authentication:** Considered in historical design specs
  alongside bearer tokens, but static bearer token auth over server-authenticated TLS was
  implemented instead to avoid client-certificate issuance and rotation overhead for
  single-developer devbox setups.

## References

- `proto/cart/v1/cart.proto` — versioned `cart.v1.CartService` Protobuf schema covering unary RPCs, run-event streaming, and bidirectional PTY streaming.
- `cartd/internal/rpc/server.go` — `CartService` gRPC server implementation, `ServeUnix` (`0600` socket), and `ServeTLS` listener setup.
- `cartd/internal/rpc/client.go` — `DialUnix` and `DialTLS` (TLS >= 1.2 with per-RPC bearer credentials) gRPC client dialers.
- `cartd/internal/rpc/auth.go` — unary and stream constant-time bearer token interceptors and transport-security-enforcing client credentials.
- `cartd/internal/rpc/pty_client.go` — client-side `AttachPTY` raw-terminal streaming and `SIGWINCH` resize forwarding.
- `cartd/cmd/cartd/main.go` — `cartd` daemon entrypoint, run recovery, graceful shutdown, and local/opt-in remote listener wiring.
- `cartd/cmd/cart/main.go` — thin `cart` CLI/TUI client, `CART_REMOTE` mode switching, and detached local `cartd` auto-start.
- `cartd/internal/config/config.go` — XDG-default Unix socket path resolution and `RemoteConfig` persistence schema.
- `docs/superpowers/specs/2026-12-15-daemon-client-architecture-design.md` — historical specification for the daemon/client topology and transport security model.
- `docs/superpowers/specs/2026-12-15-tech-stack-design.md` — historical specification motivating the language-neutral Protobuf/gRPC control protocol.
