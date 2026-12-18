---
title: Post-Prototype Native GPU GUI (`cart-gui`)
status: approved
date: 2026-12-18
approved_at: 2026-12-18T18:15:55Z
---

# Post-Prototype Native GPU GUI (`cart-gui`)

## Context

`cart` combines two fundamentally different workloads. The orchestration backend and operator CLI (`cartd`, headless `cart`, and `cart tui`) are infrastructure-heavy: embedded Starlark evaluation, embedded NATS JetStream event storage and queues, isolated Git worktree snapshots, local subprocess runners, transport-agnostic gRPC serving, and OS PTY management—all built in pure Go (`2026-12-18-self-contained-pure-go-stack`).

By contrast, a desktop control plane for inspecting Execution Graphs, streaming live Node logs, viewing Snapshot diffs, reviewing `.star` Plans, and embedding interactive workflow-scoped terminal viewports is text- and terminal-rendering-heavy.

To validate deterministic orchestration end-to-end on real repositories before investing in desktop UI development, the project shipped Milestone 1 (`cartd` and headless CLI; `2026-12-18-daemon-client-grpc-protocol`) and Milestone 2 (pure-Go dogfooding TUI; `2026-12-18-interactive-pty-workflows-and-tui`), and scheduled Milestone 3 (host-agent isolation; `2026-12-18-host-agent-isolation`) and Milestone 4 (skills and MCP provisioning; `2026-12-18-skills-and-mcp-provisioning`) ahead of the GUI.

`cart-gui` is therefore deferred post-prototype, while its technology split, daemon boundary, and minimalist v1 scope are decided upfront so `cartd` and the control protocol stay compatible from day one.

## Decision

`cart-gui` will be delivered post-prototype as a minimalist native desktop client written in **Rust** with **GPUI** and **`libghostty-vt`**, consuming the same language-neutral daemon protocol while keeping `cartd` completely `cgo`-free.

- **Post-prototype delivery:** `cart-gui` is deferred until after Milestones 1–4. Until it is built, `cart tui` and the headless `cart` CLI provide full daily dogfooding and SSH operation.

- **Native Rust GPU rendering stack:** `cart-gui` uses **GPUI** (Zed's GPU-accelerated UI framework—Vulkan via Wayland/X11 on Linux, Metal on macOS) for crisp, high-throughput text, diff, and log rendering, paired with **`libghostty-vt`** consumed through safe Rust FFI over its 1.0 C ABI for embedded terminal emulation.

- **Zero `cgo` in `cartd`:** Keeping `libghostty-vt` strictly on the Rust client side keeps `cartd` and `cart` 100% pure Go (`CGO_ENABLED=0`) static binaries (`2026-12-18-self-contained-pure-go-stack`).

- **Shared language-neutral daemon protocol:** `cart-gui` is a thin client over the same versioned, transport-agnostic Protobuf/gRPC `CartService` protocol used by the CLI and TUI (`2026-12-18-daemon-client-grpc-protocol`). It connects over a local Unix domain socket (`0600`) by default or opt-in authenticated remote TLS/TCP (e.g., laptop `cart-gui` connected to a remote Linux devbox `cartd`). Rust client stubs are generated from the single checked-in `proto/` schema; wire structs are never hand-duplicated across Go and Rust.

- **Daemon-owned execution state and PTY replay:** `cartd` remains the sole owner of Execution Graphs, Snapshots, Run Logs, OS PTY processes, and bounded raw PTY output replay ring-buffers (`2026-12-18-deterministic-harness-owns-control-flow`). On attach or re-attach to a workflow-scoped PTY, `cart-gui` feeds `cartd`'s raw replay buffer into its local `libghostty-vt` terminal instance and streams live bytes thereafter. GUI crashes or disconnects never corrupt or terminate active runs or PTY sessions.

- **Minimalist v1 GUI scope:** The initial `cart-gui` surface is strictly bounded to:
  - Live Execution Graph / Node list showing current Node statuses.
  - Plan preview with an explicit `Approve & Freeze` action before execution starts (`2026-12-18-starlark-plan-frozen-graph`).
  - Selected-Node inspector for live streaming logs and Snapshot diffs (`2026-12-18-git-snapshot-backend`).
  - Embedded `libghostty-vt` terminal viewport attached to workflow-scoped interactive PTYs (`2026-12-18-human-gates-and-intervention`, `2026-12-18-interactive-pty-workflows-and-tui`).

- **Target platforms:** Linux (Vulkan via Wayland/X11) and macOS (Metal).

## Consequences

- **Ecosystem fit without `cgo`:** The Go daemon preserves fast static builds with `go.starlark.net` and embedded NATS JetStream, while the desktop client gains native GPU text rendering and direct FFI access to `libghostty-vt` without WebView overhead.

- **Protocol discipline from day one:** Enforcing a Go/Rust boundary requires a single, versioned, transport-agnostic `proto/` schema, ensuring CLI, TUI, and future GUI clients share identical orchestration semantics locally and over the network.

- **Focused prototype roadmap:** Deferring `cart-gui` post-prototype keeps near-term engineering focused on core deterministic orchestration, host-agent isolation, and skills/MCP provisioning.

- **Two-toolchain maintenance:** Introducing `cart-gui` later adds a Rust toolchain alongside Go in build, CI, and release workflows, and requires keeping generated Rust gRPC stubs synchronized with `proto/`.

- **Strict thin-client invariant:** `cart-gui` must never duplicate scheduling, caching, snapshot, or boundary-enforcement logic; `cartd` retains sole execution authority.

## Alternatives Considered

- **All-Rust Cargo workspace (`cartd` + CLI + `cart-gui` in Rust):** Rejected despite unifying on one toolchain because it brings heavier compile cycles (`starlark-rust`, `tokio`, `gpui`), steeper lifetime friction in `starlark-rust`, no embedded NATS JetStream in Rust, and slower daemon iteration compared to Go.

- **Web-tech desktop GUI (Wails / Tauri / browser with React Flow, Monaco, and xterm.js):** Rejected despite faster access to off-the-shelf graph canvas and editor widgets because it sacrifices native GPU text and terminal feel (GPUI + `libghostty-vt`) and introduces WebView/WebKitGTK quirks on Linux.

- **Zig host application:** Rejected despite Zig being the implementation language of `libghostty-vt`; Zig lacks a native Starlark engine and embedded NATS JetStream and carries pre-1.0 stdlib churn, forcing a painful cross-language bridge for most of the system just to avoid consuming `libghostty-vt`'s stable C ABI.

- **Building `cart-gui` ahead of `cart tui` and Milestones 3–4:** Rejected so the project could validate the full deterministic workflow rapidly through a pure-Go dogfooding TUI (`2026-12-18-interactive-pty-workflows-and-tui`) and establish host-agent isolation and skills/MCP provisioning before investing in native desktop UI work.

- **General-purpose agent/terminal multiplexer in v1:** Rejected for v1 scope because supporting arbitrary ad-hoc non-Plan panes alongside Execution Graphs inflates initial complexity and risks drifting toward an open-ended interactive chat multiplexer.

## Deferred

- **Delivery timing and milestone scheduling:** Exact start timing, post-prototype milestone breakdown, and release schedule for `cart-gui`.

- **Feature set beyond the minimal v1 scope:** Full visual pan/zoom node-graph canvas or visual DAG editor, rich in-app Starlark/code editing features, complex split layouts, general-purpose non-Plan terminal multiplexing, and broader UX polish.

- **Repository layout and Rust dependency choices:** Exact workspace directory layout (monorepo subdirectories vs. separate crate root), exact GPUI and `libghostty-vt` wrapper crate selection (upstream `gpui`, `gpui-libghostty`, or direct `libghostty-vt-sys`), and pinned crate and Protobuf codegen versions.

- **PTY session coordination and expanded PTY kinds:** Exact terminal resize (`SIGWINCH`) coordination, multi-client PTY input focus handoff rules, and UI flows for workflow-scoped PTY kinds added beyond the original three (such as interactive analysis and ADR proposal sessions).

- **Packaging and additional platforms:** Native desktop packaging/distribution for Linux and macOS, plus any future Windows desktop client support.

## References

- `docs/superpowers/specs/2026-12-15-tech-stack-design.md` — Go/Rust language split, GPUI + `libghostty-vt` choice, minimalist v1 scope, and rejected alternatives
- `docs/cart/2026-12-17-milestone-roadmap-update.md` — revised milestone roadmap placing `cart-gui` as a deferred post-prototype deliverable
- `docs/superpowers/specs/2026-12-15-daemon-client-architecture-design.md` — daemon/client topology, transport-agnostic control plane, and `cart-gui` thin-client boundary
- `docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md` — decision to deliver pure-Go `cart tui` for dogfooding ahead of `cart-gui`
- `proto/cart/v1/cart.proto` — shared Protobuf/gRPC `CartService` schema consumed by daemon clients
- `AGENTS.md` — standing tech-stack convention and non-negotiable architectural invariants
