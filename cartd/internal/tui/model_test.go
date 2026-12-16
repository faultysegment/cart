package tui

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
	"github.com/faultysegment/cart/cartd/internal/snapshot"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeCartClient struct {
	cartv1.CartServiceClient

	mu                 sync.Mutex
	runs               []*cartv1.RunSummary
	runDetails         map[string]*cartv1.GetRunResponse
	harnesses          []*cartv1.HarnessStatus
	blobs              map[string][]byte
	evalResp           *cartv1.EvalPlanResponse
	evalErr            error
	startRunResp       *cartv1.ApproveAndStartRunResponse
	startRunErr        error
	startPTYResp       *cartv1.StartPTYResponse
	startPTYErr        error
	humanActionFn      func(*cartv1.HumanActionRequest) (*cartv1.HumanActionResponse, error)
	ackCalls           []string
	cleanCalls         []string
	humanCalls         []*cartv1.HumanActionRequest
	startPTYCalls      []*cartv1.StartPTYRequest
	approveStartCalls  []*cartv1.ApproveAndStartRunRequest
	subscribeStreamErr error
}

func newFakeCartClient() *fakeCartClient {
	return &fakeCartClient{
		runDetails: map[string]*cartv1.GetRunResponse{},
		blobs:      map[string][]byte{},
		harnesses: []*cartv1.HarnessStatus{
			{Name: "agy", Binary: "agy", Installed: true, Ready: true, RiskAcked: true, MaxConcurrency: 1, Detail: "1.4.12"},
			{Name: "claude", Binary: "claude", Installed: true, Ready: true, RiskAcked: false, MaxConcurrency: 2, Detail: "1.0.0"},
			{Name: "mock", Binary: "mock", Installed: true, Ready: true, RiskAcked: true, MaxConcurrency: 4, Detail: "mock"},
		},
		startPTYResp: &cartv1.StartPTYResponse{SessionId: "pty-test-1"},
		startRunResp: &cartv1.ApproveAndStartRunResponse{RunId: "run-new-1", GraphDigest: "digest-new"},
		evalResp: &cartv1.EvalPlanResponse{
			Graph:   &cartv1.GraphIR{Digest: "digest-new", RootId: "root", TargetId: "s1", Order: []string{"s1"}},
			Preview: "Graph Digest: digest-new\nTarget: s1 (1 nodes)\n",
		},
	}
}

func (f *fakeCartClient) ListRuns(_ context.Context, _ *cartv1.ListRunsRequest, _ ...grpc.CallOption) (*cartv1.ListRunsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &cartv1.ListRunsResponse{Runs: append([]*cartv1.RunSummary(nil), f.runs...)}, nil
}

func (f *fakeCartClient) GetRun(_ context.Context, req *cartv1.GetRunRequest, _ ...grpc.CallOption) (*cartv1.GetRunResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.runDetails[req.GetRunId()]; ok {
		return r, nil
	}
	return nil, status.Errorf(codes.NotFound, "run %q not found", req.GetRunId())
}

func (f *fakeCartClient) Doctor(_ context.Context, _ *cartv1.DoctorRequest, _ ...grpc.CallOption) (*cartv1.DoctorResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &cartv1.DoctorResponse{Harnesses: append([]*cartv1.HarnessStatus(nil), f.harnesses...)}, nil
}

func (f *fakeCartClient) AckHarnessRisk(_ context.Context, req *cartv1.AckHarnessRiskRequest, _ ...grpc.CallOption) (*cartv1.AckHarnessRiskResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ackCalls = append(f.ackCalls, req.GetHarness())
	for _, h := range f.harnesses {
		if h.Name == req.GetHarness() {
			h.RiskAcked = true
		}
	}
	return &cartv1.AckHarnessRiskResponse{Harness: req.GetHarness(), AckedAt: "2026-12-16T20:00:00Z"}, nil
}

func (f *fakeCartClient) EvalPlan(_ context.Context, _ *cartv1.EvalPlanRequest, _ ...grpc.CallOption) (*cartv1.EvalPlanResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.evalErr != nil {
		return nil, f.evalErr
	}
	return f.evalResp, nil
}

func (f *fakeCartClient) ApproveAndStartRun(_ context.Context, req *cartv1.ApproveAndStartRunRequest, _ ...grpc.CallOption) (*cartv1.ApproveAndStartRunResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.approveStartCalls = append(f.approveStartCalls, req)
	if f.startRunErr != nil {
		return nil, f.startRunErr
	}
	return f.startRunResp, nil
}

func (f *fakeCartClient) GetBlob(_ context.Context, req *cartv1.GetBlobRequest, _ ...grpc.CallOption) (*cartv1.GetBlobResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.blobs[req.GetSha256()]; ok {
		return &cartv1.GetBlobResponse{Data: b}, nil
	}
	return nil, status.Errorf(codes.NotFound, "blob not found")
}

func (f *fakeCartClient) HumanAction(_ context.Context, req *cartv1.HumanActionRequest, _ ...grpc.CallOption) (*cartv1.HumanActionResponse, error) {
	f.mu.Lock()
	f.humanCalls = append(f.humanCalls, req)
	fn := f.humanActionFn
	f.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return &cartv1.HumanActionResponse{Accepted: true, Detail: "ok"}, nil
}

func (f *fakeCartClient) StartPTY(_ context.Context, req *cartv1.StartPTYRequest, _ ...grpc.CallOption) (*cartv1.StartPTYResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startPTYCalls = append(f.startPTYCalls, req)
	if f.startPTYErr != nil {
		return nil, f.startPTYErr
	}
	return f.startPTYResp, nil
}

func (f *fakeCartClient) CleanRun(_ context.Context, req *cartv1.CleanRunRequest, _ ...grpc.CallOption) (*cartv1.CleanRunResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleanCalls = append(f.cleanCalls, req.GetRunId())
	return &cartv1.CleanRunResponse{Cleaned: true}, nil
}

func (f *fakeCartClient) SubscribeRunEvents(_ context.Context, _ *cartv1.SubscribeRunEventsRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[cartv1.RunEvent], error) {
	if f.subscribeStreamErr != nil {
		return nil, f.subscribeStreamErr
	}
	return nil, errors.New("stream disabled in unit test")
}

type fakeExecFactory struct {
	mu           sync.Mutex
	ptySessions  []string
	editedFiles  []string
	onAttachHook func(sessionID string)
}

func (e *fakeExecFactory) AttachPTY(sessionID string, onDone func(int, error) tea.Msg) tea.Cmd {
	return func() tea.Msg {
		e.mu.Lock()
		e.ptySessions = append(e.ptySessions, sessionID)
		hook := e.onAttachHook
		e.mu.Unlock()
		if hook != nil {
			hook(sessionID)
		}
		return onDone(0, nil)
	}
}

func (e *fakeExecFactory) EditFile(path string, onDone func(error) tea.Msg) tea.Cmd {
	return func() tea.Msg {
		e.mu.Lock()
		e.editedFiles = append(e.editedFiles, path)
		e.mu.Unlock()
		return onDone(nil)
	}
}

// drainCmd executes returned tea.Cmds breadth-first (skipping nil/infinite subscription pumps).
func drainCmd(m *Model, cmd tea.Cmd) {
	queue := []tea.Cmd{cmd}
	for steps := 0; len(queue) > 0 && steps < 32; steps++ {
		c := queue[0]
		queue = queue[1:]
		if c == nil {
			continue
		}
		msg := c()
		if msg == nil {
			continue
		}
		if batch, ok := msg.(tea.BatchMsg); ok {
			queue = append(queue, batch...)
			continue
		}
		_, next := m.Update(msg)
		if next != nil {
			queue = append(queue, next)
		}
	}
}

func keyMsg(s string) tea.KeyMsg {
	switch s {
	case "enter":
		return tea.KeyMsg{Type: tea.KeyEnter}
	case "esc":
		return tea.KeyMsg{Type: tea.KeyEsc}
	case "tab":
		return tea.KeyMsg{Type: tea.KeyTab}
	case "down":
		return tea.KeyMsg{Type: tea.KeyDown}
	case "up":
		return tea.KeyMsg{Type: tea.KeyUp}
	default:
		return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
	}
}

func TestModelInitLoadsRunsDoctorAndSelectsFirstRun(t *testing.T) {
	fc := newFakeCartClient()
	fc.runs = []*cartv1.RunSummary{
		{RunId: "run-1", Status: cartv1.RunStatus_RUN_STATUS_PAUSED, RepoDir: "/tmp/repo"},
	}
	fc.runDetails["run-1"] = &cartv1.GetRunResponse{
		Summary: fc.runs[0],
		Graph: &cartv1.GraphIR{
			Digest: "d1", RootId: "root", TargetId: "g1", Order: []string{"n1", "g1"},
			Nodes: []*cartv1.NodeSpec{
				{Id: "n1", Kind: cartv1.NodeKind_NODE_KIND_NODE, BaseId: "root", Executor: "agy"},
				{Id: "g1", Kind: cartv1.NodeKind_NODE_KIND_GATE, BaseId: "n1", Prompt: "Check README"},
			},
		},
		Nodes: []*cartv1.NodeState{
			{Id: "n1", Kind: cartv1.NodeKind_NODE_KIND_NODE, Status: cartv1.NodeStatus_NODE_STATUS_PASSED, ExportedBranch: "cart/run-1/n1"},
			{Id: "g1", Kind: cartv1.NodeKind_NODE_KIND_GATE, Status: cartv1.NodeStatus_NODE_STATUS_AWAITING_HUMAN},
		},
	}

	m := NewModel(fc, Config{RepoDir: "/tmp/repo", PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	if m.selectedRunID() != "run-1" {
		t.Fatalf("expected run-1 selected, got %q", m.selectedRunID())
	}
	if len(m.harnesses) != 3 {
		t.Fatalf("expected 3 harnesses loaded from Doctor, got %d", len(m.harnesses))
	}
	if m.currentRun == nil || len(m.currentRun.GetNodes()) != 2 {
		t.Fatalf("expected GetRun populated with 2 nodes, got %+v", m.currentRun)
	}
}

func TestModelLiveEventsUpdateInspectorAndDropStaleRunEvents(t *testing.T) {
	fc := newFakeCartClient()
	fc.runs = []*cartv1.RunSummary{
		{RunId: "run-a", Status: cartv1.RunStatus_RUN_STATUS_RUNNING},
		{RunId: "run-b", Status: cartv1.RunStatus_RUN_STATUS_RUNNING},
	}
	fc.runDetails["run-a"] = &cartv1.GetRunResponse{Summary: fc.runs[0]}
	fc.runDetails["run-b"] = &cartv1.GetRunResponse{Summary: fc.runs[1]}

	m := NewModel(fc, Config{RepoDir: t.TempDir(), PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	// Switch to run-b.
	_, cmd := m.Update(keyMsg("down"))
	drainCmd(m, cmd)
	if m.selectedRunID() != "run-b" {
		t.Fatalf("expected run-b selected, got %q", m.selectedRunID())
	}

	// Review Focus #1: Stale event from run-a must be dropped!
	m.Update(runEventMsg{
		runID: "run-a",
		event: &cartv1.RunEvent{Seq: 1, RunId: "run-a", Type: "NodeAccepted"},
	})
	if len(m.events) != 0 {
		t.Fatalf("stale event from run-a polluted run-b events: %+v", m.events)
	}

	// Event for run-b is recorded.
	m.Update(runEventMsg{
		runID:  "run-b",
		subGen: m.subGen,
		event:  &cartv1.RunEvent{Seq: 2, RunId: "run-b", Type: "OracleChecked"},
	})
	if len(m.events) != 1 || m.events[0].GetType() != "OracleChecked" {
		t.Fatalf("expected run-b event recorded, got %+v", m.events)
	}
}

func TestModelPlanFlowEvalSuccessAndMissingOrInvalidPlan(t *testing.T) {
	repo := t.TempDir()
	planFile := filepath.Join(repo, "plan.star")

	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = fe
	drainCmd(m, m.Init())

	// Review Focus #2: Plan exits without creating plan.star -> opens Plan Review modal with error cleanly.
	_, cmd := m.Update(keyMsg("p"))
	drainCmd(m, cmd)
	if m.modal != ModalPlan {
		t.Fatalf("expected ModalPlan, got %v", m.modal)
	}
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalPlanReview || m.planReviewErr == "" {
		t.Fatalf("expected ModalPlanReview with missing file error, got modal=%v err=%q", m.modal, m.planReviewErr)
	}

	// Now simulate planner writing valid plan.star when re-opened from review modal (`p` -> Enter).
	fe.onAttachHook = func(_ string) {
		_ = os.WriteFile(planFile, []byte("def plan(root):\n    return root\n"), 0o644)
	}
	_, cmd = m.Update(keyMsg("p"))
	drainCmd(m, cmd)
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalPlanReview || m.planReviewErr != "" || m.planEval == nil {
		t.Fatalf("expected ModalPlanReview with valid EvalPlan, got modal=%v err=%q eval=%+v", m.modal, m.planReviewErr, m.planEval)
	}

	// Toggle include-dirty (`d`) and approve & run (`enter`).
	_, _ = m.Update(keyMsg("d"))
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalNone {
		t.Fatalf("expected modal closed after ApproveAndStartRun, got %v", m.modal)
	}
	if len(fc.approveStartCalls) != 1 || !fc.approveStartCalls[0].IncludeDirty || fc.approveStartCalls[0].ExpectedDigest != "digest-new" {
		t.Fatalf("unexpected ApproveAndStartRun call: %+v", fc.approveStartCalls)
	}
}

func TestModelGateApproveRetryHintAndReject(t *testing.T) {
	fc := newFakeCartClient()
	fc.runs = []*cartv1.RunSummary{{RunId: "run-1", Status: cartv1.RunStatus_RUN_STATUS_PAUSED}}
	fc.runDetails["run-1"] = &cartv1.GetRunResponse{
		Summary: fc.runs[0],
		Nodes: []*cartv1.NodeState{
			{Id: "g1", Kind: cartv1.NodeKind_NODE_KIND_GATE, Status: cartv1.NodeStatus_NODE_STATUS_AWAITING_HUMAN},
			{Id: "n2", Kind: cartv1.NodeKind_NODE_KIND_NODE, Status: cartv1.NodeStatus_NODE_STATUS_PAUSED_FAILED},
		},
	}

	m := NewModel(fc, Config{RepoDir: t.TempDir(), PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	// Approve gate on g1.
	_, cmd := m.Update(keyMsg("a"))
	drainCmd(m, cmd)
	if len(fc.humanCalls) != 1 || fc.humanCalls[0].Action != cartv1.HumanActionKind_HUMAN_ACTION_KIND_APPROVE_GATE || fc.humanCalls[0].NodeId != "g1" {
		t.Fatalf("expected APPROVE_GATE on g1, got %+v", fc.humanCalls)
	}

	// Focus nodes pane, move to n2, retry with hint.
	_, _ = m.Update(keyMsg("tab"))
	_, _ = m.Update(keyMsg("down"))
	_, _ = m.Update(keyMsg("t"))
	if m.modal != ModalRetryHint {
		t.Fatalf("expected ModalRetryHint, got %v", m.modal)
	}
	m.textInput.SetValue("fix import")
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if len(fc.humanCalls) != 2 || fc.humanCalls[1].Action != cartv1.HumanActionKind_HUMAN_ACTION_KIND_RETRY_WITH_HINT || fc.humanCalls[1].Hint != "fix import" {
		t.Fatalf("expected RETRY_WITH_HINT with hint, got %+v", fc.humanCalls)
	}

	// Reject run with confirmation (`x` -> `y`).
	_, _ = m.Update(keyMsg("x"))
	if m.modal != ModalConfirmReject {
		t.Fatalf("expected ModalConfirmReject, got %v", m.modal)
	}
	_, cmd = m.Update(keyMsg("y"))
	drainCmd(m, cmd)
	if len(fc.humanCalls) != 3 || fc.humanCalls[2].Action != cartv1.HumanActionKind_HUMAN_ACTION_KIND_REJECT_TO_REPLAN {
		t.Fatalf("expected REJECT_TO_REPLAN, got %+v", fc.humanCalls)
	}
}

func TestModelInterventionCompleteFailureReusesSessionID(t *testing.T) {
	fc := newFakeCartClient()
	fc.runs = []*cartv1.RunSummary{{RunId: "run-1", Status: cartv1.RunStatus_RUN_STATUS_PAUSED}}
	fc.runDetails["run-1"] = &cartv1.GetRunResponse{
		Summary: fc.runs[0],
		Nodes: []*cartv1.NodeState{
			{Id: "n1", Kind: cartv1.NodeKind_NODE_KIND_NODE, Status: cartv1.NodeStatus_NODE_STATUS_PAUSED_FAILED},
		},
	}
	sessCount := 0
	fc.humanActionFn = func(req *cartv1.HumanActionRequest) (*cartv1.HumanActionResponse, error) {
		switch req.Action {
		case cartv1.HumanActionKind_HUMAN_ACTION_KIND_START_PTY_INTERVENTION:
			sessCount++
			return &cartv1.HumanActionResponse{Accepted: true, SessionId: "pty-int-" + string(rune('0'+sessCount)), Detail: "/tmp/wt"}, nil
		case cartv1.HumanActionKind_HUMAN_ACTION_KIND_COMPLETE_PTY_INTERVENTION:
			return nil, status.Error(codes.FailedPrecondition, "oracle failed: test -f ok")
		}
		return &cartv1.HumanActionResponse{Accepted: true}, nil
	}

	m := NewModel(fc, Config{RepoDir: t.TempDir(), PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	// Press `i` -> starts intervention session pty-int-1 -> exits shell -> ModalCompleteIntervention.
	_, cmd := m.Update(keyMsg("i"))
	drainCmd(m, cmd)
	if m.modal != ModalCompleteIntervention || m.interventionSessionID != "pty-int-1" {
		t.Fatalf("expected ModalCompleteIntervention for pty-int-1, got modal=%v sess=%q", m.modal, m.interventionSessionID)
	}

	// Press Enter -> COMPLETE fails -> modal stays open with error.
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalCompleteIntervention || !strings.Contains(m.interventionErr, "oracle failed") {
		t.Fatalf("expected intervention modal to stay open with oracle error, got modal=%v err=%q", m.modal, m.interventionErr)
	}

	// Press `i` inside modal -> re-opens shell passing previous session_id "pty-int-1"!
	_, cmd = m.Update(keyMsg("i"))
	drainCmd(m, cmd)
	if len(fc.humanCalls) != 3 {
		t.Fatalf("expected 3 humanAction calls, got %d", len(fc.humanCalls))
	}
	reopenReq := fc.humanCalls[2]
	if reopenReq.Action != cartv1.HumanActionKind_HUMAN_ACTION_KIND_START_PTY_INTERVENTION || reopenReq.SessionId != "pty-int-1" {
		t.Fatalf("expected START_PTY_INTERVENTION reusing session_id pty-int-1, got %+v", reopenReq)
	}
}

func TestModelApplyBranchDefaultNewAndFFOnlyAndClean(t *testing.T) {
	fc := newFakeCartClient()
	fc.runs = []*cartv1.RunSummary{{
		RunId:       "run-done",
		Status:      cartv1.RunStatus_RUN_STATUS_COMPLETED,
		FinalBranch: "cart/run-done/final",
		RepoDir:     "/tmp/repo",
	}}
	fc.runDetails["run-done"] = &cartv1.GetRunResponse{Summary: fc.runs[0]}

	var appliedBranch string
	var appliedOpts snapshot.ApplyOptions
	m := NewModel(fc, Config{RepoDir: "/tmp/repo", PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	m.applyFn = func(_ context.Context, _, _, target string, opts snapshot.ApplyOptions) (*snapshot.ApplyResult, error) {
		appliedBranch = target
		appliedOpts = opts
		return &snapshot.ApplyResult{Action: "fast-forwarded", TargetBranch: target, SourceBranch: "cart/run-done/final", CommitSHA: "abc"}, nil
	}
	drainCmd(m, m.Init())

	// Open Apply modal (`m`), verify default FFOnly == false, toggle `f`, enter branch name, press Enter.
	_, _ = m.Update(keyMsg("m"))
	if m.modal != ModalApply || m.applyFFOnly {
		t.Fatalf("expected ModalApply with applyFFOnly=false by default, got modal=%v ffOnly=%v", m.modal, m.applyFFOnly)
	}
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	if !m.applyFFOnly {
		t.Fatalf("expected Ctrl+F to toggle applyFFOnly=true")
	}
	m.textInput.SetValue("main")
	_, cmd := m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if appliedBranch != "main" || !appliedOpts.FFOnly {
		t.Fatalf("unexpected apply invocation: branch=%q opts=%+v", appliedBranch, appliedOpts)
	}

	// Clean run (`c` -> `y`).
	_, _ = m.Update(keyMsg("c"))
	if m.modal != ModalConfirmClean {
		t.Fatalf("expected ModalConfirmClean, got %v", m.modal)
	}
	_, cmd = m.Update(keyMsg("y"))
	drainCmd(m, cmd)
	if len(fc.cleanCalls) != 1 || fc.cleanCalls[0] != "run-done" {
		t.Fatalf("expected CleanRun(run-done), got %+v", fc.cleanCalls)
	}
}

func TestModelDoctorAckAndLogin(t *testing.T) {
	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	m := NewModel(fc, Config{RepoDir: "/tmp/repo", PlanPath: "plan.star"})
	m.exec = fe
	drainCmd(m, m.Init())

	_, cmd := m.Update(keyMsg("d"))
	drainCmd(m, cmd)
	if m.modal != ModalDoctor {
		t.Fatalf("expected ModalDoctor, got %v", m.modal)
	}
	// Move down to `claude`, press `k` (Ack), press `l` (Login).
	_, _ = m.Update(keyMsg("down"))
	_, cmd = m.Update(keyMsg("k"))
	drainCmd(m, cmd)
	if len(fc.ackCalls) != 1 || fc.ackCalls[0] != "claude" {
		t.Fatalf("expected AckHarnessRisk(claude), got %+v", fc.ackCalls)
	}
	_, cmd = m.Update(keyMsg("l"))
	drainCmd(m, cmd)
	if len(fc.startPTYCalls) != 1 || fc.startPTYCalls[0].Kind != cartv1.PTYKind_PTY_KIND_VENDOR_LOGIN || fc.startPTYCalls[0].Harness != "claude" {
		t.Fatalf("expected StartPTY(VENDOR_LOGIN, claude), got %+v", fc.startPTYCalls)
	}
}

func TestModelRemoteModeGuardsLocalActions(t *testing.T) {
	fc := newFakeCartClient()
	fc.runs = []*cartv1.RunSummary{{
		RunId:       "run-done",
		Status:      cartv1.RunStatus_RUN_STATUS_COMPLETED,
		FinalBranch: "cart/run-done/final",
	}}
	fc.runDetails["run-done"] = &cartv1.GetRunResponse{Summary: fc.runs[0]}

	m := NewModel(fc, Config{RepoDir: "/tmp/repo", PlanPath: "plan.star", IsRemote: true})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	// Review Focus #4: `p` and `m` blocked cleanly with remote mode notice; tab 3 shows remote notice.
	_, _ = m.Update(keyMsg("p"))
	if m.modal != ModalNone || !strings.Contains(strings.ToLower(m.statusMsg), "remote") {
		t.Fatalf("expected remote mode guard for Plan, got modal=%v status=%q", m.modal, m.statusMsg)
	}
	_, _ = m.Update(keyMsg("m"))
	if m.modal != ModalNone || !strings.Contains(strings.ToLower(m.statusMsg), "remote") {
		t.Fatalf("expected remote mode guard for Apply, got modal=%v status=%q", m.modal, m.statusMsg)
	}
	_, cmd := m.Update(keyMsg("3"))
	drainCmd(m, cmd)
	if !strings.Contains(strings.ToLower(m.diffContent), "remote") {
		t.Fatalf("expected remote notice in diff tab, got %q", m.diffContent)
	}
	// `n` (Run existing local plan) and `d` (Doctor) still work in remote mode.
	_, _ = m.Update(keyMsg("n"))
	if m.modal != ModalRunPlan {
		t.Fatalf("expected ModalRunPlan allowed in remote mode, got %v", m.modal)
	}
}

func TestModelViewSafeBeforeResizeAndOnNarrowTerminal(t *testing.T) {
	fc := newFakeCartClient()
	fc.runs = []*cartv1.RunSummary{{RunId: "run-1", Status: cartv1.RunStatus_RUN_STATUS_PAUSED}}
	fc.runDetails["run-1"] = &cartv1.GetRunResponse{
		Summary: fc.runs[0],
		Nodes: []*cartv1.NodeState{
			{Id: "write-readme", Kind: cartv1.NodeKind_NODE_KIND_NODE, Status: cartv1.NodeStatus_NODE_STATUS_PASSED},
		},
	}
	m := NewModel(fc, Config{RepoDir: "/tmp/repo", PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	// Review Focus #5: View before first WindowSizeMsg (0x0) and on narrow (60x18) + normal (140x40).
	if v := m.View(); v == "" {
		t.Fatal("expected non-empty View before WindowSizeMsg")
	}
	for _, sz := range [][2]int{{60, 18}, {80, 24}, {140, 40}} {
		_, _ = m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
		if v := m.View(); v == "" {
			t.Fatalf("expected non-empty View for size %dx%d", sz[0], sz[1])
		}
	}
}

func TestModelNodesPaneScrollsToFollowCursor(t *testing.T) {
	fc := newFakeCartClient()
	fc.runs = []*cartv1.RunSummary{{RunId: "run-1", Status: cartv1.RunStatus_RUN_STATUS_PAUSED}}
	fc.runDetails["run-1"] = &cartv1.GetRunResponse{
		Summary: fc.runs[0],
		Nodes: []*cartv1.NodeState{
			{Id: "step-1", Kind: cartv1.NodeKind_NODE_KIND_NODE, Status: cartv1.NodeStatus_NODE_STATUS_PASSED},
			{Id: "step-2", Kind: cartv1.NodeKind_NODE_KIND_NODE, Status: cartv1.NodeStatus_NODE_STATUS_PASSED},
			{Id: "review-gate", Kind: cartv1.NodeKind_NODE_KIND_GATE, Status: cartv1.NodeStatus_NODE_STATUS_AWAITING_HUMAN},
		},
	}

	m := NewModel(fc, Config{RepoDir: "/tmp/repo", PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})

	// Focus Nodes pane and move cursor to the 3rd node (`review-gate`).
	_, _ = m.Update(keyMsg("tab"))
	_, _ = m.Update(keyMsg("down"))
	_, _ = m.Update(keyMsg("down"))

	v := m.View()
	if !strings.Contains(v, "review-gate") {
		t.Fatalf("expected scrolled nodes pane at 80x24 to display selected node 'review-gate', got:\n%s", v)
	}
}

func TestModelViewFitsWithinTerminalHeightAndDoesNotMutateViewport(t *testing.T) {
	fc := newFakeCartClient()
	fc.runs = []*cartv1.RunSummary{{RunId: "run-1", Status: cartv1.RunStatus_RUN_STATUS_PAUSED}}
	fc.runDetails["run-1"] = &cartv1.GetRunResponse{
		Summary: fc.runs[0],
		Graph: &cartv1.GraphIR{
			Digest: "d1", RootId: "root", TargetId: "g1", Order: []string{"g1"},
			Nodes: []*cartv1.NodeSpec{
				{Id: "g1", Kind: cartv1.NodeKind_NODE_KIND_GATE, BaseId: "root", Prompt: "Line 1\nLine 2\nLine 3"},
			},
		},
		Nodes: []*cartv1.NodeState{
			{Id: "g1", Kind: cartv1.NodeKind_NODE_KIND_GATE, Status: cartv1.NodeStatus_NODE_STATUS_AWAITING_HUMAN},
		},
	}

	m := NewModel(fc, Config{RepoDir: "/home/blackcat/src/cart", PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	for _, sz := range [][2]int{{60, 18}, {80, 24}, {140, 40}} {
		_, _ = m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
		vpWBefore, vpHBefore := m.viewport.Width, m.viewport.Height
		v := m.View()
		if m.viewport.Width != vpWBefore || m.viewport.Height != vpHBefore {
			t.Fatalf("View() at %dx%d mutated viewport from %dx%d to %dx%d", sz[0], sz[1], vpWBefore, vpHBefore, m.viewport.Width, m.viewport.Height)
		}
		lines := strings.Split(v, "\n")
		if len(lines) > sz[1] {
			t.Fatalf("View() at %dx%d overflowed vertically: %d lines > %d:\n%s", sz[0], sz[1], len(lines), sz[1], v)
		}
		if !strings.Contains(lines[0], "cart tui") {
			t.Fatalf("View() at %dx%d clipped header on line 0: %q", sz[0], sz[1], lines[0])
		}
	}
}

func TestModelModalDisplaysStatusErrorsWhileOpen(t *testing.T) {
	fc := newFakeCartClient()
	fc.startRunErr = errors.New("harness agy not acked")
	fc.runs = []*cartv1.RunSummary{{
		RunId: "run-done", Status: cartv1.RunStatus_RUN_STATUS_COMPLETED, FinalBranch: "cart/run-done/final", RepoDir: "/tmp/repo",
	}}
	fc.runDetails["run-done"] = &cartv1.GetRunResponse{Summary: fc.runs[0]}

	m := NewModel(fc, Config{RepoDir: "/tmp/repo", PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	m.applyFn = func(_ context.Context, _, _, _ string, _ snapshot.ApplyOptions) (*snapshot.ApplyResult, error) {
		return nil, errors.New("branch main already exists")
	}
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	// 1) ApproveAndStartRun failure inside ModalPlanReview must be visible in View().
	m.modal = ModalPlanReview
	m.planReviewPath = "plan.star"
	m.planEval = fc.evalResp
	_, cmd := m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalPlanReview || !strings.Contains(m.View(), "harness agy not acked") {
		t.Fatalf("expected ModalPlanReview to display ApproveAndStartRun error, modal=%v view:\n%s", m.modal, m.View())
	}

	// 2) ApplyBranch failure inside ModalApply must be visible in View().
	_, _ = m.Update(keyMsg("esc"))
	_, _ = m.Update(keyMsg("m"))
	m.textInput.SetValue("main")
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalApply || !strings.Contains(m.View(), "branch main already exists") {
		t.Fatalf("expected ModalApply to display ApplyBranch error, modal=%v view:\n%s", m.modal, m.View())
	}
}

func TestModelDropsStaleBlobDiffReselectedEventsAndKeepsPendingRunID(t *testing.T) {
	fc := newFakeCartClient()
	fc.runs = []*cartv1.RunSummary{
		{RunId: "run-a", Status: cartv1.RunStatus_RUN_STATUS_RUNNING},
		{RunId: "run-b", Status: cartv1.RunStatus_RUN_STATUS_RUNNING},
	}
	fc.runDetails["run-a"] = &cartv1.GetRunResponse{
		Summary: fc.runs[0],
		Nodes:   []*cartv1.NodeState{{Id: "n1", LastLogBlob: "sha-new"}},
	}
	fc.runDetails["run-b"] = &cartv1.GetRunResponse{
		Summary: fc.runs[1],
		Nodes:   []*cartv1.NodeState{{Id: "n2", LastLogBlob: "sha-b"}},
	}
	fc.blobs["sha-new"] = []byte("fresh-log")

	m := NewModel(fc, Config{RepoDir: t.TempDir(), PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	// Switch A -> B -> A so subGen advances; stale event with old subGen (1) for run-a must be dropped!
	oldGen := m.subGen
	_, cmd := m.Update(keyMsg("down"))
	drainCmd(m, cmd)
	_, cmd = m.Update(keyMsg("up"))
	drainCmd(m, cmd)
	_, _ = m.Update(runEventMsg{
		runID:  "run-a",
		subGen: oldGen,
		event:  &cartv1.RunEvent{Seq: 99, RunId: "run-a", Type: "NodeAccepted"},
	})
	if len(m.events) != 0 {
		t.Fatalf("stale re-selected run event with old subGen was not dropped: %+v", m.events)
	}

	// Stale blob response must not overwrite fresh blob for current node.
	_, cmd = m.Update(keyMsg("2"))
	drainCmd(m, cmd)
	_, _ = m.Update(blobLoadedMsg{sha: "sha-old", data: "stale-blob"})
	if m.blobContent != "fresh-log" {
		t.Fatalf("stale blob overwrote current blobContent: %q", m.blobContent)
	}

	// Stale diff response must not overwrite current diff tab.
	_, cmd = m.Update(keyMsg("3"))
	drainCmd(m, cmd)
	origDiff := m.diffContent
	_, _ = m.Update(diffLoadedMsg{key: "stale-diff-key", text: "WRONG STALE DIFF"})
	if m.diffContent != origDiff {
		t.Fatalf("stale diff overwrote diffContent: got %q, want %q", m.diffContent, origDiff)
	}

	// Premature runsLoadedMsg before new run appears must NOT clear pendingRunID.
	_, _ = m.Update(runStartedMsg{runID: "run-new-99"})
	_, _ = m.Update(runsLoadedMsg{runs: fc.runs}) // does not contain run-new-99 yet
	if m.pendingRunID != "run-new-99" {
		t.Fatalf("pendingRunID was cleared before run-new-99 appeared in ListRuns")
	}
	withNew := append([]*cartv1.RunSummary{{RunId: "run-new-99", Status: cartv1.RunStatus_RUN_STATUS_RUNNING}}, fc.runs...)
	fc.runDetails["run-new-99"] = &cartv1.GetRunResponse{Summary: withNew[0]}
	_, cmd = m.Update(runsLoadedMsg{runs: withNew})
	drainCmd(m, cmd)
	if m.selectedRunID() != "run-new-99" || m.pendingRunID != "" {
		t.Fatalf("expected run-new-99 auto-selected and pendingRunID cleared, got sel=%q pending=%q", m.selectedRunID(), m.pendingRunID)
	}
}

func TestRunLocalGitDiffShowsPatchForMultiParentJoinCommit(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "join-diff-repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = repo
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	_ = os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o644)
	gitRun("init", "-b", "main")
	gitRun("add", "-A")
	gitRun("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "base")

	gitRun("checkout", "-b", "branch-a")
	_ = os.WriteFile(filepath.Join(repo, "auth.txt"), []byte("auth impl\n"), 0o644)
	gitRun("add", "-A")
	gitRun("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "auth")

	gitRun("checkout", "-b", "branch-b", "main")
	_ = os.WriteFile(filepath.Join(repo, "billing.txt"), []byte("billing impl\n"), 0o644)
	gitRun("add", "-A")
	gitRun("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "billing")

	gitRun("checkout", "-b", "cart/run-j/join-1", "branch-a")
	gitRun("-c", "user.name=Test", "-c", "user.email=test@example.com", "merge", "--no-edit", "branch-b")
	gitRun("checkout", "main")

	diff := runLocalGitDiff(repo, "cart/run-j/join-1")
	if !strings.Contains(diff, "billing.txt") || !strings.Contains(diff, "+billing impl") {
		t.Fatalf("expected multi-parent join diff to include billing.txt patch, got:\n%s", diff)
	}
}
