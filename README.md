# cart

**C**ART **A**utomates **R**eckless **T**ransformers.

`cart` is a deterministic execution harness that takes the manager role away from language models. Deterministic code owns control flow, write boundaries, context assembly, state transitions, and acceptance criteria—reducing a model or external coding agent to a managed, untrusted step inside an already-approved graph.

Most coding agents run an open-ended, self-steering loop where exploration, planning, editing, and stopping share a single probabilistic stream. `cart` replaces that loop with an explicit, verifiable pipeline built into self-contained pure-Go binaries (`CGO_ENABLED=0`) that require no external databases or message brokers (and zero container runtime for core daemon operation, `cart tui`, or `unisolated` mode; a local OCI CLI such as `podman` or `docker` is required only for `isolated` sandbox runs).

---

## Core Principles

- **Pure Plan → Frozen Execution Graph:** Tasks are written in a restricted pure Starlark subset (`plan(root)`) with no I/O, randomness, `while` loops, or recursion—or synthesized inside `cartd` from single-task `cart run` flags. Evaluating a plan compiles it into a content-hashed, inspectable DAG (`node`, `join`, `merge`, `gate`) that freezes once approved by a human.
- **Two-Mode Execution & OCI Isolation:** Autonomous `node` and `merge` steps (and single-task `cart run` invocations) default **fail-closed** to `mode="isolated"`—executing inside hardened, non-root OCI containers (`podman` or `docker`) with an image-defined tool universe and zero ambient host-agent state, never silently downgrading to the host. Small trusted tasks can explicitly opt into `mode="unisolated"` (visibly tagged `[HOST]`), while human-supervised interactive PTY workflows (`analyze`, `plan`, `adr propose`, `intervene`) remain `unisolated` on the host.
- **Immutable Snapshots & Clean Context:** State flows between nodes as immutable Git tree snapshots rather than mutating a shared workspace in place. Each node starts from a clean slate with explicit focus inputs and a strict `allow_write` boundary (`isolated` nodes mount a self-contained, history-free, `.git`-free `/workspace` directory; `unisolated` nodes use detached per-attempt worktrees).
- **Default Distrust & External Oracles:** On executor exit, the harness verifies `allow_write`, `.git`, symlink, and ADR boundaries on the host, then runs the plan's external oracle against a separate clean checkout (in a fresh `--network=none` container of the same pinned image digest for `isolated` nodes, with explicit `cmd("...", network=True)` opt-in). Only a passing oracle accepts the snapshot and advances the graph.
- **Replayable Run Log & Opt-In Caching:** Every state transition is recorded in an append-only run log. Repeatable checks opt into content-addressed caching via `hermetic(...)` (plain `cmd(...)` oracles are non-hermetic by default, and `hermetic(...)` rejects `network=True`). In `isolated` mode, both `hermetic(...)` cache keys and prefix replay bind the pinned OCI image digest so image rebuilds deterministically invalidate stale results.
- **Human Checkpoints & Non-Mutating Recovery:** When a run hits a planned `gate`, exhausts bounded retries, or receives a `CART_BLOCKED:` signal, execution pauses cleanly for human action—approving a gate, retrying with a hint, finishing by hand in a scoped shell (still gated by `allow_write` and the node's oracle), or rejecting to edit `plan.star` and re-run with prefix replay.

---

## Quickstart

**Milestone 1** (`cartd` daemon + headless `cart` CLI), **Milestone 2** (the interactive `cart tui`), and **Milestone 3** (two-mode execution, OCI container isolation, unified single-task `cart run`, isolated `cart login`, and sandbox diagnostics) are implemented on Linux.

### Prerequisites

- Go toolchain (see [`cartd/go.mod`](cartd/go.mod))
- `git` (both SHA-1 and SHA-256 repositories are supported)
- `podman` (recommended, rootless) or `docker` for default `isolated` autonomous runs (not required for core daemon operation, `cart tui`, interactive PTYs, or explicit `mode="unisolated"` runs)
- Any unmodified local vendor CLI you plan to use as an executor (the prototype registry includes `agy`, `claude`, and a built-in deterministic `mock` harness for local testing)

### 1. Build Static Binaries

Build `cartd` and `cart` as static pure-Go binaries:

```bash
cd cartd
CGO_ENABLED=0 go build -o ../bin/cartd ./cmd/cartd
CGO_ENABLED=0 go build -o ../bin/cart ./cmd/cart
```

When connecting locally, `cart` automatically starts `cartd` if the Unix socket is not already listening (looking next to the `cart` binary, in `CART_DAEMON_BIN`, or in `PATH`). To run `cartd` explicitly in the foreground:

```bash
./bin/cartd --socket /tmp/cartd.sock --state-dir /tmp/cart-state
```

### 2. Two-Mode Execution & Sandbox Image Setup (`isolated` Mode)

`cart` enforces two explicit execution modes:

- **`isolated` (fail-closed default for autonomous runs):** Runs `node(...)`, `merge(...)`, and single-task `cart run` executors and external oracles inside hardened non-root OCI containers (`--read-only`, `--cap-drop=ALL`, `--security-opt=no-new-privileges`, resource/PID limits, pinned image digest, and `--network=none` for oracles). If the OCI runtime or configured image is unavailable, `cartd` fails fast during preflight/start and never downgrades to the host.
- **`unisolated` (explicit host opt-in & interactive PTYs):** Runs directly on the host with zero container prerequisite. Human-supervised interactive PTY workflows (`cart analyze`, `cart plan`, `cart adr propose`, `cart intervene`) remain `unisolated`; autonomous steps opt in explicitly via `mode="unisolated"` in `plan.star` (or `--mode unisolated` on single-task `cart run`).

Build the default local sandbox image (`cart-sandbox:local`) from [`sandbox/Containerfile`](sandbox/Containerfile) using Podman (recommended) or Docker:

```bash
# Podman (recommended, rootless)
podman build -t cart-sandbox:local -f sandbox/Containerfile sandbox/

# Docker
docker build -t cart-sandbox:local -f sandbox/Containerfile sandbox/
```

See [`sandbox/README.md`](sandbox/README.md) for optional Go/Node build arguments and examples of layering vendor CLIs (`FROM cart-sandbox:local`) into a custom non-root image.

Configure OCI runtime, images, and container limits in `~/.config/cart/config.json`:

```json
{
  "sandbox": {
    "runtime": "auto",
    "default_image": "cart-sandbox:local",
    "repo_images": {
      "/path/to/repo": "cart-sandbox-custom:local"
    },
    "pull_policy": "never",
    "memory_limit": "4g",
    "cpu_limit": "2",
    "pids_limit": 512,
    "tmpfs_size": "512m",
    "selinux_relabel": "auto",
    "exec_timeout_sec": 900,
    "oracle_timeout_sec": 300
  },
  "harnesses": {
    "claude": {
      "name": "claude",
      "binary": "claude",
      "container_binary": "claude",
      "max_concurrency": 2,
      "risk_acked": false
    }
  }
}
```

- `sandbox.runtime`: `"auto"` (prefers `podman`, falls back to `docker`), `"podman"`, or `"docker"`.
- Image precedence for `isolated` nodes: per-node `image="..."` (or `--image <ref>`) > `sandbox.repo_images["<abs_repo_dir>"]` > `sandbox.default_image` > `"cart-sandbox:local"`. `cartd` resolves each image to its immutable `sha256:...` digest at run start and pins it across retries and oracles.
- `sandbox.pull_policy`: `"never"` (default — fail closed if not built/present locally) or `"missing"` (pull if absent locally).

### 3. Fast Path: Interactive TUI (`cart tui`)

Launch the dogfooding TUI to drive the entire workflow from one terminal screen:

```bash
./bin/cart tui [--repo <dir>] [--plan <path>] [--spec <path>]
```

- `--repo <dir>`: Target Git repository directory (defaults to the current working directory).
- `--plan <path>`: Default plan file path for Plan and Run modals (defaults to `plan.star`).
- `--spec <path>`: Optional explicit default specification file path for Analyze actions (defaults to auto-generated unique paths under `docs/cart/YYYY-MM-DD-<slug>-spec.md`).

For interactive tasks—interactive requirements analysis, ADR proposals, LLM planning, vendor CLI login, and paused-node shell intervention—`cart tui` temporarily suspends itself and hands your real terminal directly to the PTY session, then resumes automatically when the session exits. The header bar shows the OCI sandbox status badge (`oci:...`), and node rows display `[ISO]` or `[HOST]` mode badges.

| Workflow | Keys | Action |
| --- | --- | --- |
| **Interactive analysis** | `s` | Launch a full-screen "grill-with-doc" analysis session (`agy`, `claude`, `mock`, or `$SHELL`), optionally selecting related `approved` ADRs, producing a unique Markdown spec under `docs/cart/` (or `--spec`), then review/edit the spec and proceed directly to planning (`p`). |
| **Interactive planning** | `p` | Launch a full-screen planning session (`agy`, `claude`, `mock`, or `$SHELL`) seeded with `cart`'s Plan DSL prompt, an optional approved spec (automatically carrying forward the active session's spec), and optional related `approved` ADRs, then evaluate `plan.star` on exit. |
| **ADRs (`A:ADRs`)** | `A` | Open the ADR manager modal to browse `docs/adr/` decisions by status (`proposed`, `approved`, `implemented`), view or edit (`Enter`/`e`), create a new `proposed` ADR interactively (`n: new ADR`), approve (`a`) or mark implemented (`i`, with `c` to toggle `--commit`), and refresh (`r`). |
| **Evaluate, edit & run** | `n` | Run `plan.star` or switch to the Single-Task Quick Run form; inspect the compiled graph digest, node modes/images, and sandbox/input preflight checks, edit `plan.star` in `$VISUAL`/`$EDITOR` (`e`), toggle `--include-dirty` (`d`) or `--revalidate` (`v`), and approve/start (`Enter`). |
| **Monitor & inspect** | `1`, `2`, `3` | Follow live run and node status updates (`[ISO]`/`[HOST]` badges and pinned image digests); switch inspector tabs between Events (`1`), executor/oracle Log blobs (`2`), and branch Diffs or `plan.star` (`3`). |
| **Gates & recovery** | `a`, `t`, `i`, `x` | Approve an awaiting gate (`a`), retry a paused node with a hint (`t`), open a paused-node shell (`i`) and verify or reopen the preserved worktree on failure, or reject a run to replan (`x`). |
| **Sandbox & harnesses** | `d` | Open the Doctor modal to inspect OCI sandbox runtime/image readiness and per-harness host vs. isolated readiness + profile state, acknowledge legal/ToS risk (`k`), or run native login inside the sandbox (`l`) or on the host (`L`). |
| **Apply & clean up** | `m`, `c` | Safely integrate a completed run's final branch (`m`, with `Ctrl+F` to toggle `--ff-only`), or remove exported `cart/<run-id>/*` branches (`c`). |

> **Remote mode (`CART_REMOTE`):** Monitoring, log blobs, running local `.star` files or single-task runs, human actions, cleanup, `A:ADRs` browsing and status transitions (`Enter`, `a`, `i`, `r`), and harness `doctor`/`ack`/`login` all work over gRPC. Local-filesystem actions (`s`, `p`, `e`, local diff, `m`, and ADR `n: new ADR`/`e: Edit`) are cleanly disabled with a notice.

### 4. Headless CLI Workflow

You can also run every step directly from the CLI.

#### Check sandbox, harnesses, and authenticate

Inspect OCI sandbox status (runtime, rootless state, default image readiness/digest/platform) alongside per-harness host and isolated readiness, isolated profile status (`initialized`/`empty`), risk acknowledgment, and concurrency limits:

```bash
./bin/cart doctor
```

Before executing nodes with a harness, explicitly acknowledge legal/ToS responsibility and authenticate the unmodified vendor CLI natively:

```bash
./bin/cart ack <harness>
./bin/cart login <harness>               # Default (--isolated): authenticates inside the sandbox container into <state_dir>/profiles/<harness>/
./bin/cart login --unisolated <harness>  # Optional: authenticates directly on the host (for analyze/plan/adr propose and mode="unisolated")
```

Isolated `cart login` mounts only `<state_dir>/profiles/<harness>/` as `/home/cart` (never host `$HOME` or repository files), preserving Zero Auth Ownership. Optional `--image <ref>` and repeatable `--port <port>` flags override the login image or forward explicit localhost OAuth callback ports.

#### Manage Architecture Decision Records (optional)

`cart` enforces a 3-status lifecycle for Architecture Decision Records stored under `docs/adr/YYYY-MM-DD-<slug>.md` with human-only status transitions (`proposed` → `approved` → `implemented`):

- **`proposed`:** Drafted by an agent or human; hidden from executor worktrees and blocked from task selection until a human approves it.
- **`approved`:** Explicitly approved by a human, not yet implemented; accessible to a task only when explicitly selected via `--adr <id>` or `adrs=[...]`.
- **`implemented`:** Implemented in the codebase and confirmed by a human; automatically included in every task.

```bash
./bin/cart adr list [--status <proposed|approved|implemented>] [--json] [--repo <dir>]
./bin/cart adr show [--repo <dir>] <id>
./bin/cart adr propose [--harness <name>] [--adr <id>...] [--adr-path <path>] [--repo <dir>] [topic...]
./bin/cart adr approve [--commit] [--repo <dir>] <id>
./bin/cart adr implement [--commit] [--repo <dir>] <id>
./bin/cart adr validate [--repo <dir>]
```

`approve` and `implement` update the ADR file in the working tree by default; pass `--commit` to commit only that single ADR file. `cart adr validate` exits `0` when `docs/adr/` is valid and `1` otherwise, so it can be used directly as a `plan.star` oracle.

#### Analyze requirements and draft a plan interactively (optional)

Launch an interactive requirements analysis session (saving a unique Markdown spec under `docs/cart/` by default) and then draft a spec-aware Starlark plan. Pass repeatable `--adr <id>` flags (canonical ID or `docs/adr/<id>.md`) to include related `approved` ADRs (`implemented` ADRs are auto-included; `proposed` ADRs are rejected):

```bash
./bin/cart analyze [--harness <name>] [--spec <path>] [--adr <id>...] [--repo <dir>] [goal...]
./bin/cart plan [--harness <name>] [--plan <path>] [--spec <path>] [--adr <id>...] [--repo <dir>] [goal...]
```

For example:

```bash
./bin/cart analyze --harness claude --spec docs/cart/2026-12-17-feature-spec.md --adr 2026-12-17-use-embedded-nats "Design the new CLI flag"
./bin/cart plan --harness claude --spec docs/cart/2026-12-17-feature-spec.md --adr 2026-12-17-use-embedded-nats --plan plan.star "Implement the approved spec"
```

#### Write and evaluate a Starlark plan

A plan defines a pure `plan(root)` function that returns the target snapshot. Both `node(...)` and `merge(...)` default to `mode = "isolated"` (or accept explicit `mode = "unisolated"` for host execution), accept an optional `image = "..."` when isolated, and accept an optional `adrs = [...]` list of related `approved` ADR IDs or `docs/adr/<id>.md` paths (see [Starlark Plan DSL](#starlark-plan-dsl)). Save this example as `plan.star`:

```python
def plan(root):
    step = node(
        id = "update-docs",
        base = root,
        goal = "Update documentation for the new CLI flag",
        inputs = ["README.md", "cartd/cmd/cart/main.go"],
        allow_write = ["README.md"],
        # adrs = ["2026-12-17-use-embedded-nats"],  # optional related approved ADRs
        # mode = "isolated",                        # default; or "unisolated" for explicit host opt-in
        # image = "cart-sandbox-custom:local",      # optional OCI image override (isolated mode only)
        executor = "agy",
        oracle = hermetic(
            cmd("test -s README.md"),
            env_vars = [],
            toolchain = [],
        ),
        retries = 1,
    )

    return gate(
        id = "review-docs",
        base = step,
        prompt = "Review the README changes before finalizing",
        inspect = ["README.md"],
    )
```

Evaluate and preview the compiled execution graph (including each node's `mode=` and any `[HOST]` opt-ins) without running any executors:

```bash
./bin/cart eval plan.star
```

#### Approve, run, and inspect (unified `cart run`)

`cart run` supports two mutually exclusive forms—either an authored `<plan.star>` file OR single-task flags (which `cartd` synthesizes into a canonical single-node `plan.star` and runs through the exact same frozen-graph, snapshot, boundary, oracle, and `cart apply` pipeline):

```bash
# Form 1: Freeze and execute a Starlark plan (CLI flags never override plan-declared mode/image)
./bin/cart run --approve plan.star

# Form 2: Single-task autonomous run (defaults to --mode isolated; exports cart/<run-id>/task)
./bin/cart run \
  --goal "Update documentation for the new CLI flag" \
  --executor claude \
  --oracle "test -s README.md" \
  --input "README.md" \
  --allow-write "README.md" \
  --mode isolated \
  --approve
```

Shared `cart run` flags:

- `--approve`: Freeze the evaluated or synthesized graph and start execution (omitting `--approve` runs preview + preflight checks only).
- `--repo <dir>`: Target Git repository directory (defaults to the current directory).
- `--include-dirty`: Include uncommitted working-tree edits in the `root` snapshot (defaults to `HEAD`).
- `--revalidate`: Bypass prefix replay and the hermetic oracle cache.

Single-task `cart run` flags (mutually exclusive with `<plan.star>`):

- `--goal <text>` (required): Task objective for the synthesized `task` node.
- `--executor <harness>` (required): Executor harness name (`agy`, `claude`, `mock`, or custom).
- `--oracle <cmd>` (required, repeatable): External verification command(s); multiple flags synthesize `all_of(cmd(...), ...)`.
- `--allow-write <glob>` (repeatable): Allowed repository-relative write boundaries (defaults to read-only `[]` if omitted).
- `--input <glob>` (repeatable), `--adr <id>` (repeatable), `--retries <n>`: Optional focus inputs, related `approved` ADRs, and retry budget.
- `--mode <isolated|unisolated>`: Execution mode (defaults to `isolated`).
- `--image <ref>`, `--oracle-network`: Optional OCI image override and explicit Oracle network opt-in (valid only when `--mode isolated`).

Inspect runs, node states, exported `cart/<run-id>/<node-id>` branches, event streams, and stored log blobs:

```bash
./bin/cart status
./bin/cart status <run-id>

./bin/cart logs <run-id>
./bin/cart logs --follow <run-id>
./bin/cart logs --jsonl <run-id>   # Machine-readable JSONL output
./bin/cart blob <sha256>           # Read content-addressed executor/oracle output blobs
```

#### Handle gates, recovery, integration, and cleanup

When a run reaches a `gate(...)` node, inspect its exported branch and approve it:

```bash
./bin/cart approve <run-id> <gate-id>
```

When a node pauses after failing or signaling `CART_BLOCKED:`, recover without mutating prior snapshots:

```bash
./bin/cart retry --hint "Focus on the failing edge case" <run-id> <node-id>
./bin/cart intervene <run-id> <node-id>   # Open a scoped PTY shell in the node worktree
./bin/cart complete <session-id>          # Re-run allow_write and oracle checks after manual edits
./bin/cart reject <run-id> [node-id]      # Stop the run so you can revise plan.star and re-run
./bin/cart attach <session-id>            # Re-attach to an active PTY session
```

Integrate a completed run's final exported branch into a local Git branch:

```bash
# Default: creates a new branch without touching your checked-out branch or working tree
./bin/cart apply [--repo <dir>] <run-id> <new-branch>

# Explicit opt-in: fast-forwards an existing branch (never performs non-fast-forward merges)
./bin/cart apply --ff-only [--repo <dir>] <run-id> <existing-branch>
```

Clean up a run's exported `cart/<run-id>/*` branches once you are done:

```bash
./bin/cart clean [--repo <dir>] <run-id>
```

---

## Architecture

`cart` separates long-lived execution state (`cartd`) from thin, transport-agnostic clients (`cart` CLI, `cart tui`, and a deferred native GUI) over a single Protobuf/gRPC protocol.

Architecture decisions (current state and planned changes) live in `docs/adr/` and can be listed with `cart adr list`.

```text
+-------------------------------------------------------------------+
|                   cartd (pure Go, CGO_ENABLED=0)                  |
|  - Embedded Starlark evaluator, single-task synthesizer & prompts |
|  - Pure DAG state reducer & embedded NATS JetStream (in-process)  |
|  - Private bare Git store, materialized workspaces & worktrees    |
|  - Pluggable runners (OCI container & local host) + host checks   |
|  - Workflow-scoped OS PTY manager with replay buffer              |
+---------------------------------^---------------------------------+
                                  | Protobuf / gRPC (cart.v1.CartService)
                                  | Local Unix socket (0600, default)
                                  | OR opt-in remote TCP + TLS + bearer token
              +-------------------+-------------------+
              v                                       v
   cart CLI & Dogfooding TUI (Go)          Deferred GUI (Rust)
   - Headless CLI subcommands              cart-gui (GPUI + libghostty-vt)
   - Interactive TUI (`cart tui` with      [deferred post-prototype]
     Bubble Tea / Bubbles / Lip Gloss)
     and full-screen PTY handoff
```

### Key Subsystems

- **Daemon & Plan Compiler (`cartd`):** Runs in the background so executions survive client disconnects. Evaluates `.star` plans in an embedded Starlark runtime (`go.starlark.net`) and deterministically synthesizes single-task `cart run` flags into canonical single-node plans, enforcing step/node limits, unique IDs, complete node contracts, execution mode/image rules, reachability, and static write-scope disjointness across `join` branches.
- **Embedded Event Store & Blobs:** Runs NATS JetStream strictly in-process (no external port) with file-backed persistence for the append-only run log, concurrency-bounded work queues, image-digest-bound hermetic oracle cache, and prefix-replay index. Large logs, diffs, and oracle outputs are stored on disk as content-addressed `blobs/<sha256>` files, readable via `cart blob <sha256>`.
- **Two-Layer Git Snapshots & Self-Contained Container Workspaces:** Detects whether the target repository uses SHA-1 or SHA-256 objects and maintains a private internal bare Git store (`core.hooksPath=/dev/null`, no `origin` remotes). `isolated` nodes materialize a self-contained, history-free, `.git`-free `/workspace` directory via `git archive` (capturing back on the host and neutralizing any planted `.git` tampering before host-side boundary checks); `unisolated` nodes run in detached `git worktree` checkouts. Accepted steps export as local branches (`cart/<run-id>/<node-id>`) without modifying your active branch or working tree; failed attempts are discarded.
- **Two-Mode Runners, Containerized Oracles & Zero Auth Ownership:** `ContainerRunner` drives local `podman` or `docker` via `os/exec` with hardened non-root defaults (`--read-only`, `--cap-drop=ALL`, `--security-opt=no-new-privileges`, resource/PID limits, pinned immutable image digests), running external oracles in fresh `--network=none` containers without harness profile mounts. `LocalSubprocessRunner` handles explicit `mode="unisolated"` host steps (refusing any `isolated` spec). Each harness receives a dedicated `<state_dir>/profiles/<harness>/` profile mounted as `/home/cart` inside isolated containers—never mounting host `$HOME`—and authenticates natively via `cart login` with Zero Auth Ownership.
- **Workflow-Scoped PTYs & Shared Protocol:** Manages PTY sessions strictly for interactive requirements analysis (`PTY_KIND_ANALYSIS`), ADR proposals (`PTY_KIND_ADR_PROPOSE`), interactive planning, native vendor login (containerized `--isolated` by default, or `--unisolated` on the host), and paused-node intervention shells. If verification fails after a manual intervention, reopening the shell reuses the preserved intervention worktree instead of discarding your edits. All clients share [`proto/cart/v1/cart.proto`](proto/cart/v1/cart.proto) as the single Protobuf/gRPC contract.

---

## Status & Roadmap

| Milestone | Status | Scope |
| --- | --- | --- |
| **Milestone 1** | Implemented | Pure-Go `cartd`, root `proto/` gRPC contract, Starlark Plan DSL, Git worktree snapshots (SHA-1 & SHA-256), embedded NATS JetStream run log / work queues / hermetic cache, and headless `cart` CLI with `agy`, `claude`, and `mock` adapters. |
| **Milestone 2** | Implemented | Pure-Go dogfooding TUI (`cart tui` with Bubble Tea / Bubbles / Lip Gloss), interactive requirements analysis (`cart analyze` / `s:Spec` generating unique specs under `docs/cart/`), spec-aware interactive planning (`cart plan` / `p`) with planning PTY prompt injection, preserved intervention worktree reuse, `cart blob`, and safe local branch integration via `cart apply`. |
| **Milestone 3** | Implemented | Two-mode execution (`isolated` fail-closed OCI container default via `podman`/`docker` vs. explicit `mode="unisolated"` host opt-in), default `sandbox/Containerfile`, self-contained `.git`-free container workspaces, fresh `--network=none` containerized oracles with image-bound hermetic caching, unified single-task `cart run`, isolated per-harness profiles & `cart login [--isolated\|--unisolated]`, and sandbox diagnostics in `cart doctor` and `cart tui`. |
| **Milestone 4** | Planned | Skills and MCP provisioning and management for isolated agents. |
| **Post-Prototype** | Deferred | Minimalist native Rust GPU GUI (`cart-gui` with GPUI + `libghostty-vt` for Linux Vulkan / macOS Metal). Not yet scaffolded. |

---

## Repository Layout

```text
.
├── AGENTS.md                        # Project invariants, core vocabulary, and working conventions
├── LICENSE                          # Repository license
├── proto/                           # Single source-of-truth Protobuf/gRPC schema & Buf config
│   ├── buf.yaml
│   ├── buf.gen.yaml
│   └── cart/v1/cart.proto           # Transport-agnostic gRPC service and message definitions
├── sandbox/                         # Default OCI sandbox image (`cart-sandbox:local`) & customization docs
│   ├── Containerfile
│   └── README.md
├── cartd/                           # Pure-Go daemon, CLI, and dogfooding TUI module (CGO_ENABLED=0)
│   ├── go.mod
│   ├── cmd/
│   │   ├── cart/main.go             # Headless CLI client & `cart tui` entrypoint
│   │   └── cartd/main.go            # Background daemon entrypoint
│   ├── gen/proto/go/                # Generated Go Protobuf/gRPC stubs
│   ├── internal/
│   │   ├── adr/                     # Pure-Go ADR parser, validator, access resolver, and transitions
│   │   ├── config/                  # Daemon/CLI configuration, sandbox settings & per-harness settings
│   │   ├── engine/                  # Pure run-state reducer, preflight checks, and DAG orchestrator
│   │   ├── plan/                    # Starlark evaluator, single-task synthesizer, graph IR, planner prompts
│   │   ├── ptymgr/                  # Workflow-scoped PTY manager & raw replay ring buffer
│   │   ├── rpc/                     # gRPC server, Unix/TLS dialers, bearer-token auth, PTY client
│   │   ├── runner/                  # OCI container & host subprocess runners, vendor adapters, oracle runner
│   │   ├── snapshot/                # Private bare Git store, materialized workspaces, worktrees, boundary checks
│   │   ├── store/                   # Embedded NATS JetStream persistence & content-addressed blobs
│   │   └── tui/                     # Bubble Tea / Bubbles / Lip Gloss dogfooding TUI
│   └── e2e_test.go                  # End-to-end daemon/orchestrator tests
├── docs/adr/                        # Architecture Decision Records (`cart adr list`)
└── docs/cart/                       # Feature specifications, historical design specs, and roadmap updates
```

---

## Reference

### Starlark Plan DSL

Every `plan.star` file defines `def plan(root):` in a restricted pure Starlark subset (no `while`, recursion, I/O, or randomness) and returns the target snapshot using these builtins:

- `node(id, base, goal, inputs=[...], allow_write=[...], adrs=[...], executor=..., oracle=..., retries=0, mode="isolated", image="")` — Run an untrusted executor in an `isolated` OCI container (default) or explicit `unisolated` host worktree derived from `base`, verify `allow_write`, symlink, and ADR trust boundaries, and validate with `oracle`. `image` overrides the OCI image reference (valid only when `mode="isolated"`).
- `join(snapA, snapB, ..., id=...)` — Deterministically combine parallel branches whose cumulative `allow_write` globs since their lowest common ancestor are statically disjoint.
- `merge(id, base, candidates=[snapA, snapB], goal, inputs=[...], allow_write=[...], adrs=[...], executor=..., oracle=..., retries=0, mode="isolated", image="")` — Reconcile overlapping parallel candidate snapshots through an executor and oracle.
- `gate(id, base, prompt, inspect=[...])` — Pause execution for explicit human review and approval.
- Oracles: `cmd("...", network=False)` (non-hermetic by default; `network=True` opts an `isolated` oracle container into outbound networking), `hermetic(oracle, env_vars=[...], toolchain=[...])` (opt-in content-addressed cache; rejects `network=True`, binds pinned image digest and runs `toolchain` probes inside the container in `isolated` mode), and `all_of(o1, o2, ...)`.

**ADR scoping (`adrs=[...]` on `node(...)` and `merge(...)`):**
- Accepts an optional list of canonical ADR IDs or `docs/adr/<id>.md` paths (canonicalized, deduplicated, and sorted into the graph digest and prefix-replay key).
- `implemented` ADRs are automatically included in every node's worktree and managed prompt (explicitly selecting one is accepted idempotently).
- `approved` ADRs are hidden from executor worktrees unless explicitly listed in `adrs=[...]`.
- `proposed` ADRs are always hidden from executor worktrees and blocked (fail-fast) if referenced in `adrs=[...]` until approved by a human (`cart adr approve`).

### CLI Subcommands

| Command | Description |
| --- | --- |
| `cart tui [--repo <dir>] [--plan <path>] [--spec <path>]` | Launch the interactive dogfooding TUI. |
| `cart adr list [--status <proposed\|approved\|implemented>] [--json] [--repo <dir>]` | List ADRs in `docs/adr/`, optionally filtered by status or formatted as JSON. |
| `cart adr show [--repo <dir>] <id>` | Print an ADR's full Markdown content to stdout. |
| `cart adr propose [--harness <name>] [--adr <id>...] [--adr-path <path>] [--repo <dir>] [topic...]` | Launch an interactive PTY session to draft a new `proposed` ADR under `docs/adr/`. |
| `cart adr approve [--commit] [--repo <dir>] <id>` | Human-only transition of an ADR from `proposed` to `approved` (pass `--commit` to commit only that ADR file). |
| `cart adr implement [--commit] [--repo <dir>] <id>` | Human-only transition of an ADR from `approved` to `implemented` (pass `--commit` to commit only that ADR file). |
| `cart adr validate [--repo <dir>]` | Validate all files under `docs/adr/` (exits `0` if valid, `1` if invalid; usable as a `plan.star` oracle). |
| `cart analyze [--harness <name>] [--spec <path>] [--adr <id>...] [--repo <dir>] [goal...]` | Launch an interactive requirements/design analysis session saving a Markdown specification (auto-generated under `docs/cart/` by default), optionally attaching related `approved` ADRs. |
| `cart plan [--harness <name>] [--plan <path>] [--spec <path>] [--adr <id>...] [--repo <dir>] [goal...]` | Launch an interactive LLM planning session to draft `plan.star`, optionally grounded in an approved `--spec` and related `approved` ADRs. |
| `cart eval <plan.star>` | Evaluate a Starlark plan and print the compiled graph preview. |
| `cart run [--approve] [--revalidate] [--include-dirty] [--repo <dir>] <plan.star>` | Evaluate a Starlark plan, run input/sandbox preflight checks, and with `--approve`, freeze and execute it. |
| `cart run --goal <text> --executor <harness> --oracle <cmd>... [--oracle-network] [--input <glob>...] [--allow-write <glob>...] [--adr <id>...] [--retries <n>] [--mode <isolated\|unisolated>] [--image <ref>] [--approve] [--revalidate] [--include-dirty] [--repo <dir>]` | Synthesize a canonical single-node `plan.star` inside `cartd` (mutually exclusive with `<plan.star>`), preview/preflight it, and with `--approve`, freeze and execute it. |
| `cart status [run-id]` | List runs, or show node states, execution modes, and exported branches for a specific run. |
| `cart logs [--jsonl] [--follow] <run-id>` | Print or live-stream a run's append-only event log. |
| `cart blob <sha256>` | Print a content-addressed executor or oracle output blob. |
| `cart doctor` | Show OCI sandbox status (runtime, rootless, default image readiness/digest/platform) and per-harness host/isolated readiness, profile status, risk ack, and concurrency limits. |
| `cart ack <harness>` | Acknowledge legal/ToS risk responsibility for a harness. |
| `cart login [--isolated\|--unisolated] [--image <ref>] [--port <port>...] <harness>` | Run an unmodified vendor CLI's native login flow in a PTY (`--isolated` container profile by default; `--unisolated` for host login). |
| `cart approve <run-id> <gate-id>` | Approve a paused `gate` node and advance the run. |
| `cart retry [--hint <text>] <run-id> <node-id>` | Retry a paused node, optionally appending a human hint. |
| `cart intervene <run-id> <node-id>` | Open a scoped PTY shell inside a paused node's worktree. |
| `cart complete <session-id>` | Re-run boundary and oracle checks after a manual intervention. |
| `cart reject <run-id> [node-id]` | Stop a run so you can edit `plan.star` and re-run with prefix replay. |
| `cart attach <session-id>` | Re-attach to an active PTY session. |
| `cart apply [--ff-only] [--repo <dir>] <run-id> <branch>` | Apply a completed run's final branch locally (new branch by default; `--ff-only` for existing branches). |
| `cart clean [--repo <dir>] <run-id>` | Delete a run's exported `cart/<run-id>/*` branches. |

### Optional: Remote Daemon Connection (TLS + Bearer Token)

To expose `cartd` over a network (for example, Tailscale, WireGuard, or LAN), enable TLS and a static bearer token explicitly:

```bash
# On the remote host:
./bin/cartd \
  --remote-listen 127.0.0.1:7443 \
  --tls-cert /path/to/server.crt \
  --tls-key /path/to/server.key \
  --bearer-token "$CART_TOKEN"

# On the client:
CART_REMOTE=127.0.0.1:7443 \
CART_TLS_CA=/path/to/ca.crt \
CART_BEARER_TOKEN="$CART_TOKEN" \
  ./bin/cart status
```
