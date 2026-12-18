# cart

**C**ART **A**utomates **R**eckless **T**ransformers.

`cart` is a deterministic execution harness that takes the manager role away from language models. Deterministic code owns control flow, write boundaries, context assembly, state transitions, and acceptance criteria—reducing a model or external coding agent to a managed, untrusted step inside an already-approved graph.

Most coding agents run an open-ended, self-steering loop where exploration, planning, editing, and stopping share a single probabilistic stream. `cart` replaces that loop with an explicit, verifiable pipeline built into self-contained pure-Go binaries (`CGO_ENABLED=0`) that require no external databases, message brokers, or container daemons.

---

## Core Principles

- **Pure Plan → Frozen Execution Graph:** Tasks are written in a restricted pure Starlark subset (`plan(root)`) with no I/O, randomness, `while` loops, or recursion. Evaluating a plan compiles it into a content-hashed, inspectable DAG (`node`, `join`, `merge`, `gate`) that freezes once approved by a human.
- **Immutable Snapshots & Clean Context:** State flows between nodes as immutable Git tree snapshots rather than mutating a shared workspace in place. Each node starts from a clean slate with explicit focus inputs and a strict `allow_write` boundary.
- **Default Distrust & External Oracles:** Executors run as untrusted one-shot subprocesses in isolated per-attempt worktrees. On exit, the harness verifies `allow_write` boundaries and symlink rules on the host, then runs the plan's external oracle in a separate clean checkout. Only a passing oracle accepts the snapshot and advances the graph.
- **Replayable Run Log & Opt-In Caching:** Every state transition is recorded in an append-only run log. Repeatable checks opt into content-addressed caching via `hermetic(...)` (plain `cmd(...)` oracles are non-hermetic by default). When you revise a plan, unchanged upstream nodes replay from the log instead of spending redundant model calls.
- **Human Checkpoints & Non-Mutating Recovery:** When a run hits a planned `gate`, exhausts bounded retries, or receives a `CART_BLOCKED:` signal, execution pauses cleanly for human action—approving a gate, retrying with a hint, finishing by hand in a scoped shell (still gated by `allow_write` and the oracle), or rejecting to edit `plan.star` and re-run with prefix replay.

---

## Quickstart

Both **Milestone 1** (`cartd` daemon + headless `cart` CLI) and **Milestone 2** (the interactive `cart tui`) are implemented on Linux.

### Prerequisites

- Go toolchain (see [`cartd/go.mod`](cartd/go.mod))
- `git` (both SHA-1 and SHA-256 repositories are supported)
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

### 2. Fast Path: Interactive TUI (`cart tui`)

Launch the dogfooding TUI to drive the entire workflow from one terminal screen:

```bash
./bin/cart tui [--repo <dir>] [--plan <path>] [--spec <path>]
```

- `--repo <dir>`: Target Git repository directory (defaults to the current working directory).
- `--plan <path>`: Default plan file path for Plan and Run modals (defaults to `plan.star`).
- `--spec <path>`: Optional explicit default specification file path for Analyze actions (defaults to auto-generated unique paths under `docs/cart/YYYY-MM-DD-<slug>-spec.md`).

For interactive tasks—interactive requirements analysis, ADR proposals, LLM planning, vendor CLI login, and paused-node shell intervention—`cart tui` temporarily suspends itself and hands your real terminal directly to the PTY session, then resumes automatically when the session exits.

| Workflow | Keys | Action |
| --- | --- | --- |
| **Interactive analysis** | `s` | Launch a full-screen "grill-with-doc" analysis session (`agy`, `claude`, `mock`, or `$SHELL`), optionally selecting related `approved` ADRs, producing a unique Markdown spec under `docs/cart/` (or `--spec`), then review/edit the spec and proceed directly to planning (`p`). |
| **Interactive planning** | `p` | Launch a full-screen planning session (`agy`, `claude`, `mock`, or `$SHELL`) seeded with `cart`'s Plan DSL prompt, an optional approved spec (automatically carrying forward the active session's spec), and optional related `approved` ADRs, then evaluate `plan.star` on exit. |
| **ADRs (`A:ADRs`)** | `A` | Open the ADR manager modal to browse `docs/adr/` decisions by status (`proposed`, `approved`, `implemented`), view or edit (`Enter`/`e`), propose a new `proposed` ADR interactively (`n`), approve (`a`) or mark implemented (`i`, with `c` to toggle `--commit`), and refresh (`r`). |
| **Evaluate, edit & run** | `n` | Open the plan review modal to inspect the compiled graph digest and preview, edit `plan.star` in `$VISUAL`/`$EDITOR` (`e`), toggle `--include-dirty` (`d`) or `--revalidate` (`v`), and approve/start (`Enter`). |
| **Monitor & inspect** | `1`, `2`, `3` | Follow live run and node status updates; switch inspector tabs between Events (`1`), executor/oracle Log blobs (`2`), and branch Diffs or `plan.star` (`3`). |
| **Gates & recovery** | `a`, `t`, `i`, `x` | Approve an awaiting gate (`a`), retry a paused node with a hint (`t`), open a paused-node shell (`i`) and verify or reopen the preserved worktree on failure, or reject a run to replan (`x`). |
| **Harnesses** | `d` | Open the Doctor modal to check harness readiness, acknowledge legal/ToS risk (`k`), or run a vendor CLI's native login (`l`). |
| **Apply & clean up** | `m`, `c` | Safely integrate a completed run's final branch (`m`, with `Ctrl+F` to toggle `--ff-only`), or remove exported `cart/<run-id>/*` branches (`c`). |

> **Remote mode (`CART_REMOTE`):** Monitoring, log blobs, running local `.star` files, human actions, cleanup, `A:ADRs` browsing and status transitions (`Enter`, `a`, `i`, `r`), and harness `doctor`/`ack`/`login` all work over gRPC. Local-filesystem actions (`s`, `p`, `e`, local diff, `m`, and ADR `n: Propose`/`e: Edit`) are cleanly disabled with a notice.

### 3. Headless CLI Workflow

You can also run every step directly from the CLI.

#### Check harnesses and acknowledge risk

Inspect installed harnesses, readiness, and risk-acknowledgment state:

```bash
./bin/cart doctor
```

Before executing nodes with a harness, explicitly acknowledge legal/ToS responsibility for that harness (and run its native login flow if needed):

```bash
./bin/cart ack <harness>
./bin/cart login <harness>   # Optional: opens the unmodified vendor CLI login in a PTY
```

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

A plan defines a pure `plan(root)` function that returns the target snapshot. Both `node(...)` and `merge(...)` accept an optional `adrs = [...]` list of related `approved` ADR IDs or `docs/adr/<id>.md` paths (see [Starlark Plan DSL](#starlark-plan-dsl)). Save this example as `plan.star`:

```python
def plan(root):
    step = node(
        id = "update-docs",
        base = root,
        goal = "Update documentation for the new CLI flag",
        inputs = ["README.md", "cartd/cmd/cart/main.go"],
        allow_write = ["README.md"],
        # adrs = ["2026-12-17-use-embedded-nats"],  # optional related approved ADRs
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

Evaluate and preview the compiled execution graph without running any executors:

```bash
./bin/cart eval plan.star
```

#### Approve, run, and inspect

Freeze the evaluated graph and start execution in the current repository:

```bash
./bin/cart run --approve plan.star
```

Useful `cart run` flags:

- `--repo <dir>`: Target Git repository directory (defaults to the current directory).
- `--include-dirty`: Include uncommitted working-tree edits in the `root` snapshot (defaults to `HEAD`).
- `--revalidate`: Bypass prefix replay and the hermetic oracle cache.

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
|  - Embedded Starlark plan evaluator & planner prompt builder      |
|  - Pure DAG state reducer & embedded NATS JetStream (in-process)  |
|  - Private bare Git store (SHA-1 & SHA-256) & detached worktrees  |
|  - Pluggable local subprocess runner & host boundary/oracle checks|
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

- **Daemon & Plan Compiler (`cartd`):** Runs in the background so executions survive client disconnects. Evaluates `.star` plans in an embedded Starlark runtime (`go.starlark.net`), enforcing step/node limits, unique IDs, complete node contracts, reachability, and static write-scope disjointness across `join` branches. For interactive planning sessions, it builds a deterministic prompt describing `cart`'s Plan DSL and configured executors.
- **Embedded Event Store & Blobs:** Runs NATS JetStream strictly in-process (no external port) with file-backed persistence for the append-only run log, concurrency-bounded work queues, hermetic oracle cache, and prefix-replay index. Large logs, diffs, and oracle outputs are stored on disk as content-addressed `blobs/<sha256>` files, readable via `cart blob <sha256>`.
- **Two-Layer Git Snapshots:** Detects whether the target repository uses SHA-1 or SHA-256 objects, maintains a private internal bare Git store (`core.hooksPath=/dev/null`, no `origin` remotes), and launches each attempt in a detached `git worktree` created from an orphan 1-commit base snapshot. Accepted steps export as local branches (`cart/<run-id>/<node-id>`) without modifying your active branch or working tree; failed attempts are discarded.
- **Executors & Zero Auth Ownership:** Invokes unmodified vendor CLIs behind a pluggable `Runner` interface with per-harness concurrency limits and explicit legal/ToS risk acknowledgment (`cart ack`). `cart` relies on the user's native local CLI authentication and never implements OAuth or extracts/proxies vendor tokens.
- **Workflow-Scoped PTYs & Shared Protocol:** Manages PTY sessions strictly for interactive requirements analysis (`PTY_KIND_ANALYSIS`), ADR proposals (`PTY_KIND_ADR_PROPOSE`), interactive planning, native vendor login, and paused-node intervention shells. If verification fails after a manual intervention, reopening the shell reuses the preserved intervention worktree instead of discarding your edits. All clients share [`proto/cart/v1/cart.proto`](proto/cart/v1/cart.proto) as the single Protobuf/gRPC contract.

---

## Status & Roadmap

| Milestone | Status | Scope |
| --- | --- | --- |
| **Milestone 1** | Implemented | Pure-Go `cartd`, root `proto/` gRPC contract, Starlark Plan DSL, Git worktree snapshots (SHA-1 & SHA-256), embedded NATS JetStream run log / work queues / hermetic cache, and headless `cart` CLI with `agy`, `claude`, and `mock` adapters. |
| **Milestone 2** | Implemented | Pure-Go dogfooding TUI (`cart tui` with Bubble Tea / Bubbles / Lip Gloss), interactive requirements analysis (`cart analyze` / `s:Spec` generating unique specs under `docs/cart/`), spec-aware interactive planning (`cart plan` / `p`) with planning PTY prompt injection, preserved intervention worktree reuse, `cart blob`, and safe local branch integration via `cart apply`. |
| **Milestone 3** | Planned next | Agent isolation from the host agent. |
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
├── cartd/                           # Pure-Go daemon, CLI, and dogfooding TUI module (CGO_ENABLED=0)
│   ├── go.mod
│   ├── cmd/
│   │   ├── cart/main.go             # Headless CLI client & `cart tui` entrypoint
│   │   └── cartd/main.go            # Background daemon entrypoint
│   ├── gen/proto/go/                # Generated Go Protobuf/gRPC stubs
│   ├── internal/
│   │   ├── adr/                     # Pure-Go ADR parser, validator, access resolver, and transitions
│   │   ├── config/                  # Daemon/CLI configuration & per-harness settings
│   │   ├── engine/                  # Pure run-state reducer and DAG orchestrator
│   │   ├── plan/                    # Starlark evaluator, graph IR, glob disjointness, planner prompts
│   │   ├── ptymgr/                  # Workflow-scoped PTY manager & raw replay ring buffer
│   │   ├── rpc/                     # gRPC server, Unix/TLS dialers, bearer-token auth, PTY client
│   │   ├── runner/                  # Pluggable subprocess runner, vendor adapters, oracle runner
│   │   ├── snapshot/                # Private bare Git store, worktrees, boundary checks, join, apply
│   │   ├── store/                   # Embedded NATS JetStream persistence & content-addressed blobs
│   │   └── tui/                     # Milestone 2 Bubble Tea / Bubbles / Lip Gloss dogfooding TUI
│   └── e2e_test.go                  # End-to-end daemon/orchestrator tests
├── docs/cart/                       # `cart`-generated specifications and roadmap updates
└── docs/superpowers/                # Historical architectural design specifications and prototype implementation plans
    ├── specs/                       # Historical architectural design specifications
    └── plans/                       # Prototype implementation plans
```

---

## Reference

### Starlark Plan DSL

Every `plan.star` file defines `def plan(root):` in a restricted pure Starlark subset (no `while`, recursion, I/O, or randomness) and returns the target snapshot using these builtins:

- `node(id, base, goal, inputs=[...], allow_write=[...], adrs=[...], executor=..., oracle=..., retries=0)` — Run an untrusted executor in an isolated worktree derived from `base`, verify `allow_write` and ADR trust boundaries, and validate with `oracle`.
- `join(snapA, snapB, ..., id=...)` — Deterministically combine parallel branches whose cumulative `allow_write` globs since their lowest common ancestor are statically disjoint.
- `merge(id, base, candidates=[snapA, snapB], goal, inputs=[...], allow_write=[...], adrs=[...], executor=..., oracle=..., retries=0)` — Reconcile overlapping parallel candidate snapshots through an executor and oracle.
- `gate(id, base, prompt, inspect=[...])` — Pause execution for explicit human review and approval.
- Oracles: `cmd("...")` (non-hermetic by default), `hermetic(oracle, env_vars=[...], toolchain=[...])` (opt-in content-addressed cache), and `all_of(o1, o2, ...)`.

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
| `cart run [--approve] [--revalidate] [--include-dirty] [--repo <dir>] <plan.star>` | Evaluate a plan, and with `--approve`, freeze and execute it. |
| `cart status [run-id]` | List runs, or show node states and exported branches for a specific run. |
| `cart logs [--jsonl] [--follow] <run-id>` | Print or live-stream a run's append-only event log. |
| `cart blob <sha256>` | Print a content-addressed executor or oracle output blob. |
| `cart doctor` | Show installed harnesses, readiness, risk ack status, and concurrency limits. |
| `cart ack <harness>` | Acknowledge legal/ToS risk responsibility for a harness. |
| `cart login <harness>` | Run an unmodified vendor CLI's native login flow in a PTY. |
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
