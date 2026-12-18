---
title: Interactive PTY Workflows and the Dogfooding TUI
status: implemented
date: 2026-12-18
approved_at: 2026-12-18T18:15:55Z
implemented_at: 2026-12-18T18:15:55Z
---

# Interactive PTY Workflows and the Dogfooding TUI

## Context

`cart` separates deterministic graph orchestration, snapshotting, and verification in `cartd` from the untrusted executors that perform node work (`2026-12-18-deterministic-harness-owns-control-flow`). Several human-in-the-loop touchpoints, however, require genuine interactive terminal sessions: interviewing the user to produce a requirements specification, drafting a Starlark Plan with an LLM, proposing a new ADR, authenticating unmodified vendor CLIs, and manually repairing a paused node's isolated worktree.

Running those sessions directly inside a client process would couple their lifetime to a single terminal window or SSH connection and scatter environment scrubbing and prompt construction across clients. At the same time, dogfooding the end-to-end loop—requirements analysis, planning, deterministic evaluation and pre-flight validation, approval, live run monitoring, manual gates and intervention, and branch integration—exclusively through individual CLI invocations creates daily friction while a native desktop GUI remains deferred (`2026-12-18-native-gpu-gui`).

`cart` therefore needed a daemon-owned interactive PTY layer that cannot drift into an unbounded terminal multiplexer or self-steering agent loop, paired with a self-contained terminal UI built inside the existing pure-Go binary (`2026-12-18-self-contained-pure-go-stack`).

## Decision

`cartd` owns all interactive OS PTYs behind a strictly workflow-scoped session manager, and `cart` provides a pure-Go dogfooding TUI (`cart tui`) built with Bubble Tea and Lip Gloss that suspends itself and hands the real terminal directly to PTY sessions and external editors.

### Daemon-Owned Workflow-Scoped PTYs

- **Daemon lifecycle and replay:** `cartd` spawns and supervises OS PTYs via `ptymgr.Manager`, maintaining a bounded raw output replay ring-buffer (256 KB per session) and broadcasting live output over the bidirectional gRPC `AttachPTY` stream while forwarding raw stdin bytes and `SIGWINCH` window resize updates. Sessions survive client detach and reattach (`cart attach`) and terminate cleanly when `cartd` shuts down.

- **Closed five-kind enumeration:** `ptymgr.Manager` and `StartPTY` accept only five explicit workflow kinds and reject arbitrary shell or multiplexer sessions:

  - **`analyze` (`PTY_KIND_ANALYSIS`):** Launches a configured vendor harness (or `$SHELL` fallback) with a deterministic "grill-with-doc" prompt instructing it to interview the user and produce an English Markdown specification under `docs/cart/YYYY-MM-DD-<slug>-spec.md` (using collision-free deterministic path generation when omitted), without implementing code or writing `plan.star`.

  - **`plan` (`PTY_KIND_PLANNING`):** Launches a vendor harness (or `$SHELL` fallback) with a deterministic planner prompt teaching `cart`'s pure Starlark Plan DSL, configured executors, optional approved specification path, and ADR context. Its scrubbed environment is augmented with `CART_SOCKET` and the sibling `cart` binary directory on `PATH` so the planner can self-validate its draft via `cart eval`. Planning never executes the graph; exiting returns control to deterministic `EvalPlan` and explicit human approval (`2026-12-18-starlark-plan-frozen-graph`).

  - **`adr propose` (`PTY_KIND_ADR_PROPOSE`):** Launches a vendor harness (or `$SHELL` fallback) with a deterministic prompt to draft a single English Markdown ADR at `docs/adr/YYYY-MM-DD-<slug>.md` strictly with `status: proposed`, preserving human-only status transitions (`2026-12-18-adr-lifecycle-and-enforcement`).

  - **`login` (`PTY_KIND_VENDOR_LOGIN`):** Runs the unmodified vendor binary's native login or interactive auth command in a scrubbed environment with the harness's configured allowlist, preserving zero vendor-auth ownership (`2026-12-18-untrusted-executors-and-runners`).

  - **`intervene` (`PTY_KIND_PAUSED_NODE_SHELL`):** Provisions an isolated detached worktree for a paused or awaiting-human node—or reopens a preserved worktree when a prior intervention `session_id` is passed to `HumanAction`—and runs `$SHELL` inside it. Completing an intervention still requires passing host-side boundary checks and the node's external Oracle (`2026-12-18-boundary-checks-and-external-oracles`, `2026-12-18-human-gates-and-intervention`).

- **Deterministic ADR context:** Before launching `analyze`, `plan`, or `adr propose` PTYs, `cartd` validates `docs/adr/` and injects all `Implemented` ADRs plus any user-selected `Approved` ADRs into the initial prompt (`2026-12-18-adr-lifecycle-and-enforcement`).

- **Shared raw-TTY attach helper:** Headless CLI subcommands (`analyze`, `plan`, `adr propose`, `login`, `intervene`, `attach`) and `cart tui` share one client helper (`rpc.AttachPTYInteractive`) that enters POSIX raw terminal mode, relays `SIGWINCH` resize frames, uses a wakeup pipe to stop stdin polling cleanly without leaking readers or swallowing subsequent keystrokes, and restores terminal attributes on return.

### Pure-Go Dogfooding TUI (`cart tui`)

- **Thin client over `CartService`:** `cart tui` lives inside the static `CGO_ENABLED=0` `cart` binary and speaks exclusively over the existing gRPC `CartService` (`2026-12-18-daemon-client-grpc-protocol`). `cartd` remains the sole owner of run state: `SubscribeRunEvents` appends to the event inspector and triggers `GetRun`/`ListRuns` refreshes rather than duplicating reducer logic in the TUI.

- **Full-screen terminal handoff (`tea.Exec`):** Instead of embedding a terminal emulator pane inside Bubble Tea, `cart tui` suspends itself via `tea.Exec` (abstracted behind `ExecFactory` for deterministic unit testing) and hands the user's real terminal directly to `rpc.AttachPTYInteractive` for PTY sessions or `$VISUAL`/`$EDITOR` via `tea.ExecProcess` for editing specs, plans, and ADRs.

- **Structured post-session return modals:** Exiting an interactive handoff automatically resumes `cart tui` into the matching deterministic review or gate flow—spec review (with isolated single-file `git commit --only` before planning), plan review (`EvalPlan` + `PreflightPlan` input checks before `ApproveAndStartRun`), intervention completion (with worktree reuse if boundary or Oracle verification fails), or ADR review and lifecycle management.

- **Explicit remote-mode degradation:** When connected over `CART_REMOTE`, daemon-backed operations (monitoring, live event streams, log blobs, submitting local `.star` source bytes, human actions, intervention shells, `doctor`/`ack`/`login`, `clean`, and ADR listing/inspection/transitions) remain available, whereas operations requiring local filesystem or local Git access to the target repository (local `analyze`, `plan`, `adr propose`, `$EDITOR`, local `git show` diffs, and `apply`) are explicitly disabled with a remote-mode status notice.

## Consequences

- **Native agent rendering with zero VT100 corruption:** Handing the real terminal to `AttachPTYInteractive` allows full-screen vendor agent TUIs (`agy`, `claude`) to use truecolor, synchronized updates, and modern keyboard protocols natively without emulation glitches or key-focus traps.

- **Single self-contained binary:** Embedding `cart tui` in pure Go preserves `CGO_ENABLED=0` static builds and reuses the gRPC client, raw-TTY attach helper, and local `snapshot.ApplyBranch` integration (`2026-12-18-git-snapshot-backend`).

- **Guardrails remain intact across interactive flows:** Restricting `ptymgr.Manager` to five explicit workflow kinds keeps `cartd` from becoming a general-purpose multiplexer, and every interactive output still passes through deterministic gates (`EvalPlan`, `PreflightPlan`, boundary checks, external Oracles, or human-only ADR transitions).

- **Full-screen modality trade-off:** Active PTY and `$EDITOR` sessions take over the entire terminal instead of rendering side-by-side with the run list and node graph; embedded side-by-side terminals are left to the deferred native GPU client (`2026-12-18-native-gpu-gui`).

- **Limited remote authoring in `cart tui`:** Avoiding remote filesystem read/write RPCs keeps the protocol minimal, so authoring specs/plans/ADRs or running `apply` against a remote daemon must be performed on the daemon host or via CLI.

## Alternatives Considered

- **Embedded Go VT100 pane inside Bubble Tea (e.g., `vt10x`):** Would keep runs and nodes visible beside an interactive agent session, but Go VT100 emulators routinely glitch on full-screen agent TUIs (truecolor, synchronized output, keyboard protocols) and complicate key-focus escaping. Rejected in favor of full-screen `tea.Exec` terminal handoff.

- **Separate Rust TUI (`ratatui` + `tonic`):** Closer to the eventual Rust desktop client stack, but adds a second build chain, duplicates gRPC client wiring and local Git `apply` helpers, and delays daily dogfooding. Rejected for the dogfooding TUI.

- **General-purpose terminal and agent multiplexer (`tmux`/Herdr-style arbitrary panes):** Providing arbitrary ad-hoc shells and long-lived agent panes unrelated to `cart` touchpoints would inflate daemon scope and encourage drifting back toward open-ended, self-steering agent loops. Rejected in favor of the closed five-kind workflow PTY model.

- **Custom in-TUI Starlark and Markdown text editor:** Would avoid suspending Bubble Tea to tweak a spec, plan, or ADR, but reimplementing editor ergonomics adds unnecessary UI complexity when `$VISUAL`/`$EDITOR` handoff via `tea.ExecProcess` already returns cleanly to automatic re-evaluation and review. Rejected.

## References

- `docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md` — Milestone 2 design spec for `cart tui`, `tea.Exec` PTY handoff, and rejected TUI alternatives.
- `docs/superpowers/specs/2026-12-15-daemon-client-architecture-design.md` — Original daemon-owned, workflow-scoped PTY architecture and multiplexer non-goal.
- `proto/cart/v1/cart.proto` — `PTYKind`, `StartPTY`, `AttachPTY`, and `HumanAction` intervention RPC definitions.
- `cartd/internal/ptymgr/manager.go` — Workflow-scoped OS PTY manager, five allowed kinds, and 256 KB replay ring-buffer.
- `cartd/internal/rpc/server.go` — `StartPTY`, `AttachPTY`, and `HumanAction` handlers, ADR prompt resolution, planning env augmentation, and intervention worktree reuse.
- `cartd/internal/rpc/pty_client.go` — Shared `AttachPTYInteractive` raw-TTY, `SIGWINCH`, and non-leaking stdin poll helper.
- `cartd/internal/plan/planner_prompt.go` — Deterministic prompt builders for `analyze`, `plan`, and `adr propose` PTY sessions.
- `cartd/internal/plan/spec_path.go` — Deterministic, collision-free `docs/cart/YYYY-MM-DD-<slug>-spec.md` path generator.
- `cartd/internal/runner/harness.go` — `HarnessAdapter.LoginCommand` and `PlanCommand` implementations for vendor CLIs and `mock`.
- `cartd/internal/tui/model.go` — Bubble Tea state machine, modals, live event subscription handling, and remote-mode gating.
- `cartd/internal/tui/types.go` — `ExecFactory` and `tea.Exec` / `tea.ExecProcess` full-screen handoff wrappers.
- `cartd/internal/tui/commands.go` — Async gRPC commands, `SubscribeRunEvents` pump, local diff/plan loader, and PTY starters.
- `cartd/internal/tui/spec_git.go` — Local Git status detection and isolated `git commit --only` helper for analyzed specs.
- `cartd/cmd/cart/main.go` — Headless CLI entrypoints (`tui`, `analyze`, `plan`, `adr propose`, `login`, `intervene`, `attach`) sharing `AttachPTYInteractive`.
