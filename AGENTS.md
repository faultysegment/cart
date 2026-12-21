# cart

**C**ART **A**utomates **R**eckless **T**ransformers.

## Project Identity & Core Thesis

`cart` is a deterministic execution harness that takes the manager role away from language models. Deterministic code owns control flow, allowed boundaries, context assembly, state transitions, and acceptance criteria; a model or external coding agent is reduced to a managed, untrusted step inside an already-approved graph.

Never design or drift toward an open-ended, self-steering agent loop where exploration, planning, editing, and stopping share a single probabilistic stream.

## Repository & Working Conventions

- **English-only repository:** All project artifacts—documentation, specs, code, comments, commit messages, PRs, and issues—MUST be written in English, regardless of the language used in human conversation.
- **Decided tech stack:** Pure **Go (`CGO_ENABLED=0`)** daemon (`cartd`), headless `cart` CLI, and `cart tui` (Bubble Tea / Bubbles / Lip Gloss) using `go.starlark.net` and embedded NATS JetStream; native GPU GUI (`cart-gui` in **Rust** **GPUI** + **`libghostty-vt`**) is deferred post-prototype; transport-agnostic **Protobuf / gRPC** ([`proto/cart/v1/cart.proto`](proto/cart/v1/cart.proto), Unix socket `0600` by default, opt-in TCP+TLS+bearer token); pure **Starlark** Plan DSL (`plan.star`) plus canonical single-task synthesis inside `cartd`; two-layer **Git** Snapshot backend (SHA-1 & SHA-256, private bare store with `core.hooksPath=/dev/null` and no `origin` remotes, `.git`-free materialized `/workspace` directories for `isolated` mode, detached per-attempt `git worktree` checkouts for `unisolated` mode, and per-step exported `cart/<run-id>/<node-id>` branches); pluggable `Runner` interface with two explicit modes per `2026-12-19-agent-isolated-run`: fail-closed `isolated` OCI container execution (`ContainerRunner` via `podman`/`docker`, default for autonomous runs) and explicit `unisolated` host execution (`LocalSubprocessRunner` / host PTYs). Do NOT scaffold code or introduce dependencies without explicit agreement.
- **Self-contained binaries:** Bundle runtime infrastructure inside `cart` and `cartd` (embedded Starlark, embedded NATS JetStream, pure-Go TUI) with zero external databases, message brokers, or auxiliary daemons for core daemon operation, `cart tui`, tests, and `unisolated` mode; external host prerequisites are standard `git`, the user's own unmodified vendor CLIs, and a local OCI CLI (`podman` or `docker`) strictly when running `isolated` mode (`2026-12-19-agent-isolated-run`).
- **Document discipline:** Keep `AGENTS.md` a concise, invariant-driven AI briefing and repository/DSL/CLI navigation guide—no full architecture walkthroughs, duplicated `sandbox/README.md` config blocks, or exhaustive flag/hotkey tables. Keep `README.md` as a minimal human-readable landing page, and treat `docs/adr/` as the authoritative architecture record.
- **Specification & roadmap documents:** `cart` creates specifications, design documents, and roadmap updates under `docs/cart/` (e.g., `docs/cart/YYYY-MM-DD-<slug>-spec.md`). Existing specifications under `docs/cart/` (including migrated historical specifications) are immutable and MUST NOT be edited in place; record changes or superseding decisions by creating a new document under `docs/cart/` or a new ADR under `docs/adr/`.
- **Architecture Decision Records (ADRs):** ADRs live in `docs/adr/`, are immutable (every architectural change is a new ADR), and change status only through the human-owned `cart adr approve|implement` lifecycle.

## Documentation Map

- [`README.md`](README.md) — Minimal human-readable project overview, quickstart (`cart tui`), and roadmap.
- [`sandbox/README.md`](sandbox/README.md) — Default `Containerfile` build args, layering vendor CLIs, and `~/.config/cart/config.json` reference.
- [`docs/adr/`](docs/adr/) — Authoritative current architecture (`implemented`) and planned changes (`approved`); list with `cart adr list [--status ...]` or TUI `A:ADRs` (intentionally no `docs/adr/README.md`).
- [`docs/cart/`](docs/cart/) — Immutable feature specifications, historical design specs, and roadmap records.

## Core Vocabulary

- **Harness:** Deterministic code that owns task structure, scheduling, input assembly, boundary enforcement, effect caching, snapshotting, and oracle verification.
- **Plan:** A small program written in a tightly restricted pure functional subset that expands into an Execution Graph.
- **Execution Graph / Node:** The finite, inspectable, immutable graph produced by evaluating a Plan; each Node defines a narrow goal, explicit input slice, allowed boundaries, an Executor, and an Oracle.
- **Snapshot:** An immutable point-in-time state of the project (and environment context) passed into a Node and emitted as a candidate on exit.
- **Effect:** An interaction with the outside world—either a memoizable read/check keyed by call arguments plus exact snapshot, or a non-repeatable external action keyed by step and attempt identity.
- **Executor:** An untrusted black-box transformer behind a Node (a single model call or a full vendor-supplied coding agent) bound strictly at the Snapshot contract.
- **Oracle:** An objective, external verification check declared in the Plan that gates advancing the graph.

## Non-Negotiable Architectural Invariants

### 1. Deterministic Harness Owns Control Flow
- Maintain an explicit functional-style boundary between pure deterministic control logic and external effects.
- Deterministic code owns task shape, step ordering, input assembly, constraint checks, and state transitions.
- An Executor never steers the route: it fills an open slot in a known structure and returns a proposed change.

### 2. Editable Pure Plan → Frozen Execution Graph
- Planning translates a task into a tightly restricted pure functional subset with no side effects, external world access, randomness, or unbounded loops—supporting shared step templates, repeating branches, and parallel tracks without copy-pasting.
- Evaluating the Plan folds it into a finite, inspectable, immutable graph that a human reviews and edits (pruning branches, narrowing edit scope, reordering dependencies, swapping checks) before execution starts.
- Once approved, the graph is frozen; the Harness has zero authority to deviate from it autonomously.

### 3. Cacheable Effects & Isolated Entropy
- Structural reads, semantic queries, static analysis, and repeatable checks MUST memoize like pure functions using idempotency keys that bind call arguments together with the exact project and environment snapshot.
- Non-repeatable external actions that alter state outside the project MUST be tagged with specific step and attempt identity so replays never fire them twice.
- Model calls are the sole source of genuinely new entropy. Nondeterminism lives only on the forward pass: once received, verified, and recorded in the run log, later inspection, debugging, or rerunning a failed downstream Node replays earlier decisions from the log rather than rolling the dice again.

### 4. Immutable Snapshots, Clean Context & Swappable Executors
- Represent project state between Nodes as a chain of immutable Snapshots rather than a shared workspace edited in place. Each Node maps an input Snapshot and narrow goal to a candidate Snapshot; failed or out-of-bounds attempts roll back cleanly by discarding the candidate.
- Start every Node from a clean slate with managed context—only shared invariants, the current step description, and an explicitly chosen input slice—never an endless accumulated chat history.
- Keep the Executor contract strictly at the Snapshot boundary so the Harness stays indifferent to an agent's internals. Different Nodes in the same Plan may use different Executors (single model call or external vendor agent) without tying the architecture to one provider.

### 5. Default Distrust & Objective External Oracles
- Autonomous `node`/`merge` runs (and single-task `cart run`) default **fail-closed** to `mode="isolated"` inside hardened non-root OCI containers (`--read-only`, `--cap-drop=ALL`, `--security-opt=no-new-privileges`, pinned image digest, `.git`-free `/workspace`, zero ambient host-agent state), never silently downgrading to the host; `mode="unisolated"` is an explicit host opt-in (using detached per-attempt worktrees from `cartd`'s private bare store) and the default for interactive PTYs.
- Preserve Zero Auth Ownership: `cart` never implements OAuth or extracts/parses vendor tokens. In `isolated` mode, each harness mounts only `<state_dir>/profiles/<harness>/` as `/home/cart` (never host `$HOME`), authenticated natively via `cart login [--isolated|--unisolated]`; any direct API-key credentials (if added) stay at the Harness boundary.
- Never let an Executor grade its own work. After a step finishes, the Harness first enforces host-side formal boundaries (`allow_write`, `.git` tampering neutralization, symlink-escape checks, and ADR trust boundaries) and then runs the Plan-declared external Oracle in a separate clean checkout—a fresh `--network=none` container of the same pinned image digest for `isolated` nodes, unless explicitly opted in with `cmd(..., network=True)`.
- Only a passing Oracle locks in the new Snapshot and advances the graph. On failure, execute bounded retries passing back only a compressed failure summary; pause execution for human action when retries are exhausted or when an Executor emits `CART_BLOCKED:`.

## Build & Verification

```bash
cd cartd && CGO_ENABLED=0 go build -o ../bin/cartd ./cmd/cartd && CGO_ENABLED=0 go build -o ../bin/cart ./cmd/cart
cd cartd && go test ./...
./bin/cart adr validate
```

Remote daemon (opt-in): `cartd --remote-listen <addr> --tls-cert <crt> --tls-key <key> --bearer-token <tok>`; client env: `CART_REMOTE`, `CART_TLS_CA`, `CART_BEARER_TOKEN`.

## Repository Layout

```text
.
├── AGENTS.md                        # AI briefing, invariants, architecture & DSL/CLI navigation guide
├── README.md                        # Minimal human-readable overview, quickstart (`cart tui`), roadmap
├── LICENSE                          # Repository license
├── proto/                           # Protobuf/gRPC schema & Buf config
│   ├── buf.yaml
│   ├── buf.gen.yaml
│   └── cart/v1/cart.proto           # Transport-agnostic CartService & message definitions
├── sandbox/                         # Default OCI sandbox image (`cart-sandbox:local`)
│   ├── Containerfile
│   └── README.md
├── cartd/                           # Pure-Go module (`go.mod`, `CGO_ENABLED=0`)
│   ├── cmd/{cart,cartd}/            # Headless CLI + `cart tui` and `cartd` daemon entrypoints
│   ├── gen/proto/go/                # Generated Go Protobuf/gRPC stubs
│   ├── internal/                    # Core packages (`cartd/internal/`):
│   │   ├── adr/                     # ADR parser, validator, visibility resolver, lifecycle transitions
│   │   ├── config/                  # Daemon, sandbox, and per-harness config loading
│   │   ├── engine/                  # Pure state reducer, preflight checks, DAG orchestrator
│   │   ├── plan/                    # Starlark evaluator, single-task synthesizer, graph IR, prompts
│   │   ├── ptymgr/                  # Workflow-scoped PTY manager & raw replay ring buffer
│   │   ├── rpc/                     # gRPC server, Unix/TLS dialers, bearer-token auth, PTY client
│   │   ├── runner/                  # OCI container & host subprocess runners, harness adapters, oracles
│   │   ├── snapshot/                # Private bare Git store, materialized workspaces, worktrees, checks
│   │   ├── store/                   # Embedded NATS JetStream persistence & content-addressed blobs
│   │   └── tui/                     # Bubble Tea / Bubbles / Lip Gloss dogfooding TUI
│   ├── e2e_test.go                  # End-to-end daemon/orchestrator tests
│   └── oci_integration_test.go      # OCI container isolation integration tests
├── docs/adr/                        # Immutable ADRs (`cart adr list`; no `docs/adr/README.md`)
└── docs/cart/                       # Immutable feature specs, historical design specs, roadmap records
```

## Runtime Architecture Summary

- **Daemon & Protocol (`cartd` + gRPC):** Background pure-Go daemon surviving client disconnects; single `cart.v1.CartService` contract ([`proto/cart/v1/cart.proto`](proto/cart/v1/cart.proto)) over Unix socket (`0600`) or opt-in TCP+TLS+bearer token shared by CLI, TUI, and deferred GUI.
- **Plan Compiler & Single-Task Synthesizer:** Embedded `go.starlark.net` evaluates `plan(root)` (no `while`, recursion, I/O, or randomness); single-task `cart run` flags synthesize a canonical single-node `plan.star`; enforces limits, unique IDs, mode/image rules, reachability, and static write-scope disjointness across `join`.
- **Embedded Event Store & Blobs:** In-process NATS JetStream (file-backed, no external port) for append-only run log, concurrency queues, image-digest-bound hermetic oracle cache, and prefix-replay index; large outputs stored as content-addressed `blobs/<sha256>`.
- **Git Snapshots & Workspaces:** Auto-detects SHA-1/SHA-256 repos; private bare store (`core.hooksPath=/dev/null`, no remotes); `isolated` materializes `.git`-free `/workspace` via `git archive` (restoring hidden ADRs on capture); `unisolated` uses detached worktrees; accepted steps export `cart/<run-id>/<node-id>` branches.
- **Two-Mode Runners & Isolated Profiles:** `ContainerRunner` (`podman`/`docker`, hardened non-root, pinned `sha256` digest, `--network=none` oracle containers) vs. `LocalSubprocessRunner` (refuses `isolated`); image precedence: per-node `image` > `sandbox.repo_images` > `sandbox.default_image` > `cart-sandbox:local`; per-harness `<state_dir>/profiles/<harness>/`.
- **Workflow-Scoped PTYs:** Closed workflow set (`analyze`, `adr propose`, `plan`, `login`, paused-node `intervene`) with raw replay ring buffer and preserved intervention worktree reuse on failed verification.

## Starlark Plan DSL & CLI Surface

**Plan DSL builtins (`def plan(root):`):**
- `node(id, base, goal, inputs=[], allow_write=[], adrs=[], executor=..., oracle=..., retries=0, mode="isolated", image="")`
- `join(snapA, snapB, ..., id=...)` — requires statically disjoint cumulative `allow_write` globs from LCA.
- `merge(id, base, candidates=[...], goal, inputs=[], allow_write=[], adrs=[], executor=..., oracle=..., retries=0, mode="isolated", image="")`
- `gate(id, base, prompt, inspect=[])`
- Oracles: `cmd("...", network=False)` (non-hermetic by default), `hermetic(oracle, env_vars=[], toolchain=[])` (rejects `network=True`, binds pinned image digest when isolated), `all_of(o1, o2, ...)`.
- **ADR scoping:** `implemented` auto-included; `approved` hidden unless listed in `adrs=[...]` (canonical ID or `docs/adr/<id>.md`); `proposed` always hidden and rejected if referenced.

**CLI command groups (run `cart --help` for full flags):**
- **TUI & interactive:** `cart tui`, `cart analyze`, `cart plan`, `cart attach`
- **ADRs:** `cart adr list|show|propose|approve|implement|validate`
- **Plan & run:** `cart eval <plan.star>`, `cart run [--approve] <plan.star>`, or single-task `cart run --goal ... --executor ... --oracle ... [--allow-write ...] [--mode isolated|unisolated] [--approve]`
- **Inspect:** `cart status [run-id]`, `cart logs [--follow|--jsonl] <run-id>`, `cart blob <sha256>`
- **Sandbox & harnesses:** `cart doctor`, `cart ack <harness>`, `cart login [--isolated|--unisolated] <harness>`
- **Gates, recovery & git:** `cart approve`, `cart retry`, `cart intervene`, `cart complete`, `cart reject`, `cart apply [--ff-only]`, `cart clean`

## Open Architectural Questions

The following design questions are explicitly unresolved. Do NOT silently assume answers when designing specs or writing code; surface and align on them before working on affected components:

1. **Step granularity:** Balancing overly tiny Nodes (where specification and verification outweigh the change) against overly broad Nodes (where the black box has enough room to reintroduce chaos).
2. **Project overview for the planner:** Determining how much structural and relational project information belongs in the planning phase so generated graphs are realistic without bloating context before work begins.
