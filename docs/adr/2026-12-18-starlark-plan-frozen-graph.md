---
title: Pure Starlark Plan Compiled to a Frozen Execution Graph
status: implemented
date: 2026-12-18
approved_at: 2026-12-18T18:15:55Z
implemented_at: 2026-12-18T18:15:55Z
---

# Pure Starlark Plan Compiled to a Frozen Execution Graph

## Context

In `cart`, control flow belongs to deterministic harness code rather than an open-ended agent loop (`2026-12-18-deterministic-harness-owns-control-flow`). Before any untrusted Executor touches a repository, a task must be translated into a finite, inspectable plan that a human can review, edit, and approve.

Because Plans are both LLM-authored and human-reviewed, the Plan representation must satisfy four competing pressures simultaneously:

- **Readability and LLM accuracy:** Familiar syntax that models generate reliably and humans diff and edit quickly.
- **Reuse without copy-paste:** Support for step templates, bounded iteration, and parallel tracks across multiple packages or targets.
- **Strict purity and termination:** Evaluating a Plan must perform zero I/O, observe no external state or randomness, and always terminate deterministically.
- **Explicit dataflow and immutability:** Every step must operate over immutable Snapshots with explicit boundaries, and once approved the execution structure must be frozen so the Harness cannot deviate autonomously.

## Decision

`cart` represents Plans as pure functional programs in a restricted subset of **Starlark**, evaluated inside `cartd` into a canonical, content-hashed **Execution Graph (`GraphIR`)** that is previewed for human review and frozen upon approval.

### Restricted Pure Starlark Runtime

- Plans are `.star` files executed by an embedded pure-Go Starlark interpreter (`go.starlark.net`, upholding `2026-12-18-self-contained-pure-go-stack`).
- `while` loops and recursion are disabled at parse/eval time, and no module `load()` handler, filesystem access, network access, clock, or randomness is exposed.
- Evaluation runs under deterministic execution-step and maximum expanded-node ceilings so nested `for` loops or comprehensions cannot trigger unbounded expansion.
- The `.star` Plan source is the single source of truth; humans edit the Plan source and re-evaluate it rather than hand-editing the compiled graph.

### Functional Snapshot-Dataflow Entrypoint and Primitives

Every Plan file defines `def plan(root):`, which accepts an opaque immutable `snapshot` handle representing the initial project state (`root`) and returns the `snapshot` handle representing the target final state. Alongside standard pure Starlark built-ins (`def`, `for`, comprehensions, lists, dicts), `cart` predeclares only pure graph and Oracle constructors:

- **`node(...) -> snapshot`:** Declares an untrusted Executor transformation over an immutable `base` Snapshot with required `id`, `goal`, explicit `allow_write` list (empty for read-only steps), `executor`, and `oracle`, plus optional `inputs`, non-negative `retries`, and `adrs` references (`2026-12-18-adr-lifecycle-and-enforcement`).
- **`join(*snapshots, id?) -> snapshot`:** Declares a deterministic, zero-LLM structural fan-in combining two or more distinct parallel branch Snapshots (passed variadically or as a single list/tuple) derived from a common ancestor.
- **`merge(...) -> snapshot`:** Declares an explicit Executor+Oracle semantic fan-in taking a `base` Snapshot and two or more `candidates`, required when parallel branches have overlapping write scopes or represent competing attempts.
- **`gate(id, base, prompt, inspect?) -> snapshot`:** Declares a zero-LLM planned human checkpoint (`2026-12-18-human-gates-and-intervention`).
- **Declarative Oracle constructors:** `cmd(command)` (non-hermetic by default), `hermetic(oracle, env_vars?, toolchain?)` (explicit caching opt-in with sorted environment/toolchain declarations), and `all_of(*oracles)` (composite verification check, hermetic only if all children are hermetic; see `2026-12-18-boundary-checks-and-external-oracles`).

### Static Validation at Evaluation Time

Plan evaluation fails fast before any Executor runs unless every static invariant holds:

- **Valid, unique, ref-safe IDs:** Every node ID must be non-empty, distinct from `root`, unique across the graph, free of forbidden Git ref characters/sequences, and free of `/` prefix collisions with sibling node IDs (required for per-step exported branches in `2026-12-18-git-snapshot-backend`).
- **Complete contracts and normalized paths:** Required step fields must be non-empty, `retries` non-negative, and all `inputs`, `allow_write`, and `inspect` patterns normalized to repository-relative paths—rejecting empty strings, absolute paths, backslashes, NUL bytes, `.`, and `..` traversals.
- **Acyclic reachability with no silent dead steps:** Every node constructed during `plan(root)` must be reachable from the returned target Snapshot with no cycles or unknown snapshot references.
- **Sound static `join` disjointness:** For each `join`, evaluation computes the nearest common ancestor (LCA) of all parent branches and conservatively checks every pair of cumulative post-LCA `allow_write` patterns. The overlap checker never produces a false negative; if two patterns could match a common path, evaluation fails and directs the author to narrow `allow_write`, sequence the steps, or use `merge`.

### Content-Hashed `GraphIR`, Human Review, and Freezing

- Successful evaluation produces a topologically ordered `GraphIR` whose deterministic SHA-256 `digest` hashes the canonical JSON serialization of the ordered graph, together with a human-readable DAG preview (`cart eval`, `cart run`, and the `EvalPlan` RPC).
- `cart run` previews the evaluated graph and runs pre-flight checks without executing until explicitly approved (`--approve`).
- `ApproveAndStartRun` re-evaluates the Plan source, enforces that the resulting digest matches the reviewed `expected_digest` (preventing drift between review and launch), and persists the `GraphIR` as an immutable `PlanFrozen` event in the run log (`2026-12-18-embedded-nats-runlog-and-cache`).
- Once frozen, the Harness executes strictly that graph digest and cannot add, remove, or reorder nodes autonomously. Changing graph topology requires editing the `.star` Plan source and starting a new run.

## Consequences

### Positive

- **Predictable compilation:** Plan evaluation is pure, deterministic, and terminating; identical `.star` source always yields the exact same `GraphIR` and SHA-256 digest.
- **High authoring ergonomics:** Pythonic Starlark syntax allows reusable step factories and parallel fan-out with minimal boilerplate while remaining easy for both LLMs to emit and humans to audit.
- **Shift-left error detection:** Dead nodes, malformed boundaries, invalid Git ref IDs, and unsafe parallel `join` overlaps are caught statically during `eval` before any model call or worktree is created.
- **Tamper-evident approval boundary:** Binding execution to the reviewed `GraphIR` digest guarantees that what the human inspected is exactly what the Harness executes.

### Negative and Constraints

- **No dynamic repository introspection inside Plans:** Plans cannot inspect the filesystem, read files, or run commands during evaluation; codebase discovery must occur before planning.
- **Conservative `join` rejection:** Because static glob overlap checking prioritizes soundness over completeness, complex wildcard patterns that happen to touch disjoint files at runtime can still be rejected by `join`, requiring narrower `allow_write` scopes, sequential ordering, or an explicit `merge`.
- **No in-place graph mutation:** Adjusting dependencies or adding steps mid-run is impossible by design; the human must revise the `.star` Plan and start a new run (relying on prefix replay in `2026-12-18-embedded-nats-runlog-and-cache` to avoid redoing unchanged upstream nodes).

## Alternatives Considered

- **Custom minimal Python-like DSL:** Rejected. While a bespoke grammar would provide full control over syntax and domain types, it introduces ongoing parser, evaluator, and tooling maintenance overhead and increases LLM syntax mistakes wherever it diverges from Python.
- **Restricted CPython AST subset:** Rejected. Sandboxing CPython against escapes, mutation, and ambient nondeterminism is brittle, and embedding or requiring a CPython runtime conflicts with `cart`'s self-contained pure-Go architecture (`2026-12-18-self-contained-pure-go-stack`).
- **Imperative graph builder or static YAML/JSON manifests:** Rejected. Imperative APIs (such as `graph.add_node(...)`) rely on hidden mutable state that obscures Snapshot dataflow, whereas static data formats cannot express reusable step templates or bounded repetition without error-prone copy-pasting.
- **Implicit runtime merges or direct editing of expanded graphs:** Rejected. Implicit merges hide conflict resolution from review and weaken deterministic control flow, while editing expanded graphs breaks the `.star` Plan as the single source of truth.

## References

- `docs/superpowers/specs/2026-12-15-plan-dsl-design.md` — original Plan DSL and Execution Graph compilation design specification.
- `cartd/internal/plan/eval.go` — embedded Starlark evaluator, predeclared graph/oracle constructors, and static validation rules.
- `cartd/internal/plan/ir.go` — `GraphIR` and `NodeIR` definitions, canonical SHA-256 digest computation, and human-readable preview rendering.
- `cartd/internal/plan/glob.go` — repository-relative path/glob normalization and conservative static overlap checker for `join` validation.
- `proto/cart/v1/cart.proto` — `EvalPlan`, `PreflightPlan`, and `ApproveAndStartRun` RPC definitions and `GraphIR` protocol messages.
- `cartd/internal/rpc/server.go` — daemon plan evaluation and `expected_digest` verification before starting a run.
- `cartd/internal/engine/orchestrator.go` — persisting the approved `GraphIR` via the immutable `PlanFrozen` event.
- `cartd/cmd/cart/main.go` — `cart eval` and `cart run --approve` review-and-freeze CLI workflow.
