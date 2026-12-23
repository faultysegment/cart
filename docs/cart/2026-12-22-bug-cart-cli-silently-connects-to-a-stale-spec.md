# Specification: Fail-Closed Enforcement of Explicit `ExecutionMode` Across Client, TUI, and Daemon

- **Date:** 2026-12-22
- **Status:** Approved
- **Target File:** `docs/cart/2026-12-22-bug-cart-cli-silently-connects-to-a-stale-spec.md`
- **Related ADRs:** `2026-12-19-agent-isolated-run`, `2026-12-18-daemon-client-grpc-protocol`, `2026-12-18-deterministic-harness-owns-control-flow`, `2026-12-18-boundary-checks-and-external-oracles`, `2026-12-18-interactive-pty-workflows-and-tui`

---

## 1. Problem Statement & Root Cause

### 1.1 Observed Incident

After rebuilding `cart` and `cartd` with Milestone 3 (fail-closed OCI container isolation by default per `2026-12-19-agent-isolated-run`), running `plan.star` via the rebuilt `cart` CLI connected to an older, still-running pre-Milestone-3 `cartd` on the Unix socket (`/run/user/1000/cart/cartd.sock`). Because the older daemon predated `ExecutionMode`, it evaluated and froze `run-20261221-220756-1f6b95fd` with `mode=""` (`EXECUTION_MODE_UNSPECIFIED`) on every node, skipped sandbox preflight entirely even though `cart-sandbox:local` did not exist locally, and executed all nodes directly on the host.

When `cartd` was restarted mid-run with the new Milestone 3 binary, `RecoverRuns()` resumed the remaining node (`verify-docs`) directly on the host as well. Meanwhile, the TUI displayed `[ISO]` badges for nodes whose mode was `EXECUTION_MODE_UNSPECIFIED`, and `cart status` displayed `mode=-` (indistinguishable from `join`/`gate` nodes).

### 1.2 Root Architectural Invariant Violation

The incident exposed a split-brain violation of Milestone 3's fail-closed `ExecutionMode` invariant whenever an executable step (`NODE` or `MERGE`) has an empty or unspecified mode (`""` / `EXECUTION_MODE_UNSPECIFIED`):

1. **Client and UI assumed empty `mode` meant `isolated`:**
   - `cartd/internal/tui/view.go` (`effectiveNodeMode`) fell through to `cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED` when both `NodeState.Mode` and `NodeSpec.Mode` were `EXECUTION_MODE_UNSPECIFIED`, rendering `[ISO]` in the TUI for nodes that actually executed on the host.
   - `cartd/internal/plan/ir.go` (`formatNodeModePreview`) substituted `ModeIsolated` whenever `n.Mode == ""`, displaying `mode=isolated` in `GraphIR.Preview()`.
   - `cartd/cmd/cart/main.go` (`runCmdEval`, `postPlanEvalCheck`, `runCmdRun`) and `cartd/internal/tui/model.go` (`planEvaluatedMsg`, `planSynthesizedMsg`) accepted `EvalPlan` / `SynthesizePlan` responses containing executable `NODE`/`MERGE` specs with `EXECUTION_MODE_UNSPECIFIED` without failing closed.
   - `cartd/cmd/cart/main.go` (`formatNodeExecutionMode`) rendered `EXECUTION_MODE_UNSPECIFIED` as `mode=-` even on `NODE`/`MERGE` steps, hiding the missing mode.
2. **Engine and runner assumed empty `mode` meant `unisolated` (host execution):**
   - `cartd/internal/engine/preflight.go` (`PreflightPlan`, `preflightSandbox`) skipped sandbox preflight for any `NODE`/`MERGE` whose `Mode != plan.ModeIsolated`, allowing `Mode == ""` through without error.
   - `cartd/internal/engine/orchestrator.go` (`StartRun`, `RecoverRuns`, `executeNodeCommand`, `runOracleForNode`) branched on `nodeIR.Mode == plan.ModeIsolated` and silently fell into the `else` host-execution path when `nodeIR.Mode == ""`.
   - `cartd/internal/runner/oracle.go` (`normalizeExecContext`) silently rewrote `execCtx.Mode == ""` to `plan.ModeUnisolated`.

### 1.3 Invariant Restored by This Specification

> **Explicit ExecutionMode Invariant:** Every executable `NODE` and `MERGE` step in an evaluated `GraphIR` MUST carry an explicit `ExecutionMode` (`isolated` or `unisolated`). Empty (`""`), `EXECUTION_MODE_UNSPECIFIED`, or unrecognized modes MUST NEVER be assumed to mean `isolated` by any client/UI/preview layer and MUST NEVER fall back to `unisolated` host execution in any engine/runner layer. All evaluation, preflight, start, recovery, execution, and oracle paths MUST fail closed on unspecified or invalid modes, while historical read-only status/TUI views MUST render them explicitly as unspecified (`[UNSP]` / `mode=unspecified`).

---

## 2. Requirements & Design Decisions

| Decision Area | Selected | Alternatives Rejected & Why |
| --- | --- | --- |
| **Root fix strategy** | Enforce the fail-closed `ExecutionMode` invariant end-to-end across client, TUI, `plan/ir`, `engine`, and `runner/oracle`. | Adding a new `GetDaemonInfo` RPC, binary SHA-256 checks in `connect()`, `Shutdown` RPC, and `cart daemon` CLI subcommands adds protocol/CLI surface area not needed during active development; enforcing the `ExecutionMode` invariant directly closes both the stale-daemon isolation bypass and the client/engine split-brain with zero proto churn. |
| **Client-side validation on `EvalPlan` / `SynthesizePlan`** | Fail closed whenever any `NODE` or `MERGE` in `GraphIR.Nodes` has `mode != ISOLATED && mode != UNISOLATED`. Include an actionable error naming the node ID(s) and noting that the running `cartd` may be outdated and need restarting. | Silently accepting `EXECUTION_MODE_UNSPECIFIED` lets a stale pre-Milestone-3 `cartd` bypass sandbox preflight and freeze host runs. |
| **Mid-run crash recovery (`RecoverRuns`) & `executeNodeCommand` for `mode == ""`** | Fail closed: immediately block the node (`EventAttemptBlocked` → `StatusPausedBlocked`, run transitions to `RunPaused`) with a clear error refusing host execution, instead of executing on the host or spinning in a JetStream NAK loop. | Allowing `mode == ""` to finish on the host during `RecoverRuns()` violates the invariant that a Milestone 3 `cartd` never executes on the host unless `mode == "unisolated"` was explicitly recorded. |
| **Historical display labels in TUI, CLI, and Preview** | Use `unspecified` / `[UNSP]` (`[UNSP]` warning-styled badge in TUI, `mode=unspecified` in `cart status` and `GraphIR.Preview()`). Keep no badge / `mode=-` for `JOIN` and `GATE`. | Using "legacy" labels (`[LEGACY]`, `mode=legacy[HOST]`) accumulates vague "legacy" terminology over time and over-claims host execution even for runs blocked before running. |
| **Starlark authoring default (`plan.star` & `SingleTaskSpec`)** | Preserve existing Starlark evaluation and synthesis defaults: omitting `mode` in `plan.star` or `SingleTaskSpec` evaluates to explicit `plan.ModeIsolated` in `GraphIR`. | Removing the Starlark DSL default would break `2026-12-19-agent-isolated-run` ("`isolated` is the default mode for all autonomous execution runs"). The invariant governs `GraphIR` and wire/runtime boundaries *after* evaluation. |

---

## 3. Scope & Non-Goals

### 3.1 In Scope

1. **Plan IR (`cartd/internal/plan/ir.go`):** Explicit `ExecutionMode` validation helpers and truthful `GraphIR.Preview()` formatting (`mode=unspecified` when `n.Mode == ""`, never `mode=isolated`).
2. **Shared Proto Validation (`cartd/internal/rpc/`):** Single shared `ValidateGraphExecutionModes(*cartv1.GraphIR) error` helper used by both CLI and TUI clients.
3. **Engine Preflight, Start, Recovery, Execution, and Oracle (`cartd/internal/engine/preflight.go`, `cartd/internal/engine/orchestrator.go`):** Strict fail-closed enforcement on `PreflightPlan`, `StartRun`, `RecoverRuns`, `executeNodeCommand`, and `runOracleForNode`.
4. **Runner Oracle Normalization (`cartd/internal/runner/oracle.go`):** Remove silent empty-mode fallback to `ModeUnisolated` in `normalizeExecContext`.
5. **Headless CLI (`cartd/cmd/cart/main.go`):** Client-side validation of `EvalPlan`/`SynthesizePlan` responses in `runCmdEval`, `postPlanEvalCheck`, and `runCmdRun`, plus accurate `formatNodeExecutionMode` output in `cart status`.
6. **Interactive TUI (`cartd/internal/tui/model.go`, `cartd/internal/tui/view.go`):** Client-side validation of `planEvaluatedMsg`/`planSynthesizedMsg`, removing the `EXECUTION_MODE_ISOLATED` fallback in `effectiveNodeMode`, and rendering warning-styled `[UNSP]` in `renderNodesPane`.
7. **Unit & Integration Tests:** Targeted tests across `plan`, `rpc`, `runner`, `engine`, `cmd/cart`, and `tui` proving every fail-closed path and UI label.

### 3.2 Non-Goals

- **No Protobuf/gRPC schema changes:** Do NOT modify `proto/cart/v1/cart.proto` or regenerate `cartd/gen/proto/go/`.
- **No daemon freshness handshake or binary hashing:** Do NOT add `GetDaemonInfo` / `Shutdown` RPCs or modify `connect()` in `cartd/cmd/cart/main.go` to hash binaries or restart `cartd`.
- **No new CLI subcommands:** Do NOT add `cart daemon status|stop|restart` or `cart version`.
- **No changes to Starlark DSL defaults:** `node(...)` / `merge(...)` in `plan.star` and `SynthesizeSingleTask` MUST continue defaulting omitted `mode` to `plan.ModeIsolated` during evaluation/synthesis.
- **No ADR modifications:** Existing files under `docs/adr/` and `docs/cart/` are immutable; no new ADR is required because this change strictly enforces existing implemented ADR `2026-12-19-agent-isolated-run`.

---

## 4. Detailed Specification by Subsystem

### 4.1 Plan IR (`cartd/internal/plan/ir.go`)

1. **Add `ExecutionMode.IsValid()`:**
   ```go
   // IsValid reports whether m is an explicit, supported execution mode ("isolated" or "unisolated").
   func (m ExecutionMode) IsValid() bool {
       return m == ModeIsolated || m == ModeUnisolated
   }
   ```
2. **Add `(*GraphIR).ValidateExecutionModes() error`:**
   - Iterates over `g.Order` (deterministic graph order).
   - For each node `n := g.Nodes[id]` where `n.Kind == KindNode || n.Kind == KindMerge`:
     - If `!n.Mode.IsValid()`, collects `n.ID` (with formatted mode, e.g. `fmt.Sprintf("%s (mode=%q)", n.ID, n.Mode)`).
   - If any invalid/empty executable nodes exist, returns an explicit error:
     `execution mode validation failed: node(s) [...] have unspecified or invalid execution mode (expected "isolated" or "unisolated")`.
   - `KindJoin` and `KindGate` nodes are unaffected (`n.Mode == ""` remains valid for them).
3. **Fix `formatNodeModePreview(n NodeIR)` (`cartd/internal/plan/ir.go:143-159`):**
   - Remove the `if mode == "" { mode = ModeIsolated }` fallback completely.
   - Format explicitly:
     - `ModeIsolated` → `mode=isolated` (+ ` image=<img>` if `n.Image != ""`)
     - `ModeUnisolated` → `mode=unisolated [HOST]`
     - `""` → `mode=unspecified` (+ ` image=<img>` if `n.Image != ""`)
     - Any other unrecognized string → `mode=<raw>` (+ ` image=<img>` if `n.Image != ""`)

### 4.2 Shared Client Proto Validation (`cartd/internal/rpc/`)

Add a pure helper function in `cartd/internal/rpc/` (e.g. `validate.go` or `client.go`) shared by both `cartd/cmd/cart` and `cartd/internal/tui`:

```go
// ValidateGraphExecutionModes verifies that every executable NODE or MERGE in g
// specifies an explicit ExecutionMode (ISOLATED or UNISOLATED).
func ValidateGraphExecutionModes(g *cartv1.GraphIR) error
```

- If `g == nil`: return `fmt.Errorf("daemon returned empty graph; refusing to proceed")`.
- Iterate through `g.GetNodes()` in slice order.
- For every `n` where `n.GetKind() == cartv1.NodeKind_NODE_KIND_NODE || n.GetKind() == cartv1.NodeKind_NODE_KIND_MERGE`:
  - Check `mode := n.GetMode()`.
  - If `mode != cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED && mode != cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED`:
    - Record `n.GetId()` (or `"<unnamed>"` if empty).
- If any invalid/unspecified nodes were collected, return:
  `fmt.Errorf("graph node(s) [%s] have unspecified execution mode; refusing to proceed (the running cartd daemon may be outdated — restart cartd and retry)", strings.Join(bad, ", "))`
- `NODE_KIND_JOIN`, `NODE_KIND_GATE`, and `NODE_KIND_UNSPECIFIED` entries are not rejected by this check (preserving compatibility with non-executable nodes and minimal test fixtures).

### 4.3 Engine Preflight, Start, Recovery, Execution & Oracle

#### 4.3.1 `PreflightPlan` (`cartd/internal/engine/preflight.go:70-103`)

- Immediately after verifying `graph != nil` and `repoDir != ""`, call `if err := graph.ValidateExecutionModes(); err != nil { return nil, err }`.
- This guarantees `PreflightPlan` fails closed before inspecting files or calling `preflightSandbox`, so an empty-mode `NODE`/`MERGE` can never bypass sandbox preflight.

#### 4.3.2 `StartRun` (`cartd/internal/engine/orchestrator.go:177-203`)

- Immediately after `if graph == nil`, call `if err := graph.ValidateExecutionModes(); err != nil { return "", err }`.
- Executes **before** `preflightSandbox`, `CaptureRoot`, and `EventPlanFrozen`, guaranteeing no new run can ever be frozen with empty/invalid `Mode`.

#### 4.3.3 `RecoverRuns` (`cartd/internal/engine/orchestrator.go:272-367`)

- Inside the recovery loop over `rs.Graph.Order`, for any `KindNode` or `KindMerge` in `StatusRunning`, `StatusRetrying`, or `StatusVerifying`:
  - Check `if !nodeIR.Mode.IsValid()`:
    - Do **NOT** dispatch `CmdRunExecutor`.
    - Compute `att := ns.Attempt; if att < 1 { att = 1 }`.
    - Emit `EventAttemptBlocked` via `o.applyAndDispatch(ctx, runID, fmt.Sprintf("%s:%s:%d:blocked", runID, id, att), Event{...})` with:
      - `Type: EventAttemptBlocked`
      - `RunID: runID`, `NodeID: id`, `Attempt: att`
      - `Summary`: `fmt.Sprintf("node %q has unspecified or invalid execution mode %q; refusing to execute on host (reject run to replan with explicit mode)", id, nodeIR.Mode)`
      - `Timestamp: time.Now().UTC()`
    - Because `EventAttemptBlocked` transitions the node to `StatusPausedBlocked` and `updateRunPauseStatus` transitions the run to `RunPaused`, any stale redelivered `CART_WORK` message for that node sees `ns.Status == StatusPausedBlocked` in `executeNodeCommand` and acks cleanly as a no-op.

#### 4.3.4 `executeNodeCommand` (`cartd/internal/engine/orchestrator.go:670-1132`)

- **Before** prefix replay (`lookupReplay`), `EventAttemptStarted`, workspace provisioning, or execution:
  - Check `if !nodeIR.Mode.IsValid()`:
    - Emit `EventAttemptBlocked` (`msgID = fmt.Sprintf("%s:%s:%d:blocked", cmd.RunID, cmd.NodeID, cmd.Attempt)`) with the same clear summary refusing host execution, and return `nil` (so JetStream acks the message instead of looping forever on NAK).
- Replace `isIsolated := nodeIR.Mode == plan.ModeIsolated` with explicit mode handling (`switch nodeIR.Mode` or validated `isIsolated` strictly after `!nodeIR.Mode.IsValid()` has already returned) so only `plan.ModeUnisolated` can ever reach the host worktree / `LocalSubprocessRunner` branch.

#### 4.3.5 `runOracleForNode` (`cartd/internal/engine/orchestrator.go:1236-1296`)

- Replace `if nodeIR.Mode != plan.ModeIsolated { return o.runOracleInCleanWorktree(...) }` with an explicit `switch nodeIR.Mode`:
  - `case plan.ModeIsolated:` → container oracle path.
  - `case plan.ModeUnisolated:` → `o.runOracleInCleanWorktree(...)`.
  - `default:` → return `nil, fmt.Errorf("node %q has unspecified or invalid execution mode %q; refusing to execute oracle on host", nodeIR.ID, nodeIR.Mode)`.
- Because `CompletePausedNodeByHand` also calls `runOracleForNode`, human intervention completion on a blocked unspecified-mode node is also prevented from silently running an oracle on the host.

### 4.4 Runner Oracle Context (`cartd/internal/runner/oracle.go`)

- In `normalizeExecContext` (`cartd/internal/runner/oracle.go:134-171`):
  - Remove:
    ```go
    if mode == "" {
        mode = plan.ModeUnisolated
    }
    ```
  - When `execCtx.Mode == ""`, fall through to `default` and return an explicit error:
    `fmt.Errorf("unsupported oracle execution mode %q (expected %q or %q)", mode, plan.ModeIsolated, plan.ModeUnisolated)`.
  - `OracleExecutor.Evaluate(...)` (`oracle.go:72-76`) already passes `Mode: plan.ModeUnisolated` explicitly and continues to work unchanged.

### 4.5 Headless CLI (`cartd/cmd/cart/main.go`)

1. **`runCmdEval` (`main.go:977-997`):**
   - After `client.EvalPlan(...)` succeeds, call `rpc.ValidateGraphExecutionModes(resp.GetGraph())`.
   - On error, print `fmt.Fprintf(stderr, "error: eval failed: %v\n", err)` and return exit code `1` without printing preview.
2. **`postPlanEvalCheck` (`main.go:530-572`):**
   - After `client.EvalPlan(...)` succeeds, call `rpc.ValidateGraphExecutionModes(resp.GetGraph())`.
   - On error, print the standard `plan evaluation failed:` block with `err.Error()` to `stderr` and return exit code `1`.
3. **`runCmdRun` (`main.go:1142-1185`):**
   - After `client.SynthesizePlan(...)` (single-task branch) or `client.EvalPlan(...)` (plan-file branch) succeeds, call `rpc.ValidateGraphExecutionModes(graph)` **before** printing the preview, calling `PreflightPlan`, or calling `ApproveAndStartRun`.
   - On error, print `fmt.Fprintf(stderr, "error: eval failed: %v\n", err)` (or `error: synthesize plan: %v\n` for single-task) and return exit code `1`.
4. **`formatNodeExecutionMode` (`main.go:1483-1492`, used by `cart status <run-id>`):**
   - `EXECUTION_MODE_ISOLATED` → `"isolated"`
   - `EXECUTION_MODE_UNISOLATED` → `"unisolated[HOST]"`
   - `default` (`EXECUTION_MODE_UNSPECIFIED` or unknown):
     - If `n.GetKind() == cartv1.NodeKind_NODE_KIND_NODE || n.GetKind() == cartv1.NodeKind_NODE_KIND_MERGE` → `"unspecified"`
     - Otherwise (`NODE_KIND_JOIN`, `NODE_KIND_GATE`, etc.) → `"-"`

### 4.6 Interactive TUI (`cartd/internal/tui/model.go` & `cartd/internal/tui/view.go`)

1. **`planEvaluatedMsg` (`tui/model.go:502-519`):**
   - When `msg.err == nil`, call `rpc.ValidateGraphExecutionModes(msg.resp.GetGraph())`.
   - If validation fails, treat identically to an evaluation error:
     - `m.planEval = nil`
     - `m.planReviewErr = err.Error()`
     - Increment `m.planPreflightSeq`, clear `m.planPreflightLoading`, `m.planPreflight`, `m.planPreflightErr`
     - Return `m, nil` (do NOT invoke `m.startPlanPreflight()`; pressing `Enter` in `ModalPlanReview` is blocked because `m.planReviewErr != "" || m.planEval == nil`).
2. **`planSynthesizedMsg` (`tui/model.go:520-538`):**
   - When `msg.err == nil`, call `rpc.ValidateGraphExecutionModes(msg.resp.GetGraph())`.
   - If validation fails, set `m.setStatus("SynthesizePlan failed: "+err.Error(), true)` and return `m, nil` without transitioning to `ModalPlanReview` or invoking `m.startPlanPreflight()`.
3. **`effectiveNodeMode` (`tui/view.go:1439-1453`):**
   - Remove `return cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED`!
   - When neither `n.GetMode()` nor `findNodeSpec(g, n.GetId()).GetMode()` is specified, return `cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED`.
4. **`renderNodesPane` (`tui/view.go:318-350`):**
   - For `NODE_KIND_NODE` and `NODE_KIND_MERGE`:
     - `EXECUTION_MODE_ISOLATED` → `modeBadge = "[ISO]"` (standard styling)
     - `EXECUTION_MODE_UNISOLATED` → `modeBadge = "[HOST]"` (warning styling via `styleStatusWarn`)
     - `default` (`EXECUTION_MODE_UNSPECIFIED` or unknown) → `modeBadge = "[UNSP]"` (warning styling via `styleStatusWarn`, identical highlight behavior to `[HOST]` for both selected and unselected rows)
   - For `NODE_KIND_JOIN` and `NODE_KIND_GATE`:
     - `modeBadge = ""` (no badge rendered).

---

## 5. Edge Cases & Behavioral Matrix

| Scenario | Executable Step (`NODE` / `MERGE`) Mode | Expected Behavior |
| --- | --- | --- |
| New `plan.star` omits `mode` | Evaluated by `plan.Eval` → `ModeIsolated` | Explicit `ModeIsolated` in `GraphIR`; passes client/daemon validation; enforces container preflight & execution. |
| New `plan.star` sets `mode="unisolated"` | Evaluated by `plan.Eval` → `ModeUnisolated` | Explicit `ModeUnisolated`; passes validation; rendered as `[HOST]` / `unisolated[HOST]`; runs on host. |
| New `cart` CLI/TUI talks to stale pre-Milestone-3 `cartd` | `EvalPlan` returns `EXECUTION_MODE_UNSPECIFIED` | `ValidateGraphExecutionModes` fails closed immediately in `cart eval`, `cart plan`, `cart run`, and TUI Plan Review with restart-`cartd` hint; `PreflightPlan` and `ApproveAndStartRun` are NOT called. |
| `PreflightPlan` or `StartRun` called directly with `NodeIR{Kind: KindNode, Mode: ""}` | `""` (empty) | Rejected fail-closed before `CaptureRoot`, `preflightSandbox`, or `EventPlanFrozen`. |
| `RecoverRuns()` recovers an in-flight persisted run with `NodeIR.Mode == ""` | `""` (empty) | Emits `EventAttemptBlocked` immediately; node becomes `StatusPausedBlocked`, run becomes `RunPaused`; zero host commands or containers executed; redelivered `CART_WORK` messages no-op. |
| `executeNodeCommand` receives a command for a node with `Mode == ""` or invalid string | `""` / `"bogus"` | Emits `EventAttemptBlocked` before prefix replay or `EventAttemptStarted`; returns `nil` (acks work, no NAK retry loop). |
| `runOracleForNode` / `CompletePausedNodeByHand` invoked for a node with `Mode == ""` | `""` / `"bogus"` | Returns explicit error refusing to run oracle on host. |
| `OracleExecutor.EvaluateWithContext` called with `Mode == ""` | `""` | Returns explicit error from `normalizeExecContext`. |
| `cart status <run-id>` inspects historical run with `Mode == EXECUTION_MODE_UNSPECIFIED` | `UNSPECIFIED` | `NODE`/`MERGE` displays `mode=unspecified`; `JOIN`/`GATE` displays `mode=-`. |
| `cart tui` inspects historical run with `Mode == EXECUTION_MODE_UNSPECIFIED` | `UNSPECIFIED` | `NODE`/`MERGE` displays warning-styled `[UNSP]` (NEVER `[ISO]`); `JOIN`/`GATE` displays no mode badge. |
| `GraphIR.Preview()` called on a `GraphIR` whose `NodeIR.Mode == ""` | `""` | Prints `mode=unspecified` (NEVER `mode=isolated`). |

---

## 6. Affected Files & Interfaces

| File | Changes |
| --- | --- |
| `cartd/internal/plan/ir.go` | Add `(ExecutionMode).IsValid()`, `(*GraphIR).ValidateExecutionModes() error`; fix `formatNodeModePreview` to emit `mode=unspecified` instead of `mode=isolated` when `n.Mode == ""`. |
| `cartd/internal/plan/eval_test.go` | Add tests for `ExecutionMode.IsValid`, `GraphIR.ValidateExecutionModes`, and `GraphIR.Preview()` with empty `NodeIR.Mode`. |
| `cartd/internal/rpc/client.go` (or `cartd/internal/rpc/validate.go`) | Add `ValidateGraphExecutionModes(*cartv1.GraphIR) error`. |
| `cartd/internal/rpc/rpc_test.go` | Add unit tests for `ValidateGraphExecutionModes` (nil graph, valid isolated/unisolated, join/gate unspecified allowed, node/merge unspecified rejected, multiple bad nodes reported in order). |
| `cartd/internal/engine/preflight.go` | Call `graph.ValidateExecutionModes()` at the top of `PreflightPlan`. |
| `cartd/internal/engine/orchestrator.go` | Call `graph.ValidateExecutionModes()` at the top of `StartRun`; fail closed with `EventAttemptBlocked` in `RecoverRuns` and `executeNodeCommand` for `!nodeIR.Mode.IsValid()`; explicit `switch nodeIR.Mode` fail-closed in `runOracleForNode`. |
| `cartd/internal/engine/orchestrator_test.go` | Add tests for `PreflightPlan`, `StartRun`, `RecoverRuns`, `executeNodeCommand`, and `runOracleForNode` / `CompletePausedNodeByHand` failing closed on empty/invalid `Mode` (verifying zero host subprocess calls and deterministic `StatusPausedBlocked` / `RunPaused`). |
| `cartd/internal/runner/oracle.go` | Remove `if mode == "" { mode = plan.ModeUnisolated }` in `normalizeExecContext`; fail closed on empty mode. |
| `cartd/internal/runner/runner_test.go` | Add test asserting `EvaluateWithContext` with empty `Mode` returns an error and does not invoke the runner. |
| `cartd/cmd/cart/main.go` | Call `rpc.ValidateGraphExecutionModes` in `runCmdEval`, `postPlanEvalCheck`, and `runCmdRun`; update `formatNodeExecutionMode` to return `"unspecified"` for `NODE`/`MERGE` with `EXECUTION_MODE_UNSPECIFIED` and `"-"` for `JOIN`/`GATE`. |
| `cartd/cmd/cart/main_test.go` | Add tests for `runCmdEval`, `postPlanEvalCheck`, `runCmdRun` (plan file + single-task) rejecting `EXECUTION_MODE_UNSPECIFIED` on `NODE`/`MERGE` without calling `PreflightPlan` or `ApproveAndStartRun`, and `runCmdStatus` showing `mode=unspecified` for unspecified `NODE`/`MERGE` vs `mode=-` for `JOIN`/`GATE`. |
| `cartd/internal/tui/model.go` | Call `rpc.ValidateGraphExecutionModes` in `planEvaluatedMsg` and `planSynthesizedMsg`. |
| `cartd/internal/tui/view.go` | Fix `effectiveNodeMode` to return `EXECUTION_MODE_UNSPECIFIED` (never `EXECUTION_MODE_ISOLATED`); render warning-styled `[UNSP]` badge in `renderNodesPane` for `NODE`/`MERGE` with `EXECUTION_MODE_UNSPECIFIED`. |
| `cartd/internal/tui/model_test.go` | Update/add tests confirming: (1) historical `NODE`/`MERGE` with `EXECUTION_MODE_UNSPECIFIED` renders `[UNSP]` and NEVER `[ISO]`, (2) `JOIN`/`GATE` still renders no mode badge, (3) `planEvaluatedMsg` and `planSynthesizedMsg` with unspecified node mode fail closed and block `PreflightPlan` / `ApproveAndStartRun`. |

---

## 7. Verification & Oracle Criteria

All of the following objective checks MUST pass:

1. **Build cleanly (`CGO_ENABLED=0`):**
   ```bash
   cd cartd && CGO_ENABLED=0 go build -o ../bin/cartd ./cmd/cartd && CGO_ENABLED=0 go build -o ../bin/cart ./cmd/cart
   ```
2. **Full Go test suite passes with zero regressions:**
   ```bash
   cd cartd && go test ./...
   ```
3. **ADR validation passes (no ADR files broken or unexpectedly altered):**
   ```bash
   ./bin/cart adr validate
   ```
4. **No proto schema drift:**
   `git diff -- proto/ cartd/gen/` MUST be empty.
5. **Required new/updated unit & integration test assertions:**
   - `plan`: `GraphIR.Preview()` with `NodeIR{Kind: KindNode, Mode: ""}` contains `mode=unspecified` and does NOT contain `mode=isolated`; `GraphIR.ValidateExecutionModes()` rejects `""` and `"bogus"` on `KindNode`/`KindMerge` while allowing `""` on `KindJoin`/`KindGate`.
   - `rpc`: `ValidateGraphExecutionModes` rejects `nil` graph and any `NODE_KIND_NODE`/`NODE_KIND_MERGE` with `EXECUTION_MODE_UNSPECIFIED` (error mentions node ID and restarting `cartd`), while accepting explicit `ISOLATED`/`UNISOLATED` and `JOIN`/`GATE` with `UNSPECIFIED`.
   - `runner`: `OracleExecutor.EvaluateWithContext` with `Mode: ""` returns an error and executes 0 commands.
   - `engine`:
     - `PreflightPlan` and `StartRun` reject a `GraphIR` with empty `Mode` on a `KindNode` or `KindMerge` without creating a run or invoking runners.
     - `RecoverRuns()` on a seeded interrupted run with `NodeIR.Mode == ""` transitions the node to `StatusPausedBlocked` and the run to `RunPaused` with 0 host runner invocations.
     - `executeNodeCommand` on a node with `Mode == ""` emits `EventAttemptBlocked` (no prefix replay, no host execution, returns `nil`).
     - `CompletePausedNodeByHand` / `runOracleForNode` on a node with `Mode == ""` returns an error and executes 0 host oracle commands.
   - `cmd/cart`:
     - `runCmdEval`, `postPlanEvalCheck`, and `runCmdRun` (both `<plan.star>` and single-task) return exit code `1` when `EvalPlan`/`SynthesizePlan` returns a `NODE`/`MERGE` with `EXECUTION_MODE_UNSPECIFIED`, and make 0 calls to `PreflightPlan` or `ApproveAndStartRun`.
     - `runCmdStatus` prints `mode=unspecified` for `NODE`/`MERGE` with `EXECUTION_MODE_UNSPECIFIED` and `mode=-` for `JOIN`/`GATE`.
   - `tui`:
     - `View()` for a run containing a `NODE`/`MERGE` with `EXECUTION_MODE_UNSPECIFIED` renders `[UNSP]` and does NOT render `[ISO]`.
     - `planEvaluatedMsg` with an unspecified-mode `NODE`/`MERGE` sets `planReviewErr`, clears `planEval`, makes 0 calls to `PreflightPlan`, and blocks `Enter` from calling `ApproveAndStartRun`.
     - `planSynthesizedMsg` with an unspecified-mode `NODE` sets an error status and makes 0 calls to `PreflightPlan`.
