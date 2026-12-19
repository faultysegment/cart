# Specification: Dogfooding TUI (`cart tui`) — Milestone 2

- **Date:** 2026-12-16
- **Status:** Approved
- **Target File:** `docs/cart/2026-12-16-dogfooding-tui-spec.md`
- **Scope:** Milestone 2 prototype interactive client (`cart tui`) and minimal daemon planning-PTY extension.
- **Origin:** Migrated from historical `docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md` (original date and body prose preserved).
- **Related ADRs:** `2026-12-18-interactive-pty-workflows-and-tui` (see `docs/adr/` via `cart adr list` for current architecture and planned changes).

---

## 1. Intent & Roadmap Context

Milestone 1 delivered the pure-Go daemon (`cartd`), root `proto/` gRPC contract, headless `cart` CLI, Starlark Plan DSL, Git worktree snapshot backend, embedded NATS JetStream event store, and real-world `agy` / `claude` / `mock` execution.

Before investing in a separate native Rust GPU GUI (`cart-gui`), Milestone 2 delivers a fast, self-contained **TUI sufficient for daily dogfooding** inside the existing `cart` binary (`cart tui`). This lets the user perform the entire deterministic workflow from one terminal interface:

1. Plan a `plan.star` interactively with an LLM harness (`agy` or `claude`).
2. Statically evaluate, inspect, edit, approve, and start the frozen Execution Graph.
3. Monitor runs and per-node status live as events stream from `cartd`.
4. Inspect event logs, executor/oracle output blobs, and exported Git branch diffs.
5. Act on manual gates and paused nodes (`approve`, `retry --hint`, `intervene` shell + `complete`, `reject`), check/acknowledge harnesses (`doctor`/`ack`/`login`), and integrate completed runs (`apply` / `clean`).

**Roadmap update:**
- **Milestone 2 (this spec):** Pure-Go Dogfooding TUI (`cart tui`).
- **Milestone 3 (next, separate spec):** Skills & MCP management.
- **Deferred (post-prototype):** Native Rust GPUI + `libghostty-vt` GUI (`cart-gui`).

---

## 2. Goals, Non-Goals, and Anti-Goals

### Goals
- Complete end-to-end dogfooding loop inside `cart tui` without dropping back to manual CLI commands.
- Zero external runtime dependencies; single static `CGO_ENABLED=0` `cart` binary.
- Preserves transport-agnostic architecture: `cart tui` communicates with `cartd` strictly over the existing gRPC `CartService` (local Unix socket with auto-start by default, or remote TLS/TCP via `CART_REMOTE`).
- Reliable interactive LLM planning (`agy`, `claude`) and paused-node shell intervention with zero terminal-emulation corruption.
- Deterministic, testable Bubble Tea state machine verified with unit tests against a mock `CartServiceClient`.

### Non-Goals
- Skills or MCP configuration/management (Milestone 3).
- Multi-repository workspace switcher or split-pane embedded VT100 terminal emulator.
- Custom Starlark text editor inside the TUI (use `$EDITOR` via terminal handoff).
- Replacing or breaking any existing headless `cart` CLI subcommand.

### Anti-Goals (Must Never Happen)
- Allowing the planning LLM to execute the graph or mutate the repo silently as part of execution—planning ONLY helps the human draft an editable `plan.star`, which MUST still pass deterministic `EvalPlan` and explicit human approval before `ApproveAndStartRun`.
- Silently modifying the user's checked-out branch or working tree outside an explicit `apply` action (which defaults to creating a new branch and only fast-forwards an existing branch with explicit `--ff-only`).
- Duplicating orchestration, caching, or snapshot logic inside the TUI; `cartd` remains the sole owner of run state.

---

## 3. Architectural Approaches Considered

| Approach | Summary | Trade-offs | Decision |
| :--- | :--- | :--- | :--- |
| **A. Go Bubble Tea TUI inside `cart` + full-screen PTY handoff (`tea.Exec`)** | `cart tui` subcommand using `bubbletea`/`bubbles`/`lipgloss`. Runs interactive `PLANNING`, `VENDOR_LOGIN`, and `PAUSED_NODE_SHELL` PTYs by cleanly suspending the TUI and attaching the user's real terminal to `cartd`'s `AttachPTY` stream; returns to TUI automatically on exit. | **Pros:** Single `CGO_ENABLED=0` binary; reuses Go gRPC client + `snapshot.ApplyBranch`; 100% native rendering for complex full-screen agent TUIs (`agy`, `claude`) with zero VT100 bugs. **Cons:** Planning/intervention takes full terminal screen while active rather than a side-by-side split pane. | **Selected** |
| **B. Go Bubble Tea TUI + embedded Go VT100 pane (`vt10x`)** | Render `agy`/`claude` inside a sub-pane of Bubble Tea via a Go terminal emulator. | **Pros:** Keep run list visible while planning. **Cons:** Go VT100 emulators routinely glitch on full-screen agent TUIs (truecolor, synchronized updates, keyboard protocols) and complicate key-focus escaping. | Rejected |
| **C. Separate Rust TUI (`cart-tui` with `ratatui` + `tonic`)** | New Rust crate talking to `cartd` over gRPC. | **Pros:** Closer to future Rust GUI stack. **Cons:** Slower time-to-dogfooding (separate build chain, Rust protobuf/gRPC client, duplicating local `apply` Git helper). | Rejected for M2 |

---

## 4. Constraints

- Pure Go (`CGO_ENABLED=0`), static compilation preserved for both `cartd` and `cart`.
- Only pure-Go TUI libraries added to `cartd/go.mod`: `github.com/charmbracelet/bubbletea`, `github.com/charmbracelet/bubbles`, `github.com/charmbracelet/lipgloss`.
- Backward-compatible Protobuf evolution in `proto/cart/v1/cart.proto` (additive optional fields only; existing RPCs and CLI behavior unchanged).
- English-only repository artifacts (`AGENTS.md`).

---

## 5. Daemon & Protocol Extension (Minimal Delta)

### 5.1 Protobuf Extension (`proto/cart/v1/cart.proto`)
Add two optional fields to `StartPTYRequest`:

```protobuf
message StartPTYRequest {
  PTYKind kind = 1;
  string harness = 2;
  string run_id = 3;
  string node_id = 4;
  string repo_dir = 5;
  uint32 rows = 6;
  uint32 cols = 7;
  string prompt = 8;     // Optional user task goal for PTY_KIND_PLANNING
  string plan_path = 9;  // Optional target plan file path for PTY_KIND_PLANNING (default: "plan.star")
}
```

### 5.2 Harness Adapter & Deterministic Planner Prompt
- Extend `runner.HarnessAdapter` with:
  ```go
  PlanCommand(bin string, initialPrompt string) []string
  ```
  - `agyAdapter`: if `initialPrompt != ""`, returns `[]string{bin, "-i", initialPrompt}` (interactive session seeded with initial prompt); otherwise `[]string{bin}`.
  - `claudeAdapter`: if `initialPrompt != ""`, returns `[]string{bin, initialPrompt}`; otherwise `[]string{bin}`.
  - `MockAdapter`: launches deterministic shell / `sh -c "printf 'mock planner session\n'"` (or `CART_MOCK_PLAN_CMD` for automated tests).
- Add a pure helper `plan.BuildPlannerPrompt(planPath string, userGoal string, availableHarnesses []string) string` that produces a concise, deterministic prompt instructing the interactive LLM planner to:
  1. Inspect the repository as needed.
  2. Write a valid Starlark plan file at `planPath` (default `plan.star`) defining `def plan(root):`.
  3. Use only `cart`'s supported pure Starlark builtins (`node`, `join`, `merge`, `gate`, `cmd`, `hermetic`, `all_of`), explicit `allow_write` globs, objective external oracles, and Starlark string concatenation (`+`, never adjacent literals).
  4. List the configured harnesses (`availableHarnesses`) so the planner chooses valid executor names.
  5. Include `userGoal` if provided by the user.
- In `rpc.Server.StartPTY` for `PTY_KIND_PLANNING`:
  - When `req.GetHarness() != ""`: resolve harness adapter & binary, collect configured harness names, build `plannerPrompt := plan.BuildPlannerPrompt(planPath, req.GetPrompt(), harnessNames)`, and launch `adapter.PlanCommand(bin, plannerPrompt)` in `req.GetRepoDir()` using scrubbed env (`BuildScrubbedEnv(envAllow)` + `TERM=xterm-256color`).
  - When `req.GetHarness() == ""`: fall back to `$SHELL` in `req.GetRepoDir()`.

### 5.3 Reopening Preserved Intervention Worktrees *(Design Call)*
- Extend `rpc.Server.HumanAction` for `HUMAN_ACTION_KIND_START_PTY_INTERVENTION` (using the existing `HumanActionRequest.session_id` field—no proto change required):
  - When `req.GetSessionId() != ""`: look up `info` in `PTYManager`, validate `info.Kind == ptymgr.KindPausedNodeShell`, matching `info.RunID == req.GetRunId()` and `info.NodeID == req.GetNodeId()`, and verify `info.Dir` still exists on disk. If valid, spawn a new `KindPausedNodeShell` PTY directly inside the preserved `info.Dir` instead of provisioning a fresh worktree.
  - When `req.GetSessionId() == ""`: preserve existing behavior (`PreparePausedNodeWorktree` creates a fresh worktree from `baseTree`).
  - Scope: reuse is modal-scoped (closing the Complete Intervention Modal with `[Esc] Leave Paused` or restarting `cartd` means the next `[i]` starts a fresh worktree).

---

## 6. TUI Architecture & User Experience (`cart tui`)

### 6.1 Entrypoint & Connection
- Subcommand: `cart tui [--repo <dir>] [--plan <path>]`
  - `--repo`: target Git repository directory (defaults to current working directory).
  - `--plan`: default plan file path used by Plan/Run actions (defaults to `plan.star` inside `--repo`).
- Uses the exact same `connect(ctx)` helper as other `cart` subcommands (auto-starts local `cartd` over Unix socket, or dials `CART_REMOTE` via TLS + bearer token).
- Detects `isRemote := os.Getenv("CART_REMOTE") != ""` *(Design Call)*:
  - In **local mode** (default), all TUI actions work end-to-end.
  - In **`CART_REMOTE` mode**, monitoring (`ListRuns`, `GetRun`, `SubscribeRunEvents`), log blobs (`GetBlob`), running a local `.star` file (`n`, uploading source bytes via `EvalPlan`/`ApproveAndStartRun`), human actions (`a`, `t`, `i`, `x`), `clean` (`c`), and `doctor`/`ack`/`login` (`d`) all work over gRPC. Local-filesystem operations—LLM planning into a local `plan.star` (`p`), `$EDITOR` (`e`), local `git diff` in tab `[3]`, and `apply` (`m`)—are explicitly disabled with a clear `remote mode` status notice rather than adding remote file read/write RPCs in Milestone 2.

### 6.2 Screen Layout & Panes

```text
┌─ cart tui ─ <repoDir> ─────────────────────── [agy: ready+acked] ────┐
│ Runs (focused/tab)  │ Graph & Nodes                                  │
│ ▸ run-...-6208  OK  │  ✓ write-readme   [node]   agy   att=1         │
│   run-...-8ab8  PAU │  ⏸ review-readme  [gate]   AWAITING_HUMAN      │
│                     │    prompt: Review README.md before finalizing. │
│                     │                                                │
├─────────────────────┴────────────────────────────────────────────────┤
│ Inspector: [1] Events   [2] Log (Blob)   [3] Diff / Plan             │
│ (scrollable viewport showing selected tab content)                   │
├──────────────────────────────────────────────────────────────────────┤
│ p:Plan  n:Run  a:Approve  t:Retry  i:Shell  x:Reject  m:Apply  d:Doc │
└──────────────────────────────────────────────────────────────────────┘
```

- **Header bar:** Repo path, connection mode (`local` / `remote`), compact harness readiness badge summary from `Doctor`, and transient status/error banner.
- **Left pane — Runs:** All runs from `ListRuns` (newest first) showing short run ID, compact status badge (`RUN`, `PAU`, `OK`, `STOP`, `ERR`), and final branch indicator. Selecting a run loads `GetRun` and switches the live `SubscribeRunEvents` subscription to that run.
- **Right pane — Graph & Nodes:** Topological node list (`GetRun.Nodes` + `GetRun.Graph.Nodes` metadata) for the selected run, showing status icon, node ID, kind (`node`/`join`/`merge`/`gate`), executor, attempt/retries, exported branch, and inline gate `prompt` or `last_error` for the highlighted node.
- **Bottom pane — Inspector (scrollable viewport):**
  - **`[1]` Events:** Formatted chronological stream of `RunEvent` items for the selected run (seq, time, type, node, summary/branch). Auto-scrolls on new events unless the user scrolled up.
  - **`[2]` Log (Blob):** Lazily fetches `GetBlob(selectedNode.LastLogBlob)` and displays the full executor/oracle output. Shows an empty-state message when the node has no blob yet.
  - **`[3]` Diff / Plan:**
    - When a node with an `ExportedBranch` is selected (local mode): runs `git diff <branch>^..<branch>` (or for a `gate` with `AWAITING_HUMAN`, diffs its `BaseID`'s exported branch against its parent, so the human can review changes *before* approving the gate!).
    - When no run is selected (or selected node has no branch yet): displays the current `plan.star` contents if present.
- **Footer bar:** Context-sensitive keybinding hints (only highlighting actions valid for the current selection).

### 6.3 Core Interactive Workflows

#### A. Plan with LLM (`p`)
1. Opens **Plan Modal** with:
   - Task description text input (optional — leave empty to open interactive planner with Plan DSL instructions only).
   - Plan file path input (pre-filled with `--plan`, default `plan.star`).
   - Harness selector cycling through installed/ready harnesses (defaulting to first ready non-mock harness, e.g. `agy`, fallback `claude`, fallback `$SHELL`).
2. On confirm (`Enter`):
   - Calls `StartPTY(PTY_KIND_PLANNING, harness, repo_dir, prompt, plan_path, rows, cols)`.
   - Suspends Bubble Tea via `tea.Exec` and attaches the real terminal directly to `AttachPTY` (reusing shared raw-TTY + `SIGWINCH` attach logic refactored out of `cmd/cart/main.go`).
3. When the user exits the planner (`Ctrl+D` / `/exit`):
   - Bubble Tea resumes automatically.
   - Reads `<planPath>` from disk and calls `EvalPlan`.
   - Opens **Plan Review Modal**:
     - If `EvalPlan` **succeeded**: shows `Graph Digest` and `Preview` + toggles `[d] include-dirty`, `[v] revalidate`, plus actions `[Enter] Approve & Run`, `[e] Edit in $EDITOR`, `[p] Re-open Planner`, `[Esc] Close`.
     - If `EvalPlan` **failed** (or file not created): shows the exact Starlark validation error, plus actions `[p] Re-open Planner`, `[e] Edit in $EDITOR`, `[Esc] Close`.

#### B. Run Existing Plan (`n`)
1. Opens **Run Plan Modal** (plan file path pre-filled with `--plan`, default `plan.star`).
2. Reads file → calls `EvalPlan` → transitions directly into the same **Plan Review Modal** above.
3. On `[Enter] Approve & Run`: calls `ApproveAndStartRun` with `expected_digest`, closes modal, refreshes `ListRuns`, selects the newly created run, and starts streaming its events live.

#### C. Live Event Streaming & Refresh
- Whenever the selected `runID` changes, `cart tui` cancels any previous `SubscribeRunEvents` stream and starts a new background subscription goroutine sending Bubble Tea messages (`runEventMsg`, `runStreamErrMsg`).
- Each incoming event appends to the Events tab AND triggers a debounced/immediate `GetRun` + `ListRuns` refresh so node statuses, `LastError`, `LastLogBlob`, and `ExportedBranch` stay strictly consistent with `cartd` without duplicating reducer logic in the TUI.

#### D. Manual Gates & Paused Node Intervention
- **`[a]` Approve Gate:** Enabled when selected node is `NODE_KIND_GATE` and `NODE_STATUS_AWAITING_HUMAN`. Calls `HumanAction(APPROVE_GATE)` immediately and refreshes run state.
- **`[t]` Retry with Hint:** Enabled when selected node is `PAUSED_FAILED` or `PAUSED_BLOCKED`. Opens a single-line hint modal → calls `HumanAction(RETRY_WITH_HINT)`.
- **`[i]` Intervene (Paused Node Shell):** Enabled when selected node is `PAUSED_FAILED`, `PAUSED_BLOCKED`, or `AWAITING_HUMAN`.
  1. Calls `HumanAction(START_PTY_INTERVENTION)` to provision the isolated worktree and PTY session (`session_id`).
  2. Suspends Bubble Tea via `tea.Exec` and attaches to `AttachPTY(session_id)`.
  3. On shell exit, Bubble Tea resumes and opens **Complete Intervention Modal**:
     - `[Enter] Verify & Complete` → calls `HumanAction(COMPLETE_PTY_INTERVENTION)` (runs host `allow_write` + external Oracle). If it fails, displays the exact boundary/Oracle error in the modal with `[i] Re-open shell` (passing the previous `session_id` to `HumanAction(START_PTY_INTERVENTION)` per Section 5.3 to reuse the preserved worktree) or `[Esc] Dismiss`.
     - `[Esc] Leave Paused` → closes modal without completing.
- **`[x]` Reject Run:** Opens y/N confirmation modal → calls `HumanAction(REJECT_TO_REPLAN)`.

#### E. Apply & Clean Completed Runs
- **`[m]` Apply Branch:** Enabled when selected run is `RUN_STATUS_COMPLETED` and `FinalBranch != ""` (local mode).
  - Opens **Apply Modal**: target branch name input + `[f]` toggle for `--ff-only` (default `false` = new branch only, matching `snapshot.ApplyBranch` policy).
  - Runs `snapshot.ApplyBranch` and shows the result (created branch + `git checkout` hint, or fast-forwarded branch, or error).
- **`[c]` Clean Branches:** Opens y/N confirmation modal → calls `CleanRun`.

#### F. Doctor & Risk Ack (`d`)
- Opens **Doctor Modal** populated via `Doctor` RPC, listing each harness (`name`, `installed`, `ready`, `risk_acked`, `max_concurrency`, `detail`).
- Actions inside modal:
  - `[k]` Acknowledge selected harness risk (`AckHarnessRisk`).
  - `[l]` Launch vendor login PTY (`StartPTY(VENDOR_LOGIN)`) via `tea.Exec` and refresh `Doctor` on return.

### 6.4 Package Layout & Refactoring
- Extract reusable raw-TTY PTY attach helper (`AttachPTYInteractive(ctx, client, sessionID, stdin, stdout) (int, error)`) into `cartd/internal/rpc/pty_client.go` (or `internal/tui/pty_exec.go` shared with `cmd/cart/main.go`) so `cart login`, `cart attach`, `cart intervene`, and `cart tui` all share one tested implementation.
- Place TUI in `cartd/internal/tui/`:
  - `model.go`: Bubble Tea `Model`, state types, `Init`/`Update`, keyboard routing, pane focus.
  - `view.go`: Lip Gloss layout rendering (header, runs pane, graph/nodes pane, inspector viewport, footer, modals).
  - `commands.go`: async `tea.Cmd` wrappers around `cartv1.CartServiceClient`, `SubscribeRunEvents` subscription pump, `tea.Exec` PTY/editor commands, and local `git diff` / `snapshot.ApplyBranch` commands.
  - `model_test.go`: deterministic state-machine tests using a fake `cartv1.CartServiceClient` covering all core flows (load runs, select run, live event update, plan → eval → review → start, gate approve, retry with hint, intervention complete/failure, apply new branch vs `--ff-only`, doctor + ack).

---

## 7. Left to the Builder

- Exact Lip Gloss color palette, borders, truncation widths, and status glyphs (must degrade cleanly on standard 80×24+ terminals).
- Exact viewport keybindings (e.g., `j`/`k`, `PgUp`/`PgDn`, `g`/`G`) and pane-focus cycling (`Tab` / `Shift+Tab`).
- Minor layout breakpoints on narrow terminals (e.g., stacking Runs above Nodes below ~90 columns).
- Updating `AGENTS.md` to reflect that Milestone 2 prototype uses the Go TUI (`cart tui`) while native `cart-gui` is deferred post-prototype.
