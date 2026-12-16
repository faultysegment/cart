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
|  - Embedded Starlark Plan evaluator (go.starlark.net)             |
|  - Pure DAG state reducer + Embedded NATS JetStream (in-process)  |
|  - Private bare Git store + detached per-attempt git worktrees    |
|  - Pluggable local subprocess Runner + host boundary/Oracle checks|
|  - Workflow-scoped OS PTY manager (creack/pty + replay buffer)    |
+---------------------------------^---------------------------------+
                                  | Protobuf / gRPC (cart.v1.CartService)
                                  | Local Unix socket (0600, default)
                                  | OR opt-in remote TCP + TLS + bearer token
             +--------------------+--------------------+
             v                                         v
     Headless CLI (Go)                       Planned GUI (Rust)
   cart eval/run/status/logs/             cart-gui (GPUI + libghostty-vt)
   doctor/ack/login/approve/clean         [not yet scaffolded]
```

### Core Components

- **`cartd` (Pure-Go Daemon, `CGO_ENABLED=0`):** Owns all execution state and long-lived lifecycles so runs survive client disconnects.
  - **Embedded Starlark (`go.starlark.net`):** Compiles `.star` Plans into a canonical `GraphIR`, enforcing termination ceilings, unique IDs, complete node contracts, reachability, and static write-scope disjointness on `join`.
  - **Embedded NATS JetStream (`InProcessServer`):** Runs strictly in-process (no external NATS port) with file-backed persistence for the append-only Run Log (`CART_EVENTS`), concurrency-bounded WorkQueues (`CART_WORK`), hermetic Oracle cache (`CART_EFFECT_CACHE`), and prefix-replay index (`CART_REPLAY_INDEX`). Large logs, diffs, and Oracle outputs are stored on disk as content-addressed `blobs/<sha256>`.
  - **Git Worktree Snapshots:** Uses a two-layer Git model. `cartd` maintains a private internal bare Git store (`core.hooksPath=/dev/null`, zero `origin` remotes) and provisions detached per-attempt `git worktree` checkouts from orphan 1-commit `base` Snapshots. Accepted steps are exported as local branches (`cart/<run-id>/<node-id>`) in the target repository without modifying the user's checked-out branch or working tree; failed attempts are never exported.
  - **Executors & Zero Auth Ownership:** Invokes unmodified vendor CLIs (via a pluggable `Runner` interface) using the user's own local authentication, with configurable per-harness `max_concurrency` and explicit per-harness legal/ToS risk acknowledgment (`cart ack`). `cart` never implements OAuth or extracts/proxies vendor tokens.
  - **Workflow-Scoped PTYs:** Manages interactive PTY sessions exclusively for read-only planning, native vendor CLI login (`cart login`), and paused-Node intervention shells (`cart intervene`).
- **Headless `cart` CLI (Pure Go):** Talks to `cartd` over the same gRPC protocol, auto-starting a local `cartd` process on the configured Unix socket when needed, or connecting remotely over TLS + bearer token.
- **Root `proto/` gRPC Contract:** [`proto/cart/v1/cart.proto`](proto/cart/v1/cart.proto) defines `cart.v1.CartService` as the single transport-agnostic schema shared across Go and future Rust clients (covering plan evaluation, run approval/lifecycle, event streaming, blob reads, harness doctor/risk ack, human actions, PTY streaming, and run cleanup).
- **Planned `cart-gui` (Rust — GPUI + `libghostty-vt`):** A minimalist native GPU desktop client (Linux Vulkan / macOS Metal) for live DAG inspection, Plan preview and approval, log/diff viewing, and embedded `libghostty-vt` viewports for workflow-scoped PTYs. Planned for the next milestone and not yet scaffolded.

---

## Repository Layout

```text
.
├── AGENTS.md                  # Project invariants, core vocabulary, and working conventions
├── LICENSE                    # Repository license
├── proto/                     # Single source-of-truth Protobuf/gRPC schema & Buf config
│   ├── buf.yaml
│   ├── buf.gen.yaml
│   └── cart/v1/cart.proto     # cart.v1.CartService RPC and message definitions
├── cartd/                     # Pure-Go daemon and headless CLI module (CGO_ENABLED=0)
│   ├── go.mod
│   ├── cmd/
│   │   ├── cart/main.go       # Headless CLI client
│   │   └── cartd/main.go      # Background daemon entrypoint
│   ├── gen/proto/go/          # Generated Go Protobuf/gRPC stubs
│   ├── internal/
│   │   ├── config/            # Daemon/CLI configuration & per-harness settings
│   │   ├── engine/            # Pure RunState reducer and DAG orchestrator
│   │   ├── plan/              # Embedded Starlark evaluator, GraphIR, glob disjointness
│   │   ├── ptymgr/            # Workflow-scoped PTY manager & raw replay ring-buffer
│   │   ├── rpc/               # gRPC server, Unix/TLS dialers, bearer-token auth
│   │   ├── runner/            # Pluggable Runner, vendor harness adapters, Oracle runner
│   │   ├── snapshot/          # Private bare Git store, worktrees, boundary checks, join
│   │   └── store/             # Embedded NATS JetStream streams/KV & content-addressed blobs
│   └── e2e_test.go            # End-to-end daemon/orchestrator tests
└── docs/superpowers/
    ├── specs/                 # Approved architectural design specifications
    └── plans/                 # Prototype implementation plans
```

---

## Prototype Quickstart

The current codebase implements the **Linux-first Milestone 1 prototype** (`cartd` + headless `cart` CLI).

### Prerequisites

- Go toolchain (see `cartd/go.mod`)
- `git`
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

### 2. Check Harnesses & Acknowledge Risk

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

### 3. Author & Evaluate a Starlark Plan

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

### 4. Approve, Run & Inspect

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

Inspect or stream the append-only Run Log (use `--jsonl` for `jq`/machine-readable output):

```bash
./bin/cart logs <run-id>
./bin/cart logs --follow <run-id>
./bin/cart logs --jsonl <run-id>
```

### 5. Human Gates, Pause Recovery & Cleanup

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

Once you have merged or inspected the exported step branches, clean up a run's exported `cart/<run-id>/*` branches:

```bash
./bin/cart clean <run-id>
# Or specify the target repository explicitly:
./bin/cart clean --repo /path/to/repo <run-id>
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
