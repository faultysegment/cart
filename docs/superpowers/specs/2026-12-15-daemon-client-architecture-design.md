# Daemon & Client Control Plane Architecture Design

**Date:** 2026-12-15  
**Status:** Approved  
**Scope:** Process topology, daemon/client separation (`cartd` + TUI/CLI clients), local control protocol, and workflow-scoped interactive PTY sessions.

---

## Intent & Why

Modern agent-aware terminals (such as Herdr and Rex) solve visibility and session survival across multiple running coding agents, but leave orchestration, dependency tracking, scope enforcement, rollback, and verification entirely to the human.

`cart` delivers the ergonomics of a live agent control plane ("an agent terminal on steroids") while preserving deterministic orchestration: users inspect a live Execution Graph, stream containerized Node logs and Snapshot diffs, review Oracle outcomes, and drop into surgical interactive terminals only at explicit human-in-the-loop touchpoints—without losing running graphs when a terminal window closes or an SSH connection drops.

---

## Goals, Non-Goals & Anti-Goals

### Goals
- Separate long-lived execution state from UI rendering via a local background daemon (`cartd`) and thin clients (TUI + headless CLI).
- Keep active Execution Graph runs and controlled PTY sessions alive across client attach/detach, terminal restarts, and SSH disconnects.
- Deliver a live TUI Mission Control running inside any existing terminal emulator (Ghostty, WezTerm, Alacritty, iTerm, tmux, SSH).
- Support the exact same capabilities scriptably via a headless CLI over the same daemon protocol.
- Scope interactive PTY sessions strictly to `cart`'s workflow touchpoints: interactive read-only planning, native vendor CLI login, and paused-Node human intervention.

### Non-Goals
- Building a native desktop GUI or GPU-accelerated terminal emulator (e.g., libghostty/Electron) in v1.
- Building a general-purpose `tmux`/Herdr-style multiplexer for arbitrary ad-hoc agent/shell panes unrelated to a `cart` Plan in v1.
- Remote multi-user hosting or network-exposed daemon listeners by default (local Unix domain socket only; remote access relies on standard SSH forwarding).
- Choosing the implementation language, wire encoding library, or Snapshot storage backend.

### Anti-Goals
- **No drift into an interactive chat multiplexer:** Interactive PTYs must never turn `cart` into an open-ended, self-steering agent loop ([AGENTS.md](../../../AGENTS.md), Core Thesis).
- **No privileged daemon coupling to UI state:** TUI crashes or disconnects must never corrupt a running Execution Graph, Snapshot chain, or Run Log.
- **No TCP/unauthenticated socket exposure by default:** Never bind the control plane to `0.0.0.0` or an unauthenticated local port.

---

## Constraints

- Must uphold [AGENTS.md](../../../AGENTS.md) Invariants 1–5 (deterministic control flow, frozen approved graphs, replayable run logs, immutable Snapshots, default distrust).
- Must compose cleanly with the [Executor Harnesses design](./2026-12-14-executor-harnesses-design.md) (`cart` never authenticates users; Docker containers per Node) and the [Plan DSL design](./2026-12-15-plan-dsl-design.md) (Plan as single source of truth; Starlark `eval` → frozen graph).

---

## Approaches Considered

### Approach 1: Local Daemon (`cartd`) + Thin TUI/CLI Clients with Workflow-Scoped PTYs *(Selected)*
A persistent local daemon owns all graph execution, Docker lifecycles, Snapshots, Effect caching, Run Logs, and workflow-scoped PTYs. Thin TUI and CLI clients connect over a local Unix domain socket (`0600`) using structured RPC + streaming events.

- **Trade-offs:** Adds a daemon/IPC boundary compared to a single foreground CLI process, and defers ad-hoc non-Plan panes out of v1.
- **Why selected:** Execution survives terminal/SSH drops; TUI works in every terminal emulator with zero GPU-renderer overhead; CLI and TUI share one source of truth; future Web/Desktop clients can attach to the same protocol without modifying orchestrator internals; keeps v1 laser-focused on deterministic orchestration instead of rebuilding `tmux`.

### Approach 2: Hybrid General-Purpose Agent Multiplexer + Orchestrator in v1 *(Deferred)*
Build a full Herdr-style terminal multiplexer (arbitrary interactive agent panes, screen-scraping/status heuristics, split layouts, full VT100 screen-buffer emulation) alongside Execution Graphs from day one.

- **Trade-offs:** "One terminal for everything," but significantly inflates v1 scope and risks shifting engineering effort away from `cart`'s core orchestrator, Snapshots, and Oracles. Can be layered on later if needed.

### Approach 3: Native Desktop Terminal App (Superlogical Rex Style) *(Rejected)*
Build a standalone desktop application with an embedded terminal renderer.

- **Trade-offs:** Maximum visual polish, but forces users off their preferred terminal emulator, breaks native SSH workflows, and turns the project into a cross-platform GUI/terminal-emulator effort.

---

## Design Decisions

### 1. Component Topology *(User Decision)*
```text
+---------------------------------------------------------------+
|                      cartd (local daemon)                     |
|  - Starlark Plan evaluator & Frozen Execution Graph engine    |
|  - Immutable Snapshot store + Effect cache + Run Log          |
|  - Docker Executor & Oracle runner (per-harness concurrency)  |
|  - Workflow-scoped PTY manager (attach/detach persistence)    |
+-------------------------------^-------------------------------+
                                | Unix domain socket (0600)
                                | RPC + streaming events + PTY I/O
        +-----------------------+-----------------------+
        v                       v                       v
   TUI Client             Headless CLI           Future GUI / Web
 (cart / cart ui)     (cart eval/run/logs/       (optional later,
  any terminal/SSH     status/doctor/login)       same protocol)
```

### 2. Daemon Responsibilities (`cartd`) *(User Decision + Proposed Boundaries)*
- **Execution & State Ownership:** Evaluates Plans, freezes approved graph digests, schedules ready Nodes honoring per-harness `max_concurrency`, enforces formal write boundaries, runs external Oracles, manages bounded retries, and records all events and accepted Snapshots to the append-only Run Log.
- **Harness Supervision:** Runs readiness checks (`doctor`), tracks per-harness user risk acknowledgments, and orchestrates ephemeral Docker containers with `tmpfs`/env auth and egress allowlists.
- **Controlled PTY Lifecycle:** Owns exactly three workflow-scoped interactive PTY session types:
  1. **Interactive Planning Session:** A read-only agent/planner session that helps the human draft or revise a `.star` Plan while `cartd` live-evaluates it into a DAG preview (never mutates the project directly).
  2. **Vendor CLI Login Handoff:** Spawns the unmodified vendor binary's native login flow (`claude login`, `codex login`, `agy login`, etc.) so the user authenticates directly without `cart` touching credentials.
  3. **Paused-Node Intervention Shell:** When a Node exhausts retries and pauses, opens an interactive shell scoped to that Node's isolated Snapshot so the human can inspect, repair by hand, and hand back to the Oracle/Harness.
- **Lifecycle *(Proposed Default)*:** On-demand auto-start (like `tmux`/`herdr`—any `cart` client connects to the user-local socket and spawns `cartd` if not already running; `cartd` also supports explicit foreground execution for `systemd --user` / `launchd`).

### 3. Client Surfaces *(User Decision + Proposed UX)*
- **TUI Client (`cart` / `cart ui`):**
  - Live **Execution Graph (DAG)** view showing per-Node states (`pending`, `running`, `verifying`, `retrying`, `passed`, `paused`, `failed`) and active Executor harness.
  - Selected-Node inspector: live streaming container logs, candidate Snapshot diff viewer, formal boundary report, and external Oracle output.
  - Plan review flow: live DAG preview from `plan.star` with explicit **Approve & Freeze** action before execution starts.
  - One-key attach/detach to any of the three scoped PTY sessions (planning, login, paused-Node shell).
- **Headless CLI Client (`cart <subcommand>`):**
  - Full non-interactive access to daemon operations (`eval`, `run`, `status`, `logs`, `attach`, `doctor`, `login`, `approve`, `resume`, `cancel`) with machine-readable output options for scripting.

### 4. Local Transport & Security *(Proposed Default)*
- Control plane binds exclusively to a user-owned Unix domain socket with `0600` permissions (e.g., `$XDG_RUNTIME_DIR/cart/cartd.sock`, falling back to a user-private state directory).
- Protocol carries typed RPC requests/responses, multiplexed event subscriptions (DAG state transitions, Node log chunks, Oracle results), and raw byte streams for attached PTY sessions.
- Multiple clients may attach simultaneously (e.g., TUI open in one terminal while CLI queries `cart status` in another); PTY input ownership is coordinated cleanly by `cartd`.

---

## Left to the Builder

- Exact RPC framing/serialization format (e.g., JSON-RPC / gRPC / CBOR over Unix socket) and TUI framework (tied to the upcoming tech-stack decision—e.g., Go + Bubble Tea or Rust + Ratatui).
- Exact state machine and human-intervention action set when a Node pauses (aligned with Open Question #5 in [AGENTS.md](../../../AGENTS.md): manual Snapshot completion vs Plan revision vs boundary widening vs rollback).
- Exact idle-shutdown policy for auto-started `cartd` when no runs or PTY sessions are active.
- Exact terminal-resize (`SIGWINCH`) and scrollback buffering strategy for re-attaching clients to workflow-scoped PTYs.
