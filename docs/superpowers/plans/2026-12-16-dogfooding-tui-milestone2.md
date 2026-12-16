# Milestone 2: Dogfooding TUI (`cart tui`) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build a pure-Go interactive TUI (`cart tui`) inside the `cart` binary—plus the minimal `cartd` planning-PTY and preserved-intervention-worktree extensions—so the full dogfooding loop (LLM planning → eval/review → run → live status/events/logs/diffs → gate approve / retry / shell intervene / reject → apply / clean / doctor) works end-to-end from one terminal UI.

**Architecture:** Extend `StartPTYRequest` with optional `prompt` and `plan_path` fields so `cartd` launches interactive vendor planners (`agy -i <prompt>`, `claude <prompt>`) seeded with a deterministic Starlark Plan DSL prompt, and allow `START_PTY_INTERVENTION` to reuse a preserved intervention worktree via `session_id`. Implement `cart tui` in `cartd/internal/tui` with Bubble Tea / Bubbles / Lip Gloss as a thin gRPC client using `tea.Exec` full-screen handoff for interactive PTYs (`PLANNING`, `PAUSED_NODE_SHELL`, `VENDOR_LOGIN`) and `$EDITOR`.

**Tech Stack:** Go (`CGO_ENABLED=0`), Protobuf / gRPC (`buf` + `protoc-gen-go`), `github.com/charmbracelet/bubbletea`, `github.com/charmbracelet/bubbles`, `github.com/charmbracelet/lipgloss`, `golang.org/x/sys/unix`, `github.com/creack/pty`.

**Spec:** `docs/superpowers/specs/2026-12-16-dogfooding-tui-design.md`

## Global Constraints

- Pure Go (`CGO_ENABLED=0`) static compilation MUST pass for both `./cmd/cartd` and `./cmd/cart`.
- Only pure-Go TUI libraries added to `cartd/go.mod`: `github.com/charmbracelet/bubbletea`, `github.com/charmbracelet/bubbles`, `github.com/charmbracelet/lipgloss` (and their pure-Go transitive deps).
- Protobuf changes in `proto/cart/v1/cart.proto` MUST be strictly additive and backward-compatible.
- English-only repository artifacts (code, comments, tests, docs, commit messages).
- Never duplicate orchestration/reducer logic inside the TUI; `cartd` remains the sole owner of run state.
- `cart` MUST never silently modify the user's checked-out branch or working tree outside an explicit `apply` action (new branch by default; `--ff-only` required for existing branches).
- Always commit with `git -c user.name="Ilya Skrypitsa" -c user.email="ilya.skrypitsa@gmail.com"`.

## Review Focus

1. **Stale event from previous run during rapid run switching:** an in-flight `runEventMsg` arriving for an unselected `runID` must be dropped and never pollute the newly selected run's Events pane (pinned in Task 4 `model_test.go`).
2. **Missing or invalid `plan.star` after exiting planner:** returning from `StartPTY(PLANNING)` when `<plan_path>` does not exist or fails `EvalPlan` must open the Plan Review Modal showing the error with `[p] Re-open Planner` and `[e] Edit` without crashing (pinned in Task 4 `model_test.go`).
3. **Mismatched or wrong-kind `session_id` on `START_PTY_INTERVENTION`:** passing a `session_id` from a different run/node or from `PTY_KIND_PLANNING` MUST return `InvalidArgument` / `FailedPrecondition` rather than opening a shell in the wrong directory (pinned in Task 2 `rpc_test.go`).
4. **Remote mode (`CART_REMOTE`) gating:** pressing `p` (Plan), `m` (Apply), or opening tab `[3]` (`Diff/Plan`) when `isRemote == true` must display a clear `remote mode` status banner without touching local disk/git, while `n` (Run local `.star`), `a`/`t`/`i`/`x`, `d`, and `[1]`/`[2]` remain functional (pinned in Task 4 `model_test.go`).
5. **Narrow or pre-sized terminal rendering (`0x0` and `60x18`):** calling `View()` before the first `tea.WindowSizeMsg` or on a narrow terminal must never panic and must stack/clamp cleanly (pinned in Task 4 `model_test.go`).

---

## File Structure Overview

- `proto/cart/v1/cart.proto` — add optional `prompt` (field 8) and `plan_path` (field 9) to `StartPTYRequest`; regenerate `cartd/gen/proto/go/cart/v1/cart.pb.go`.
- `cartd/internal/plan/planner_prompt.go` & `planner_prompt_test.go` — deterministic Starlark Plan DSL prompt builder (`BuildPlannerPrompt`).
- `cartd/internal/runner/harness.go` & `runner_test.go` — `PlanCommand(bin, initialPrompt string) []string` on `HarnessAdapter` and implementations (`agy`, `claude`, `mock`).
- `cartd/internal/rpc/server.go` & `rpc_test.go` — wire `StartPTY(PTY_KIND_PLANNING)` with `PlanCommand` + `BuildPlannerPrompt`; support modal-scoped preserved-worktree reuse in `HumanAction(START_PTY_INTERVENTION)` via `req.SessionId`.
- `cartd/internal/rpc/pty_client.go` & `pty_client_test.go` — shared raw-TTY + `SIGWINCH` interactive PTY attach helper (`AttachPTYInteractive`, `TerminalSize`, `MakeRawTerminal`) used by both CLI subcommands and `cart tui`.
- `cartd/internal/tui/{types.go,commands.go,model.go,view.go,model_test.go}` — Bubble Tea TUI model, async gRPC/git/exec commands, Lip Gloss views & modals, and deterministic state-machine tests.
- `cartd/cmd/cart/main.go` — refactor PTY attach to `rpc.AttachPTYInteractive` and wire `cart tui [--repo <dir>] [--plan <path>]`.
- `cartd/e2e_test.go` — end-to-end integration test exercising `StartPTY(PLANNING)` and `tui.Model` against a live Unix-socket `cartd`.

---

### Task 1: Protobuf Extension, Deterministic Planner Prompt & `PlanCommand` Adapters

**Files:**
- Modify: `proto/cart/v1/cart.proto:223-232`
- Regenerate: `cartd/gen/proto/go/cart/v1/cart.pb.go`
- Create: `cartd/internal/plan/planner_prompt.go`
- Create: `cartd/internal/plan/planner_prompt_test.go`
- Modify: `cartd/internal/runner/harness.go:25-166`
- Modify: `cartd/internal/runner/runner_test.go:118-145`
- Modify: `cartd/internal/engine/orchestrator_test.go:580-600`

**Interfaces:**
- Consumes: existing `proto/buf.yaml`, `proto/buf.gen.yaml`, `runner.HarnessAdapter`
- Produces:
  - `cartv1.StartPTYRequest.GetPrompt() string` and `GetPlanPath() string`
  - `plan.BuildPlannerPrompt(planPath string, userGoal string, availableHarnesses []string) string`
  - `runner.HarnessAdapter.PlanCommand(bin string, initialPrompt string) []string`

- [ ] **Step 1: Add optional fields `prompt = 8` and `plan_path = 9` to `StartPTYRequest` in `proto/cart/v1/cart.proto` and regenerate Go stubs**

Edit `proto/cart/v1/cart.proto` to append `string prompt = 8;` and `string plan_path = 9;` inside `StartPTYRequest`, then regenerate `cartd/gen/proto/go/cart/v1/cart.pb.go` via `buf generate` (using `buf` + `protoc-gen-go` + `protoc-gen-go-grpc` from `PATH` or installed to `/tmp/cart-proto-tools`).

- [ ] **Step 2: Write failing tests for `plan.BuildPlannerPrompt` and `HarnessAdapter.PlanCommand`**

Create `cartd/internal/plan/planner_prompt_test.go`:
```go
package plan

import (
	"strings"
	"testing"
)

func TestBuildPlannerPromptContainsDSLSpecHarnessesAndGoal(t *testing.T) {
	p := BuildPlannerPrompt("", "Add README.md", []string{"claude", "agy", "mock"})
	for _, want := range []string{
		"plan.star",
		"def plan(root):",
		"node(", "join(", "merge(", "gate(",
		"cmd(", "hermetic(", "all_of(",
		"allow_write",
		"agy, claude, mock",
		"Add README.md",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("planner prompt missing %q:\n%s", want, p)
		}
	}
	pCustom := BuildPlannerPrompt("plans/auth.star", "", []string{"agy"})
	if !strings.Contains(pCustom, "plans/auth.star") {
		t.Fatalf("expected custom plan path in prompt:\n%s", pCustom)
	}
}
```

In `cartd/internal/runner/runner_test.go`, extend `TestHarnessAdaptersCommandShapes` with assertions for `PlanCommand`:
- `agy.PlanCommand("agy", "make plan")` → `[]string{"agy", "-i", "make plan"}`
- `agy.PlanCommand("agy", "")` → `[]string{"agy"}`
- `claude.PlanCommand("claude", "make plan")` → `[]string{"claude", "make plan"}`
- `claude.PlanCommand("claude", "")` → `[]string{"claude"}`

- [ ] **Step 3: Run tests to verify RED**

Run: `cd cartd && CGO_ENABLED=0 go test -count=1 ./internal/plan ./internal/runner`
Expected: FAIL (`undefined: BuildPlannerPrompt`, `PlanCommand undefined`).

- [ ] **Step 4: Implement `plan.BuildPlannerPrompt` and `HarnessAdapter.PlanCommand`**

- Implement `BuildPlannerPrompt(planPath, userGoal string, availableHarnesses []string) string` in `cartd/internal/plan/planner_prompt.go`:
  - Default `planPath` to `"plan.star"` when blank.
  - Sort & deduplicate `availableHarnesses` for deterministic output.
  - Emit concise instructions covering: Starlark pure subset (no `while`, no recursion, use `+` for multiline strings), required `def plan(root):`, exact signatures for `node`, `join`, `merge`, `gate`, `cmd`, `hermetic`, `all_of`, target `planPath`, available harnesses, and `userGoal` when non-empty.
- Add `PlanCommand(bin string, initialPrompt string) []string` to `HarnessAdapter` in `cartd/internal/runner/harness.go`:
  - `agyAdapter`: `[]string{bin, "-i", initialPrompt}` if `initialPrompt != ""` else `[]string{bin}`.
  - `claudeAdapter`: `[]string{bin, initialPrompt}` if `initialPrompt != ""` else `[]string{bin}`.
  - `MockAdapter`: if `os.Getenv("CART_MOCK_PLAN_CMD") != ""` run `sh -c "$CART_MOCK_PLAN_CMD" cart-mock-plan <initialPrompt>`, else `[]string{"sh", "-c", "printf 'mock planner session\\n'"}`.
- Add stub `func (c *customMockAdapter) PlanCommand(bin, _ string) []string { return []string{"true"} }` in `cartd/internal/engine/orchestrator_test.go`.

- [ ] **Step 5: Run tests to verify GREEN**

Run: `cd cartd && CGO_ENABLED=0 go test -count=1 ./internal/plan ./internal/runner ./internal/engine`
Expected: PASS across all 3 packages.

- [ ] **Step 6: Commit**

```bash
git add proto/ cartd/gen/ cartd/internal/plan/ cartd/internal/runner/ cartd/internal/engine/orchestrator_test.go
git -c user.name="Ilya Skrypitsa" -c user.email="ilya.skrypitsa@gmail.com" commit -m "feat(proto,plan,runner): add planning PTY prompt fields, planner prompt builder, and PlanCommand adapters"
```

---

### Task 2: Daemon Planning-PTY Wiring & Preserved Intervention Worktree Reuse

**Files:**
- Modify: `cartd/internal/rpc/server.go:295-335,378-405`
- Modify: `cartd/internal/rpc/rpc_test.go`

**Interfaces:**
- Consumes: `cartv1.StartPTYRequest.{GetPrompt,GetPlanPath}`, `plan.BuildPlannerPrompt`, `runner.HarnessAdapter.PlanCommand`, `ptymgr.Manager.GetInfo`
- Produces:
  - `rpc.Server.StartPTY(PTY_KIND_PLANNING)` launching `adapter.PlanCommand(bin, plan.BuildPlannerPrompt(...))`
  - `rpc.Server.HumanAction(START_PTY_INTERVENTION)` reusing preserved `info.Dir` when `req.SessionId != ""` passes validation

- [ ] **Step 1: Write failing tests in `cartd/internal/rpc/rpc_test.go`**

Add two tests:
1. `TestStartPTYPlanningUsesAdapterPlanCommandAndPrompt`: sets `t.Setenv("CART_MOCK_PLAN_CMD", "printf 'PROMPT=%s' \"$1\"")`, starts `StartPTY` with `PTY_KIND_PLANNING`, `Harness: "mock"`, `Prompt: "add auth"`, `PlanPath: "custom.star"`, attaches via `AttachPTY`, and asserts output contains `"custom.star"`, `"add auth"`, and `"def plan(root):"`.
2. `TestStartPTYInterventionReusesPreservedWorktreeAndRejectsMismatchedSession`:
   - Runs a failing node to `PAUSED_FAILED`, calls `HumanAction(START_PTY_INTERVENTION)` → gets `sess1` and `wtDir1`.
   - Writes a marker file in `wtDir1` that still fails Oracle, calls `COMPLETE_PTY_INTERVENTION` (fails, preserving `wtDir1`).
   - Calls `HumanAction(START_PTY_INTERVENTION)` with `SessionId: sess1`, `RunId`, `NodeId` → gets `sess2` and asserts `resp2.Detail == wtDir1` (same directory, marker file still present!).
   - Verifies Review Focus #3: calling `START_PTY_INTERVENTION` with a `PTY_KIND_PLANNING` session ID or mismatched `RunId`/`NodeId` returns `codes.InvalidArgument` / `codes.FailedPrecondition`.

- [ ] **Step 2: Run tests to verify RED**

Run: `cd cartd && CGO_ENABLED=0 go test -count=1 -run 'TestStartPTYPlanning|TestStartPTYInterventionReuse' ./internal/rpc`
Expected: FAIL (planning runs raw binary/shell without prompt; intervention creates a brand-new worktree dir and ignores `session_id`).

- [ ] **Step 3: Implement planning-PTY wiring and preserved-worktree reuse in `cartd/internal/rpc/server.go`**

- In `StartPTY` `case PTY_KIND_PLANNING`:
  - If `req.GetHarness() != ""`: look up `adapter` via `s.deps.Registry.Get(req.GetHarness())` (return `InvalidArgument` if unknown), resolve binary & `envAllow` via `s.deps.Config.HarnessSnapshot`, collect harness names from `s.deps.Config.SnapshotHarnesses()`, build `plannerPrompt := plan.BuildPlannerPrompt(req.GetPlanPath(), req.GetPrompt(), harnessNames)`, and set `cmd = adapter.PlanCommand(bin, plannerPrompt)`.
- In `HumanAction` `case HUMAN_ACTION_KIND_START_PTY_INTERVENTION`:
  - If `req.GetSessionId() != ""`: call `info, err := s.deps.PTYManager.GetInfo(req.GetSessionId())` → validate `err == nil`, `info.Kind == ptymgr.KindPausedNodeShell`, `info.RunID == req.GetRunId()`, `info.NodeID == req.GetNodeId()`, and `os.Stat(info.Dir)` is a directory; otherwise return `codes.InvalidArgument` / `codes.FailedPrecondition`. Reuse `wtDir = info.Dir`.
  - Otherwise call `s.deps.Orchestrator.PreparePausedNodeWorktree(ctx, req.GetRunId(), req.GetNodeId())`.

- [ ] **Step 4: Run tests to verify GREEN**

Run: `cd cartd && CGO_ENABLED=0 go test -count=1 ./internal/rpc && go test -race -count=1 ./internal/rpc`
Expected: PASS with 0 races.

- [ ] **Step 5: Commit**

```bash
git add cartd/internal/rpc/server.go cartd/internal/rpc/rpc_test.go
git -c user.name="Ilya Skrypitsa" -c user.email="ilya.skrypitsa@gmail.com" commit -m "feat(rpc): wire planning PTY prompt command and preserved intervention worktree reuse"
```

---

### Task 3: Shared Interactive PTY Client Helper & Bubble Tea Dependencies

**Files:**
- Modify: `cartd/go.mod`, `cartd/go.sum`
- Create: `cartd/internal/rpc/pty_client.go`
- Create: `cartd/internal/rpc/pty_client_test.go`
- Modify: `cartd/cmd/cart/main.go:370-550`

**Interfaces:**
- Consumes: `cartv1.CartServiceClient.AttachPTY`, `github.com/creack/pty`, `golang.org/x/sys/unix`
- Produces:
  - `rpc.TerminalSize(f *os.File) (rows uint32, cols uint32)`
  - `rpc.MakeRawTerminal(fd int) (restore func(), isTTY bool)`
  - `rpc.AttachPTYInteractive(ctx context.Context, client cartv1.CartServiceClient, sessionID string, stdin *os.File, stdout io.Writer) (int, error)`

- [ ] **Step 1: Add pure-Go Bubble Tea dependencies to `cartd/go.mod`**

Run `go get` inside `cartd/` for:
- `github.com/charmbracelet/bubbletea`
- `github.com/charmbracelet/bubbles`
- `github.com/charmbracelet/lipgloss`
Verify `CGO_ENABLED=0 go build ./...` succeeds with no CGo requirements.

- [ ] **Step 2: Write failing test `TestAttachPTYInteractiveStreamsOutputAndExitCode` in `cartd/internal/rpc/pty_client_test.go`**

Test starts an in-process Unix-socket `rpc.Server`, launches a `VENDOR_LOGIN` `mock` PTY session, invokes `AttachPTYInteractive(ctx, client, sessID, devNullFile, &outBuf)`, and verifies `exitCode == 0`, `err == nil`, and `outBuf.String()` contains `"mock harness requires no login"`.

- [ ] **Step 3: Run test to verify RED**

Run: `cd cartd && CGO_ENABLED=0 go test -count=1 -run TestAttachPTYInteractive ./internal/rpc`
Expected: FAIL (`undefined: AttachPTYInteractive`).

- [ ] **Step 4: Implement `cartd/internal/rpc/pty_client.go` and refactor `cartd/cmd/cart/main.go`**

- Move `makeRawTerminal` and `attachSession` core logic from `cmd/cart/main.go` into `rpc.MakeRawTerminal`, `rpc.TerminalSize`, and `rpc.AttachPTYInteractive` (returning `(exitCode, err)` instead of calling `os.Exit` directly, restoring terminal before returning, and handling `SIGWINCH` only when `isTTY` is true).
- Update `cmd/cart/main.go` (`cmdLogin`, `attachSession`) to call `rpc.TerminalSize` and `rpc.AttachPTYInteractive`.

- [ ] **Step 5: Run tests and build CLI to verify GREEN**

Run: `cd cartd && CGO_ENABLED=0 go test -count=1 ./internal/rpc && CGO_ENABLED=0 go build ./cmd/cart`
Expected: PASS and exit 0.

- [ ] **Step 6: Commit**

```bash
git add cartd/go.mod cartd/go.sum cartd/internal/rpc/pty_client.go cartd/internal/rpc/pty_client_test.go cartd/cmd/cart/main.go
git -c user.name="Ilya Skrypitsa" -c user.email="ilya.skrypitsa@gmail.com" commit -m "feat(rpc): add shared AttachPTYInteractive helper and Bubble Tea dependencies"
```

---

### Task 4: Dogfooding TUI State Machine, Async Commands, Lip Gloss Views & Modals (`cartd/internal/tui`)

**Files:**
- Create: `cartd/internal/tui/types.go`
- Create: `cartd/internal/tui/commands.go`
- Create: `cartd/internal/tui/model.go`
- Create: `cartd/internal/tui/view.go`
- Create: `cartd/internal/tui/model_test.go`

**Interfaces:**
- Consumes: `cartv1.CartServiceClient`, `rpc.AttachPTYInteractive`, `rpc.TerminalSize`, `snapshot.ApplyBranch`, `snapshot.ApplyOptions`
- Produces:
  - `tui.Config{RepoDir string, PlanPath string, IsRemote bool}`
  - `tui.NewModel(client cartv1.CartServiceClient, cfg Config) *Model`
  - `tui.Run(ctx context.Context, client cartv1.CartServiceClient, cfg Config) error`

- [ ] **Step 1: Write failing state-machine tests in `cartd/internal/tui/model_test.go`**

Implement a thread-safe `fakeCartClient` (implementing `cartv1.CartServiceClient`) and `fakeExecFactory` (returning controllable `tea.Cmd`s for PTY/editor handoffs), and write deterministic tests covering every spec workflow and Review Focus item:
1. `TestModelInitLoadsRunsDoctorAndSelectsFirstRun` — verifies `ListRuns`, `Doctor`, `GetRun`, and header badges.
2. `TestModelLiveEventsUpdateInspectorAndDropStaleRunEvents` (**Review Focus #1**) — verifies incoming `runEventMsg` updates Events tab & refreshes run, while a stale event for an older unselected `runID` is ignored.
3. `TestModelPlanFlowEvalSuccessAndMissingOrInvalidPlan` (**Review Focus #2**) — tests `p` → Plan Modal → `StartPTY(PLANNING)` + exec handoff → return → `EvalPlan` success → Plan Review Modal → `[Enter]` `ApproveAndStartRun`; AND missing/invalid `plan.star` opens Plan Review Modal with error + `[p]`/`[e]` actions without crashing.
4. `TestModelGateApproveRetryHintAndReject` — tests `[a]` on `AWAITING_HUMAN` gate, `[t]` retry modal with hint on `PAUSED_FAILED`, `[x]` reject confirmation.
5. `TestModelInterventionCompleteFailureReusesSessionID` — tests `[i]` → `START_PTY_INTERVENTION` → exec return → Complete Intervention Modal → failed `COMPLETE_PTY_INTERVENTION` displays error → pressing `[i]` calls `START_PTY_INTERVENTION` passing the previous `session_id`!
6. `TestModelApplyBranchDefaultNewAndFFOnlyAndClean` — tests `[m]` Apply Modal toggling `[f]` (`--ff-only`) and `[c]` Clean confirmation.
7. `TestModelDoctorAckAndLogin` — tests `[d]` Doctor Modal → `[k]` `AckHarnessRisk` and `[l]` `StartPTY(VENDOR_LOGIN)`.
8. `TestModelRemoteModeGuardsLocalActions` (**Review Focus #4**) — with `IsRemote: true`, pressing `p`, `m`, or viewing tab `[3]` sets clear `remote mode` notice without calling local disk/git helpers, while `n`, `a`, `d`, and `[1]`/`[2]` still work.
9. `TestModelViewSafeBeforeResizeAndOnNarrowTerminal` (**Review Focus #5**) — calls `View()` at `0x0`, `60x18`, and `140x40` with populated state and modals without panicking.

- [ ] **Step 2: Run tests to verify RED**

Run: `cd cartd && CGO_ENABLED=0 go test -count=1 ./internal/tui`
Expected: FAIL (package/symbols undefined).

- [ ] **Step 3: Implement `types.go`, `commands.go`, `model.go`, and `view.go` in `cartd/internal/tui/`**

- `types.go`:
  - `Config{RepoDir, PlanPath string; IsRemote bool}`, `FocusPane` (`PaneRuns`, `PaneNodes`, `PaneInspector`), `InspectorTab` (`TabEvents`, `TabLog`, `TabDiffPlan`), `ModalKind` (`ModalNone`, `ModalPlan`, `ModalRunPlan`, `ModalPlanReview`, `ModalRetryHint`, `ModalCompleteIntervention`, `ModalConfirmReject`, `ModalApply`, `ModalConfirmClean`, `ModalDoctor`).
  - `ExecFactory` interface (`AttachPTY(sessionID string, onDone func(int, error) tea.Msg) tea.Cmd`, `EditFile(path string, onDone func(error) tea.Msg) tea.Cmd`) with default `tea.Exec` implementation using `rpc.AttachPTYInteractive` and `$EDITOR` (fallback `vi`).
- `commands.go`:
  - Async `tea.Cmd` functions for all RPCs (`listRunsCmd`, `getRunCmd`, `doctorCmd`, `evalPlanFileCmd`, `startRunCmd`, `getBlobCmd`, `humanActionCmd`, `ackHarnessCmd`, `cleanRunCmd`, `startPTYCmd`), local `loadNodeDiffOrPlanCmd` (handles both accepted node branches and `AWAITING_HUMAN` gate base branches), `applyBranchCmd` (calls `snapshot.ApplyBranch`), and a cancellable `SubscribeRunEvents` subscription pump delivering `runEventMsg` / `runStreamClosedMsg` cleanly via a per-subscription `chan tea.Msg` + `context.CancelFunc`.
- `model.go`:
  - Pure Bubble Tea `Model` handling `Init`, `Update` (global keys, pane focus `Tab`/`Shift+Tab`, `↑`/`↓`/`j`/`k`, inspector tabs `1`/`2`/`3` + viewport scroll, context-sensitive actions `p`/`n`/`a`/`t`/`i`/`x`/`m`/`c`/`d`/`r`/`q`, modal input via `bubbles/textinput`, `IsRemote` guards, cancellation of old event stream on run switch and on quit).
  - Export `Run(ctx context.Context, client cartv1.CartServiceClient, cfg Config) error` running `tea.NewProgram(m, tea.WithAltScreen())`.
- `view.go`:
  - Clean Lip Gloss 3-pane layout (`Runs` + `Graph & Nodes` on top, `Inspector` viewport on bottom; stacks Runs above Nodes when `width < 90`), inline gate `prompt` and `last_error`, centered modal overlays, and safe width/height clamping when `width == 0 || height == 0`.

- [ ] **Step 4: Run tests with and without `-race` to verify GREEN**

Run: `cd cartd && CGO_ENABLED=0 go test -count=1 -v ./internal/tui && go test -race -count=1 ./internal/tui`
Expected: PASS, 0 races.

- [ ] **Step 5: Commit**

```bash
git add cartd/internal/tui/
git -c user.name="Ilya Skrypitsa" -c user.email="ilya.skrypitsa@gmail.com" commit -m "feat(tui): add Bubble Tea dogfooding TUI with planning, live monitoring, logs, diffs, and gate actions"
```

---

### Task 5: Wire `cart tui` Subcommand & End-to-End Verification

**Files:**
- Modify: `cartd/cmd/cart/main.go:44-110`
- Modify: `cartd/e2e_test.go`

**Interfaces:**
- Consumes: `tui.Run`, `tui.NewModel`, `tui.Config`, `rpc.Server`
- Produces: `cart tui [--repo <dir>] [--plan <path>]` CLI entrypoint

- [ ] **Step 1: Add E2E test `TestEndToEndTUIPlanningAndGateApproval` in `cartd/e2e_test.go`**

Spins up a live Unix-socket `cartd` (with `CART_MOCK_PLAN_CMD` writing a valid `plan.star` with a `node` + `gate`, and `CART_MOCK_CMD` satisfying the oracle), constructs `tui.NewModel(client, tui.Config{RepoDir: repo, PlanPath: planPath})`, drives it through:
1. `StartPTY(PTY_KIND_PLANNING)` → executes mock planner writing `plan.star`,
2. `EvalPlan` → Plan Review Modal → `ApproveAndStartRun`,
3. Live event streaming until gate hits `AWAITING_HUMAN`,
4. Pressing `a` to approve the gate → run reaches `RUN_STATUS_COMPLETED`,
5. Applying via `snapshot.ApplyBranch` to a new branch `feat/tui-e2e` and verifying the resulting file exists on that branch.

- [ ] **Step 2: Run E2E test to verify RED**

Run: `cd cartd && CGO_ENABLED=0 go test -count=1 -run TestEndToEndTUI .`
Expected: FAIL (until `cmdTUI` and any glue are wired, or passes on `tui.NewModel` — wire `cart tui` subcommand in `cmd/cart/main.go` and assert `cart tui --help` / `cart` usage output includes `tui`).

- [ ] **Step 3: Wire `cart tui [--repo <dir>] [--plan <path>]` in `cartd/cmd/cart/main.go`**

Add `case "tui": cmdTUI(client, args)` to `main()`, add `cart tui [--repo <dir>] [--plan <path>]` to `usage()`, and implement `cmdTUI`:
- Parses `--repo` (default `os.Getwd()`) and `--plan` (default `"plan.star"`).
- Detects `isRemote := os.Getenv("CART_REMOTE") != ""`.
- Calls `tui.Run(context.Background(), client, tui.Config{RepoDir: targetRepo, PlanPath: *planPath, IsRemote: isRemote})`.

- [ ] **Step 4: Run full verification suite, race detector, and static binary builds**

Run:
```bash
cd cartd
CGO_ENABLED=0 go test -count=1 ./...
go test -race -count=1 ./...
CGO_ENABLED=0 go build -o ./bin/cartd ./cmd/cartd
CGO_ENABLED=0 go build -o ./bin/cart ./cmd/cart
```
Expected: ALL packages PASS (`CGO_ENABLED=0` and `-race`), both static binaries compile cleanly with exit 0.

- [ ] **Step 5: Commit**

```bash
git add cartd/cmd/cart/main.go cartd/e2e_test.go
git -c user.name="Ilya Skrypitsa" -c user.email="ilya.skrypitsa@gmail.com" commit -m "feat(cli): wire cart tui subcommand and add end-to-end TUI integration test"
```
