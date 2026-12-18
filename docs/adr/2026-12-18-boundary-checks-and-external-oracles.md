---
title: Host-Side Boundary Checks and External Oracles
status: implemented
date: 2026-12-18
approved_at: 2026-12-18T18:15:55Z
implemented_at: 2026-12-18T18:15:55Z
---

# Host-Side Boundary Checks and External Oracles

## Context

`cart` treats every Executor as an untrusted black-box transformer operating inside an isolated attempt workspace (`2026-12-18-untrusted-executors-and-runners`, `2026-12-18-git-snapshot-backend`). Even a well-intentioned coding agent can edit files outside its assigned scope, introduce symlinks that escape the repository root, leave untracked artifacts in its working tree, or declare success without passing objective verification.

Because `cart` runs locally without containers (`2026-12-18-self-contained-pure-go-stack`), host-side verification commands can also depend implicitly on live services, wall-clock time, environment variables, or local toolchain versions. Caching arbitrary shell commands by default would allow a single omitted flag in an authored or model-generated `plan.star` to poison `CART_EFFECT_CACHE` with stale passes.

At the same time, formal containment must be enforced before executing any candidate code, failed attempts need deterministic feedback without flooding retry prompts with megabyte logs, and failures must escalate cleanly to a human rather than looping indefinitely.

## Decision

Executors never grade their own work. Every `node` and `merge` attempt—including human hand-completion of a paused step (`2026-12-18-human-gates-and-intervention`)—must pass a deterministic two-stage host-side verification pipeline before its candidate Snapshot can advance the Execution Graph (`2026-12-18-deterministic-harness-owns-control-flow`).

### Stage 1: Formal Host-Side Boundary Checks

After an attempt finishes, the Harness captures the workspace into an immutable candidate Git tree in `cartd`'s private bare store. Before any Oracle runs, the Harness enforces formal boundaries purely on the host by diffing the immutable base and candidate Git trees with rename detection disabled:

- **Hidden-ADR collision rejection:** During filtered capture, hidden ADR files are transparently restored from the base tree; any Executor write that collides with a hidden ADR path immediately fails the boundary stage.
- **`allow_write` enforcement:** Every added, modified, or deleted path must match at least one normalized repository-relative glob pattern in the node's `allow_write` list. Patterns reject absolute paths, backslashes, NUL bytes, and parent (`..`) traversal segments.
- **Symlink-escape prevention:** Every newly created or modified symlink in the candidate tree—and any symlink chain whose resolution traverses a changed symlink—is resolved purely against the candidate tree. Absolute targets, backslash targets, paths traversing above the workspace root, and symlink loops or chains exceeding 40 hops are rejected.
- **ADR trust boundaries:** Any change touching `docs/adr` is checked host-side against the structural validity and immutability rules in `2026-12-18-adr-lifecycle-and-enforcement`.

If any formal boundary check fails, the candidate Snapshot is rejected immediately and the Oracle is never run.

### Stage 2: External Oracles in a Clean Checkout

Every `node` and `merge` step requires a Plan-declared external Oracle (`2026-12-18-starlark-plan-frozen-graph`), constructed from `cmd(...)`, `all_of(...)`, and optionally `hermetic(...)`. Once boundary checks pass:

- **Clean candidate checkout:** The Harness creates a history-free orphan commit from the full candidate tree (including restored hidden ADRs) and checks it out into a fresh, separate detached worktree dedicated to Oracle execution, removing that worktree afterward. Oracles never run inside the Executor's workspace.
- **Scrubbed subprocess execution:** Each command runs through the pluggable `Runner` (`sh -c <command>`) with a scrubbed environment containing safe baseline developer variables plus only explicitly declared `env_vars`, preventing daemon secrets from leaking into verification commands.
- **Sequential composite checks:** Composite `all_of(...)` Oracles evaluate child checks in declared order and fail fast on the first failing child.
- **Strict graph advancement:** An Oracle passes only on exit code `0`. Only a candidate that passes both formal boundary checks and its external Oracle is recorded as an accepted Snapshot (`EventNodeAccepted`), exported as a per-step Git branch, indexed for prefix replay, and permitted to unblock downstream nodes. Failed candidates are discarded.

### Safe-by-Default Non-Hermetic Semantics and Opt-In Caching

- **Non-hermetic default:** Bare `cmd(...)` Oracles are non-hermetic by default. They never read from or write to `CART_EFFECT_CACHE`; they always execute fresh against the clean candidate worktree, while recording their outcome and full output blob SHA in `CART_EVENTS` (`2026-12-18-embedded-nats-runlog-and-cache`).
- **Explicit `hermetic(...)` opt-in:** Authors opt repeatable checks into `CART_EFFECT_CACHE` by wrapping a command or `all_of(...)` expression in `hermetic(oracle, env_vars=[...], toolchain=[...])`, which applies recursively to child checks. Because Starlark omits `@decorator` syntax, `hermetic(...)` is a regular function wrapper.
- **Deterministic effect keys:** Hermetic cache keys are `sha256` digests over the command string, candidate tree SHA, runtime `GOOS/GOARCH`, sorted declared `env_vars` values, and sorted outputs of declared `toolchain` probe commands executed under the same scrubbed environment.
- **Clean cache writes:** Cache entries are written only for `hermetic(...)` checks that complete normally (never on context cancellation or runner errors).
- **Forced revalidation:** Starting a run with `revalidate` (`cart run --revalidate`) bypasses both prefix replay and `CART_EFFECT_CACHE` lookups so checks re-execute fresh.

### Bounded Retries and Compressed Failure Summaries

- **Full logs in blobs:** Full Executor and Oracle outputs are stored immutably in the content-addressed blob store (`blobs/<sha256>`) for human inspection.
- **Fixed-budget failure summaries:** On boundary or Oracle failure, the Harness constructs a deterministic, byte-capped failure summary (4096 bytes by default). Boundary summaries enumerate exact out-of-scope paths and symlink or ADR violations; Oracle summaries carry the exit code, command, optional human hint, and a byte-capped tail of combined stdout/stderr.
- **Finite retry budget:** The pure state reducer decrements the node's declared `retries` count (default `0` when omitted) and dispatches a fresh attempt carrying only the compressed failure summary. Runner errors follow the same retry budget.
- **Human escalation:** An explicit `CART_BLOCKED:` marker pauses the node immediately (`paused_blocked`) without consuming retries. Once retries are exhausted, the node enters `paused_failed` and returns control to a human (`2026-12-18-human-gates-and-intervention`) rather than retrying indefinitely.

## Consequences

- **High trust in accepted Snapshots:** Downstream nodes and exported branches can rely on both file-scope containment and objective verification having passed on an untampered candidate tree.
- **No silent cache poisoning:** Unmarked live, flaky, or environment-sensitive checks never pollute `CART_EFFECT_CACHE`, while repeatable builds and unit tests can still memoize via reusable Starlark helpers wrapping `hermetic(...)`.
- **Clean retry context without losing diagnostics:** Retries stay free of megabyte log dumps while complete raw outputs remain addressable in `blobs/<sha256>` through CLI and TUI views.
- **Operational overhead:** Every verified attempt pays for provisioning and removing a clean Oracle worktree, and authors must explicitly declare `env_vars` and `toolchain` probes to opt into hermetic caching.
- **Uniform enforcement across manual fixes:** Human hand-completions of `node` and `merge` steps are gated by the exact same boundary and Oracle checks, preserving invariants during manual recovery.

## Alternatives Considered

- **Hermetic-by-default caching with opt-out (`hermetic=False`):** Rejected because local host checks frequently depend on wall-clock time, network services, or undeclared tools; omitting a single opt-out flag in a plan would silently serve stale cached passes and undermine trust.
- **Running Oracles inside the Executor's workspace or accepting Executor self-reports:** Rejected because an untrusted Executor can leave untracked files, alter workspace state, or misreport check results; verifying a captured Git tree in a separate clean checkout eliminates workspace coupling.
- **Passing raw failure logs into retries or permitting unbounded retries:** Rejected because unbounded logs bloat retry prompts and degrade recovery quality, while unbounded retry loops waste compute instead of escalating to human judgment.
- **Python-style `@hermetic` decorators in `plan.star`:** Rejected because standard Starlark (`go.starlark.net`) does not support `@decorator` syntax; a regular `hermetic(...)` wrapper function works natively and composes cleanly inside Starlark templates.

## References

- `cartd/internal/snapshot/boundary.go` — host-side `allow_write`, symlink-escape, and ADR boundary verification against Git trees
- `cartd/internal/runner/oracle.go` — external Oracle evaluation, `all_of` fail-fast execution, scrubbed environment, and `hermetic(...)` effect-cache keying
- `cartd/internal/runner/summary.go` — deterministic fixed-budget boundary and Oracle failure summary formatting
- `cartd/internal/runner/runner.go` — scrubbed subprocess environment construction and pluggable `Runner` execution
- `cartd/internal/plan/eval.go` — Starlark `cmd(...)`, `hermetic(...)`, and `all_of(...)` Oracle constructors
- `cartd/internal/plan/glob.go` — repository-relative path normalization and `allow_write` glob matching
- `cartd/internal/engine/orchestrator.go` — post-capture boundary check ordering, clean Oracle worktree provisioning, and human hand-completion verification
- `cartd/internal/engine/reducer.go` — pure retry-budget accounting, `paused_failed` escalation, and `EventNodeAccepted` graph advancement
- `proto/cart/v1/cart.proto` — `OracleSpec` schema and `ApproveAndStartRunRequest.revalidate` control-plane flag
- `docs/superpowers/specs/2026-12-16-oracle-hermeticity-and-prototype-scope-design.md` — original design rationale for non-hermetic-by-default Oracles and bounded failure summaries
