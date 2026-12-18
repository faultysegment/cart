# Specification: Daemon & Client Control Plane Architecture

- **Date:** 2026-12-15
- **Status:** Approved
- **Target File:** `docs/cart/2026-12-15-daemon-client-architecture-spec.md`
- **Scope:** Process topology, daemon/client separation (`cartd` + native GPU GUI & headless CLI clients), transport-agnostic control protocol (local and remote network), and workflow-scoped interactive PTY sessions.
- **Origin:** Migrated from historical `docs/superpowers/specs/2026-12-15-daemon-client-architecture-design.md` (original date and body prose preserved).
- **Related ADRs:** `2026-12-18-daemon-client-grpc-protocol`, `2026-12-18-interactive-pty-workflows-and-tui` (see `docs/adr/` via `cart adr list` for current architecture and planned changes).

---

## Intent & Why

Modern agent-aware terminals (such as Herdr and Rex) solve visibility and session survival across multiple running coding agents, but leave orchestration, dependency tracking, scope enforcement, rollback, and verification entirely to the human.

`cart` delivers the ergonomics of a live agent control plane ("an agent terminal on steroids") while preserving deterministic orchestration: users inspect a live Execution Graph, stream Node process logs and Snapshot diffs, review Oracle outcomes, and drop into surgical interactive terminals only at explicit human-in-the-loop touchpoints—without losing running graphs when a terminal window closes or an SSH connection drops.

---

## Goals, Non-Goals & Anti-Goals

### Goals
- Separate long-lived execution state from UI rendering via a background daemon (`cartd`) and thin clients (minimalist native GPU desktop GUI + headless CLI).
- Keep active Execution Graph runs and controlled PTY sessions alive across client attach/detach, GUI restarts, and network/SSH disconnects.
- Support both **local** connections (Unix domain socket by default) and **authenticated remote network** connections (e.g., connecting a laptop `cart-gui` to `cartd` on a Linux devbox over Tailscale/WireGuard/LAN).
- Deliver a minimalist v1 native GPU desktop GUI (`cart-gui`) focused on crisp text, diffs, logs, and embedded workflow-scoped terminals, with room to grow richer visual graph features post-v1.
- Support the exact same core capabilities scriptably via a headless CLI over the same daemon protocol.
- Scope interactive PTY sessions strictly to `cart`'s workflow touchpoints: interactive read-only planning, native vendor CLI login, and paused-Node human intervention.

### Non-Goals
- Building a TUI client in v1 (headless CLI covers non-GUI/SSH operation; a TUI can be added later over the same protocol if desired).
- Building a feature-heavy visual IDE or full pan/zoom node-graph editor in v1 (`cart-gui` starts intentionally minimalist).
- Building a general-purpose `tmux`/Herdr-style multiplexer for arbitrary ad-hoc agent/shell panes unrelated to a `cart` Plan in v1.
- Multi-tenant SaaS hosting (remote access is for a developer connecting to their own `cartd` instance, consistent with per-user subscription EULA boundaries).
- Choosing the Snapshot storage backend.

### Anti-Goals
- **No drift into an interactive chat multiplexer:** Interactive PTYs must never turn `cart` into an open-ended, self-steering agent loop ([AGENTS.md](../../AGENTS.md), Core Thesis).
- **No privileged daemon coupling to UI state:** GUI crashes or disconnects must never corrupt a running Execution Graph, Snapshot chain, or Run Log.
- **No unauthenticated plaintext network listeners:** Never expose an unauthenticated or unencrypted TCP listener on `0.0.0.0`; network mode requires explicit opt-in with TLS and authentication.

---

## Constraints

- Must uphold [AGENTS.md](../../AGENTS.md) Invariants 1–5 (deterministic control flow, frozen approved graphs, replayable run logs, immutable Snapshots, default distrust).
- Must compose cleanly with the [Executor Harnesses design](./2026-12-14-executor-harnesses-spec.md) (`cart` never authenticates users; local subprocesses behind a pluggable `Runner`), the [Plan DSL design](./2026-12-15-plan-dsl-spec.md) (Plan as single source of truth; Starlark `eval` → frozen graph), and the [Tech Stack design](./2026-12-15-tech-stack-spec.md) (Go `cartd`/CLI + Rust GPUI/`libghostty-vt` GUI).

---

## Approaches Considered

### Approach 1: Transport-Agnostic Daemon (`cartd`) + Minimalist Native GPU GUI (`cart-gui`) & Headless CLI with Workflow-Scoped PTYs *(Selected)*
A persistent Go daemon owns all graph execution, local subprocess `Runner` lifecycles, Snapshots, Effect caching, Run Logs, and OS PTY processes. A minimalist native GPU desktop client (Rust + GPUI + `libghostty-vt`) and a headless CLI connect over a **transport-agnostic** versioned RPC + streaming protocol (local Unix domain socket by default; optional remote TCP with TLS + auth for devboxes/Tailscale/LAN).

- **Trade-offs:** Introduces a Go/Rust cross-language protocol boundary and defers rich visual GUI features and ad-hoc non-Plan panes out of v1.
- **Why selected:** Execution survives GUI restarts and SSH drops; native GPU text/terminal rendering fits code diffs, logs, and embedded PTYs far better than terminal UI constraints; keeping v1 minimalist avoids UI bloat while preserving a clear growth path; headless CLI guarantees full scriptability and SSH usability without the GUI.

### Approach 2: TUI Client Inside Existing Terminal Emulator *(Superseded)*
Run a terminal UI (Bubble Tea / Ratatui) inside Ghostty/WezTerm/tmux.

- **Trade-offs:** Faster initial UI shell and native SSH display, but constrains visual Execution Graph presentation, side-by-side diffs, and embedded PTY ergonomics compared to a native GPU GUI. Still possible later as an optional client over the exact same `cartd` socket protocol.

### Approach 3: Hybrid General-Purpose Agent Multiplexer + Orchestrator in v1 *(Deferred)*
Build a full Herdr/Rex-style general-purpose terminal multiplexer for arbitrary interactive agent panes alongside Execution Graphs from day one.

- **Trade-offs:** "One terminal for everything," but significantly inflates v1 scope and risks shifting engineering effort away from `cart`'s core orchestrator, Snapshots, and Oracles. Can be layered on later if needed.

---

## Design Decisions

### 1. Component Topology *(User Decision)*
```text
+---------------------------------------------------------------+
|                  cartd (Go daemon, no cgo)                    |
|  - Starlark Plan evaluator & Frozen Execution Graph engine    |
|  - Immutable Snapshot store + Effect cache + Run Log          |
|  - Pluggable Executor & Oracle Runner (per-harness concurrency)|
|  - Workflow-scoped OS PTY manager + raw replay ring-buffer    |
+-------------------------------^-------------------------------+
                                | Pluggable transport:
                                | Unix socket (0600, default)
                                | OR TCP + TLS/auth (remote)
                                | Protobuf/gRPC + streaming PTY
        +-----------------------+-----------------------+
        v                       v                       v
  Minimalist GUI           Headless CLI          Future Clients
(Rust: GPUI +             (Go: cart eval/run/    (optional TUI /
 libghostty-vt)            status/doctor/login)   Web / richer UI)
```

### 2. Daemon Responsibilities (`cartd`) *(User Decision + Proposed Boundaries)*
- **Execution & State Ownership:** Evaluates Plans, freezes approved graph digests, schedules ready Nodes honoring per-harness `max_concurrency`, enforces formal write boundaries, runs external Oracles, manages bounded retries, and records all events and accepted Snapshots to the append-only Run Log.
- **Harness Supervision:** Runs readiness checks (`doctor`), tracks per-harness user risk acknowledgments, and executes unmodified vendor CLIs inside isolated per-attempt `git worktree` workspaces via the pluggable `Runner`.
- **Controlled PTY Lifecycle:** Owns OS PTY processes and bounded raw replay ring-buffers for exactly three workflow-scoped interactive PTY session types:
  1. **Interactive Planning Session:** A read-only agent/planner session that helps the human draft or revise a `.star` Plan while `cartd` live-evaluates it into a DAG preview (never mutates the project directly).
  2. **Vendor CLI Login Handoff:** Spawns the unmodified vendor binary's native login flow (`claude login`, `codex login`, `agy login`, etc.) so the user authenticates directly without `cart` touching credentials.
  3. **Paused-Node Intervention Shell:** When a Node exhausts retries and pauses, opens an interactive shell scoped to that Node's isolated Snapshot so the human can inspect, repair by hand, and hand back to the Oracle/Harness.
- **Lifecycle *(Proposed Default)*:** On-demand auto-start—any `cart` / `cart-gui` client connects to the user-local socket and spawns `cartd` if not already running; `cartd` also supports explicit foreground execution for `systemd --user` / `launchd`.

### 3. Client Surfaces *(User Decision + Proposed UX)*
- **Minimalist Native GPU GUI (`cart-gui`, v1 scope):**
  - Live **Execution Graph / Node status view** (`pending`, `running`, `verifying`, `retrying`, `passed`, `paused`, `failed`) and active Executor harness.
  - Selected-Node inspector: live streaming process logs, candidate Snapshot diff viewer, formal boundary report, and external Oracle output.
  - Plan review flow: DAG preview from `plan.star` with explicit **Approve & Freeze** action before execution starts.
  - Embedded **`libghostty-vt`** terminal viewport to attach/detach to any of the three scoped PTY sessions (planning, login, paused-Node shell), replaying `cartd`'s raw ring-buffer on attach.
- **Headless CLI Client (`cart <subcommand>`):**
  - Full non-interactive access to daemon operations (`eval`, `run`, `status`, `logs`, `attach`, `doctor`, `login`, `approve`, `resume`, `cancel`) with machine-readable output options for scripting and SSH workflows.

### 4. Transport-Agnostic Control Plane & Security *(User Decision + Proposed Defaults)*
- **Not locked to Unix sockets:** The RPC protocol (Protobuf/gRPC) is completely independent of the underlying transport so clients can connect both locally and across a network (e.g., laptop `cart-gui` connecting to `cartd` on a remote Linux devbox over Tailscale/WireGuard/LAN).
- **Default local mode:** Binds to a user-owned Unix domain socket with `0600` permissions (e.g., `$XDG_RUNTIME_DIR/cart/cartd.sock`), requiring zero TLS setup for single-machine use.
- **Opt-in remote network mode:** Listens on an explicitly configured TCP address (`host:port`) with **mandatory TLS + authentication** (mTLS or TLS + bearer token; never plaintext unauthenticated `0.0.0.0`).
- Protocol carries typed RPC requests/responses, multiplexed event subscriptions (DAG state transitions, Node log chunks, Oracle results), and raw byte streams for attached PTY sessions.
- Multiple clients may attach simultaneously (e.g., remote `cart-gui` open while local CLI queries `cart status`); PTY input ownership is coordinated cleanly by `cartd`.

---

## Left to the Builder

- Exact Protobuf/gRPC schema definitions (or switch to JSON-RPC if chosen at approval) and PTY ring-buffer sizing/resize (`SIGWINCH`) coordination between `cartd` and `cart-gui`.
- Exact state machine and human-intervention action set when a Node pauses (aligned with Open Question #5 in [AGENTS.md](../../AGENTS.md): manual Snapshot completion vs Plan revision vs boundary widening vs rollback).
- Exact idle-shutdown policy for auto-started `cartd` when no runs or PTY sessions are active.
