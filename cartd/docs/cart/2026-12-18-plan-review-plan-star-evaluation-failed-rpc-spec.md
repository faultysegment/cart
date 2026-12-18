# Specification: Prevent Faulty `plan.star` Delivery & Improve Evaluation Error Recovery

- **Date:** 2026-12-18
- **Status:** Approved
- **Target Component:** `cartd` (Starlark Plan DSL, Planner Prompt, Planning PTY RPC), `cart` CLI, `cart tui`

---

## 1. Context & Problem Statement

During an interactive planning session (`StartPTY(PTY_KIND_PLANNING)`), the planning agent generated a faulty `plan.star` containing valid Python 3 syntax that is invalid in Starlark:

```python
joined = join(*branches, id="join-initial-adrs-and-pointers")
```

In `go.starlark.net`, keyword arguments may not follow `*args` (`keyword argument may not follow *args`). Four compounding gaps allowed this broken plan to be delivered and obscured recovery:

1. **No planner self-validation:** `BuildPlannerPromptWithSpecAndADRs` (`internal/plan/planner_prompt.go`) tells the planner to write `plan.star` and ask the user to exit without ever instructing it to run `cart eval <plan.star>` first. Moreover, `StartPTY(PTY_KIND_PLANNING)` (`internal/rpc/server.go`) scrubs `CART_SOCKET` and does not put a sibling `cart` binary directory on `PATH`, so `cart eval` inside the planning PTY is not reliably runnable in non-default or local-build setups.
2. **DSL & prompt trap for dynamic fan-in:** `builtinJoin` (`internal/plan/eval.go`) only accepts variadic positional snapshot arguments (`join(snapA, snapB, ..., id=...)`), not a list/tuple. When a plan builds parallel branches in a `for` loop (`branches = []`), LLMs naturally write `join(*branches, id=...)`, hitting Starlark's argument-ordering restriction. Separately, runtime `*starlark.EvalError` failures inside `plan(root)` only format `err.Error()`, dropping `Backtrace()` line numbers.
3. **Truncated TUI error display and weak recovery:** In `internal/tui/view.go`, `ModalPlanReview` renders `"Evaluation failed:\n" + m.planReviewErr` with the raw gRPC error prefix (`rpc error: code = InvalidArgument desc = ...`) and without width wrapping or vertical height clamping, causing errors to wrap/clip badly (e.g., cutting off right at `plan`). In `internal/tui/model.go`, `ModalPlanReview` ignores `r` during error states, and pressing `p` (`Re-open Planner`) discards the evaluation error and resets `planPathInput` to `m.cfg.PlanPath`.
4. **Silent CLI failure:** Unlike `cart analyze` (which runs `postAnalyzeSpecCheck` on exit), `cart plan` (`cmd/cart/main.go`) exits `0` immediately after `attachSession` without evaluating whether the target plan file exists or passes `EvalPlan`.

---

## 2. Goals

1. **Catch faulty plans during the planning session:** Ensure the planner agent can reliably execute `cart eval <target>` against the active `cartd` daemon over RPC inside `PTY_KIND_PLANNING`, and instruct it to validate and fix any errors before telling the user to exit.
2. **Eliminate the `join(...)` Starlark footgun:** Allow `join(...)` to accept a single list or tuple of snapshots in addition to variadic positional arguments, and document Starlark call-syntax constraints in the planner prompt.
3. **Surface actionable line numbers for runtime plan errors:** Include Starlark `Backtrace()` frames for `*starlark.EvalError` in `plan.Eval`.
4. **Make TUI `ModalPlanReview` error display readable and recoverable:** Strip gRPC status boilerplate, wrap and height-clamp error output to fit the modal cleanly at any supported terminal size, enable `r` to re-evaluate, and carry the failed plan path and error summary into `ModalPlan` when the user presses `p`.
5. **Enforce post-exit evaluation in `cart plan` CLI:** Automatically evaluate the written plan file via `EvalPlan` RPC when a local `cart plan` session exits, printing the unwrapped error and returning a non-zero exit code if missing or invalid.

## 3. Non-Goals & Anti-Goals

- **No autonomous planner retry loop:** `cart` MUST NOT automatically re-spawn or loop the planning agent after PTY exit. Interactive planning remains human-steered; validation happens inside the session (via `cart eval`) and deterministically on exit (via `ModalPlanReview` or `cart plan` post-exit check).
- **No protobuf / gRPC schema changes:** Do not modify `proto/cart/v1/cart.proto` or add new RPC methods/fields. Reuse `EvalPlan` and `StartPTYRequest.Prompt`.
- **No bypassing `cartd` for `cart eval`:** `cart eval <plan.star>` continues to evaluate through `cartd`'s `EvalPlan` RPC so `cartd` remains the single source of truth.
- **No `--preflight` flag on `cart eval`:** Keep `cart eval` focused on pure `EvalPlan` validation; repository pre-flight input checks remain in `ModalPlanReview` and `cart run`.
- **No vertical scroll state in `ModalPlanReview`:** Error text in `ModalPlanReview` uses wrap + vertical clamp with `... (+N more lines)` (consistent with `ModalSpecReview` and `ModalPlanReview`'s valid preview), not scroll keybindings.
- **No secret leakage into PTYs:** `CART_BEARER_TOKEN`, `CART_REMOTE`, `CART_TLS_CA`, and other daemon credentials MUST remain strictly scrubbed from all PTYs and subprocesses.
- **No changes to unrelated files or historical specs:** Do not edit historical specs under `docs/superpowers/specs/` or prior `docs/cart/` files, and do not treat fixing any existing ad-hoc `plan.star` in a user working tree as a deliverable of implementing this spec.

---

## 4. Detailed Design & Requirements

### 4.1 Starlark Plan DSL (`internal/plan/eval.go`)

#### 4.1.1 List/Tuple Support in `builtinJoin`
Extend `builtinJoin` while staying 100% backwards-compatible with existing variadic calls:

- **Variadic form (existing):** `join(snapA, snapB, ..., id=...)` — two or more positional `*snapshotVal` arguments plus optional keyword `id` (string).
- **Single-sequence form (new):** `join([snapA, snapB, ...], id=...)` or `join((snapA, snapB, ...), id=...)` — when `len(args) == 1` and `args[0]` is a `*starlark.List` or `starlark.Tuple`:
  - Unpack its elements as the snapshot list.
  - Enforce the same invariants as the variadic form:
    - At least 2 snapshot elements (`join requires at least 2 snapshot arguments`).
    - Every element must be a `*snapshotVal` (`join arguments must be snapshots, got <type>`).
    - No duplicate snapshot IDs (`join received duplicate snapshot "<id>"`).
- **Disallowed mixed form:** If `len(args) > 1` and any argument is a list/tuple (e.g., `join([snapA, snapB], snapC)`), reject it cleanly (existing non-snapshot type check produces a clear error such as `join arguments must be snapshots, got list`; optionally clarify `"join arguments must be snapshots (or a single list/tuple of snapshots), got list"`).
- **Empty or single-element sequence:** `join([])` or `join([snapA])` returns `join requires at least 2 snapshot arguments`.
- **Keyword arguments:** Continue allowing only optional `id=<string>`.

#### 4.1.2 Starlark Backtrace on Runtime Errors
In `plan.Eval`:

- Add an internal helper (e.g., `formatStarlarkError(err error) string` or error wrapper preserving `errors.As`/`Unwrap`):
  - If `var evalErr *starlark.EvalError; errors.As(err, &evalErr)` is true, include `strings.TrimSpace(evalErr.Backtrace())` in the formatted error message returned from `starlark.ExecFileOptions` and `starlark.Call`.
  - For `syntax.Error`, `resolve.ErrorList`, or other errors, keep the existing message (`file:line:col: ...`).
- Preserve the existing wrapping prefixes (`starlark eval <filename>: ...` and `plan(root) failed: ...`) so existing error handling remains recognizable and structured.

---

### 4.2 Planner Prompt (`internal/plan/planner_prompt.go`)

Update `BuildPlannerPromptWithSpecAndADRs`:

1. **Document `join` forms and Starlark argument-order rules:**
   - Document `join(snapA, snapB, ..., id=...)` **and** `join([snapA, snapB, ...], id=...)` (explicitly recommending passing a list variable `join(branches, id=...)` when joining dynamically built branches).
   - Explicitly state in the Plan DSL rules that Starlark forbids keyword arguments after `*args` (never write `fn(*items, id=...)`; pass a list to `join(branches, id=...)` or put keyword args before `*args`).
2. **Require self-validation via `cart eval` before finishing:**
   - Replace the final instruction with an explicit validation gate for the planner agent:
     - Write the resulting plan to `<target>`.
     - Run `cart eval <target>` (shell-quoted if needed, or exact `<target>` path) and inspect its output.
     - If `cart eval` reports any syntax, evaluation, or graph error, fix `<target>` and re-run `cart eval <target>` until it succeeds with exit code `0`.
     - Only after `cart eval <target>` passes, tell the user they can exit to review and run it in `cart tui` (or `cart run`).

---

### 4.3 Planning PTY Environment Plumbing (`internal/rpc/server.go`)

To ensure `cart eval <target>` inside `PTY_KIND_PLANNING` talks reliably to the active `cartd` daemon over RPC without leaking secrets:

1. **Track active Unix socket path on `Server`:**
   - Add an unexported `unixSocketPath string` field on `Server` (guarded by `s.mu`).
   - Record `sockPath` inside `ServeUnix(ctx, sockPath)` once bound (and clear on exit if desired).
   - Add a helper `s.activeUnixSocketPath() string` that returns `s.unixSocketPath` if non-empty, falling back to `s.deps.Config.SocketPath` (if `s.deps.Config != nil`).
2. **Environment augmentation for `PTY_KIND_PLANNING` only:**
   - Start from `env := append(runner.BuildScrubbedEnv(envAllow), "TERM=xterm-256color")` (unchanged).
   - **Inject `CART_SOCKET`:** If `sock := s.activeUnixSocketPath(); sock != ""`, set/replace `CART_SOCKET=<sock>` in `env`.
     - MUST NOT set `CART_SOCKET` for `PTY_KIND_ANALYSIS`, `PTY_KIND_ADR_PROPOSE`, `PTY_KIND_LOGIN`, `PTY_KIND_INTERVENTION`, or any Executor/Oracle subprocess.
     - MUST NEVER inject `CART_BEARER_TOKEN`, `CART_REMOTE`, `CART_TLS_CA`, or any secret.
   - **Prepend sibling `cart` directory to `PATH`:** Resolve `exe, err := os.Executable()`; if `err == nil`, check whether a sibling `cart` binary (regular executable file) exists at `filepath.Join(filepath.Dir(exe), "cart")`. If present, prepend `filepath.Dir(exe)` to the `PATH` entry in `env` (if not already the first path element, using `os.PathListSeparator`).
     - This ensures local/development builds (e.g., `cartd/bin/cartd` + `cartd/bin/cart`) work out of the box even when `cart` is not installed globally on `$PATH`.
     - Provide a small pure/testable helper function (e.g., `augmentPlanningEnv(baseEnv []string, socketPath string, siblingDir string) []string`) so unit tests can verify exact `PATH` and `CART_SOCKET` manipulation deterministically without mutating process binaries.

---

### 4.4 TUI `ModalPlanReview` Error Presentation & Recovery (`internal/tui/model.go`, `internal/tui/view.go`)

#### 4.4.1 Unwrapping gRPC Errors
- Add a helper `unwrapRPCError(err error) string` in `internal/tui` (using `google.golang.org/grpc/status` and `google.golang.org/grpc/codes`):
  - If `err == nil`, return `""`.
  - If `st, ok := status.FromError(err); ok && st.Code() != codes.OK && strings.TrimSpace(st.Message()) != ""`, return `st.Message()`.
  - Otherwise return `err.Error()`.
- Use `unwrapRPCError(msg.err)` when setting `m.planReviewErr` in `planEvaluatedMsg` (`internal/tui/model.go`).
  - Example: `rpc error: code = InvalidArgument desc = starlark eval plan.star: plan.star:534:26: keyword argument may not follow *args` becomes `starlark eval plan.star: plan.star:534:26: keyword argument may not follow *args`.

#### 4.4.2 Width-Wrapped & Height-Bounded Rendering in `ModalPlanReview`
In `internal/tui/view.go` (`case ModalPlanReview:` when `m.planReviewErr != ""`):

1. **Line normalization & wrapping:**
   - Implement a deterministic wrapping helper `wrapText(text string, maxW int) []string`:
     - Normalize `\r\n` and `\r` to `\n`, replace `\t` with two spaces (`"  "`).
     - Split on `\n`.
     - For each line, wrap to visual width `<= maxW` (rune/cell width aware, matching existing `truncate` width semantics). Prefer breaking on whitespace; if a single token exceeds `maxW` (e.g., long file path or identifier), hard-break the token across lines rather than overflowing or clipping mid-modal.
2. **Height budgeting & clamping:**
   - Footer in error state: `"r: Re-evaluate  •  p: Re-open Planner  •  e: Edit in $EDITOR  •  Esc: close"`.
   - Compute available vertical lines for the wrapped error body from `lay.h`, accounting for:
     - Modal chrome (`4`: top/bottom double border + vertical padding),
     - Title (`1`),
     - `"Evaluation failed:"` heading (`1`),
     - Wrapped footer height (`lipgloss.Height(lipgloss.NewStyle().Width(wrapW).Render(footer))`),
     - Optional status error line (`m.statusMsg != "" && m.statusErr`),
     - Airy double-newline vs. compact single-newline fallback on short terminals (same pattern as the `m.planEval != nil` branch in `ModalPlanReview`).
   - Ensure `availErrLines >= 1`.
   - If `len(wrappedLines) > availErrLines`:
     - When `availErrLines >= 2`, render the first `availErrLines - 1` lines in `styleStatusErr` and append a final muted indicator line: `... (+N more lines)` (truncated to `innerW`).
     - When `availErrLines == 1`, render the first line in `styleStatusErr`.
   - Render each error line individually with `styleStatusErr.Render(line)` (or within `innerW`) so Lip Gloss does not re-wrap or corrupt modal borders.
   - Guarantee that rendered modal width never exceeds `lay.modalW` (within `lay.w`) and rendered modal height stays bounded within `lay.h` (for standard terminal heights `>= 12`).

#### 4.4.3 Recovery Actions in `ModalPlanReview`
In `internal/tui/model.go` (`case ModalPlanReview:` key handling):

1. **`r` (Re-evaluate in error state):**
   - Currently `r` only triggers `startPlanPreflight()` when `m.planReviewErr == "" && m.planEval != nil`.
   - When `m.planReviewErr != ""` (or `m.planEval == nil`):
     - Clear transient status (`m.setStatus("", false)`).
     - Re-run `evalPlanFileCmd(m.client, m.cfg.RepoDir, m.planReviewPath)`.
2. **`p` (Re-open Planner):**
   - Preserve the currently reviewed plan path (`m.planReviewPath`, falling back to `m.cfg.PlanPath` if empty) in `m.planPathInput` instead of resetting to `m.cfg.PlanPath`.
   - Preserve `m.lastPlanSpecPath` and `m.lastPlanSelectedADRs`.
   - When `m.planReviewErr != ""`:
     - Pre-fill `m.textInput` with a concise single-line repair goal containing the failed plan path and unwrapped evaluation error, e.g.:
       `Fix evaluation error in <planPath>: <compactErr>`
     - Sanitize newlines/tabs in `<compactErr>` to single spaces (via `sanitizeSingleLine`) and cap `<compactErr>` at a reasonable length (e.g., 300 runes with `...` suffix if longer) so Bubble Tea's single-line `textinput` remains responsive and readable while still carrying the failing file:line and cause.
     - Place cursor at the end (`CursorEnd()`) so the user can either press Enter immediately to launch the repair planning PTY or edit the prompt first.
   - When `m.planReviewErr == ""` (valid plan preview): keep `m.textInput` empty as before (while still preserving `m.planReviewPath`).

---

### 4.5 CLI `cart plan` Post-Exit Evaluation & `cart eval` Error Formatting (`cmd/cart/main.go`)

1. **Shared CLI gRPC error unwrapping:**
   - Add a small helper `unwrapRPCError(err error) string` in `cmd/cart/main.go` (same `status.FromError(err)` → `st.Message()` logic as TUI).
   - Use it in `cmdEval` (`eval failed: <msg>`) so `cart eval` prints clean Starlark/graph errors without the `rpc error: code = InvalidArgument desc = ` noise (making both planner output and human CLI usage cleaner).
2. **Post-exit evaluation in `cart plan`:**
   - Extract a testable helper `postPlanEvalCheck(ctx context.Context, client cartv1.CartServiceClient, repoDir, planPath string, stdout, stderr io.Writer) int` invoked by `cmdPlan` after `attachSession` returns (skipped with return code `0` when `os.Getenv("CART_REMOTE") != ""`, matching `postAnalyzeSpecCheck`).
   - Resolve `fullPath` from `repoDir` and `planPath` (relative paths joined with `repoDir`; absolute paths used as-is; blank `planPath` defaults to `"plan.star"`).
   - Read `fullPath`:
     - If missing or unreadable: print a clear message to `stderr` (e.g., `plan evaluation failed: read "<fullPath>": <err>\nRun 'cart plan' to create or fix the plan, or 'cart eval <planPath>' after editing.`) and return `1`.
   - Call `client.EvalPlan(ctx, &cartv1.EvalPlanRequest{Filename: filepath.Base(fullPath), Source: src})`:
     - If `EvalPlan` returns an error: print `plan evaluation failed:\n<unwrapRPCError(err)>\n` plus a concise hint (`Fix <planPath> and verify with 'cart eval <planPath>', or re-run 'cart plan'.`) to `stderr` and return `1`.
     - If `EvalPlan` succeeds: print a brief confirmation to `stdout` (including graph digest and node count, plus next-step hint `cart run --approve <planPath>`) and return `0`.
   - In `cmdPlan`, if `postPlanEvalCheck` returns non-zero, exit with that code (`os.Exit(code)`).

---

## 5. Edge Cases & Security Invariants

1. **Dynamic fan-in with `join`:**
   - `join(branches, id="merge-all")` with a list or tuple of 2+ snapshots succeeds and produces the exact same `GraphIR` and content digest as `join(branches[0], branches[1], ..., id="merge-all")`.
   - `join([])`, `join([onlyOne])`, `join([snapA, snapA])`, `join([snapA, "not-a-snap"])`, and `join([snapA, snapB], snapC)` all fail with clear errors.
2. **Runtime vs. parse errors in `plan.Eval`:**
   - Syntax error (`join(*branches, id="x")`) still includes `plan.star:<line>:<col>: ...`.
   - Runtime error inside a helper called from `plan(root)` includes the Starlark `Backtrace()` showing the call stack and line numbers.
3. **PTY env isolation:**
   - `PTY_KIND_PLANNING` receives `CART_SOCKET=<active unix socket>` and prepended sibling `cart` dir (when sibling `cart` exists).
   - `PTY_KIND_ANALYSIS`, `PTY_KIND_ADR_PROPOSE`, `PTY_KIND_LOGIN`, `PTY_KIND_INTERVENTION`, and Executor/Oracle subprocesses do **not** receive `CART_SOCKET` or sibling `PATH` injection.
   - `CART_BEARER_TOKEN` and `CART_REMOTE` remain scrubbed in **all** PTY kinds including `PTY_KIND_PLANNING`.
   - If `CART_SOCKET` is empty (e.g., unit test without Unix listener or config socket), `CART_SOCKET` is not injected with an empty value.
   - If `PATH` is missing from `baseEnv` when sibling `cart` dir is present, `PATH=<siblingDir>` is added cleanly without a trailing colon.
4. **Short/narrow terminal rendering in `ModalPlanReview`:**
   - Very long unbroken error strings (e.g., 200-char path with no spaces) wrap cleanly within `innerW` without breaking the double-border box.
   - Multi-line Starlark backtraces on a short terminal (e.g., `80x16` or `60x12`) clamp cleanly with `... (+N more lines)` and keep the title and footer visible.
5. **Custom plan paths during TUI repair:**
   - Reviewing `custom/my.star`, hitting an evaluation error, pressing `p` preserves `custom/my.star` in `planPathInput`, pre-fills the repair goal in `textInput`, and keeps `lastPlanSpecPath` and `lastPlanSelectedADRs`.
   - Pressing `r` in `ModalPlanReview` error state re-reads and re-evaluates `custom/my.star`; if fixed externally, transitions cleanly into the valid preview + preflight state.
6. **Remote mode (`CART_REMOTE` set):**
   - `cart plan` skips local `postPlanEvalCheck` (since the file lives on the remote host) and exits `0` after `attachSession`, matching `postAnalyzeSpecCheck`.
   - `ModalPlanReview` continues blocking `p` and `e` in remote mode as today.
7. **Empty/missing `plan.star` after `cart plan`:**
   - If the user exits `cart plan` early before writing `plan.star`, `postPlanEvalCheck` reports the missing file cleanly on `stderr` and exits `1` (no panic, no silent exit `0`).

---

## 6. Affected Files & Interfaces

No `.proto` files or generated Protobuf stubs change.

| File | Changes |
|------|---------|
| `internal/plan/eval.go` | Accept single list/tuple of snapshots in `builtinJoin`; format `*starlark.EvalError` with `Backtrace()` in `Eval`. |
| `internal/plan/eval_test.go` | Unit tests for `join([a, b], id=...)`, `join((a, b), id=...)`, invalid list/mixed calls, digest equivalence with variadic `join`, and runtime `Backtrace()` formatting. |
| `internal/plan/planner_prompt.go` | Update `BuildPlannerPromptWithSpecAndADRs` with `join(branches, id=...)`, Starlark `*args` caveat, and mandatory `cart eval <target>` verification instruction before exiting. |
| `internal/plan/planner_prompt_test.go` | Update/add assertions for `join` list syntax, Starlark `*args` warning, and `cart eval` validation instructions. |
| `internal/rpc/server.go` | Track active Unix socket path on `Server`; add `augmentPlanningEnv` helper; inject `CART_SOCKET` and sibling `cart` `PATH` prefix for `PTY_KIND_PLANNING` only. |
| `internal/rpc/rpc_test.go` | Verify `PTY_KIND_PLANNING` receives `CART_SOCKET` and sibling `cart` `PATH` while still scrubbing `CART_BEARER_TOKEN`, and verify `PTY_KIND_ANALYSIS` does **not** receive `CART_SOCKET`. |
| `internal/tui/model.go` | Add `unwrapRPCError`; store unwrapped error in `m.planReviewErr`; handle `r` in `ModalPlanReview` error state; preserve `m.planReviewPath` and pre-fill concise repair goal in `ModalPlan` when `p` is pressed from a failed `ModalPlanReview`. |
| `internal/tui/view.go` | Add `wrapText` helper; wrap and height-clamp `ModalPlanReview` error body with `... (+N more lines)`; update error-state footer to include `r: Re-evaluate`. |
| `internal/tui/model_test.go` | Unit tests for gRPC error unwrapping, `ModalPlanReview` wrapping/clamping on narrow & short viewports (including long unbroken tokens and multi-line backtraces), `r` re-evaluation from error state, and `p` preserving custom plan path + pre-filling repair goal. |
| `cmd/cart/main.go` | Add `unwrapRPCError`; use in `cmdEval`; add `postPlanEvalCheck` called after `attachSession` in `cmdPlan`. |
| `cmd/cart/main_test.go` | Unit tests for `postPlanEvalCheck` (valid plan -> exit 0, missing file -> exit 1, invalid plan with gRPC error -> unwrapped stderr + exit 1, `CART_REMOTE` skip) and `cmdEval` error formatting. |

---

## 7. Objective Verification / Oracle Criteria

An implementation satisfies this specification when all of the following objective checks pass cleanly:

1. **Full pure-Go unit & integration test suite:**
   ```sh
   CGO_ENABLED=0 go test ./...
   ```
   exits `0` with all new and existing tests passing, including:
   - `go test ./internal/plan/...` (covering list/tuple `join`, invalid `join` shapes, digest parity, runtime `Backtrace()`, and planner prompt rules),
   - `go test ./internal/rpc/...` (covering `PTY_KIND_PLANNING` `CART_SOCKET` + sibling `PATH` injection, `PTY_KIND_ANALYSIS` non-injection, and `CART_BEARER_TOKEN` scrubbing),
   - `go test ./internal/tui/...` (covering gRPC unwrapping, `ModalPlanReview` wrap/clamp bounds, `r` re-evaluate, and `p` repair-goal & plan-path preservation),
   - `go test ./cmd/cart/...` (covering `cart plan` post-exit `EvalPlan` check and `cart eval` unwrapped errors).
2. **Race detector check on modified packages:**
   ```sh
   go test -race ./internal/plan/... ./internal/rpc/... ./internal/tui/... ./cmd/cart/...
   ```
   exits `0` with zero data races (specifically verifying `Server.unixSocketPath` synchronization).
3. **Pure-Go binary build:**
   ```sh
   CGO_ENABLED=0 go build ./cmd/cart ./cmd/cartd
   ```
   succeeds with exit code `0`.
4. **End-to-end regression verification:**
   - Evaluating a plan that uses `join(branches, id="...")` succeeds via `EvalPlan`.
   - Evaluating a plan with a Starlark syntax error (`join(*branches, id="...")`) or a runtime error inside `plan(root)` produces an error containing the filename and line number, renders inside `ModalPlanReview` without exceeding `modalW` or terminal height `h`, and strips the `rpc error: code = ... desc = ` prefix.
