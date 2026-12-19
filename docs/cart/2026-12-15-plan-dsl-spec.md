# Specification: Plan DSL & Execution Graph Compilation

- **Date:** 2026-12-15
- **Status:** Approved
- **Target File:** `docs/cart/2026-12-15-plan-dsl-spec.md`
- **Scope:** The pure functional Plan DSL syntax, core Snapshot-dataflow primitives, static validation rules, and compilation into a frozen Execution Graph.
- **Origin:** Migrated from historical `docs/superpowers/specs/2026-12-15-plan-dsl-design.md` (original date and body prose preserved).
- **Related ADRs:** `2026-12-18-starlark-plan-frozen-graph` (see `docs/adr/` via `cart adr list` for current architecture and planned changes).

---

## Intent & Why

In `cart`, an LLM planner translates a task into a **Plan** that a human reviews, edits, and approves before any untrusted Executor runs. Because the Plan is both **LLM-generated** and **human-reviewed/edited**, the DSL must optimize simultaneously for:

1. **High LLM accuracy & human readability:** Familiar Python-like syntax so models rarely emit syntax errors and humans can inspect and edit plans rapidly with clean diffs.
2. **Strict purity and termination:** No I/O, no external world access, no randomness, and no unbounded loops—guaranteeing that evaluating a Plan always terminates deterministically and folds into a finite Execution Graph.
3. **Pure functional Snapshot semantics:** Every transformation operates on an immutable copy of its input Snapshot; parallel branches never mutate shared state and always recombine through an explicit fan-in node.

---

## Goals, Non-Goals & Anti-Goals

### Goals
- Use the **Plan source as the single source of truth**; the compiled Execution Graph is a deterministic, read-only frozen artifact derived from it.
- Express reusable step templates, finite loops/comprehensions, sequential pipelines, and parallel tracks cleanly without copy-pasting.
- Represent the Execution Graph as pure functional dataflow over immutable `Snapshot` values rather than imperative graph mutation.
- Enforce explicit fan-in after parallel branches via two distinct primitives: a zero-LLM deterministic `join` (for statically disjoint write scopes) and an Executor+Oracle `merge` node (for overlapping or competing candidates).
- Catch graph errors (duplicate IDs, missing boundaries/oracles, overlapping `join` write scopes, unreachable nodes) statically during Plan evaluation before any Executor starts.

### Non-Goals
- Direct manual editing of the expanded Execution Graph (edits happen in the Plan source, which is re-evaluated into a fresh graph).
- General-purpose scripting, package imports, filesystem inspection, or network access inside Plans.
- Deciding `cart`'s implementation language, Snapshot storage backend, or Open Architectural Questions #1–#5 in [AGENTS.md](../../AGENTS.md).

### Anti-Goals
- **No implicit parallel merges:** Two parallel branches can never silently overwrite each other or trigger hidden runtime merges.
- **No imperative global graph builders:** Avoid hidden mutable state (e.g., `graph.add_node(...)`) that obscures dataflow and dependencies.
- **No arbitrary Python runtime inside `cart`:** Never rely on sandboxing CPython `eval`/`exec` for purity guarantees.

---

## Constraints

- Must uphold [AGENTS.md](../../AGENTS.md) Invariants 1–5 (deterministic control flow, pure Plan → frozen Execution Graph, cacheable effects, immutable Snapshots, external Oracles).
- Must remain compatible with a future Go or Rust implementation of `cart` (both have mature embedded Starlark runtimes: `go.starlark.net` and `starlark-rust`).

---

## Approaches Considered

### Approach 1: Embedded Starlark with Pure Snapshot-Dataflow API *(Selected)*
Use standard **Starlark** (the deterministic Python dialect from Bazel/Buck2) with `while` loops and recursion disabled, exposing only `cart`'s pure graph constructors (`node`, `join`, `merge`, oracle builders) and standard pure Starlark built-ins (`def`, `for`, comprehensions, `list`, `dict`, `struct`).

- **Trade-offs:** Lacks full Python features (`class`, `try/except`, stdlib imports) and custom operators like `|>`—all of which are desirable omissions for a pure Plan language. Ties `cart`'s implementation to ecosystems with a mature Starlark engine (notably Go or Rust).
- **Why selected:** Zero I/O, zero randomness, deterministic iteration, frozen values, guaranteed termination, and Python syntax already mastered by LLMs and developers without building and maintaining a custom parser/interpreter.

### Approach 2: Custom Minimal Python-Like DSL *(Rejected)*
Design a bespoke Python-indentation grammar, parser, static checker, and evaluator specifically for `cart`.

- **Trade-offs:** Total control over syntax, domain types, and error messages in any host language, but creates permanent parser/evaluator/tooling maintenance overhead and increases LLM syntax mistakes on subtle divergences from Python.

### Approach 3: Restricted CPython AST Subset *(Rejected)*
Parse real Python via `ast.parse` and execute a restricted subset inside CPython.

- **Trade-offs:** Native Python IDE/linter compatibility, but reliably sandboxing CPython against escapes, mutation, and nondeterminism is brittle and forces a CPython runtime dependency.

---

## Design Decisions

### 1. Plan as Single Source of Truth *(User Decision)*
Humans always edit the `.star` Plan source, never the expanded Execution Graph.
- `cart eval <plan.star>` deterministically compiles the Plan into:
  1. A **canonical Execution Graph IR** (machine-readable, content-hashed artifact frozen upon human approval), and
  2. A **human-readable preview** (DAG structure, per-node boundaries, executors, and oracles) for review before execution.
- Once approved, the Harness executes strictly the frozen graph digest (Invariant 2).

### 2. Pure Functional Dataflow Entrypoint & Primitives *(User Decision + Proposed API)*
A Plan defines a pure entrypoint `plan(root)` that accepts the initial immutable project `Snapshot` handle (`root`) and returns the target `Snapshot` handle representing the final desired state. Every primitive is pure and returns an immutable `Snapshot` handle (building the DAG structurally as an expression graph):

- **`node(...) -> Snapshot`** — Single untrusted Executor transformation over an immutable copy of `base`:
  - `id`: unique, deterministic string identifier (used in run logs, replay, and Effect keys).
  - `base`: input `Snapshot` handle.
  - `goal`: narrow task description for the Executor.
  - `inputs`: explicit read slice (paths/globs from `base`, plus optional upstream read-only artifacts).
  - `allow_write`: explicit write boundary (paths/globs the Executor is permitted to create, modify, or delete; empty list `[]` for read-only/analysis nodes).
  - `executor`: target harness identifier (matching an enabled harness from the [Executor Harnesses design](./2026-12-14-executor-harnesses-spec.md), with optional model/profile parameters).
  - `oracle`: objective external verification check gating acceptance of the candidate Snapshot.
  - `retries`: bounded non-negative integer retry limit on formal-boundary or Oracle failure.

- **`join(*snapshots) -> Snapshot`** — Deterministic, zero-LLM structural fan-in owned by the Harness:
  - Combines the filesystem deltas of two or more parallel branches derived from a common ancestor Snapshot.
  - **Static disjointness guarantee:** At `eval` time, the compiler verifies that the cumulative `allow_write` scopes of all joined branches since their lowest common ancestor are **provably disjoint**. The check is sound/conservative: if two glob/path patterns *could* match a common path, `eval` rejects `join` with an error instructing the author to narrow write scopes, sequence the steps, or use `merge`.
  - Because write scopes are disjoint (and read-only nodes have empty `allow_write`), `join` is a commutative, associative, total pure function with zero runtime merge conflicts.

- **`merge(...) -> Snapshot`** — Explicit semantic fan-in / candidate resolution node (Executor + Oracle):
  - Required whenever parallel branches have overlapping `allow_write` scopes OR represent competing candidates solving the same task (e.g., comparing outputs from two different Executors).
  - Takes `base` (reference Snapshot, typically the common ancestor) and `candidates=[snap_a, snap_b, ...]` (exposed to the Executor as read-only diffs/views alongside `inputs`), plus its own `id`, `goal`, `allow_write`, `executor`, `oracle`, and `retries`.
  - Produces a single verified `Snapshot` gated by formal boundaries and its own external Oracle.

- **`gate(id, base, prompt, inspect=[...]) -> Snapshot`** — Planned human checkpoint (zero LLM):
  - Suspends downstream execution (`awaiting_human`) until a human reviews the Snapshot diff and either approves, applies manual edits via a scoped PTY shell and approves, or rejects into a Plan revision with prefix replay (see [Human Intervention & Gates design](./2026-12-15-human-intervention-and-gates-spec.md)).

- **Oracle builders (minimal core):**
  - Declarative pure constructors `cmd(command, ...)` (non-hermetic by default; never cross-run cached), `hermetic(oracle, env_vars=[...], toolchain=[...])` (explicit opt-in to `CART_EFFECT_CACHE` with declared environment fingerprint), and combinators such as `all_of(...)` (see [Oracle, Non-Hermetic Checks & Prototype Scope](./2026-12-16-oracle-hermeticity-and-prototype-scope-spec.md)).

### 3. Example Plan Sketch
```python
def plan(root):
    def impl_pkg(snap, pkg, goal):
        return node(
            id = "impl-" + pkg,
            base = snap,
            goal = goal,
            inputs = [pkg + "/**", "shared/types/**"],
            allow_write = [pkg + "/**"],
            executor = "copilot",
            oracle = cmd("go test ./" + pkg + "/..."),
            retries = 2,
        )

    # Parallel branches from immutable copies of `root`
    auth    = impl_pkg(root, "pkg/auth",    "Add token validation")
    billing = impl_pkg(root, "pkg/billing", "Add invoice webhook")

    # Zero-LLM pure join (statically proven disjoint allow_write)
    combined = join(auth, billing)

    # Competing candidates for a sensitive refactor, resolved by explicit merge
    wire_a = node(
        id = "wire-claude",
        base = combined,
        goal = "Wire auth and billing into cmd/server",
        inputs = ["cmd/server/**", "pkg/auth/**", "pkg/billing/**"],
        allow_write = ["cmd/server/**"],
        executor = "claude",
        oracle = cmd("go test ./..."),
        retries = 2,
    )
    wire_b = node(
        id = "wire-codex",
        base = combined,
        goal = "Wire auth and billing into cmd/server",
        inputs = ["cmd/server/**", "pkg/auth/**", "pkg/billing/**"],
        allow_write = ["cmd/server/**"],
        executor = "codex",
        oracle = cmd("go test ./..."),
        retries = 2,
    )

    return merge(
        id = "select-wire",
        base = combined,
        candidates = [wire_a, wire_b],
        goal = "Select the cleaner wiring implementation or combine their strongest parts",
        inputs = ["cmd/server/**"],
        allow_write = ["cmd/server/**"],
        executor = "copilot",
        oracle = cmd("go test -race ./..."),
        retries = 1,
    )
```

### 4. Static Validation & Safety Bounds at `eval` Time *(Proposed Defaults)*
Evaluating a Plan MUST enforce all of the following before producing a valid Execution Graph:
1. **Termination & resource ceiling:** Starlark `while` and recursion disabled; additionally enforce a deterministic execution step/fuel cap and maximum expanded Node count to prevent combinatorial blowup in nested `for` loops.
2. **Unique deterministic IDs:** Every reachable `node`, `merge`, and `gate` must have a unique, non-empty `id`.
3. **Complete contracts:** Every `node` and `merge` must specify non-empty `goal`, explicit `allow_write` (list of patterns, possibly empty for read-only), `executor`, `oracle`, and bounded `retries`; every `gate` must specify a non-empty `prompt`.
4. **Sound `join` disjointness:** All branches passed to `join` must share a common ancestor and have statically provably disjoint cumulative `allow_write` patterns.
5. **No silent dead nodes:** Any `node`/`merge`/`gate` constructed during `plan(root)` that is not reachable from the returned target Snapshot fails validation (preventing accidental dropped steps in LLM-generated plans).

---

## Left to the Builder

- Choice of embedded Starlark runtime (`go.starlark.net` vs `starlark-rust`), tied to the upcoming tech-stack decision.
- Exact canonical serialization schema (e.g., canonical JSON + SHA-256 digest) for the frozen Execution Graph IR and human-readable DAG preview formatting.
- Exact glob-disjointness algorithm (e.g., normalized path prefix trees / conservative finite-automaton intersection) and path normalization rules (rejecting `..` traversal or absolute paths).
- Exact representation of read-only candidate diffs/views exposed to a `merge` node's workspace.
- Optional future deterministic selector combinators (e.g., selecting the first passing candidate by Oracle score) if needed beyond `join` and `merge`.
