# Specification: Tech Stack & Language Split

- **Date:** 2026-12-15
- **Status:** Approved
- **Target File:** `docs/cart/2026-12-15-tech-stack-spec.md`
- **Scope:** Implementation languages, core libraries, and build/protocol boundary across the `cartd` daemon, headless CLI, and minimalist native GPU GUI client.
- **Origin:** Migrated from historical `docs/superpowers/specs/2026-12-15-tech-stack-design.md` (original date and body prose preserved).
- **Related ADRs:** `2026-12-18-self-contained-pure-go-stack`, `2026-12-18-daemon-client-grpc-protocol` (see `docs/adr/` via `cart adr list` for current architecture and planned changes).

---

## Intent & Why

`cart` combines two very different workloads:

1. **Infrastructure & orchestration (`cartd` + headless `cart` CLI):** Embedded Starlark evaluation, embedded NATS JetStream event sourcing and queues, isolated per-attempt `git worktree` Snapshots, pluggable local subprocess `Runner`, concurrent Node scheduling, local and remote RPC, and OS PTY process management.
2. **Text- and terminal-heavy desktop UI (`cart-gui`):** Inspecting Execution Graphs, streaming Node process logs, viewing Snapshot diffs, editing `.star` Plans, and embedding responsive, GPU-accelerated interactive terminal viewports for workflow-scoped PTYs.

Splitting the backend/CLI in **Go** and the minimalist native GUI in **Rust (GPUI + `libghostty-vt`)** plays directly to each ecosystem's strengths while keeping `cartd` completely `cgo`-free and enforcing a clean, language-neutral daemon protocol from day one.

---

## Goals, Non-Goals & Anti-Goals

### Goals
- Keep `cartd` and the headless `cart` CLI as a **pure Go (`CGO_ENABLED=0`)** static binary with fast compile cycles and zero external daemon dependencies.
- Deliver a **minimalist v1 native GPU desktop client (`cart-gui`)** in **Rust** using **GPUI** (Zed's UI framework) and **`libghostty-vt`** for crisp text rendering and embedded workflow-scoped PTY viewports.
- Enforce a single, versioned, language-neutral, **transport-agnostic** schema so `cartd` works both locally (Unix socket) and remotely over the network (TCP + TLS/auth, e.g., laptop `cart-gui` → remote Linux devbox `cartd`).
- Keep v1 GUI scope deliberately minimal—proving core orchestration workflows before investing in advanced visual features.

### Non-Goals
- Scaffolding code, initializing `go.mod` / `Cargo.toml`, or pinning exact crate/module versions yet.
- Choosing the Snapshot storage backend (deferred to a dedicated spec).
- Implementing rich IDE features (full visual node-graph editor, complex split layouts, general-purpose terminal multiplexing) in v1 of `cart-gui`.
- Building a TUI client in v1 (headless CLI covers terminal/SSH operation).

### Anti-Goals
- **No `cgo` inside `cartd`:** Keeping `libghostty-vt` on the Rust client side keeps `cartd` + `cart` CLI cleanly static and cross-compilable.
- **No hand-duplicated wire structs across Go and Rust:** Protocol definitions must come from one shared schema to prevent silent drift.
- **No Zig host rewrite:** While `libghostty-vt` is written in Zig, Zig lacks a native Starlark engine and embedded NATS JetStream ecosystem; consuming `libghostty-vt`'s frozen 1.0 C ABI from Rust gives native FFI without building Starlark from scratch.

---

## Constraints

- Must support **Linux** (Vulkan via Wayland/X11) and **macOS** (Metal) for `cart-gui`, and Linux/macOS for `cartd` + `cart` CLI.
- Must compose cleanly with the [Executor Harnesses design](./2026-12-14-executor-harnesses-spec.md), [Plan DSL design](./2026-12-15-plan-dsl-spec.md), and updated [Daemon & Client Architecture design](./2026-12-15-daemon-client-architecture-spec.md).

---

## Approaches Considered

### Approach 1: Go Daemon & CLI (`cartd` / `cart`) + Rust Native GUI (`cart-gui` on GPUI + `libghostty-vt`) *(Selected)*
- **Go (`CGO_ENABLED=0`):** `go.starlark.net`, embedded NATS JetStream (`nats-server/v2/server`), pluggable `Runner` (local `os/exec` subprocesses in v1), `git` plumbing/worktrees, `creack/pty` + bounded raw PTY replay ring-buffer, transport-agnostic gRPC server (Unix socket + TLS/TCP).
- **Rust:** **GPUI** (Zed's GPU-accelerated text/UI framework) + **`libghostty-vt`** (stable 1.0 C ABI virtual terminal parser/state) for the minimalist desktop GUI.
- **Trade-offs:** Requires two toolchains (Go + Rust) in build/CI and an explicit cross-language protocol schema.
- **Why selected:** Matches each side to its strongest ecosystem (`go.starlark.net` + embedded NATS JetStream + zero-`cgo` Go daemon; Zed's text-focused GPUI + zero-`cgo` native FFI to `libghostty-vt` in Rust), enforces a clean daemon protocol boundary from day one, and lets `cartd` + `cart` CLI be built and tested headlessly before GUI polish.

### Approach 2: All-Rust Cargo Workspace *(Rejected)*
Build `cartd`, CLI, and `cart-gui` together in Rust (`starlark-rust`, `tokio`, GPUI, `libghostty-vt`).
- **Trade-offs:** Single toolchain and shared Rust crates, but heavier compile times (`starlark-rust` + `tokio` + `gpui`), steeper lifetime friction in `starlark-rust`, no embedded NATS JetStream in Rust, and slower daemon iteration compared to Go.

### Approach 3: Web-Tech Desktop GUI (Wails / Tauri / Browser + React Flow + Monaco + xterm.js) *(Rejected)*
- **Trade-offs:** Faster access to off-the-shelf DAG canvas and code editor widgets, but trades away native GPU text/terminal feel (GPUI + `libghostty-vt`) and introduces WebView/WebKitGTK quirks on Linux.

### Approach 4: Zig Host Application *(Rejected)*
- **Trade-offs:** Native language of `libghostty-vt`, but has no native Starlark engine or embedded NATS JetStream and pre-1.0 stdlib HTTP/async churn—forcing a painful cross-language bridge for 90% of the system to simplify a 10% library that already exposes a stable C ABI.

---

## Design Decisions

### 1. Backend & Headless CLI: Go (`CGO_ENABLED=0`) *(User Decision)*
- **Plan evaluation:** `go.starlark.net` (with `while` and recursion disabled, `SetMaxExecutionSteps`, `Thread.Cancel`; optional short-lived subprocess `RLIMIT_AS` guard if needed against memory bombs).
- **Event log, queues & caches:** Embedded NATS JetStream (`InProcessServer`, no external broker) + content-addressed `blobs/<sha256>`.
- **Process execution (`Runner`):** Pluggable `Runner` interface using isolated local OS subprocesses (`os/exec`) inside detached per-attempt `git worktree` directories in v1 (stronger sandboxing can plug behind `Runner` later).
- **PTY ownership:** `creack/pty` in `cartd` with a bounded raw output replay ring-buffer per active workflow-scoped PTY session; `cartd` stays 100% `cgo`-free.
- **Headless CLI (`cart`):** Ships alongside (or as the same binary as) `cartd` for scripting, debugging, and SSH usage without needing the GUI.

### 2. Minimalist Desktop Client: Rust (`GPUI` + `libghostty-vt`) *(User Decision)*
- **UI Framework:** **GPUI** (Zed's Rust GPU framework — Vulkan on Linux Wayland/X11, Metal on macOS), chosen specifically for high-throughput text rendering, diffs, logs, and native terminal compositing.
- **Terminal Engine:** **`libghostty-vt`** (via safe Rust FFI wrappers) running in `cart-gui`. On attach/re-attach to any workflow-scoped PTY, `cart-gui` feeds `cartd`'s raw replay buffer into its local `libghostty-vt` `Terminal` instance and streams live bytes thereafter.
- **v1 Minimalist Scope *(User Decision)*:** Strictly minimal initial UI surface—Execution Graph / Node list with live statuses, Plan preview + `Approve & Freeze`, selected-Node log & Snapshot diff viewer, and embedded `libghostty-vt` viewport for the 3 workflow-scoped PTYs. Richer visual graph canvas, advanced editor features, and UX polish are explicitly deferred post-v1.

### 3. Cross-Language, Transport-Agnostic Control Protocol *(User Decision + Proposed Default)*
- Single source-of-truth schema checked into the repository (e.g., `proto/`) generating typed Go server/client stubs and Rust client stubs.
- **Proposed default:** **Protobuf / gRPC** over a pluggable listener/dialer:
  - **Local default:** Unix domain socket (`0600`) with zero TLS friction.
  - **Remote network (opt-in):** TCP (`host:port`) with mandatory TLS + authentication (mTLS or bearer token), enabling laptop-to-devbox and Tailscale/LAN workflows out of the box.
- Native bidirectional HTTP/2 streaming handles live Node logs, DAG state events, and PTY byte streams identically across local and remote transports with zero manual struct duplication between Go and Rust. *(Alternative if human-readable wire debugging is preferred over codegen: JSON-RPC 2.0 over Unix socket / WebSocket-TLS with a shared JSON Schema.)*

---

## Left to the Builder

- Exact Go/Rust repository layout (single monorepo with `go/` + `gui/` + `proto/` vs separate subdirectories) and pinned library versions at scaffolding time.
- Exact `gpui` / `libghostty-vt` wrapper crate selection (evaluating upstream `gpui`, `gpui-libghostty`, or thin direct `libghostty-vt-sys` integration against current release stability).
- Exact local persistence engine in `cartd` for the append-only Run Log and Effect cache (e.g., pure-Go SQLite such as `modernc.org/sqlite` or append-only log files, keeping `CGO_ENABLED=0`).
- Exact Snapshot storage backend (to be decided in the next dedicated design spec).
