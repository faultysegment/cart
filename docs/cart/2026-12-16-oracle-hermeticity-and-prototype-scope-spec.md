# Specification: Oracle Execution, Non-Hermetic Checks & Prototype Scope

- **Date:** 2026-12-16
- **Status:** Approved
- **Target File:** `docs/cart/2026-12-16-oracle-hermeticity-and-prototype-scope-spec.md`
- **Scope:** Safe-by-default non-hermetic Oracle semantics (resolving Open Question #3 in [AGENTS.md](../../AGENTS.md)), retry failure summaries, and explicit scope boundaries for the initial **prototype** build.
- **Origin:** Migrated from historical `docs/superpowers/specs/2026-12-16-oracle-hermeticity-and-prototype-scope-design.md` (original date and body prose preserved).
- **Related ADRs:** `2026-12-18-boundary-checks-and-external-oracles` (see `docs/adr/` via `cart adr list` for current architecture and planned changes).

---

## Intent & Why

Running `cart` locally without containers means host-side checks can easily depend on live state, wall-clock time, network services, or local toolchain versions. If checks were cached by default, a single forgotten flag in an LLM-generated `plan.star` would silently poison `CART_EFFECT_CACHE` with stale passes and erode trust in reproducibility.

At the same time, our immediate goal is a **working prototype** (not a polished v1 release) that proves `cart`'s core thesis end-to-end on real repositories before investing in production packaging, mTLS PKI, or cross-OS polish.

---

## Goals, Non-Goals & Anti-Goals

### Goals
- Make every bare `cmd(...)` Oracle **non-hermetic by default** so caching never produces false hits.
- Provide an explicit opt-in Starlark wrapper (`hermetic(...)`) that declares environment inputs (`env_vars`, `toolchain` version probes) for deterministic `CART_EFFECT_CACHE` keys.
- Compress formal-boundary and Oracle failures into deterministic, fixed-budget failure summaries for bounded retries while storing full outputs in `blobs/<sha256>`.
- Define lean **prototype scope cuts** (Linux-first, simple TLS + bearer token for opt-in remote mode) so we can move cleanly into implementation planning.

### Non-Goals
- Full mTLS certificate authority / automated remote pairing UX in the prototype (simple TLS + static bearer token is sufficient for prototype remote testing).
- Native Windows `cartd` (ConPTY) or Windows MSVC DLL packaging for `cart-gui` during the prototype (Linux-first; architecture remains cross-platform compatible).
- Prematurely finalizing empirical Open Questions #1 (`step granularity`) and #2 (`project overview for the planner`) in [AGENTS.md](../../AGENTS.md)—these will be tuned by running the prototype on real tasks.

### Anti-Goals
- **No implicit cross-run caching of arbitrary shell commands:** Caching is strictly opt-in via `hermetic(...)`.
- **No raw megabyte log dumps into retry prompts:** Retries receive only a bounded deterministic failure summary plus any human hint.
- **No `@decorator` syntax in Starlark specs:** Standard Starlark (`go.starlark.net`) does not support Python `@decorator` syntax; wrappers are regular function calls.

---

## Approaches Considered

### Approach 1: Non-Hermetic by Default + Explicit `hermetic(...)` Wrapper *(Selected)*
Bare `cmd(...)` Oracles always execute fresh against a clean candidate worktree and record results only in `CART_EVENTS` (never in `CART_EFFECT_CACHE`). Authors explicitly opt repeatable checks into `CART_EFFECT_CACHE` via `hermetic(cmd(...), env_vars=[...], toolchain=[...])`.

- **Trade-offs:** Slightly more verbose for cacheable unit tests (one wrapper call, easily hidden inside a reusable Starlark template function).
- **Why selected:** Zero risk of LLM-generated plans silently poisoning the Effect Cache; directly anchors host `env_fingerprint` without requiring container image digests.

### Approach 2: Hermetic by Default + Opt-Out `hermetic=False` *(Rejected)*
Cache every `cmd(...)` automatically unless marked `hermetic=False`.

- **Trade-offs:** Less typing, but unsafe by default—a single omitted flag on a live/flaky/time-dependent check silently breaks trust in caching and reproducibility.

---

## Design Decisions

### 1. Safe-by-Default Non-Hermetic Oracles (Resolves Open Question #3) *(User Decision)*
- **Default (`cmd(...)`):** Treated as **non-hermetic**. Never read from or written to `CART_EFFECT_CACHE`; always executed fresh in a clean detached worktree of `CandidateSnapshot`, with outcome + full log blob SHA recorded in `CART_EVENTS`.
- **Opt-in caching (`hermetic(...)`):** Explicit Starlark function wrapper (since Starlark omits `@decorator` syntax):
  ```python
  # Default: non-hermetic (always runs fresh, no cross-run cache)
  oracle = cmd("pytest tests/e2e")

  # Explicit opt-in cacheable check with declared environment fingerprint
  oracle = hermetic(
      cmd("go test ./..."),
      env_vars = ["CGO_ENABLED"],
      toolchain = ["go version"],
  )
  ```
- **Effect Cache key (`CART_EFFECT_CACHE`):** `sha256(cmd + snapshot_tree_sha + runtime_os_arch + declared_env_vars + toolchain_probe_outputs)`.
- **Prefix replay interaction:** Editing `plan.star` and re-freezing replays unchanged upstream `NodeAccepted` records from `CART_REPLAY_INDEX` by default, with an explicit CLI/UI flag (`--revalidate` / `--no-replay`) when the user wants non-hermetic upstream checks re-executed.

### 2. Bounded Deterministic Retry Failure Summary *(Proposed Default)*
- Full Oracle stdout/stderr and full boundary reports are saved as immutable `blobs/<sha256>` files for GUI/CLI inspection.
- The next bounded retry receives **only** a deterministic compressed summary capped at a configurable budget (default ~4–8 KB):
  - For formal boundary failures: exact list of out-of-scope modified/created/deleted paths and rejected symlink escapes.
  - For Oracle failures: command, exit code, and bounded tail/failing lines from stdout/stderr, plus any explicit human note from `retry with hint`.

### 3. Prototype Scope Cuts *(User Decision + Proposed Defaults)*
We treat this initial build explicitly as a **prototype** to validate the core orchestration loop end-to-end:
- **Platform:** Linux-first (`cartd` + `cart` CLI in pure Go `CGO_ENABLED=0`, minimalist `cart-gui` in Rust GPUI + `libghostty-vt` on Vulkan). macOS/Windows packaging and native Windows ConPTY deferred post-prototype.
- **Control plane transport:** Transport-agnostic Protobuf/gRPC from day one; local Unix domain socket (`0600`) by default; opt-in remote TCP uses simple **TLS + static bearer token** (deferring mTLS CA/pairing ceremony).
- **Minimal vertical slice:**
  1. `cartd` + headless `cart` CLI (Starlark `eval` + static `join` validation → private bare Git worktrees + per-step exported branches → Embedded NATS JetStream Run Log/WorkQueues/KV → pluggable local `Runner` + formal `allow_write` + Oracle/hermetic cache → `gate` & human pause/PTY actions → gRPC API).
  2. Minimalist `cart-gui` (Rust GPUI + `libghostty-vt`: connect to `cartd`, view live DAG/Node statuses, `Approve & Freeze`, inspect logs/diffs, attach embedded `libghostty-vt` terminal to workflow-scoped PTYs).

---

## Left to the Builder

- Exact failure-summary truncation budget and test-output extractor heuristics (simple head+tail cap is sufficient for the prototype).
- Exact CLI flag names for `--no-replay` / `--revalidate` and bearer-token configuration file layout.
- Exact Protobuf service definitions in `proto/` (established in the implementation plan).
