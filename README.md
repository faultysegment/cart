# cart

**C**ART **A**utomates **R**eckless **T**ransformers.

`cart` is a deterministic execution harness that takes the manager role away from language models. Deterministic code owns control flow, allowed write boundaries, context assembly, state transitions, and acceptance criteria; a model or external coding agent is reduced to a managed, untrusted step inside an already-approved graph.

Rather than running an open-ended, self-steering agent loop where exploration, planning, editing, and stopping share a single probabilistic stream, `cart` enforces a strict workflow:

1. **Pure Plan → Frozen Execution Graph:** Tasks are expressed in a tightly restricted pure functional Starlark subset (`plan(root)`) with no I/O, randomness, `while` loops, or recursion. Evaluating a Plan compiles it into a content-hashed, inspectable DAG (`node`, `join`, `merge`, `gate`) that is frozen upon human approval.
2. **Immutable Snapshots & Clean Context:** State flows between Nodes as immutable Git tree Snapshots rather than mutating a shared workspace in place. Each Node starts from a clean slate with explicit focus inputs and an explicit `allow_write` boundary.
3. **Default Distrust & External Oracles:** Untrusted Executors run as one-shot local subprocesses inside isolated per-attempt workspaces. On exit, the harness verifies `allow_write` boundaries and symlink-escape rules on the host, then runs the Plan-declared external Oracle in a separate clean checkout. Only a passing Oracle accepts the Snapshot and advances the graph.
4. **Replayable Run Log & Opt-In Effect Caching:** Execution is recorded in an append-only event log. Repeatable checks opt into content-addressed caching via `hermetic(...)` (bare `cmd(...)` Oracles are non-hermetic by default). Revising a Plan replays unchanged upstream Nodes from the Run Log instead of spending redundant model calls.
5. **Human Checkpoints & Non-Mutating Recovery:** When a Node hits a planned `gate`, exhausts bounded retries, or signals `CART_BLOCKED:`, the run pauses cleanly for human action—approving a gate, retrying with a hint, finishing by hand in a scoped PTY shell (still gated by `allow_write` and the Oracle), or rejecting to edit `plan.star` and re-freeze with prefix replay.

---

## Architecture Overview

`cart` is designed around **self-contained binaries** with zero external databases, message brokers, or container daemons. Only standard `git` and the user's own unmodified vendor CLIs are external host prerequisites.

```text
+-------------------------------------------------------------------+
|                   cartd (pure Go, CGO_ENABLED=0)                  |
|  - Embedded Starlark Plan evaluator (go.starlark.net) + planner   |
|    prompt builder (BuildPlannerPrompt)                            |
|  - Pure DAG state reducer + Embedded NATS JetStream (in-process)  |
|  - Private bare Git store (SHA-1 & SHA-256) + detached worktrees  |
|  - Pluggable local subprocess Runner + host boundary/Oracle checks|
|  - Workflow-scoped OS PTY manager (creack/pty + replay buffer)    |
+---------------------------------^---------------------------------+
                                  | Protobuf / gRPC (cart.v1.CartService)
                                  | Local Unix socket (0600, default)
                                  | OR opt-in remote TCP + TLS + bearer token
              +-------------------+-------------------+
              v                                       v
   cart CLI & Dogfooding TUI (Go)          Deferred GUI (Rust)
   - Headless CLI: eval/run/status/        cart-gui (GPUI + libghostty-vt)
     logs/blob/doctor/ack/login/           [deferred post-prototype]
     approve/retry/intervene/complete/
     reject/attach/apply/clean
   - Interactive TUI: cart tui
     (Bubble Tea / Bubbles / Lip Gloss)
     with full-screen PTY handoff
```

### Core Components

- **`cartd` (Pure-Go Daemon, `CGO_ENABLED=0`):** Owns all execution state and long-lived lifecycles so runs survive client disconnects.
  - **Embedded Starlark (`go.starlark.net`) & Planner Prompting:** Compiles `.star` Plans into a canonical `GraphIR`, enforcing termination ceilings, unique IDs, complete node contracts, reachability, and static write-scope disjointness on `join`. For interactive planning sessions (`PTY_KIND_PLANNING`), `cartd` accepts an optional user goal (`prompt`) and target file (`plan_path`) via `StartPTYRequest`, constructs a deterministic planner prompt with `plan.BuildPlannerPrompt` (`cartd/internal/plan/planner_prompt.go`) teaching `cart`'s exact Plan DSL and configured executors, and injects it via each harness adapter's `PlanCommand`.
  - **Embedded NATS JetStream (`InProcessServer`):** Runs strictly in-process (no external NATS port) with file-backed persistence for the append-only Run Log (`CART_EVENTS`), concurrency-bounded WorkQueues (`CART_WORK`), hermetic Oracle cache (`CART_EFFECT_CACHE`), and prefix-replay index (`CART_REPLAY_INDEX`). Large logs, diffs, and Oracle outputs are stored on disk as content-addressed `blobs/<sha256>` (readable via `GetBlob` / `cart blob <sha256>`).
  - **Git Worktree Snapshots (SHA-1 & SHA-256):** Uses a two-layer Git model (`cartd/internal/snapshot/store.go`). `cartd` detects the target repository's Git object format (`--show-object-format`) so both SHA-1 and SHA-256 Git repositories are supported, initializes a private internal bare Git store (`core.hooksPath=/dev/null`, zero `origin` remotes), and provisions detached per-attempt `git worktree` checkouts from orphan 1-commit `base` Snapshots. Accepted steps are exported as local branches (`cart/<run-id>/<node-id>`) in the target repository without modifying the user's checked-out branch or working tree; failed attempts are never exported. Local integration (`snapshot.ApplyBranch` in `cartd/internal/snapshot/apply.go`) creates a new branch by default without modifying the checked-out branch or working tree, and fast-forwards an existing branch only with explicit `--ff-only` (never performing non-fast-forward merges).
  - **Executors & Zero Auth Ownership:** Invokes unmodified vendor CLIs (via a pluggable `Runner` interface and `HarnessAdapter` implementations in `cartd/internal/runner/harness.go`, including `PlanCommand`, `LoginCommand`, and `BuildExecCommand`) using the user's own local authentication, with configurable per-harness `max_concurrency` and explicit per-harness legal/ToS risk acknowledgment (`cart ack`). `cart` never implements OAuth or extracts/proxies vendor tokens.
  - **Workflow-Scoped PTYs & Preserved Intervention Worktree Reuse:** Manages interactive PTY sessions exclusively for interactive planning (`PTY_KIND_PLANNING`), native vendor CLI login (`PTY_KIND_VENDOR_LOGIN`), and paused-Node intervention shells (`PTY_KIND_PAUSED_NODE_SHELL`). When a manual intervention verification (`COMPLETE_PTY_INTERVENTION`) fails boundary or Oracle checks, passing the previous `session_id` back to `HumanAction(START_PTY_INTERVENTION)` reopens a shell directly inside the preserved intervention worktree rather than discarding edits and provisioning a fresh checkout. Both CLI and TUI share the raw-TTY / `SIGWINCH` client attach logic in `cartd/internal/rpc/pty_client.go`.
- **Headless `cart` CLI & Dogfooding TUI (`cart tui`, Pure Go):** Shipped in a single static `CGO_ENABLED=0` binary talking to `cartd` over gRPC, auto-starting a local `cartd` process on the configured Unix socket when needed, or connecting remotely over TLS + bearer token (`CART_REMOTE`).
  - **`cart tui` (`cartd/internal/tui/`):** Built with Bubble Tea, Bubbles, and Lip Gloss for daily dogfooding. Uses full-screen PTY handoff (`tea.Exec` + `rpc.AttachPTYInteractive`) to suspend the TUI and attach the real terminal directly for interactive LLM planning, native vendor login, and paused-node shell intervention—avoiding embedded VT100 glitches—then resumes automatically for `EvalPlan` review, `$EDITOR` edits, live event monitoring, log blob / diff inspection, gate/pause actions, and `apply`/`clean`.
- **Root `proto/` gRPC Contract:** [`proto/cart/v1/cart.proto`](proto/cart/v1/cart.proto) defines `cart.v1.CartService` as the single transport-agnostic schema shared across Go and future Rust clients (covering plan evaluation, run approval/lifecycle, event streaming, blob reads, harness doctor/risk ack, human actions, PTY streaming including `StartPTYRequest.prompt` / `plan_path`, and run cleanup).
- **Deferred `cart-gui` (Rust — GPUI + `libghostty-vt`):** A minimalist native GPU desktop client (Linux Vulkan / macOS Metal) for live DAG inspection, Plan preview and approval, log/diff viewing, and embedded `libghostty-vt` viewports. Deferred post-prototype; not yet scaffolded.

---

## Status & Roadmap

- **Milestone 1 (Implemented):** Pure-Go daemon (`cartd`), root `proto/` gRPC contract, Starlark Plan DSL, Git worktree snapshot backend (SHA-1 & SHA-256), embedded NATS JetStream Run Log / WorkQueue / hermetic Effect Cache, and headless `cart` CLI with `agy`, `claude`, and `mock` harness adapters.
- **Milestone 2 (Implemented):** Pure-Go dogfooding TUI (`cart tui` built with Bubble Tea / Bubbles / Lip Gloss in `cartd/internal/tui/`), planning PTY prompt injection (`PlanCommand` / `BuildPlannerPrompt`), preserved intervention worktree reuse, `cart blob`, and safe local integration via `cart apply`.
- **Milestone 3 (Planned Next):** Skills & MCP management.
- **Post-Prototype (Deferred):** Native Rust GPU GUI (`cart-gui` with GPUI + `libghostty-vt`).

---

## Repository Layout

```text
.
├── AGENTS.md                        # Project invariants, core vocabulary, and working conventions
├── LICENSE                          # Repository license
├── proto/                           # Single source-of-truth Protobuf/gRPC schema & Buf config
│   ├── buf.yaml
│   ├── buf.gen.yaml
│   └── cart/v1/cart.proto           # cart.v1.CartService RPC and message definitions
├── cartd/                           # Pure-Go daemon, CLI, and dogfooding TUI module (CGO_ENABLED=0)
│   ├── go.mod
│   ├── cmd/
│   │   ├── cart/main.go             # Headless CLI client & `cart tui` entrypoint
│   │   └── cartd/main.go            # Background daemon entrypoint
│   ├── gen/proto/go/                # Generated Go Protobuf/gRPC stubs
│   ├── internal/
│   │   ├── config/                  # Daemon/CLI configuration & per-harness settings
│   │   ├── engine/                  # Pure RunState reducer and DAG orchestrator
│   │   ├── plan/                    # Starlark evaluator, GraphIR, glob disjointness
│   │   │   └── planner_prompt.go    # Deterministic BuildPlannerPrompt for planning PTYs
│   │   ├── ptymgr/                  # Workflow-scoped PTY manager & raw replay ring-buffer
│   │   ├── rpc/                     # gRPC server, Unix/TLS dialers, bearer-token auth
│   │   │   └── pty_client.go        # Shared raw-TTY / SIGWINCH AttachPTYInteractive client
│   │   ├── runner/                  # Pluggable Runner, vendor harness adapters, Oracle runner
│   │   ├── snapshot/                # Private bare Git store (SHA-1/SHA-256), worktrees, checks, join
│   │   │   └── apply.go             # Safe ApplyBranch integration (new branch or --ff-only)
│   │   ├── store/                   # Embedded NATS JetStream streams/KV & content-addressed blobs
│   │   └── tui/                     # Milestone 2 Bubble Tea / Bubbles / Lip Gloss dogfooding TUI
│   └── e2e_test.go                  # End-to-end daemon/orchestrator tests
└── docs/superpowers/
    ├── specs/                       # Approved architectural design specifications
    │   └── 2026-12-16-dogfooding-tui-design.md  # Milestone 2 `cart tui` design spec
    └── plans/                       # Prototype implementation plans
        ├── 2026-12-16-prototype-milestone1-cartd-cli.md
        └── 2026-12-16-dogfooding-tui-milestone2.md
```

---

## Prototype Quickstart & CLI Reference

The codebase implements both **Milestone 1** (`cartd` + headless `cart` CLI) and **Milestone 2** (the pure-Go dogfooding TUI, `cart tui`) on Linux.

### Prerequisites

- Go toolchain (see `cartd/go.mod`)
- `git` (SHA-1 and SHA-256 repositories supported)
- Any unmodified local vendor CLI you intend to run as an Executor (the prototype registry includes `agy`, `claude`, and a built-in deterministic `mock` harness for local testing)

### 1. Build Static Pure-Go Binaries

Build `cartd` and `cart` with `CGO_ENABLED=0`:

```bash
cd cartd
CGO_ENABLED=0 go build -o ../bin/cartd ./cmd/cartd
CGO_ENABLED=0 go build -o ../bin/cart ./cmd/cart
```

When `cart` connects locally, it automatically starts `cartd` (looking next to the `cart` binary, via `CART_DAEMON_BIN`, or in `PATH`) if the Unix socket is not already listening. You can also run `cartd` explicitly in the foreground:

```bash
./bin/cartd --socket /tmp/cartd.sock --state-dir /tmp/cart-state
```

### 2. Interactive Dogfooding TUI (`cart tui`)

Launch the full workflow from a single terminal UI:

```bash
./bin/cart tui [--repo <dir>] [--plan <path>]
```

- `--repo <dir>`: target Git repository directory (defaults to the current working directory).
- `--plan <path>`: default plan file path for Plan/Run modals (defaults to `plan.star`).

Inside `cart tui` you can drive the entire deterministic lifecycle without dropping back to manual CLI commands:
- **Interactive Planning (`p`):** Opens a full-screen PTY handoff to a configured harness (`agy`, `claude`, `mock`, or `$SHELL`) seeded via `StartPTYRequest` (`prompt` / `plan_path`) and `BuildPlannerPrompt`, then automatically evaluates the resulting `plan.star` on exit.
- **Evaluate, Edit, Approve & Run (`n` / Plan Review modal):** Inspect the compiled `GraphIR` digest and preview, edit `plan.star` in `$VISUAL`/`$EDITOR` (`e`), toggle `--include-dirty` (`d`) or `--revalidate` (`v`), and freeze/start the run (`Enter`).
- **Live Monitoring & Inspector (`1`/`2`/`3`):** Watch runs and topological node states update live via `SubscribeRunEvents`, and inspect chronological Events (`[1]`), content-addressed executor/oracle Log blobs (`[2]`), and exported branch Diffs / `plan.star` contents (`[3]`).
- **Gate & Pause Actions:** Approve manual gates (`a`), retry paused nodes with a hint (`t`), launch a full-screen paused-node intervention shell (`i`) and verify/complete or reopen the preserved worktree on failure, or reject a run to replan (`x`).
- **Harnesses & Run Integration:** Check harness readiness, acknowledge legal/ToS risk (`k`), or launch native vendor login PTYs (`l`) in the Doctor modal (`d`); integrate completed runs safely (`m` → `ApplyBranch` with `Ctrl+F` `--ff-only` toggle) and clean exported `cart/<run-id>/*` branches (`c`).
- **Remote Mode (`CART_REMOTE`):** Monitoring, log blobs, running local `.star` files, human actions, `clean`, and `doctor`/`ack`/`login` work over gRPC; local-filesystem-only actions (`p`, `e`, local diff, `m`) are cleanly disabled with a remote-mode notice.

### 3. Check Harnesses & Acknowledge Risk (CLI)

Inspect installed harnesses, readiness, and risk-acknowledgment state:

```bash
./bin/cart doctor
```

Before executing Nodes with a harness, explicitly acknowledge legal/ToS responsibility for that harness (and run its native vendor login flow if needed):

```bash
./bin/cart ack <harness>
# Optional: launch the unmodified vendor CLI's native login in a PTY
./bin/cart login <harness>
```

### 4. Author & Evaluate a Starlark Plan

Plans define a pure `plan(root)` entrypoint returning the target Snapshot. For example (`plan.star`):

```python
def plan(root):
    step = node(
        id = "update-docs",
        base = root,
        goal = "Update documentation for the new CLI flag",
        inputs = ["README.md", "cartd/cmd/cart/main.go"],
        allow_write = ["README.md"],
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

Evaluate and preview the compiled Execution Graph without executing anything:

```bash
./bin/cart eval plan.star
```

### 5. Approve, Run & Inspect

Freeze the evaluated graph digest and start execution in the current repository (or pass `--repo <dir>`):

```bash
./bin/cart run --approve plan.star
```

Useful `cart run` flags:
- `--repo <dir>`: target Git repository directory (defaults to the current working directory)
- `--include-dirty`: include uncommitted working-tree edits in the `root` Snapshot (defaults to `HEAD`)
- `--revalidate`: bypass prefix replay and the hermetic Effect Cache

Check active/past runs and per-node states (including exported `cart/<run-id>/<node-id>` branches):

```bash
./bin/cart status
./bin/cart status <run-id>
```

Inspect or stream the append-only Run Log (use `--jsonl` for `jq`/machine-readable output), and read content-addressed executor/oracle output blobs referenced in events or node state:

```bash
./bin/cart logs <run-id>
./bin/cart logs --follow <run-id>
./bin/cart logs --jsonl <run-id>
./bin/cart blob <sha256>
```

### 6. Human Gates, Pause Recovery, Apply & Cleanup

When a run reaches a `gate(...)` Node (`NODE_STATUS_AWAITING_HUMAN`), review the exported branch from `cart status <run-id>` and approve it:

```bash
./bin/cart approve <run-id> <gate-id>
```

For paused Nodes (`paused:failed` / `paused:blocked`), `cart` provides non-mutating recovery commands:

```bash
./bin/cart retry --hint "Focus on the failing edge case" <run-id> <node-id>
./bin/cart intervene <run-id> <node-id>   # Opens a scoped PTY shell in the node worktree
./bin/cart complete <session-id>          # Re-runs allow_write & Oracle checks after manual edits
./bin/cart reject <run-id> [node-id]      # Stops the run so you can revise plan.star and re-run
./bin/cart attach <session-id>            # Re-attaches to an active PTY session
```

Integrate a completed run's final exported branch safely into a local Git branch—by default creating a new branch without modifying your checked-out branch or working tree, and only fast-forwarding an existing branch when `--ff-only` is explicit:

```bash
# Default: creates a new branch without modifying your checked-out branch or working tree
./bin/cart apply [--repo <dir>] <run-id> <new-branch>

# Explicit opt-in: fast-forward an already-existing branch (never performs non-FF merges)
./bin/cart apply --ff-only [--repo <dir>] <run-id> <existing-branch>
```

Once you have integrated or inspected the exported step branches, clean up a run's exported `cart/<run-id>/*` branches:

```bash
./bin/cart clean <run-id>
# Or specify the target repository explicitly:
./bin/cart clean --repo /path/to/repo <run-id>
```

### CLI Subcommand Summary

```text
cart tui [--repo <dir>] [--plan <path>]
cart eval <plan.star>
cart run [--approve] [--revalidate] [--include-dirty] [--repo <dir>] <plan.star>
cart status [run-id]
cart logs [--jsonl] [--follow] <run-id>
cart blob <sha256>
cart doctor
cart ack <harness>
cart login <harness>
cart approve <run-id> <gate-id>
cart retry [--hint <text>] <run-id> <node-id>
cart intervene <run-id> <node-id>
cart complete <session-id>
cart reject <run-id> [node-id]
cart attach <session-id>
cart apply [--ff-only] [--repo <dir>] <run-id> <branch>
cart clean [--repo <dir>] <run-id>
```

### Optional: Remote Daemon Connection (TLS + Bearer Token)

To expose `cartd` over a network (e.g., Tailscale/WireGuard/LAN), configure TLS and a static bearer token explicitly:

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
