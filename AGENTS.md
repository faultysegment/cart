# cart

**C**ART **A**utomates **R**eckless **T**ransformers.

## Project Identity & Core Thesis

`cart` is a deterministic execution harness that takes the manager role away from language models. Deterministic code owns control flow, allowed boundaries, context assembly, state transitions, and acceptance criteria; a model or external coding agent is reduced to a managed, untrusted step inside an already-approved graph.

Never design or drift toward an open-ended, self-steering agent loop where exploration, planning, editing, and stopping share a single probabilistic stream.

## Repository & Working Conventions

- **English-only repository:** All project artifacts—documentation, specs, code, comments, commit messages, PRs, and issues—MUST be written in English, regardless of the language used in human conversation.
- **Decided tech stack:** Daemon (`cartd`), headless CLI, and Milestone 2 dogfooding TUI (`cart tui` with Bubble Tea / Lip Gloss) in pure **Go (`CGO_ENABLED=0`)** (`go.starlark.net`, embedded NATS JetStream); native GPU GUI (`cart-gui` in **Rust** **GPUI** + **`libghostty-vt`**) is deferred post-prototype; transport-agnostic **Protobuf / gRPC** control protocol (local Unix socket by default, opt-in TLS/TCP for remote); **Starlark** Plan DSL; **Git** Snapshot backend (private `cartd` bare store + isolated per-attempt `git worktree` + per-step exported branches); pluggable `Runner` interface (local isolated subprocesses in v1). Do NOT scaffold code or introduce dependencies without explicit agreement.
- **Self-contained binaries:** Because `cart` is primarily a local developer tool, bundle maximum runtime infrastructure inside `cart`'s own binaries (embedded Starlark, embedded NATS JetStream, pure-Go TUI)—never require external databases, message brokers, container daemons, or auxiliary background services. Only standard `git` and the user's own unmodified vendor CLIs are external host prerequisites.
- **Document discipline:** Keep `AGENTS.md` concise and invariant-driven. Update it only when project invariants, core vocabulary, or standing conventions change.
- **Specification & roadmap documents:** `cart` creates specifications, design documents, and roadmap updates under `docs/cart/` (e.g., `docs/cart/YYYY-MM-DD-<slug>-spec.md`). Historical specifications (including `docs/superpowers/specs/` and prior documents under `docs/cart/`) are immutable and MUST NOT be edited in place; record changes or superseding decisions by creating a new document under `docs/cart/`.
- **Architecture Decision Records (ADRs):** ADRs live in `docs/adr/`, are immutable (every architectural change is a new ADR), and change status only through the human-owned `cart adr approve|implement` lifecycle.

## Documentation Map

- `README.md` — User-facing overview, quickstart, and CLI/TUI reference.
- `docs/adr/` — Single source of truth for current architecture (`implemented` ADRs) and planned changes (`approved` ADRs); list with `cart adr list [--status ...]` or TUI `A:ADRs`.
- `docs/cart/` — Feature specifications, design documents, and roadmap records.
- `docs/superpowers/` — Immutable historical specifications and plans.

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
- Treat every Executor as an untrusted transformer running inside an isolated per-attempt workspace (detached `git worktree` from `cartd`'s private bare store, with no access to the user's repository `.git` history, active working tree, or `origin` remotes) behind a pluggable `Runner` interface so stronger OS/sandbox isolation can be added later without changing core orchestration.
- Keep `cart` strictly out of vendor authentication: for unmodified subscription-backed vendor CLIs, `cart` never implements OAuth, parses, or extracts tokens—it runs the unmodified local binary using the user's native CLI authentication. For direct API-key Executors (if added), credentials remain managed at the Harness boundary rather than leaked into prompts or workspace files.
- Isolate all `cart`-managed agents from the host agent environment (while preserving native local CLI authentication / Zero Auth Ownership) so managed agents do not inherit ambient host-agent state or customizations and only receive capabilities explicitly provisioned by `cart` (exact isolation mechanisms to be defined in Milestone 3).
- Never let an Executor grade its own work. After a step finishes, the Harness first enforces formal contract boundaries on the host (confirming nothing outside allowed scope was touched and no symlink escape paths appeared) and then runs the Plan-declared external Oracle in a separate clean checkout of the candidate Snapshot.
- Only a passing Oracle locks in the new Snapshot and advances the graph. On failure, execute a bounded number of retries passing back only a compressed failure summary; once retries are exhausted, pause execution and return control to a human instead of guessing indefinitely.

## Open Architectural Questions

The following design questions are explicitly unresolved. Do NOT silently assume answers when designing specs or writing code; surface and align on them before working on affected components:

1. **Step granularity:** Balancing overly tiny Nodes (where specification and verification outweigh the change) against overly broad Nodes (where the black box has enough room to reintroduce chaos).
2. **Project overview for the planner:** Determining how much structural and relational project information belongs in the planning phase so generated graphs are realistic without bloating context before work begins.
