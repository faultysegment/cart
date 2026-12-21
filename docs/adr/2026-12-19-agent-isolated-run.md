---
title: Two-Mode Agent Execution and OCI Container Isolated Runs
status: approved
date: 2026-12-19
approved_at: 2026-12-21T17:49:25Z
---

# Two-Mode Agent Execution and OCI Container Isolated Runs

## Context

On a developer's host machine, local coding agents (`agy`, `claude`, and similar vendor CLIs) have ambient access to a broad set of host tools, MCP servers, personal plugins, skills, hooks, dotfiles, credentials, and host filesystem and network resources. Milestones 1 and 2 established detached per-attempt Git worktrees (`2026-12-18-git-snapshot-backend`), environment scrubbing behind a pluggable `Runner` (`2026-12-18-untrusted-executors-and-runners`), and post-exit host-side boundary checks with external Oracles (`2026-12-18-boundary-checks-and-external-oracles`). However, v1 local subprocesses still share the host OS filesystem, host binaries, and ambient host agent configuration.

`2026-12-18-host-agent-isolation` established Milestone 3's high-level requirement to isolate managed agents from the host agent environment while preserving native local CLI authentication (Zero Auth Ownership), leaving concrete isolation surfaces, mechanisms, and runner backends deferred.

Three practical forces shape the concrete design:

- **Strict control over autonomous runs:** For autonomous agentic work, the operator must control exactly what tools, context, and capabilities the agent can and cannot use—receiving explicit context and a task, executing inside a locked-down boundary, and committing only a verified result.
- **Cross-platform parity:** `cart` targets Linux, macOS, and Windows developer workstations. Relying on three divergent native OS sandbox implementations introduces uneven confinement semantics and high platform-maintenance overhead, whereas a single OCI image behaves uniformly across operating systems.
- **Low friction for small and interactive work:** Human-supervised interactive workflows (`analyze`, `plan`, `adr propose`) and small trusted local tasks should remain fast and daemon-free without forcing container overhead on every interaction.

## Decision

`cart` adopts an explicit **two-mode agent execution model** (`isolated` and `unisolated`), backs `isolated` runs with a cross-platform **OCI container sandbox (`podman` / `docker`)** behind `Runner`, runs external Oracles for `isolated` nodes in fresh network-disabled containers, and exposes single-task autonomous agentic runs by synthesizing a single-node `plan.star` inside `cartd`.

### Two Explicit Run Modes (`isolated` and `unisolated`)

- **`isolated` mode (autonomous agentic runs):** Executes agents inside an OCI container sandbox (`podman` or `docker`) with an explicitly controlled image, zero ambient host-agent config/tools, a self-contained workspace, and containerized external Oracle verification. **`isolated` is the default mode for all autonomous execution runs** (multi-node `plan.star` runs and single-node agentic runs).
- **`unisolated` mode (small and interactive tasks):** Executes agents directly on the host via `LocalSubprocessRunner` or local `ptymgr.Manager` with zero container runtime prerequisite. **`unisolated` is the default mode for human-supervised interactive PTY workflows** (`analyze`, `plan`, `adr propose`) and is available as an explicit, visibly declared opt-in for small trusted local execution tasks.
- **Fail-closed enforcement:** Whenever `isolated` mode is requested (by default or explicitly) and a local OCI runtime (`podman` or `docker`) or configured sandbox image is unavailable, `cartd` MUST fail fast before starting execution. `cartd` MUST NEVER silently downgrade an `isolated` run to `unisolated`.
- **Explicit refinement of prior ADRs:**
  - Refines `2026-12-18-host-agent-isolation`: strict host-agent isolation is enforced by `isolated` mode (the default for all autonomous execution), while `unisolated` is an explicit, visibly marked host-execution mode for small or human-supervised interactive tasks rather than duplicating a second host-side config-stripping stack.
  - Refines `2026-12-18-self-contained-pure-go-stack`: `cartd` and `cart` remain self-contained `CGO_ENABLED=0` pure-Go binaries requiring zero external daemons for core daemon operation, `cart tui`, tests, and `unisolated` mode; a local OCI runtime CLI (`podman` or `docker`) is required only when executing in `isolated` mode.

### Cross-Platform OCI Container Sandbox behind `Runner`

- **Pluggable `ContainerRunner`:** `cartd` implements an OCI container backend behind the existing `Runner` interface (`2026-12-18-untrusted-executors-and-runners`) that drives local `podman` or `docker` (supporting rootless execution where available). Core orchestration, the pure reducer, and Snapshot storage remain decoupled from container runtime specifics.
- **Image-defined tool universe:** A single OCI image defines the complete set of OS utilities, compilers, runtimes, and vendor CLIs available to the agent across Linux, macOS, and Windows. Host `$HOME`, host `/usr/bin`, host MCP servers, personal plugins, skills, hooks, dotfiles, and credentials are never mounted. `cart` supports a minimal default sandbox image plus user- and project-configured image overrides so operators explicitly control what tools an agent can and cannot invoke.
- **Hardened container defaults:** Isolated containers run as a non-root user, drop all Linux capabilities (`--cap-drop=ALL`), mount a read-only root filesystem (allowing writes only to `/workspace`, ephemeral `/tmp`, and the scoped harness profile mount), enforce explicit process/PID/resource/timeout limits, and never mount `~/.ssh`, `~/.gitconfig`, or ambient host agent directories.
- **Zero Auth Ownership preserved:** Each external harness receives a dedicated `cart`-owned profile directory/volume mounted into the container, separate from the user's host `$HOME`. `cart login <harness>` launches the unmodified vendor CLI's native login command interactively inside the container once so the vendor CLI manages its own authentication natively inside that isolated profile. `cart` never implements OAuth, parses, copies, extracts, or proxies vendor credentials.
- **Clean Milestone 4 provisioning hook:** Because the container starts with zero ambient skills, rules, or MCP servers, future Milestone 4 (`2026-12-18-skills-and-mcp-provisioning`) can deterministically inject or mount only task-declared skills and MCP configurations into the container's clean harness profile per run.

### Self-Contained Container Workspace and `cartd`-Owned Commits

- **No bare-store `.git` pointer inside containers:** Unlike host detached worktrees whose `.git` file points back to `cartd`'s private bare store on the host, for `isolated` runs `cartd` materializes a **self-contained, history-free workspace** from the node's filtered base Snapshot (with hidden ADRs stripped per `2026-12-18-adr-lifecycle-and-enforcement`, zero user `.git` history, zero remotes, and no reference to `cartd`'s bare store) and mounts only that workspace at `/workspace`.
- **Managed context and task input:** The agent starts from a clean slate inside the container receiving only `cart`'s deterministically assembled context (visible ADR index, focus `inputs`, `allow_write` boundaries, task `goal`, and any bounded retry summary or human hint).
- **`cartd`-owned capture, verification, and commit export:** On container exit, `cartd` captures the resulting `/workspace` directory into its private bare store on the host (ignoring any `.git` tampering), enforces host-side `allow_write`, symlink-escape, hidden-ADR collision, and ADR trust boundary checks (`2026-12-18-boundary-checks-and-external-oracles`), verifies the external Oracle, and commits and exports the accepted Snapshot as a `cart/<run-id>/<node-id>` branch (`2026-12-18-git-snapshot-backend`). Untrusted containers never touch the user's live working tree, real `.git` repository, or upstream remotes.

### Single-Task Agentic Runs Synthesized as Single-Node `plan.star`

- **Single unified execution pipeline:** `cart` supports a first-class single-task isolated agentic run where a user supplies explicit context (`inputs`, optional `adrs`), a task (`goal`), `allow_write` boundaries, an `executor`, and an `oracle` without hand-writing a multi-step plan.
- **`plan.star` remains canonical in `cartd`:** Rather than introducing a separate ad-hoc execution engine, `cartd` synthesizes a canonical single-node `plan.star` for the task, evaluates and freezes it into a standard `GraphIR` (`2026-12-18-starlark-plan-frozen-graph`), and runs it through the exact same pure reducer (`2026-12-18-deterministic-harness-owns-control-flow`), JetStream run log (`2026-12-18-embedded-nats-runlog-and-cache`), OCI container sandbox, host-side boundary checks, containerized Oracle verification, bounded retries, human gates, and non-destructive `cart apply` branch integration.

### Containerized External Oracles (`--network=none` by Default)

- **Fresh clean Oracle container:** After host-side boundary checks pass for an `isolated` node, `cartd` materializes a separate clean checkout of the complete candidate Snapshot (including restored hidden ADRs) and runs the Plan-declared external Oracle in a **fresh, separate OCI container** using the same sandbox image.
- **Network disabled by default:** Oracle containers execute with networking disabled (`--network=none`) by default. Non-hermetic Oracles that genuinely require network access must opt in explicitly.
- **Image-bound hermetic cache keys:** For `hermetic(...)` Oracles executed in `isolated` mode, the resolved OCI image digest is included in the `CART_EFFECT_CACHE` key alongside command, candidate tree SHA, runtime platform, declared `env_vars`, and `toolchain` probes so sandbox image updates deterministically invalidate stale cache entries.

## Consequences

### Positive

- **Consistent cross-platform confinement:** One OCI image provides identical filesystem, process, and tool-universe isolation across Linux, macOS, and Windows without maintaining divergent per-OS sandbox engines.
- **Explicit capability and tool control:** Autonomous agents can only invoke tools baked into the configured image and capabilities explicitly provisioned by `cart`, eliminating ambient host-agent tool, plugin, and MCP leakage.
- **Safer, reproducible verification:** Executing external Oracles in fresh `--network=none` containers of the same image prevents untrusted generated tests or build scripts from running on the host OS and guarantees toolchain parity with the Executor.
- **Zero architectural split-brain:** Synthesizing single-task agentic runs into a single-node `plan.star` preserves frozen `GraphIR` digests, deterministic prefix replay, event logging, ADR enforcement, and `cart apply` workflows across both single-task and multi-node runs.
- **Low-friction interactive workflows:** Keeping `unisolated` mode daemon-free and default for human-supervised interactive sessions preserves fast local ergonomics for `analyze`, `plan`, `adr propose`, and small trusted runs.
- **EULA-safe authentication:** Running unmodified vendor CLIs natively inside containers against `cart`-owned profile volumes preserves Zero Auth Ownership without inspecting or extracting tokens.

### Trade-offs and Constraints

- **External runtime required for `isolated` mode:** Developers using `isolated` mode must have `podman` or `docker` available locally, narrowing the earlier zero-container-daemon constraint to core daemon operation and `unisolated` mode.
- **Image and toolchain management:** Compilers, SDKs, and vendor CLIs used during `isolated` runs must exist inside the configured sandbox image rather than being inherited automatically from the host OS.
- **Container and mount overhead:** Materializing self-contained workspaces and running separate Executor and Oracle containers adds startup and bind-mount overhead (particularly across macOS/Windows VM filesystem bridges), though this remains small relative to LLM inference latency.
- **Linux CLI authentication prerequisite:** Vendor CLIs used in `isolated` mode must support native Linux CLI login inside a container (such as device-code flow or forwarded localhost callback during `cart login`).
- **Explicit host trust in `unisolated` mode:** Because `unisolated` mode runs on the host without container confinement or duplicate host-side config stripping, it is suitable only for human-supervised interactive sessions or small explicitly opted-in trusted tasks.

## Alternatives Considered

- **Native per-OS daemon-free sandboxes (Linux namespaces/Landlock, macOS Seatbelt, Windows AppContainer):** Keeps `isolated` mode free of container runtimes and reuses host binaries, but requires maintaining three platform-specific sandbox drivers with uneven isolation semantics (for example, path-deny policies on macOS vs. mount namespaces on Linux) and weaker control over the exact tool universe. Rejected in favor of cross-platform OCI image parity.
- **Agent-profile and scrubbed-environment isolation only (no OS or container sandbox):** Isolates vendor CLI config directories and strips `PATH` without kernel confinement. Rejected for autonomous runs because coding agents with shell access can still inspect host files outside the worktree and invoke arbitrary host binaries.
- **Mandatory container isolation for all workflows (including interactive PTYs):** Enforces uniform confinement everywhere, including `analyze`, `plan`, and `adr propose`, but adds startup, image, and runtime friction to small or actively human-supervised tasks and makes a container runtime a hard prerequisite for using `cart` at all. Rejected in favor of explicit `isolated` and `unisolated` modes.
- **Standalone ad-hoc execution path bypassing `plan.star` and `GraphIR`:** Implementing single-task isolated runs outside the Starlark/GraphIR pipeline would duplicate state management, bypass frozen graph digests, and fragment replay, boundary checks, and ADR enforcement. Rejected in favor of synthesizing a single-node `plan.star` inside `cartd`.
- **Running external Oracles on the host for `isolated` nodes:** Avoids a second container startup and reuses host build caches, but risks host-vs-container toolchain drift and executes untrusted Executor-generated code and tests directly on the host OS. Rejected in favor of fresh `--network=none` Oracle containers using the same image.
- **Mounting host detached worktrees or allowing direct agent commits to user branches:** Exposing a host detached worktree's `.git` pointer either breaks inside a container or leaks `cartd`'s private bare store, while letting agents commit directly to mounted user branches undermines host-side boundary checks and immutable Snapshot ownership. Rejected in favor of self-contained history-free workspaces captured on the host by `cartd`.
- **Duplicating host-side config stripping inside `unisolated` mode:** Stripping host plugins/MCPs on the host in addition to container isolation would preserve literal host-agent isolation in interactive sessions, but requires maintaining a second per-harness config-isolation mechanism and separate host vs. container logins. Rejected in favor of making `isolated` the fail-closed default for all autonomous runs.

## Deferred

This ADR establishes the two-mode execution architecture, OCI container sandbox model, workspace/commit boundary, single-node `plan.star` synthesis, and containerized Oracle policy. Concrete implementation details are deferred to the Milestone 3 design specification under `docs/cart/`:

- **CLI, TUI, Starlark DSL, and Protobuf schemas:** Exact flags, `plan.star` attributes for run mode and sandbox image selection, single-task agentic run RPC/CLI syntax, and TUI mode indicators.
- **OCI runtime discovery and `Doctor` diagnostics:** Auto-detection precedence between `podman` and `docker`, rootless checks, image readiness verification, and `Doctor` RPC reporting.
- **Default sandbox image definition and publishing:** Base image contents, non-root UID/GID mapping across Linux/macOS/Windows, and user/project custom Dockerfile/image resolution.
- **Interactive container login plumbing:** Exact PTY and optional localhost callback-port forwarding mechanics for `cart login <harness>` inside containers across supported vendor CLIs.
- **Executor egress controls:** Whether future iterations add optional outbound network allowlisting or proxy controls for Executor containers beyond the Oracle's `--network=none` default.

## References

- `docs/adr/2026-12-18-host-agent-isolation.md` — Approved Milestone 3 invariant refined by this ADR's two-mode boundary and concrete OCI container mechanism.
- `docs/adr/2026-12-18-self-contained-pure-go-stack.md` — Pure-Go binary invariant refined to scope OCI runtime requirements strictly to `isolated` mode.
- `docs/adr/2026-12-18-untrusted-executors-and-runners.md` — Pluggable `Runner` interface, `HarnessAdapter` registry, and Zero Auth Ownership boundary.
- `docs/adr/2026-12-18-git-snapshot-backend.md` — Private bare store, immutable Snapshots, per-step exported branches, and `cart apply`.
- `docs/adr/2026-12-18-boundary-checks-and-external-oracles.md` — Host-side boundary checks, separate clean Oracle checkouts, and `hermetic(...)` caching.
- `docs/adr/2026-12-18-starlark-plan-frozen-graph.md` — Pure Starlark `plan.star` compilation into content-hashed frozen `GraphIR`.
- `docs/adr/2026-12-18-deterministic-harness-owns-control-flow.md` — Pure deterministic reducer and harness-owned control flow.
- `docs/adr/2026-12-18-interactive-pty-workflows-and-tui.md` — Workflow-scoped interactive PTYs (`analyze`, `plan`, `adr propose`, `login`, `intervene`).
- `docs/adr/2026-12-18-adr-lifecycle-and-enforcement.md` — ADR visibility filtering and host-side trust boundaries.
- `cartd/internal/runner/runner.go` — `Runner` interface and v1 `LocalSubprocessRunner`.
- `cartd/internal/runner/harness.go` — `HarnessAdapter` registry (`agy`, `claude`, `mock`).
- `cartd/internal/snapshot/store.go` — Snapshot tree capture, worktree provisioning, and branch export.
- `cartd/internal/engine/orchestrator.go` — Node execution, boundary checks, and external Oracle orchestration.
