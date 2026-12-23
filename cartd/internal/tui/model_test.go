package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
	"github.com/faultysegment/cart/cartd/internal/plan"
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
	sandbox            *cartv1.SandboxStatus
	doctorLastDeadline time.Time
	blobs              map[string][]byte
	evalResp           *cartv1.EvalPlanResponse
	evalErr            error
	synthesizeResp     *cartv1.SynthesizePlanResponse
	synthesizeErr      error
	synthesizeFn       func(*cartv1.SynthesizePlanRequest) (*cartv1.SynthesizePlanResponse, error)
	synthesizeCalls    []*cartv1.SynthesizePlanRequest
	preflightResp      *cartv1.PreflightPlanResponse
	preflightErr       error
	preflightFn        func(*cartv1.PreflightPlanRequest) (*cartv1.PreflightPlanResponse, error)
	preflightCalls     []*cartv1.PreflightPlanRequest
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

	adrs                []*cartv1.ADRInfo
	adrValidationErrors []*cartv1.ADRValidationError
	listADRsErr         error
	adrContents         map[string]string
	getADRErr           error
	transitionADRErr    error
	transitionADRFn     func(*cartv1.TransitionADRRequest) (*cartv1.TransitionADRResponse, error)
	listADRsCalls       []*cartv1.ListADRsRequest
	getADRCalls         []*cartv1.GetADRRequest
	transitionADRCalls  []*cartv1.TransitionADRRequest
}

func newFakeCartClient() *fakeCartClient {
	return &fakeCartClient{
		runDetails:  map[string]*cartv1.GetRunResponse{},
		blobs:       map[string][]byte{},
		adrContents: map[string]string{},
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

func (f *fakeCartClient) Doctor(ctx context.Context, _ *cartv1.DoctorRequest, _ ...grpc.CallOption) (*cartv1.DoctorResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if dl, ok := ctx.Deadline(); ok {
		f.doctorLastDeadline = dl
	}
	return &cartv1.DoctorResponse{
		Harnesses: append([]*cartv1.HarnessStatus(nil), f.harnesses...),
		Sandbox:   f.sandbox,
	}, nil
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

func (f *fakeCartClient) SynthesizePlan(_ context.Context, req *cartv1.SynthesizePlanRequest, _ ...grpc.CallOption) (*cartv1.SynthesizePlanResponse, error) {
	f.mu.Lock()
	f.synthesizeCalls = append(f.synthesizeCalls, req)
	fn := f.synthesizeFn
	resp := f.synthesizeResp
	err := f.synthesizeErr
	f.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	if err != nil {
		return nil, err
	}
	if resp != nil {
		return resp, nil
	}
	return &cartv1.SynthesizePlanResponse{
		Filename: "synthesized-task.star",
		Source:   []byte("def plan(root):\n    return node(id=\"task\", base=root, goal=\"ok\", executor=\"claude\", oracle=cmd(\"true\"))\n"),
		Graph:    &cartv1.GraphIR{Digest: "digest-synth", RootId: "root", TargetId: "task", Order: []string{"task"}},
		Preview:  "Graph Digest: digest-synth\nTarget: task (1 nodes)\n  [node]  task (after: root) mode=isolated executor=claude\n",
	}, nil
}

func (f *fakeCartClient) PreflightPlan(_ context.Context, req *cartv1.PreflightPlanRequest, _ ...grpc.CallOption) (*cartv1.PreflightPlanResponse, error) {
	f.mu.Lock()
	f.preflightCalls = append(f.preflightCalls, req)
	fn := f.preflightFn
	resp := f.preflightResp
	err := f.preflightErr
	f.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	if err != nil {
		return nil, err
	}
	if resp != nil {
		return resp, nil
	}
	return &cartv1.PreflightPlanResponse{GraphDigest: "digest-new"}, nil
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

func cloneADRInfo(a *cartv1.ADRInfo) *cartv1.ADRInfo {
	if a == nil {
		return nil
	}
	return &cartv1.ADRInfo{
		Id:            a.GetId(),
		Path:          a.GetPath(),
		Title:         a.GetTitle(),
		Status:        a.GetStatus(),
		Date:          a.GetDate(),
		ApprovedAt:    a.GetApprovedAt(),
		ImplementedAt: a.GetImplementedAt(),
	}
}

func (f *fakeCartClient) ListADRs(_ context.Context, req *cartv1.ListADRsRequest, _ ...grpc.CallOption) (*cartv1.ListADRsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listADRsCalls = append(f.listADRsCalls, req)
	if f.listADRsErr != nil {
		return nil, f.listADRsErr
	}
	adrs := make([]*cartv1.ADRInfo, 0, len(f.adrs))
	for _, a := range f.adrs {
		adrs = append(adrs, cloneADRInfo(a))
	}
	valErrs := append([]*cartv1.ADRValidationError(nil), f.adrValidationErrors...)
	return &cartv1.ListADRsResponse{
		Adrs:             adrs,
		ValidationErrors: valErrs,
	}, nil
}

func (f *fakeCartClient) GetADR(_ context.Context, req *cartv1.GetADRRequest, _ ...grpc.CallOption) (*cartv1.GetADRResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getADRCalls = append(f.getADRCalls, req)
	if f.getADRErr != nil {
		return nil, f.getADRErr
	}
	for _, a := range f.adrs {
		if a.GetId() == req.GetId() || a.GetPath() == req.GetId() {
			content := f.adrContents[a.GetId()]
			if content == "" {
				content = fmt.Sprintf("---\ntitle: %s\nstatus: %s\ndate: %s\n---\n\n# %s\n", a.GetTitle(), adrStatusLabel(a.GetStatus()), a.GetDate(), a.GetTitle())
			}
			return &cartv1.GetADRResponse{Info: cloneADRInfo(a), Content: content}, nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "ADR %q not found", req.GetId())
}

func (f *fakeCartClient) TransitionADR(_ context.Context, req *cartv1.TransitionADRRequest, _ ...grpc.CallOption) (*cartv1.TransitionADRResponse, error) {
	f.mu.Lock()
	f.transitionADRCalls = append(f.transitionADRCalls, req)
	fn := f.transitionADRFn
	tErr := f.transitionADRErr
	f.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	if tErr != nil {
		return nil, tErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.adrs {
		if a.GetId() == req.GetId() {
			a.Status = req.GetTargetStatus()
			if req.GetTargetStatus() == cartv1.ADRStatus_ADR_STATUS_APPROVED {
				a.ApprovedAt = "2026-12-18T10:00:00Z"
			} else if req.GetTargetStatus() == cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED {
				a.ImplementedAt = "2026-12-18T11:00:00Z"
			}
			resp := &cartv1.TransitionADRResponse{
				Info:      cloneADRInfo(a),
				Committed: req.GetCommit(),
			}
			if req.GetCommit() {
				resp.CommitSha = "abcdef1234567890"
			}
			return resp, nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "ADR %q not found", req.GetId())
}

type fakeExecFactory struct {
	mu           sync.Mutex
	ptySessions  []string
	editedFiles  []string
	onAttachHook func(sessionID string)
	onEditHook   func(path string)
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
		hook := e.onEditHook
		e.mu.Unlock()
		if hook != nil {
			hook(path)
		}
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
	case "shift+tab":
		return tea.KeyMsg{Type: tea.KeyShiftTab}
	case "down":
		return tea.KeyMsg{Type: tea.KeyDown}
	case "up":
		return tea.KeyMsg{Type: tea.KeyUp}
	case "left":
		return tea.KeyMsg{Type: tea.KeyLeft}
	case "right":
		return tea.KeyMsg{Type: tea.KeyRight}
	case "backspace":
		return tea.KeyMsg{Type: tea.KeyBackspace}
	case "space":
		return tea.KeyMsg{Type: tea.KeySpace}
	case "ctrl+u":
		return tea.KeyMsg{Type: tea.KeyCtrlU}
	case "ctrl+t":
		return tea.KeyMsg{Type: tea.KeyCtrlT}
	default:
		return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
	}
}

func typeString(m *Model, s string) {
	for _, r := range s {
		_, _ = m.Update(keyMsg(string(r)))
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
	_, cmd = m.Update(keyMsg("d"))
	drainCmd(m, cmd)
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

func TestModelAnalyzeWorkflowSpecReviewAndHandoffToPlan(t *testing.T) {
	repo := t.TempDir()
	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = fe
	m.nowFn = func() time.Time { return time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC) }
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	if m.cfg.SpecPath != "" {
		t.Fatalf("expected default cfg.SpecPath='', got %q", m.cfg.SpecPath)
	}
	mainView := m.View()
	if !strings.Contains(mainView, "s:Spec") {
		t.Fatalf("expected footer hint 's:Spec' in main view, got:\n%s", mainView)
	}
	if !strings.Contains(mainView, "'s'") {
		t.Fatalf("expected idle status banner to mention 's', got:\n%s", mainView)
	}

	// 1) Press 's' -> ModalAnalyze pre-filled with auto-generated docs/cart/YYYY-MM-DD-spec.md.
	_, _ = m.Update(keyMsg("s"))
	if m.modal != ModalAnalyze {
		t.Fatalf("expected ModalAnalyze, got %v", m.modal)
	}
	if m.analyzeFocusField != 0 || m.specPathInput.Value() != "docs/cart/2026-12-16-spec.md" || !m.specPathAuto {
		t.Fatalf("unexpected ModalAnalyze initial state: focus=%d spec=%q auto=%v", m.analyzeFocusField, m.specPathInput.Value(), m.specPathAuto)
	}

	// Fill topic (field 0), Tab -> spec path (field 1), Tab -> harness picker (field 2), pick claude.
	m.textInput.SetValue("Design OAuth flow")
	_, _ = m.Update(keyMsg("tab"))
	if m.analyzeFocusField != 1 {
		t.Fatalf("expected analyzeFocusField=1, got %d", m.analyzeFocusField)
	}
	m.specPathInput.SetValue("docs/auth-spec.md")
	_, _ = m.Update(keyMsg("tab"))
	if m.analyzeFocusField != 2 {
		t.Fatalf("expected analyzeFocusField=2, got %d", m.analyzeFocusField)
	}
	_, _ = m.Update(keyMsg("right")) // agy -> claude

	// Launch Analysis PTY when spec file does NOT exist yet -> exits into ModalSpecReview with missing error.
	_, cmd := m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if len(fc.startPTYCalls) != 1 {
		t.Fatalf("expected 1 StartPTY call, got %d", len(fc.startPTYCalls))
	}
	req := fc.startPTYCalls[0]
	if req.Kind != cartv1.PTYKind_PTY_KIND_ANALYSIS || req.Harness != "claude" || req.Prompt != "Design OAuth flow" || req.SpecPath != "docs/auth-spec.md" || req.RepoDir != repo {
		t.Fatalf("unexpected ANALYSIS StartPTY request: %+v", req)
	}
	if m.modal != ModalSpecReview || m.specReviewErr == "" {
		t.Fatalf("expected ModalSpecReview with missing spec error, got modal=%v err=%q", m.modal, m.specReviewErr)
	}
	missingView := m.View()
	if !strings.Contains(missingView, "Failed to load spec") || strings.Contains(missingView, "Proceed to Plan") {
		t.Fatalf("expected missing spec error without Proceed to Plan action, got:\n%s", missingView)
	}

	// Pressing Enter while spec failed to load must stay in ModalSpecReview.
	_, _ = m.Update(keyMsg("enter"))
	if m.modal != ModalSpecReview {
		t.Fatalf("expected Enter disabled when spec failed to load, got modal=%v", m.modal)
	}

	// 2) Press 's' inside ModalSpecReview -> re-opens ModalAnalyze pre-filled with docs/auth-spec.md.
	_, _ = m.Update(keyMsg("s"))
	if m.modal != ModalAnalyze || m.specPathInput.Value() != "docs/auth-spec.md" {
		t.Fatalf("expected ModalAnalyze pre-filled with docs/auth-spec.md, got modal=%v spec=%q", m.modal, m.specPathInput.Value())
	}

	// Simulate analysis PTY writing docs/auth-spec.md on disk.
	specFile := filepath.Join(repo, "docs/auth-spec.md")
	fe.onAttachHook = func(_ string) {
		_ = os.MkdirAll(filepath.Dir(specFile), 0o755)
		_ = os.WriteFile(specFile, []byte("# Auth Spec\n\n- Support PKCE\n- Persist tokens\n"), 0o644)
	}
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalSpecReview || m.specReviewErr != "" || !strings.Contains(m.specReviewContent, "Support PKCE") {
		t.Fatalf("expected loaded ModalSpecReview, got modal=%v err=%q content=%q", m.modal, m.specReviewErr, m.specReviewContent)
	}
	loadedView := m.View()
	if !strings.Contains(loadedView, "# Auth Spec") || !strings.Contains(loadedView, "Proceed to Plan") {
		t.Fatalf("expected spec preview and Proceed to Plan hint, got:\n%s", loadedView)
	}

	// 3) Press 'e' inside ModalSpecReview -> opens $EDITOR and reloads updated spec.
	fe.onEditHook = func(path string) {
		_ = os.WriteFile(path, []byte("# Auth Spec v2\n\n- Updated via editor\n"), 0o644)
	}
	_, cmd = m.Update(keyMsg("e"))
	drainCmd(m, cmd)
	if len(fe.editedFiles) != 1 || fe.editedFiles[0] != specFile {
		t.Fatalf("expected EditFile(%q), got %+v", specFile, fe.editedFiles)
	}
	if m.modal != ModalSpecReview || !strings.Contains(m.specReviewContent, "Updated via editor") {
		t.Fatalf("expected reloaded spec content after editor exit, got modal=%v content=%q", m.modal, m.specReviewContent)
	}

	// 4) Press Enter in ModalSpecReview -> opens ModalPlan pre-filled with specPathInput = docs/auth-spec.md.
	_, _ = m.Update(keyMsg("enter"))
	if m.modal != ModalPlan {
		t.Fatalf("expected ModalPlan after Proceed to Plan, got %v", m.modal)
	}
	if m.specPathInput.Value() != "docs/auth-spec.md" {
		t.Fatalf("expected ModalPlan specPathInput pre-filled with 'docs/auth-spec.md', got %q", m.specPathInput.Value())
	}

	// Launch Planning PTY -> sends SpecPath on PTY_KIND_PLANNING.
	fe.onAttachHook = nil
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if len(fc.startPTYCalls) != 3 {
		t.Fatalf("expected 3 total StartPTY calls, got %d", len(fc.startPTYCalls))
	}
	planReq := fc.startPTYCalls[2]
	if planReq.Kind != cartv1.PTYKind_PTY_KIND_PLANNING || planReq.SpecPath != "docs/auth-spec.md" || planReq.PlanPath != "plan.star" {
		t.Fatalf("expected PLANNING StartPTY with SpecPath='docs/auth-spec.md', got %+v", planReq)
	}
}

func TestModelAnalyzeEmptySpecShowsErrorAndBlocksProceed(t *testing.T) {
	repo := t.TempDir()
	specFile := filepath.Join(repo, "spec.md")
	if err := os.WriteFile(specFile, []byte("   \n\t\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fc := newFakeCartClient()
	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star", SpecPath: "spec.md"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	_, _ = m.Update(keyMsg("s"))
	_, cmd := m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalSpecReview || !strings.Contains(m.specReviewErr, "empty") {
		t.Fatalf("expected empty spec error in ModalSpecReview, got modal=%v err=%q", m.modal, m.specReviewErr)
	}
	_, _ = m.Update(keyMsg("enter"))
	if m.modal != ModalSpecReview {
		t.Fatalf("expected Enter disabled for empty spec, got modal=%v", m.modal)
	}
}

func TestModelDirectPlanEmptyAndManualSpecPathAndFieldCycling(t *testing.T) {
	repo := t.TempDir()
	fc := newFakeCartClient()
	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star", SpecPath: "spec.md"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	// Direct 'p' leaves specPathInput blank by default even when cfg.SpecPath is set.
	_, _ = m.Update(keyMsg("p"))
	if m.modal != ModalPlan {
		t.Fatalf("expected ModalPlan, got %v", m.modal)
	}
	if m.specPathInput.Value() != "" {
		t.Fatalf("expected direct 'p' to leave specPathInput blank, got %q", m.specPathInput.Value())
	}

	// Verify 5 Tab-cycled fields: 0 -> 1 -> 2 -> 3 -> 4 -> 0.
	for _, want := range []int{1, 2, 3, 4, 0} {
		_, _ = m.Update(keyMsg("tab"))
		if m.planFocusField != want {
			t.Fatalf("expected planFocusField=%d after tab, got %d", want, m.planFocusField)
		}
	}

	// Submit directly with blank spec_path.
	_, cmd := m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if len(fc.startPTYCalls) != 1 || fc.startPTYCalls[0].Kind != cartv1.PTYKind_PTY_KIND_PLANNING || fc.startPTYCalls[0].SpecPath != "" {
		t.Fatalf("expected direct PLANNING call with empty SpecPath, got %+v", fc.startPTYCalls)
	}

	// Close review modal, open 'p' again, enter manual spec_path on field 1, custom plan_path on field 2, ADRs on field 3, harness on field 4.
	_, _ = m.Update(keyMsg("esc"))
	_, _ = m.Update(keyMsg("p"))
	_, _ = m.Update(keyMsg("tab")) // field 1: specPathInput
	for _, r := range "custom-spec.md" {
		_, _ = m.Update(keyMsg(string(r)))
	}
	if m.specPathInput.Value() != "custom-spec.md" {
		t.Fatalf("expected typed specPathInput 'custom-spec.md', got %q", m.specPathInput.Value())
	}
	// Non-key message forwarding on specPathInput should not panic.
	_, _ = m.Update(struct{}{})

	_, _ = m.Update(keyMsg("tab")) // field 2: planPathInput
	m.planPathInput.SetValue("custom.star")
	_, _ = m.Update(keyMsg("tab"))   // field 3: harness
	_, _ = m.Update(keyMsg("right")) // agy -> claude
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if len(fc.startPTYCalls) != 2 {
		t.Fatalf("expected 2 StartPTY calls, got %d", len(fc.startPTYCalls))
	}
	req := fc.startPTYCalls[1]
	if req.Kind != cartv1.PTYKind_PTY_KIND_PLANNING || req.SpecPath != "custom-spec.md" || req.PlanPath != "custom.star" || req.Harness != "claude" {
		t.Fatalf("unexpected manual PLANNING StartPTY request: %+v", req)
	}
}

func TestModelRemoteModeGuardsAnalysisAndSpecEditor(t *testing.T) {
	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	m := NewModel(fc, Config{RepoDir: "/tmp/repo", PlanPath: "plan.star", IsRemote: true})
	m.exec = fe
	drainCmd(m, m.Init())

	// 's' from main view is blocked in CART_REMOTE mode.
	_, _ = m.Update(keyMsg("s"))
	if m.modal != ModalNone || !m.statusErr || !strings.Contains(strings.ToLower(m.statusMsg), "remote") {
		t.Fatalf("expected remote guard for 's', got modal=%v err=%v status=%q", m.modal, m.statusErr, m.statusMsg)
	}

	// Inside ModalSpecReview, [e] Edit, [s] Re-open Analysis, and [Enter] Proceed to Plan are gated in CART_REMOTE.
	m.modal = ModalSpecReview
	m.specReviewPath = "spec.md"
	m.specReviewContent = "# Spec\ncontent"
	m.specReviewErr = ""

	_, cmd := m.Update(keyMsg("e"))
	drainCmd(m, cmd)
	if len(fe.editedFiles) != 0 || !m.statusErr || !strings.Contains(strings.ToLower(m.statusMsg), "remote") {
		t.Fatalf("expected remote guard for spec editor, edited=%v status=%q", fe.editedFiles, m.statusMsg)
	}

	m.setStatus("", false)
	_, _ = m.Update(keyMsg("s"))
	if m.modal != ModalSpecReview || !m.statusErr || !strings.Contains(strings.ToLower(m.statusMsg), "remote") {
		t.Fatalf("expected remote guard for re-open analysis in ModalSpecReview, modal=%v status=%q", m.modal, m.statusMsg)
	}

	m.setStatus("", false)
	_, _ = m.Update(keyMsg("enter"))
	if m.modal != ModalSpecReview || !m.statusErr || !strings.Contains(strings.ToLower(m.statusMsg), "remote") {
		t.Fatalf("expected remote guard for proceed to plan in ModalSpecReview, modal=%v status=%q", m.modal, m.statusMsg)
	}
}

func TestModelAnalysisAndPlanModalsRenderCleanlyAtZeroAndNarrowSizes(t *testing.T) {
	fc := newFakeCartClient()
	m := NewModel(fc, Config{RepoDir: "/tmp/repo", PlanPath: "plan.star", SpecPath: "docs/very-long-spec-path.md"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	var longSpec strings.Builder
	for i := 0; i < 40; i++ {
		longSpec.WriteString("## Section with a very long heading that exceeds narrow terminal widths easily 0123456789\n")
	}

	sizes := [][2]int{{0, 0}, {60, 18}, {80, 24}, {140, 40}}
	for _, sz := range sizes {
		if sz[0] > 0 || sz[1] > 0 {
			_, _ = m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
			if m.specPathInput.Width != m.textInput.Width || m.specPathInput.Width != m.planPathInput.Width {
				t.Fatalf("expected resizeViewport to sync specPathInput.Width (%d) with textInput (%d) and planPathInput (%d)",
					m.specPathInput.Width, m.textInput.Width, m.planPathInput.Width)
			}
		}

		// ModalAnalyze
		m.openAnalyzeModal("spec.md")
		if v := m.View(); v == "" || !strings.Contains(v, "Analyze") {
			t.Fatalf("ModalAnalyze failed to render cleanly at %dx%d", sz[0], sz[1])
		}

		// ModalSpecReview (loaded long spec)
		m.modal = ModalSpecReview
		m.specReviewPath = "docs/very-long-spec-path.md"
		m.specReviewContent = longSpec.String()
		m.specReviewErr = ""
		v := m.View()
		if v == "" || !strings.Contains(v, "more lines") {
			t.Fatalf("ModalSpecReview (long spec) failed to render clamped preview at %dx%d:\n%s", sz[0], sz[1], v)
		}
		if sz[1] > 0 {
			if gotLines := len(strings.Split(v, "\n")); gotLines > sz[1] {
				t.Fatalf("ModalSpecReview overflowed vertically at %dx%d: %d > %d", sz[0], sz[1], gotLines, sz[1])
			}
		}

		// ModalSpecReview (error state)
		m.specReviewContent = ""
		m.specReviewErr = "read spec.md: no such file or directory"
		if v := m.View(); v == "" || !strings.Contains(v, "Failed to load spec") {
			t.Fatalf("ModalSpecReview (error) failed to render at %dx%d", sz[0], sz[1])
		}

		// ModalPlan (4 fields)
		m.openPlanModal("spec.md")
		v = m.View()
		if v == "" || !strings.Contains(v, "Spec file") || !strings.Contains(v, "Plan file path") {
			t.Fatalf("ModalPlan failed to render 4 fields at %dx%d:\n%s", sz[0], sz[1], v)
		}
	}
}

func TestModelAnalyzeAndPlanShiftTabBlinkRoutingAndDirectorySpecError(t *testing.T) {
	repo := t.TempDir()
	// Create a directory at the spec path to verify directory error handling.
	specDir := filepath.Join(repo, "docs-dir")
	if err := os.MkdirAll(specDir, 0o755); err != nil {
		t.Fatal(err)
	}

	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	// Whitespace-only PlanPath defaults to plan.star; whitespace-only SpecPath normalizes to "" (auto mode).
	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "   ", SpecPath: "   "})
	if m.cfg.PlanPath != "plan.star" || m.cfg.SpecPath != "" {
		t.Fatalf("expected whitespace config paths normalized, got plan=%q spec=%q", m.cfg.PlanPath, m.cfg.SpecPath)
	}
	m.exec = fe
	m.nowFn = func() time.Time { return time.Date(2026, 12, 16, 14, 30, 0, 0, time.UTC) }
	drainCmd(m, m.Init())

	// 1) ModalAnalyze: Shift+Tab reverse cycling (0 -> 3 -> 2 -> 1 -> 0) and blink routing per field.
	_, _ = m.Update(keyMsg("s"))
	if m.modal != ModalAnalyze || m.analyzeFocusField != 0 {
		t.Fatalf("expected ModalAnalyze field 0, got modal=%v field=%d", m.modal, m.analyzeFocusField)
	}
	if _, cmd := m.Update(textinput.Blink()); cmd == nil {
		t.Fatal("expected non-nil blink cmd for ModalAnalyze field 0 (textInput)")
	}
	_, _ = m.Update(keyMsg("shift+tab"))
	if m.analyzeFocusField != 3 {
		t.Fatalf("expected analyzeFocusField=3 after Shift+Tab from 0, got %d", m.analyzeFocusField)
	}
	if _, cmd := m.Update(textinput.Blink()); cmd != nil {
		t.Fatal("expected nil blink cmd on ModalAnalyze ADR picker (field 3)")
	}
	_, _ = m.Update(keyMsg("shift+tab"))
	if m.analyzeFocusField != 2 {
		t.Fatalf("expected analyzeFocusField=2 after Shift+Tab from 3, got %d", m.analyzeFocusField)
	}
	if _, cmd := m.Update(textinput.Blink()); cmd != nil {
		t.Fatal("expected nil blink cmd on ModalAnalyze harness picker (field 2)")
	}
	_, _ = m.Update(keyMsg("shift+tab"))
	if m.analyzeFocusField != 1 {
		t.Fatalf("expected analyzeFocusField=1 after Shift+Tab from 2, got %d", m.analyzeFocusField)
	}
	if _, cmd := m.Update(textinput.Blink()); cmd == nil {
		t.Fatal("expected non-nil blink cmd for ModalAnalyze field 1 (specPathInput)")
	}
	_, _ = m.Update(keyMsg("shift+tab"))
	if m.analyzeFocusField != 0 {
		t.Fatalf("expected analyzeFocusField=0 after Shift+Tab from 1, got %d", m.analyzeFocusField)
	}

	// Point specPathInput at a directory -> exits into ModalSpecReview with directory error and Enter blocked.
	m.specPathInput.SetValue("docs-dir")
	_, cmd := m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalSpecReview || !strings.Contains(strings.ToLower(m.specReviewErr), "directory") {
		t.Fatalf("expected directory error in ModalSpecReview, got modal=%v err=%q", m.modal, m.specReviewErr)
	}
	_, _ = m.Update(keyMsg("enter"))
	if m.modal != ModalSpecReview {
		t.Fatalf("expected Enter disabled for directory spec path, got modal=%v", m.modal)
	}
	_, _ = m.Update(keyMsg("esc"))

	// 2) ModalPlan: Shift+Tab reverse cycling (0 -> 4 -> 3 -> 2 -> 1 -> 0) and blink routing across all 3 inputs.
	_, _ = m.Update(keyMsg("p"))
	if m.modal != ModalPlan || m.planFocusField != 0 {
		t.Fatalf("expected ModalPlan field 0, got modal=%v field=%d", m.modal, m.planFocusField)
	}
	if _, cmd := m.Update(textinput.Blink()); cmd == nil {
		t.Fatal("expected non-nil blink cmd for ModalPlan field 0 (textInput)")
	}
	_, _ = m.Update(keyMsg("shift+tab"))
	if m.planFocusField != 4 {
		t.Fatalf("expected planFocusField=4 after Shift+Tab from 0, got %d", m.planFocusField)
	}
	if _, cmd := m.Update(textinput.Blink()); cmd != nil {
		t.Fatal("expected nil blink cmd on ModalPlan ADR picker (field 4)")
	}
	_, _ = m.Update(keyMsg("shift+tab"))
	if m.planFocusField != 3 {
		t.Fatalf("expected planFocusField=3 after Shift+Tab from 4, got %d", m.planFocusField)
	}
	if _, cmd := m.Update(textinput.Blink()); cmd != nil {
		t.Fatal("expected nil blink cmd on ModalPlan harness picker (field 3)")
	}
	_, _ = m.Update(keyMsg("shift+tab"))
	if m.planFocusField != 2 {
		t.Fatalf("expected planFocusField=2 after Shift+Tab from 3, got %d", m.planFocusField)
	}
	if _, cmd := m.Update(textinput.Blink()); cmd == nil {
		t.Fatal("expected non-nil blink cmd for ModalPlan field 2 (planPathInput)")
	}
	_, _ = m.Update(keyMsg("shift+tab"))
	if m.planFocusField != 1 {
		t.Fatalf("expected planFocusField=1 after Shift+Tab from 2, got %d", m.planFocusField)
	}
	if _, cmd := m.Update(textinput.Blink()); cmd == nil {
		t.Fatal("expected non-nil blink cmd for ModalPlan field 1 (specPathInput)")
	}
	_, _ = m.Update(keyMsg("shift+tab"))
	if m.planFocusField != 0 {
		t.Fatalf("expected planFocusField=0 after Shift+Tab from 1, got %d", m.planFocusField)
	}
}

func TestModelSpecReviewClampsLongTabbedSpecWithErrorBannerAtMinTerminalSize(t *testing.T) {
	fc := newFakeCartClient()
	m := NewModel(fc, Config{RepoDir: "/tmp/repo", PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	var longSpec strings.Builder
	for i := 0; i < 60; i++ {
		longSpec.WriteString("\t\t- Deeply indented specification bullet with tabs and long trailing text 0123456789abcdef\n")
	}

	m.modal = ModalSpecReview
	m.specReviewPath = "docs/very-long-spec-file-name-for-clamping-test.md"
	m.specReviewContent = longSpec.String()
	m.specReviewErr = ""
	m.setStatus("Remote mode (CART_REMOTE): sample modal error banner", true)

	for _, sz := range [][2]int{{40, 16}, {60, 18}, {80, 24}} {
		_, _ = m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
		v := m.View()
		if !strings.Contains(v, "more lines") {
			t.Fatalf("expected clamped preview marker at %dx%d:\n%s", sz[0], sz[1], v)
		}
		if gotLines := len(strings.Split(v, "\n")); gotLines > sz[1] {
			t.Fatalf("ModalSpecReview overflowed vertically at %dx%d: %d > %d:\n%s", sz[0], sz[1], gotLines, sz[1], v)
		}
	}
}

func TestModelDoctorNoReadyHarnessDefaultsToShellAndReopenPlannerPreservesSpec(t *testing.T) {
	repo := t.TempDir()
	specFile := filepath.Join(repo, "spec.md")
	if err := os.WriteFile(specFile, []byte("# Approved Spec\n- goal\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fc := newFakeCartClient()
	fc.harnesses = []*cartv1.HarnessStatus{
		{Name: "agy", Binary: "agy", Installed: false, Ready: false},
		{Name: "claude", Binary: "claude", Installed: false, Ready: false},
		{Name: "mock", Binary: "mock", Installed: true, Ready: true, RiskAcked: true},
	}
	fe := &fakeExecFactory{}
	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star", SpecPath: "spec.md"})
	m.exec = fe
	drainCmd(m, m.Init())

	// When Doctor reports zero ready non-mock harnesses, default picker choice falls back to "shell" (Harness == "").
	_, _ = m.Update(keyMsg("s"))
	if got := m.planHarnesses[m.planHarnessIdx]; got != "shell" {
		t.Fatalf("expected default harness 'shell' when no non-mock harness is ready, got %q", got)
	}
	_, cmd := m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if len(fc.startPTYCalls) != 1 || fc.startPTYCalls[0].Kind != cartv1.PTYKind_PTY_KIND_ANALYSIS || fc.startPTYCalls[0].Harness != "" {
		t.Fatalf("expected shell fallback ANALYSIS StartPTY with empty harness, got %+v", fc.startPTYCalls)
	}

	// Proceed to Plan from ModalSpecReview -> launch planning (plan.star missing -> ModalPlanReview error) -> press 'p' to reopen planner.
	if m.modal != ModalSpecReview {
		t.Fatalf("expected ModalSpecReview, got %v", m.modal)
	}
	_, _ = m.Update(keyMsg("enter"))
	if m.modal != ModalPlan || m.specPathInput.Value() != "spec.md" {
		t.Fatalf("expected ModalPlan pre-filled with spec.md, got modal=%v spec=%q", m.modal, m.specPathInput.Value())
	}
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalPlanReview || m.planReviewErr == "" {
		t.Fatalf("expected ModalPlanReview with missing plan.star error, got modal=%v err=%q", m.modal, m.planReviewErr)
	}
	_, _ = m.Update(keyMsg("p"))
	if m.modal != ModalPlan || m.specPathInput.Value() != "spec.md" {
		t.Fatalf("expected reopening ModalPlan from ModalPlanReview to preserve spec.md, got modal=%v spec=%q", m.modal, m.specPathInput.Value())
	}
}

func TestModelAnalyzeAutoSpecPathLivePreviewLockAndClearFallback(t *testing.T) {
	repo := t.TempDir()
	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	fixedNow := time.Date(2026, 12, 16, 14, 30, 0, 0, time.UTC)

	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = fe
	m.nowFn = func() time.Time { return fixedNow }
	drainCmd(m, m.Init())

	if m.specPathInput.Placeholder != "docs/cart/YYYY-MM-DD-topic-spec.md" {
		t.Fatalf("unexpected initial specPathInput placeholder: %q", m.specPathInput.Placeholder)
	}

	// Open ModalAnalyze in auto mode -> pre-fills docs/cart/YYYY-MM-DD-spec.md.
	_, _ = m.Update(keyMsg("s"))
	if m.modal != ModalAnalyze || !m.specPathAuto || m.specPathInput.Value() != "docs/cart/2026-12-16-spec.md" {
		t.Fatalf("expected auto ModalAnalyze initial state, got modal=%v auto=%v val=%q", m.modal, m.specPathAuto, m.specPathInput.Value())
	}

	// Typing in Field 0 live-updates Field 1, and backspacing live-updates Field 1 backwards.
	typeString(m, "OAuth PKCE")
	if !m.specPathAuto || m.specPathInput.Value() != "docs/cart/2026-12-16-oauth-pkce-spec.md" {
		t.Fatalf("expected live-updated spec path, got auto=%v val=%q", m.specPathAuto, m.specPathInput.Value())
	}
	_, _ = m.Update(keyMsg("backspace"))
	if !m.specPathAuto || m.specPathInput.Value() != "docs/cart/2026-12-16-oauth-pkc-spec.md" {
		t.Fatalf("expected backspace in Field 0 to live-update spec path, got auto=%v val=%q", m.specPathAuto, m.specPathInput.Value())
	}

	// Clearing Field 0 back to empty reverts Field 1 to the slugless dated path while auto mode is active.
	_, _ = m.Update(keyMsg("ctrl+u"))
	if !m.specPathAuto || m.specPathInput.Value() != "docs/cart/2026-12-16-spec.md" {
		t.Fatalf("expected clearing Field 0 to revert to slugless path, got auto=%v val=%q", m.specPathAuto, m.specPathInput.Value())
	}

	// Pasting into Field 0 also live-updates Field 1.
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("OAuth PKCE"), Paste: true})
	if !m.specPathAuto || m.specPathInput.Value() != "docs/cart/2026-12-16-oauth-pkce-spec.md" {
		t.Fatalf("expected pasted Field 0 input to live-update spec path, got auto=%v val=%q", m.specPathAuto, m.specPathInput.Value())
	}

	// Navigating in Field 1 without editing preserves auto mode.
	_, _ = m.Update(keyMsg("tab"))
	_, _ = m.Update(keyMsg("left"))
	_, _ = m.Update(keyMsg("right"))
	if !m.specPathAuto {
		t.Fatalf("expected cursor movement in Field 1 not to lock specPathAuto")
	}

	// Editing Field 1 via backspace immediately locks auto-update.
	_, _ = m.Update(keyMsg("backspace"))
	if m.specPathAuto {
		t.Fatalf("expected backspace edit in Field 1 to lock specPathAuto")
	}
	// Further manual edits in Field 1 keep auto-update locked so Field 0 edits do not overwrite it.
	_, _ = m.Update(keyMsg("ctrl+u"))
	typeString(m, "docs/custom.md")
	if m.specPathAuto || m.specPathInput.Value() != "docs/custom.md" {
		t.Fatalf("expected manual Field 1 edit to lock auto-update, got auto=%v val=%q", m.specPathAuto, m.specPathInput.Value())
	}

	_, _ = m.Update(keyMsg("shift+tab"))
	typeString(m, " v2")
	if m.specPathInput.Value() != "docs/custom.md" {
		t.Fatalf("expected locked spec path not to be overwritten by Field 0 typing, got %q", m.specPathInput.Value())
	}

	// Clearing Field 1 and pressing Enter falls back to an auto-generated path for the current topic.
	_, _ = m.Update(keyMsg("tab"))
	_, _ = m.Update(keyMsg("ctrl+u"))
	if m.specPathInput.Value() != "" {
		t.Fatalf("expected cleared specPathInput, got %q", m.specPathInput.Value())
	}
	_, cmd := m.Update(keyMsg("enter"))
	drainCmd(m, cmd)

	if len(fc.startPTYCalls) != 1 {
		t.Fatalf("expected 1 StartPTY call, got %d", len(fc.startPTYCalls))
	}
	wantSpec := "docs/cart/2026-12-16-oauth-pkce-v2-spec.md"
	if got := fc.startPTYCalls[0].GetSpecPath(); got != wantSpec {
		t.Fatalf("expected fallback auto spec path %q, got %q", wantSpec, got)
	}
	if m.cfg.SpecPath != "" {
		t.Fatalf("expected cfg.SpecPath to remain unmodified '', got %q", m.cfg.SpecPath)
	}

	// Whitespace-only Field 1 on Enter also falls back to collision-free auto-generated path.
	if err := os.MkdirAll(filepath.Join(repo, filepath.FromSlash(plan.DefaultSpecDir)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, filepath.FromSlash(wantSpec)), []byte("# existing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _ = m.Update(keyMsg("esc"))
	_, _ = m.Update(keyMsg("s"))
	typeString(m, "OAuth PKCE v2")
	_, _ = m.Update(keyMsg("tab"))
	_, _ = m.Update(keyMsg("ctrl+u"))
	typeString(m, "   ")
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if len(fc.startPTYCalls) != 2 {
		t.Fatalf("expected 2 StartPTY calls, got %d", len(fc.startPTYCalls))
	}
	wantCollidedSpec := "docs/cart/2026-12-16-oauth-pkce-v2-2-spec.md"
	if got := fc.startPTYCalls[1].GetSpecPath(); got != wantCollidedSpec {
		t.Fatalf("expected whitespace Field 1 fallback to collided path %q, got %q", wantCollidedSpec, got)
	}
}

func TestModelAnalyzeSecondMainScreenPressGeneratesUniquePath(t *testing.T) {
	repo := t.TempDir()
	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	fixedNow := time.Date(2026, 12, 16, 14, 30, 0, 0, time.UTC)

	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = fe
	m.nowFn = func() time.Time { return fixedNow }
	drainCmd(m, m.Init())

	// First 's' creates docs/cart/2026-12-16-spec.md.
	fe.onAttachHook = func(_ string) {
		p := filepath.Join(repo, filepath.FromSlash("docs/cart/2026-12-16-spec.md"))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte("# First Spec\n"), 0o644)
	}
	_, _ = m.Update(keyMsg("s"))
	if m.specPathInput.Value() != "docs/cart/2026-12-16-spec.md" {
		t.Fatalf("expected first auto path, got %q", m.specPathInput.Value())
	}
	_, cmd := m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalSpecReview || m.specReviewPath != "docs/cart/2026-12-16-spec.md" {
		t.Fatalf("expected ModalSpecReview for first spec, got modal=%v path=%q", m.modal, m.specReviewPath)
	}
	if m.cfg.SpecPath != "" {
		t.Fatalf("expected cfg.SpecPath to stay empty, got %q", m.cfg.SpecPath)
	}

	// Return to main screen and press 's' again -> generates -2-spec.md instead of reusing first path.
	_, _ = m.Update(keyMsg("esc"))
	_, _ = m.Update(keyMsg("s"))
	if m.modal != ModalAnalyze || !m.specPathAuto || m.specPathInput.Value() != "docs/cart/2026-12-16-2-spec.md" {
		t.Fatalf("expected second 's' to generate unique path 'docs/cart/2026-12-16-2-spec.md', got modal=%v auto=%v val=%q",
			m.modal, m.specPathAuto, m.specPathInput.Value())
	}

	// Live topic typing also respects existing topic collisions on disk.
	existingTopicSpec := filepath.Join(repo, filepath.FromSlash("docs/cart/2026-12-16-billing-spec.md"))
	if err := os.WriteFile(existingTopicSpec, []byte("# Billing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	typeString(m, "billing")
	if m.specPathInput.Value() != "docs/cart/2026-12-16-billing-2-spec.md" {
		t.Fatalf("expected collision-free live path 'docs/cart/2026-12-16-billing-2-spec.md', got %q", m.specPathInput.Value())
	}

	// Completing a slugged session and pressing 's' from main screen again starts fresh in auto mode
	// rather than reusing the previous slugged spec path, and re-typing the same topic increments to -3-spec.md.
	fe.onAttachHook = func(_ string) {
		p := filepath.Join(repo, filepath.FromSlash("docs/cart/2026-12-16-billing-2-spec.md"))
		_ = os.WriteFile(p, []byte("# Billing v2\n"), 0o644)
	}
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalSpecReview || m.specReviewPath != "docs/cart/2026-12-16-billing-2-spec.md" {
		t.Fatalf("expected ModalSpecReview for billing-2, got modal=%v path=%q", m.modal, m.specReviewPath)
	}
	_, _ = m.Update(keyMsg("esc"))
	_, _ = m.Update(keyMsg("s"))
	if m.modal != ModalAnalyze || !m.specPathAuto || m.specPathInput.Value() != "docs/cart/2026-12-16-2-spec.md" {
		t.Fatalf("expected fresh auto path on main-screen 's' after slugged session, got modal=%v auto=%v val=%q",
			m.modal, m.specPathAuto, m.specPathInput.Value())
	}
	typeString(m, "billing")
	if m.specPathInput.Value() != "docs/cart/2026-12-16-billing-3-spec.md" {
		t.Fatalf("expected third billing path 'docs/cart/2026-12-16-billing-3-spec.md', got %q", m.specPathInput.Value())
	}
}

func TestModelAnalyzeReopenFromSpecReviewPreservesPathAndLocksAuto(t *testing.T) {
	repo := t.TempDir()
	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	fixedNow := time.Date(2026, 12, 16, 14, 30, 0, 0, time.UTC)

	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = fe
	m.nowFn = func() time.Time { return fixedNow }
	drainCmd(m, m.Init())

	targetRel := "docs/cart/2026-12-16-oauth-spec.md"
	fe.onAttachHook = func(_ string) {
		p := filepath.Join(repo, filepath.FromSlash(targetRel))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte("# OAuth Spec\n"), 0o644)
	}
	_, _ = m.Update(keyMsg("s"))
	typeString(m, "oauth")
	_, cmd := m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalSpecReview || m.specReviewPath != targetRel {
		t.Fatalf("expected ModalSpecReview for %q, got modal=%v path=%q", targetRel, m.modal, m.specReviewPath)
	}

	// Re-open via 's' from ModalSpecReview -> preserves specReviewPath and locks auto-update.
	_, _ = m.Update(keyMsg("s"))
	if m.modal != ModalAnalyze || m.specPathAuto || m.specPathInput.Value() != targetRel {
		t.Fatalf("expected locked ModalAnalyze with %q, got modal=%v auto=%v val=%q", targetRel, m.modal, m.specPathAuto, m.specPathInput.Value())
	}
	typeString(m, "different topic")
	if m.specPathInput.Value() != targetRel {
		t.Fatalf("expected reopened path %q to stay locked while typing topic, got %q", targetRel, m.specPathInput.Value())
	}

	// Re-open via 's' from ModalSpecReview in error state (missing file) also preserves path and locks auto-update.
	_, _ = m.Update(keyMsg("esc"))
	fe.onAttachHook = nil
	missingRel := "docs/cart/2026-12-16-missing-spec.md"
	_, _ = m.Update(keyMsg("s"))
	typeString(m, "missing")
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalSpecReview || m.specReviewErr == "" || m.specReviewPath != missingRel {
		t.Fatalf("expected missing spec error in ModalSpecReview for %q, got modal=%v err=%q path=%q", missingRel, m.modal, m.specReviewErr, m.specReviewPath)
	}
	_, _ = m.Update(keyMsg("s"))
	if m.modal != ModalAnalyze || m.specPathAuto || m.specPathInput.Value() != missingRel {
		t.Fatalf("expected locked ModalAnalyze from error ModalSpecReview with %q, got modal=%v auto=%v val=%q", missingRel, m.modal, m.specPathAuto, m.specPathInput.Value())
	}
	typeString(m, "retry topic")
	if m.specPathInput.Value() != missingRel {
		t.Fatalf("expected error-reopened path %q to stay locked while typing topic, got %q", missingRel, m.specPathInput.Value())
	}
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if got := fc.startPTYCalls[len(fc.startPTYCalls)-1].GetSpecPath(); got != missingRel {
		t.Fatalf("expected StartPTY after reopen to preserve %q, got %q", missingRel, got)
	}
}

func TestModelSpecReviewEditCreatesParentDirsAndHandlesMkdirFailure(t *testing.T) {
	// 1) Missing docs/cart/ directory is created before calling EditFile.
	repo := t.TempDir()
	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = fe
	drainCmd(m, m.Init())

	specRel := "docs/cart/2026-12-16-new-spec.md"
	expectedFull := filepath.Join(repo, filepath.FromSlash(specRel))
	m.modal = ModalSpecReview
	m.specReviewPath = specRel
	m.specReviewErr = "not found"

	var dirExistedBeforeEdit bool
	fe.onEditHook = func(path string) {
		fi, err := os.Stat(filepath.Dir(path))
		dirExistedBeforeEdit = err == nil && fi.IsDir()
		_ = os.WriteFile(path, []byte("# Created in editor\n"), 0o644)
	}

	_, cmd := m.Update(keyMsg("e"))
	drainCmd(m, cmd)
	if !dirExistedBeforeEdit {
		t.Fatalf("expected parent dir %q to be created before EditFile", filepath.Dir(expectedFull))
	}
	if len(fe.editedFiles) != 1 || fe.editedFiles[0] != expectedFull {
		t.Fatalf("expected EditFile(%q), got %+v", expectedFull, fe.editedFiles)
	}
	if m.modal != ModalSpecReview || m.specReviewErr != "" || !strings.Contains(m.specReviewContent, "Created in editor") {
		t.Fatalf("expected reloaded spec after edit, got modal=%v err=%q content=%q", m.modal, m.specReviewErr, m.specReviewContent)
	}
	if m.lastSessionSpecPath != specRel {
		t.Fatalf("expected lastSessionSpecPath=%q after editing valid spec, got %q", specRel, m.lastSessionSpecPath)
	}

	// Returning to main screen and pressing 'p' auto-fills the spec created/edited via 'e'.
	_, _ = m.Update(keyMsg("esc"))
	_, _ = m.Update(keyMsg("p"))
	if m.modal != ModalPlan || m.specPathInput.Value() != specRel {
		t.Fatalf("expected ModalPlan auto-filled with edited spec %q, got modal=%v val=%q", specRel, m.modal, m.specPathInput.Value())
	}
	_, _ = m.Update(keyMsg("esc"))

	// Pressing 'e' in ModalSpecReview when specReviewPath is empty falls back to docs/cart/spec.md.
	fallbackRepo := t.TempDir()
	feFallback := &fakeExecFactory{}
	mFallback := NewModel(fc, Config{RepoDir: fallbackRepo, PlanPath: "plan.star"})
	mFallback.exec = feFallback
	drainCmd(mFallback, mFallback.Init())
	mFallback.modal = ModalSpecReview
	mFallback.specReviewPath = ""
	mFallback.specReviewErr = "not found"
	wantFallbackFull := filepath.Join(fallbackRepo, filepath.FromSlash(plan.DefaultSpecFallback))
	var fallbackDirExisted bool
	feFallback.onEditHook = func(path string) {
		fi, err := os.Stat(filepath.Dir(path))
		fallbackDirExisted = err == nil && fi.IsDir()
		_ = os.WriteFile(path, []byte("# Fallback Spec\n"), 0o644)
	}
	_, cmd = mFallback.Update(keyMsg("e"))
	drainCmd(mFallback, cmd)
	if !fallbackDirExisted || len(feFallback.editedFiles) != 1 || feFallback.editedFiles[0] != wantFallbackFull {
		t.Fatalf("expected fallback EditFile(%q) with docs/cart created, dirExisted=%v edited=%+v",
			wantFallbackFull, fallbackDirExisted, feFallback.editedFiles)
	}
	if mFallback.lastSessionSpecPath != plan.DefaultSpecFallback {
		t.Fatalf("expected fallback lastSessionSpecPath=%q, got %q", plan.DefaultSpecFallback, mFallback.lastSessionSpecPath)
	}

	// 2) If MkdirAll fails (e.g. "docs" is a regular file), surface status error and do NOT invoke EditFile.
	blockedRepo := t.TempDir()
	if err := os.WriteFile(filepath.Join(blockedRepo, "docs"), []byte("blocker"), 0o644); err != nil {
		t.Fatal(err)
	}
	feBlocked := &fakeExecFactory{}
	mBlocked := NewModel(fc, Config{RepoDir: blockedRepo, PlanPath: "plan.star"})
	mBlocked.exec = feBlocked
	drainCmd(mBlocked, mBlocked.Init())
	_, _ = mBlocked.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	mBlocked.modal = ModalSpecReview
	mBlocked.specReviewPath = "docs/cart/2026-12-16-blocked-spec.md"
	mBlocked.specReviewErr = "not found"

	_, cmd = mBlocked.Update(keyMsg("e"))
	drainCmd(mBlocked, cmd)
	if len(feBlocked.editedFiles) != 0 {
		t.Fatalf("expected EditFile not called when MkdirAll fails, got %+v", feBlocked.editedFiles)
	}
	if mBlocked.modal != ModalSpecReview || !mBlocked.statusErr || !strings.Contains(mBlocked.statusMsg, "Create spec directory failed") {
		t.Fatalf("expected Create spec directory error status and ModalSpecReview preserved on MkdirAll failure, got modal=%v err=%v status=%q",
			mBlocked.modal, mBlocked.statusErr, mBlocked.statusMsg)
	}
	if v := mBlocked.View(); !strings.Contains(v, "Create spec directory failed") {
		t.Fatalf("expected ModalSpecReview View to display MkdirAll failure banner, got:\n%s", v)
	}
}

func TestModelPlanInSessionSpecHandoffAndFailedLoadPreservation(t *testing.T) {
	repo := t.TempDir()
	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	fixedNow := time.Date(2026, 12, 16, 14, 30, 0, 0, time.UTC)

	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = fe
	m.nowFn = func() time.Time { return fixedNow }
	drainCmd(m, m.Init())

	// Before any spec is loaded in this session, pressing 'p' leaves Spec file blank.
	_, _ = m.Update(keyMsg("p"))
	if m.modal != ModalPlan || m.specPathInput.Value() != "" {
		t.Fatalf("expected blank Spec file before any session spec load, got modal=%v val=%q", m.modal, m.specPathInput.Value())
	}
	if m.specPathInput.Placeholder != "Optional spec file (e.g. docs/cart/YYYY-MM-DD-topic-spec.md)" {
		t.Fatalf("unexpected ModalPlan specPathInput placeholder: %q", m.specPathInput.Placeholder)
	}
	_, _ = m.Update(keyMsg("esc"))

	// Load a valid spec via analysis flow -> sets lastSessionSpecPath.
	validSpecRel := "docs/cart/2026-12-16-auth-spec.md"
	fe.onAttachHook = func(_ string) {
		p := filepath.Join(repo, filepath.FromSlash(validSpecRel))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte("# Auth Spec\n- login\n"), 0o644)
	}
	_, _ = m.Update(keyMsg("s"))
	typeString(m, "auth")
	_, cmd := m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.lastSessionSpecPath != validSpecRel {
		t.Fatalf("expected lastSessionSpecPath=%q, got %q", validSpecRel, m.lastSessionSpecPath)
	}
	_, _ = m.Update(keyMsg("esc"))

	// Pressing 'p' from main screen now auto-fills lastSessionSpecPath.
	_, _ = m.Update(keyMsg("p"))
	if m.modal != ModalPlan || m.specPathInput.Value() != validSpecRel {
		t.Fatalf("expected ModalPlan auto-filled with %q, got modal=%v val=%q", validSpecRel, m.modal, m.specPathInput.Value())
	}
	_, _ = m.Update(keyMsg("esc"))

	// A subsequent failed spec load must NOT overwrite lastSessionSpecPath.
	fe.onAttachHook = nil
	_, _ = m.Update(keyMsg("s"))
	typeString(m, "broken")
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalSpecReview || m.specReviewErr == "" {
		t.Fatalf("expected missing spec error in ModalSpecReview, got modal=%v err=%q", m.modal, m.specReviewErr)
	}
	if m.lastSessionSpecPath != validSpecRel {
		t.Fatalf("failed spec load overwrote lastSessionSpecPath: got %q, want %q", m.lastSessionSpecPath, validSpecRel)
	}

	// Whitespace-only content or blank specPath without error also must NOT overwrite lastSessionSpecPath.
	_, _ = m.Update(specLoadedMsg{specPath: "docs/cart/2026-12-16-empty-spec.md", content: "  \n\t "})
	if m.lastSessionSpecPath != validSpecRel {
		t.Fatalf("empty spec load overwrote lastSessionSpecPath: got %q, want %q", m.lastSessionSpecPath, validSpecRel)
	}
	_, _ = m.Update(specLoadedMsg{specPath: "   ", content: "# Non-empty content with blank path\n"})
	if m.lastSessionSpecPath != validSpecRel {
		t.Fatalf("blank specPath load overwrote lastSessionSpecPath: got %q, want %q", m.lastSessionSpecPath, validSpecRel)
	}
	_, _ = m.Update(keyMsg("esc"))

	_, _ = m.Update(keyMsg("p"))
	if m.modal != ModalPlan || m.specPathInput.Value() != validSpecRel {
		t.Fatalf("expected ModalPlan to retain %q after failed load, got modal=%v val=%q", validSpecRel, m.modal, m.specPathInput.Value())
	}
	_, _ = m.Update(keyMsg("esc"))

	// Editing a missing spec to whitespace-only fails reload and preserves previous lastSessionSpecPath,
	// whereas editing it to valid content updates lastSessionSpecPath for subsequent 'p' presses.
	editedSpecRel := "docs/cart/2026-12-16-edited-spec.md"
	m.modal = ModalSpecReview
	m.specReviewPath = editedSpecRel
	m.specReviewErr = "not found"
	fe.onEditHook = func(path string) {
		_ = os.WriteFile(path, []byte("   \n\t "), 0o644)
	}
	_, cmd = m.Update(keyMsg("e"))
	drainCmd(m, cmd)
	if m.modal != ModalSpecReview || !strings.Contains(m.specReviewErr, "empty") {
		t.Fatalf("expected empty spec error after whitespace edit, got modal=%v err=%q", m.modal, m.specReviewErr)
	}
	if m.lastSessionSpecPath != validSpecRel {
		t.Fatalf("failed edit reload overwrote lastSessionSpecPath: got %q, want %q", m.lastSessionSpecPath, validSpecRel)
	}

	fe.onEditHook = func(path string) {
		_ = os.WriteFile(path, []byte("# Edited Spec\n- updated\n"), 0o644)
	}
	_, cmd = m.Update(keyMsg("e"))
	drainCmd(m, cmd)
	if m.modal != ModalSpecReview || m.specReviewErr != "" || m.lastSessionSpecPath != editedSpecRel {
		t.Fatalf("expected valid edit to update lastSessionSpecPath=%q, got modal=%v err=%q last=%q",
			editedSpecRel, m.modal, m.specReviewErr, m.lastSessionSpecPath)
	}
	_, _ = m.Update(keyMsg("esc"))
	_, _ = m.Update(keyMsg("p"))
	if m.modal != ModalPlan || m.specPathInput.Value() != editedSpecRel {
		t.Fatalf("expected ModalPlan to auto-fill edited spec %q, got modal=%v val=%q", editedSpecRel, m.modal, m.specPathInput.Value())
	}
}

func TestModelAnalyzeExplicitConfigSpecPathPreservedAndLocked(t *testing.T) {
	repo := t.TempDir()
	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	fixedNow := time.Date(2026, 12, 16, 14, 30, 0, 0, time.UTC)

	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star", SpecPath: "custom/my-spec.md"})
	m.exec = fe
	m.nowFn = func() time.Time { return fixedNow }
	drainCmd(m, m.Init())

	_, _ = m.Update(keyMsg("s"))
	if m.modal != ModalAnalyze || m.specPathAuto || m.specPathInput.Value() != "custom/my-spec.md" {
		t.Fatalf("expected explicit SpecPath locked in ModalAnalyze, got modal=%v auto=%v val=%q",
			m.modal, m.specPathAuto, m.specPathInput.Value())
	}

	// Live topic typing does NOT overwrite explicit --spec path.
	typeString(m, "new feature topic")
	if m.specPathInput.Value() != "custom/my-spec.md" {
		t.Fatalf("expected explicit SpecPath preserved during topic typing, got %q", m.specPathInput.Value())
	}

	// Clearing Field 1 and submitting falls back to explicit cfg.SpecPath verbatim.
	_, _ = m.Update(keyMsg("tab"))
	_, _ = m.Update(keyMsg("ctrl+u"))
	_, cmd := m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if len(fc.startPTYCalls) != 1 || fc.startPTYCalls[0].GetSpecPath() != "custom/my-spec.md" {
		t.Fatalf("expected StartPTY fallback to explicit cfg.SpecPath 'custom/my-spec.md', got %+v", fc.startPTYCalls)
	}
	if m.cfg.SpecPath != "custom/my-spec.md" {
		t.Fatalf("expected cfg.SpecPath preserved verbatim, got %q", m.cfg.SpecPath)
	}

	// Returning to main screen and pressing 's' again keeps explicit --spec locked (never switches to auto docs/cart/).
	_, _ = m.Update(keyMsg("esc"))
	_, _ = m.Update(keyMsg("s"))
	if m.modal != ModalAnalyze || m.specPathAuto || m.specPathInput.Value() != "custom/my-spec.md" {
		t.Fatalf("expected second 's' press to preserve explicit --spec locked, got modal=%v auto=%v val=%q",
			m.modal, m.specPathAuto, m.specPathInput.Value())
	}
}

func TestResolveAndLoadSpecPathDefaults(t *testing.T) {
	repo := t.TempDir()
	wantFull := filepath.Join(repo, filepath.FromSlash(plan.DefaultSpecFallback))
	if got := resolveSpecPath(repo, ""); got != wantFull {
		t.Fatalf("resolveSpecPath(%q, \"\") = %q, want %q", repo, got, wantFull)
	}
	wantNested := filepath.Join(repo, filepath.FromSlash("docs/cart/2026-12-16-topic-spec.md"))
	if got := resolveSpecPath(repo, "docs/cart/2026-12-16-topic-spec.md"); got != wantNested {
		t.Fatalf("resolveSpecPath nested = %q, want %q", got, wantNested)
	}
	absSpec := filepath.Join(t.TempDir(), "abs-spec.md")
	if got := resolveSpecPath(repo, absSpec); got != absSpec {
		t.Fatalf("resolveSpecPath absolute = %q, want %q", got, absSpec)
	}
	if err := os.MkdirAll(filepath.Dir(wantFull), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wantFull, []byte("# Default Spec\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	msg, ok := loadSpecFileCmd(repo, "", false)().(specLoadedMsg)
	if !ok {
		t.Fatalf("expected specLoadedMsg, got %T", msg)
	}
	if msg.err != nil || msg.specPath != plan.DefaultSpecFallback || !strings.Contains(msg.content, "Default Spec") {
		t.Fatalf("unexpected loadSpecFileCmd fallback result: %+v", msg)
	}
}

func initTestGitRepo(t *testing.T, withIdentity bool) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	gitRun("init", "-b", "main")
	if withIdentity {
		gitRun("config", "user.name", "Alice Dev")
		gitRun("config", "user.email", "alice@example.com")
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("add", "README.md")
	gitRun("-c", "user.name=Init", "-c", "user.email=init@example.com", "commit", "-m", "initial commit")
	return repo
}

func runGitOutput(t *testing.T, repo string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestDetectSpecGitStatusAllStates(t *testing.T) {
	ctx := context.Background()

	// Non-Git directory and empty repoDir -> SpecGitNotRepo.
	nonGit := t.TempDir()
	if err := os.WriteFile(filepath.Join(nonGit, "spec.md"), []byte("# spec\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := DetectSpecGitStatus(ctx, nonGit, "spec.md"); got != SpecGitNotRepo {
		t.Fatalf("expected SpecGitNotRepo for non-git dir, got %v", got)
	}
	if got := DetectSpecGitStatus(ctx, "", "spec.md"); got != SpecGitNotRepo {
		t.Fatalf("expected SpecGitNotRepo for empty repoDir, got %v", got)
	}

	repo := initTestGitRepo(t, true)
	specDir := filepath.Join(repo, "docs", "cart")
	if err := os.MkdirAll(specDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Untracked.
	specRel := "docs/cart/2026-12-17-states-spec.md"
	specAbs := filepath.Join(repo, filepath.FromSlash(specRel))
	if err := os.WriteFile(specAbs, []byte("# v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := DetectSpecGitStatus(ctx, repo, specRel); got != SpecGitUntracked {
		t.Fatalf("expected SpecGitUntracked, got %v", got)
	}

	// Staged (A ).
	runGitOutput(t, repo, "add", "--", specRel)
	if got := DetectSpecGitStatus(ctx, repo, specRel); got != SpecGitStaged {
		t.Fatalf("expected SpecGitStaged for A, got %v", got)
	}

	// Staged + modified on disk (AM).
	if err := os.WriteFile(specAbs, []byte("# v1 edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := DetectSpecGitStatus(ctx, repo, specRel); got != SpecGitStaged {
		t.Fatalf("expected SpecGitStaged for AM, got %v", got)
	}

	// Committed clean.
	runGitOutput(t, repo, "add", "--", specRel)
	runGitOutput(t, repo, "commit", "-m", "add spec")
	if got := DetectSpecGitStatus(ctx, repo, specRel); got != SpecGitCommitted {
		t.Fatalf("expected SpecGitCommitted, got %v", got)
	}

	// Modified in working tree ( M).
	if err := os.WriteFile(specAbs, []byte("# v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := DetectSpecGitStatus(ctx, repo, specRel); got != SpecGitModified {
		t.Fatalf("expected SpecGitModified for ' M', got %v", got)
	}

	// Modified and staged (M ) and then edited again (MM).
	runGitOutput(t, repo, "add", "--", specRel)
	if got := DetectSpecGitStatus(ctx, repo, specRel); got != SpecGitModified {
		t.Fatalf("expected SpecGitModified for 'M ', got %v", got)
	}
	if err := os.WriteFile(specAbs, []byte("# v3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := DetectSpecGitStatus(ctx, repo, specRel); got != SpecGitModified {
		t.Fatalf("expected SpecGitModified for 'MM', got %v", got)
	}

	// Ignored by .gitignore (both file rule and directory rule).
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("docs/ignored/\n*.ignored.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ignoredFileRel := "docs/cart/secret.ignored.md"
	if err := os.WriteFile(filepath.Join(repo, filepath.FromSlash(ignoredFileRel)), []byte("# secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := DetectSpecGitStatus(ctx, repo, ignoredFileRel); got != SpecGitIgnored {
		t.Fatalf("expected SpecGitIgnored for ignored file, got %v", got)
	}
	ignoredDirSpecRel := "docs/ignored/spec.md"
	if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, filepath.FromSlash(ignoredDirSpecRel))), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, filepath.FromSlash(ignoredDirSpecRel)), []byte("# secret dir\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := DetectSpecGitStatus(ctx, repo, ignoredDirSpecRel); got != SpecGitIgnored {
		t.Fatalf("expected SpecGitIgnored for ignored dir, got %v", got)
	}

	// Outside repository (relative traversal, external abs path, and symlink escape).
	outsideFile := filepath.Join(t.TempDir(), "outside-spec.md")
	if err := os.WriteFile(outsideFile, []byte("# outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := DetectSpecGitStatus(ctx, repo, outsideFile); got != SpecGitOutsideRepo {
		t.Fatalf("expected SpecGitOutsideRepo for external abs path, got %v", got)
	}
	if got := DetectSpecGitStatus(ctx, repo, "../outside-spec.md"); got != SpecGitOutsideRepo {
		t.Fatalf("expected SpecGitOutsideRepo for .. traversal, got %v", got)
	}
	escapeLink := filepath.Join(specDir, "escape-spec.md")
	if err := os.Symlink(outsideFile, escapeLink); err != nil {
		t.Fatal(err)
	}
	if got := DetectSpecGitStatus(ctx, repo, "docs/cart/escape-spec.md"); got != SpecGitOutsideRepo {
		t.Fatalf("expected SpecGitOutsideRepo for symlink escape, got %v", got)
	}
	if _, err := CommitSpecFile(ctx, repo, outsideFile, SpecGitUntracked); err == nil {
		t.Fatal("expected CommitSpecFile to reject path outside repoDir")
	}
	if _, err := CommitSpecFile(ctx, repo, "docs/cart/escape-spec.md", SpecGitUntracked); err == nil {
		t.Fatal("expected CommitSpecFile to reject symlink escaping repoDir")
	}
}

func TestModelSpecReviewAutoCommitPreservesUnrelatedStagedAndIdentity(t *testing.T) {
	repo := initTestGitRepo(t, true)

	// Stage an unrelated file in .git/index; auto-commit MUST NEVER sweep it into the commit.
	if err := os.WriteFile(filepath.Join(repo, "unrelated.txt"), []byte("keep staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitOutput(t, repo, "add", "unrelated.txt")

	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = fe
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	// 1) Untracked spec -> ModalSpecReview displays untracked status + Commit & Proceed footer, commits only spec on Enter.
	specRel := "docs/cart/2026-12-17-feature-spec.md"
	specAbs := filepath.Join(repo, filepath.FromSlash(specRel))
	if err := os.MkdirAll(filepath.Dir(specAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(specAbs, []byte("# Feature Spec\n\nInitial draft.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	drainCmd(m, loadSpecFileCmd(repo, specRel, false))
	if m.modal != ModalSpecReview || m.specGitStatus != SpecGitUntracked {
		t.Fatalf("expected ModalSpecReview with SpecGitUntracked, got modal=%v status=%v", m.modal, m.specGitStatus)
	}
	v := m.View()
	if !strings.Contains(v, "Git: untracked") || !strings.Contains(v, "Enter: Commit & Proceed to Plan") {
		t.Fatalf("expected untracked git status line and Commit & Proceed footer, got:\n%s", v)
	}

	_, cmd := m.Update(keyMsg("enter"))
	if cmd == nil {
		t.Fatal("expected async commitSpecFileCmd on Enter for untracked spec")
	}
	drainCmd(m, cmd)
	if m.modal != ModalPlan || m.specPathInput.Value() != specRel || m.specGitStatus != SpecGitCommitted {
		t.Fatalf("expected ModalPlan with spec committed, got modal=%v spec=%q gitStatus=%v", m.modal, m.specPathInput.Value(), m.specGitStatus)
	}
	if !strings.Contains(m.statusMsg, "Committed spec "+specRel) || m.statusErr {
		t.Fatalf("expected Committed spec status message, got msg=%q err=%v", m.statusMsg, m.statusErr)
	}
	if gotSubj := runGitOutput(t, repo, "show", "-s", "--format=%s", "HEAD"); gotSubj != "docs(cart): add spec 2026-12-17-feature-spec.md" {
		t.Fatalf("unexpected commit subject: %q", gotSubj)
	}
	if gotIdent := runGitOutput(t, repo, "show", "-s", "--format=%an <%ae> | %cn <%ce>", "HEAD"); gotIdent != "Alice Dev <alice@example.com> | Alice Dev <alice@example.com>" {
		t.Fatalf("expected configured Git identity preserved, got %q", gotIdent)
	}
	if gotFiles := runGitOutput(t, repo, "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD"); gotFiles != specRel {
		t.Fatalf("expected HEAD commit to contain only %q, got %q", specRel, gotFiles)
	}
	if st := runGitOutput(t, repo, "status", "--porcelain"); st != "A  unrelated.txt" {
		t.Fatalf("expected unrelated.txt to remain staged in index, got status:\n%s", st)
	}

	// 2) Staged + edited in $EDITOR (AM) -> stages latest content and commits only spec with "add spec".
	stagedRel := "docs/cart/2026-12-17-staged-spec.md"
	stagedAbs := filepath.Join(repo, filepath.FromSlash(stagedRel))
	if err := os.WriteFile(stagedAbs, []byte("# Staged v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitOutput(t, repo, "add", "--", stagedRel)
	drainCmd(m, loadSpecFileCmd(repo, stagedRel, false))
	if m.modal != ModalSpecReview || m.specGitStatus != SpecGitStaged {
		t.Fatalf("expected SpecGitStaged, got modal=%v status=%v", m.modal, m.specGitStatus)
	}
	if !strings.Contains(m.View(), "Git: staged (not committed)") {
		t.Fatalf("expected staged status line in view:\n%s", m.View())
	}
	fe.onEditHook = func(path string) {
		_ = os.WriteFile(path, []byte("# Staged v2 edited in $EDITOR\n"), 0o644)
	}
	_, cmd = m.Update(keyMsg("e"))
	drainCmd(m, cmd)
	if m.specGitStatus != SpecGitStaged {
		t.Fatalf("expected SpecGitStaged after editing staged spec (AM), got %v", m.specGitStatus)
	}
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalPlan {
		t.Fatalf("expected ModalPlan after committing AM spec, got %v", m.modal)
	}
	if gotBody := runGitOutput(t, repo, "show", "HEAD:"+stagedRel); !strings.Contains(gotBody, "Staged v2 edited in $EDITOR") {
		t.Fatalf("expected committed AM spec to contain post-editor content, got %q", gotBody)
	}
	if gotSubj := runGitOutput(t, repo, "show", "-s", "--format=%s", "HEAD"); gotSubj != "docs(cart): add spec 2026-12-17-staged-spec.md" {
		t.Fatalf("unexpected AM commit subject: %q", gotSubj)
	}
	if st := runGitOutput(t, repo, "status", "--porcelain"); st != "A  unrelated.txt" {
		t.Fatalf("expected unrelated.txt still staged after AM commit, got:\n%s", st)
	}

	// 3) Modified committed spec -> commit message uses "update spec".
	if err := os.WriteFile(specAbs, []byte("# Feature Spec\n\nUpdated section.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	drainCmd(m, loadSpecFileCmd(repo, specRel, false))
	if m.modal != ModalSpecReview || m.specGitStatus != SpecGitModified {
		t.Fatalf("expected SpecGitModified, got modal=%v status=%v", m.modal, m.specGitStatus)
	}
	if !strings.Contains(m.View(), "Git: modified (uncommitted)") {
		t.Fatalf("expected modified status line in view:\n%s", m.View())
	}
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalPlan {
		t.Fatalf("expected ModalPlan after updating spec, got %v", m.modal)
	}
	if gotSubj := runGitOutput(t, repo, "show", "-s", "--format=%s", "HEAD"); gotSubj != "docs(cart): update spec 2026-12-17-feature-spec.md" {
		t.Fatalf("expected update spec commit subject, got %q", gotSubj)
	}
	if st := runGitOutput(t, repo, "status", "--porcelain"); st != "A  unrelated.txt" {
		t.Fatalf("expected unrelated.txt still staged after modified spec commit, got:\n%s", st)
	}

	// 4) Already committed clean spec -> shows "Git: committed", "Enter: Proceed to Plan", proceeds synchronously without new commit.
	headBefore := runGitOutput(t, repo, "rev-parse", "HEAD")
	drainCmd(m, loadSpecFileCmd(repo, specRel, false))
	if m.modal != ModalSpecReview || m.specGitStatus != SpecGitCommitted {
		t.Fatalf("expected SpecGitCommitted, got modal=%v status=%v", m.modal, m.specGitStatus)
	}
	v = m.View()
	if !strings.Contains(v, "Git: committed") || !strings.Contains(v, "Enter: Proceed to Plan") || strings.Contains(v, "Commit & Proceed") {
		t.Fatalf("unexpected committed view:\n%s", v)
	}
	_, cmd = m.Update(keyMsg("enter"))
	if m.specCommitting || m.modal != ModalPlan {
		t.Fatalf("expected immediate transition to ModalPlan without committing for committed spec, got modal=%v committing=%v", m.modal, m.specCommitting)
	}
	drainCmd(m, cmd)
	if headAfter := runGitOutput(t, repo, "rev-parse", "HEAD"); headAfter != headBefore {
		t.Fatalf("expected no new commit for already committed spec: before=%s after=%s", headBefore, headAfter)
	}
}

func TestModelSpecReviewAutoCommitFallbackIdentityNoConfigMutation(t *testing.T) {
	repo := initTestGitRepo(t, false)
	emptyGlobal := filepath.Join(t.TempDir(), "empty-gitconfig")
	if err := os.WriteFile(emptyGlobal, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", emptyGlobal)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "")
	t.Setenv("GIT_AUTHOR_EMAIL", "")
	t.Setenv("GIT_COMMITTER_NAME", "")
	t.Setenv("GIT_COMMITTER_EMAIL", "")

	gitConfigPath := filepath.Join(repo, ".git", "config")
	cfgBefore, err := os.ReadFile(gitConfigPath)
	if err != nil {
		t.Fatal(err)
	}

	specRel := "docs/cart/2026-12-17-fallback-spec.md"
	specAbs := filepath.Join(repo, filepath.FromSlash(specRel))
	if err := os.MkdirAll(filepath.Dir(specAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(specAbs, []byte("# Fallback Identity Spec\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fc := newFakeCartClient()
	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())
	drainCmd(m, loadSpecFileCmd(repo, specRel, false))

	_, cmd := m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalPlan {
		t.Fatalf("expected auto-commit with fallback identity to succeed and open ModalPlan, got modal=%v status=%q", m.modal, m.statusMsg)
	}

	gotIdent := runGitOutput(t, repo, "show", "-s", "--format=%an <%ae> | %cn <%ce>", "HEAD")
	wantIdent := "cart:spec <cart@local> | cart:spec <cart@local>"
	if gotIdent != wantIdent {
		t.Fatalf("expected fallback identity %q, got %q", wantIdent, gotIdent)
	}

	cfgAfter, err := os.ReadFile(gitConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(cfgBefore, cfgAfter) {
		t.Fatalf(".git/config was mutated during fallback identity commit!\nbefore:\n%s\nafter:\n%s", string(cfgBefore), string(cfgAfter))
	}

	// Verify GIT_AUTHOR_* / GIT_COMMITTER_* env vars are preserved verbatim when set without .git/config user.*.
	t.Setenv("GIT_AUTHOR_NAME", "Env Author")
	t.Setenv("GIT_AUTHOR_EMAIL", "env@author.local")
	t.Setenv("GIT_COMMITTER_NAME", "Env Committer")
	t.Setenv("GIT_COMMITTER_EMAIL", "env@committer.local")

	specRel2 := "docs/cart/2026-12-17-env-ident-spec.md"
	if err := os.WriteFile(filepath.Join(repo, filepath.FromSlash(specRel2)), []byte("# Env Identity Spec\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	drainCmd(m, loadSpecFileCmd(repo, specRel2, false))
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalPlan {
		t.Fatalf("expected env identity commit to succeed, got modal=%v status=%q", m.modal, m.statusMsg)
	}
	gotEnvIdent := runGitOutput(t, repo, "show", "-s", "--format=%an <%ae> | %cn <%ce>", "HEAD")
	wantEnvIdent := "Env Author <env@author.local> | Env Committer <env@committer.local>"
	if gotEnvIdent != wantEnvIdent {
		t.Fatalf("expected env identity %q preserved, got %q", wantEnvIdent, gotEnvIdent)
	}
}

func TestModelSpecReviewAutoCommitFailureStaysInModalAndRechecksStatus(t *testing.T) {
	repo := initTestGitRepo(t, true)
	hookPath := filepath.Join(repo, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\necho 'pre-commit hook rejected spec' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	specRel := "docs/cart/2026-12-17-hook-fail-spec.md"
	specAbs := filepath.Join(repo, filepath.FromSlash(specRel))
	if err := os.MkdirAll(filepath.Dir(specAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(specAbs, []byte("# Hook Test Spec\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fc := newFakeCartClient()
	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})
	drainCmd(m, loadSpecFileCmd(repo, specRel, false))

	if m.specGitStatus != SpecGitUntracked {
		t.Fatalf("expected SpecGitUntracked before failed commit, got %v", m.specGitStatus)
	}

	// Pressing Enter runs git add + git commit --only; pre-commit hook fails -> stays in ModalSpecReview with error banner and re-checked status.
	_, cmd := m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalSpecReview {
		t.Fatalf("expected to stay in ModalSpecReview on commit failure, got %v", m.modal)
	}
	if !m.statusErr || !strings.Contains(m.statusMsg, "Auto-commit spec failed:") || !strings.Contains(m.statusMsg, "pre-commit hook rejected spec") {
		t.Fatalf("expected Auto-commit spec failed error banner with hook detail, got err=%v msg=%q", m.statusErr, m.statusMsg)
	}
	// git add succeeded before pre-commit failed, so re-checked status is now SpecGitStaged.
	if m.specGitStatus != SpecGitStaged {
		t.Fatalf("expected re-checked status SpecGitStaged after failed hook, got %v", m.specGitStatus)
	}
	v := m.View()
	if !strings.Contains(v, "Auto-commit spec failed:") || !strings.Contains(v, "Git: staged (not committed)") {
		t.Fatalf("expected ModalSpecReview view to render commit error and refreshed staged status:\n%s", v)
	}

	// Fixing the hook and pressing Enter again succeeds and advances to ModalPlan.
	if err := os.Remove(hookPath); err != nil {
		t.Fatal(err)
	}
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalPlan || m.specGitStatus != SpecGitCommitted {
		t.Fatalf("expected retry Enter after fixing hook to commit and open ModalPlan, got modal=%v status=%v err=%q", m.modal, m.specGitStatus, m.statusMsg)
	}
}

func TestModelSpecReviewNonGitIgnoredOutsideAndRemote(t *testing.T) {
	// 1) Non-Git directory: omits Git line, footer says "Enter: Proceed to Plan", Enter proceeds synchronously.
	nonGit := t.TempDir()
	specFile := filepath.Join(nonGit, "spec.md")
	if err := os.WriteFile(specFile, []byte("# Non-Git Spec\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fc := newFakeCartClient()
	m := NewModel(fc, Config{RepoDir: nonGit, PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})
	drainCmd(m, loadSpecFileCmd(nonGit, "spec.md", false))

	if m.specGitStatus != SpecGitNotRepo {
		t.Fatalf("expected SpecGitNotRepo, got %v", m.specGitStatus)
	}
	v := m.View()
	if strings.Contains(v, "Git:") || !strings.Contains(v, "Enter: Proceed to Plan") || strings.Contains(v, "Commit & Proceed") {
		t.Fatalf("expected Git line omitted in non-Git repo, got:\n%s", v)
	}
	_, cmd := m.Update(keyMsg("enter"))
	if m.specCommitting || m.modal != ModalPlan {
		t.Fatalf("expected immediate Enter -> ModalPlan without committing in non-Git dir, got modal=%v committing=%v", m.modal, m.specCommitting)
	}
	drainCmd(m, cmd)

	// 2) Ignored spec and outside-repo spec inside Git repo: show warnings, Enter proceeds without committing.
	repo := initTestGitRepo(t, true)
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("ignored-spec.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "ignored-spec.md"), []byte("# Ignored\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	headBefore := runGitOutput(t, repo, "rev-parse", "HEAD")

	mGit := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	mGit.exec = &fakeExecFactory{}
	drainCmd(mGit, mGit.Init())
	_, _ = mGit.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	drainCmd(mGit, loadSpecFileCmd(repo, "ignored-spec.md", false))
	if mGit.specGitStatus != SpecGitIgnored {
		t.Fatalf("expected SpecGitIgnored, got %v", mGit.specGitStatus)
	}
	v = mGit.View()
	if !strings.Contains(v, "Git: ignored by .gitignore") || !strings.Contains(v, "Enter: Proceed to Plan") {
		t.Fatalf("expected ignored status warning and Proceed to Plan footer, got:\n%s", v)
	}
	_, cmd = mGit.Update(keyMsg("enter"))
	if mGit.specCommitting || mGit.modal != ModalPlan {
		t.Fatalf("expected immediate Enter -> ModalPlan without committing for ignored spec, got modal=%v committing=%v", mGit.modal, mGit.specCommitting)
	}
	drainCmd(mGit, cmd)

	outsideSpec := filepath.Join(t.TempDir(), "external-spec.md")
	if err := os.WriteFile(outsideSpec, []byte("# External\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	drainCmd(mGit, loadSpecFileCmd(repo, outsideSpec, false))
	if mGit.specGitStatus != SpecGitOutsideRepo {
		t.Fatalf("expected SpecGitOutsideRepo, got %v", mGit.specGitStatus)
	}
	v = mGit.View()
	if !strings.Contains(v, "Git: outside repository") || !strings.Contains(v, "Enter: Proceed to Plan") {
		t.Fatalf("expected outside-repo status warning and Proceed to Plan footer, got:\n%s", v)
	}
	_, cmd = mGit.Update(keyMsg("enter"))
	if mGit.specCommitting || mGit.modal != ModalPlan {
		t.Fatalf("expected immediate Enter -> ModalPlan without committing for outside-repo spec, got modal=%v committing=%v", mGit.modal, mGit.specCommitting)
	}
	drainCmd(mGit, cmd)
	if headAfter := runGitOutput(t, repo, "rev-parse", "HEAD"); headAfter != headBefore {
		t.Fatalf("expected no commit for ignored/outside specs: before=%s after=%s", headBefore, headAfter)
	}

	// 3) Remote mode skips Git status inspection and omits Git line.
	msg, ok := loadSpecFileCmd(repo, "ignored-spec.md", true)().(specLoadedMsg)
	if !ok || msg.err != nil || msg.gitStatus != SpecGitUnknown {
		t.Fatalf("expected SpecGitUnknown in remote mode, got %+v", msg)
	}
}

func TestModelPlanReviewPreflightBlockingDirtyToggleRefreshAndStaleDrop(t *testing.T) {
	repo := t.TempDir()
	planFile := filepath.Join(repo, "plan.star")
	if err := os.WriteFile(planFile, []byte("def plan(root):\n    return root\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	missingFive := []*cartv1.InputIssue{
		{NodeId: "n1", Pattern: "docs/s1.md", Kind: cartv1.InputIssueKind_INPUT_ISSUE_KIND_STAGED, Detail: "staged in index s1"},
		{NodeId: "n2", Pattern: "docs/s2.md", Kind: cartv1.InputIssueKind_INPUT_ISSUE_KIND_UNTRACKED, Detail: "untracked s2"},
		{NodeId: "n3", Pattern: "docs/s3.md", Kind: cartv1.InputIssueKind_INPUT_ISSUE_KIND_ABSENT, Detail: "absent s3"},
		{NodeId: "n4", Pattern: "docs/s4.md", Kind: cartv1.InputIssueKind_INPUT_ISSUE_KIND_IGNORED, Detail: "ignored s4"},
		{NodeId: "n5", Pattern: "docs/s5.md", Kind: cartv1.InputIssueKind_INPUT_ISSUE_KIND_DIRECTORY, Detail: "directory s5"},
	}
	dirtyFour := []*cartv1.InputIssue{
		{NodeId: "d1", Pattern: "a.go", Kind: cartv1.InputIssueKind_INPUT_ISSUE_KIND_MODIFIED, Detail: "dirty a.go"},
		{NodeId: "d2", Pattern: "b.go", Kind: cartv1.InputIssueKind_INPUT_ISSUE_KIND_MODIFIED, Detail: "dirty b.go"},
		{NodeId: "d3", Pattern: "c.go", Kind: cartv1.InputIssueKind_INPUT_ISSUE_KIND_MODIFIED, Detail: "dirty c.go"},
		{NodeId: "d4", Pattern: "d.go", Kind: cartv1.InputIssueKind_INPUT_ISSUE_KIND_MODIFIED, Detail: "dirty d.go"},
	}

	var mu sync.Mutex
	mode := "missing"
	fc := newFakeCartClient()
	fc.evalResp = &cartv1.EvalPlanResponse{
		Graph: &cartv1.GraphIR{Digest: "digest-pf", RootId: "root", TargetId: "n1", Order: []string{"n1"}},
		Preview: strings.Join([]string{
			"Graph Digest: digest-pf",
			"Target: n1 (1 nodes)",
			"Line 3", "Line 4", "Line 5", "Line 6", "Line 7", "Line 8", "Line 9", "Line 10",
		}, "\n"),
	}
	fc.preflightFn = func(req *cartv1.PreflightPlanRequest) (*cartv1.PreflightPlanResponse, error) {
		mu.Lock()
		cur := mode
		mu.Unlock()
		switch cur {
		case "error":
			return nil, errors.New("daemon git failure")
		case "missing":
			if !req.GetIncludeDirty() {
				return &cartv1.PreflightPlanResponse{GraphDigest: "digest-pf", MissingInputs: missingFive}, nil
			}
			return &cartv1.PreflightPlanResponse{GraphDigest: "digest-pf"}, nil
		case "dirty":
			return &cartv1.PreflightPlanResponse{GraphDigest: "digest-pf", DirtyInputs: dirtyFour}, nil
		default:
			return &cartv1.PreflightPlanResponse{GraphDigest: "digest-pf"}, nil
		}
	}

	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	// 1) Evaluate plan -> triggers PreflightPlan(include_dirty=false) -> 5 missing inputs block Enter locally.
	_, _ = m.Update(keyMsg("n"))
	_, cmd := m.Update(keyMsg("enter"))
	drainCmd(m, cmd)

	if m.modal != ModalPlanReview {
		t.Fatalf("expected ModalPlanReview, got %v", m.modal)
	}
	if len(fc.preflightCalls) != 1 || fc.preflightCalls[0].GetIncludeDirty() {
		t.Fatalf("expected 1 PreflightPlan call with include_dirty=false, got %+v", fc.preflightCalls)
	}
	v := m.View()
	for _, want := range []string{"• n1: staged in index s1", "• n4: ignored s4", "... (+1 more)", "r: Re-check", "d: Toggle include-dirty"} {
		if !strings.Contains(v, want) {
			t.Fatalf("expected missing inputs view to contain %q, got:\n%s", want, v)
		}
	}
	if strings.Contains(v, "• n5:") || strings.Contains(v, "Enter: Approve & Run") {
		t.Fatalf("expected 5th missing input capped and Enter omitted while blocked, got:\n%s", v)
	}

	// Pressing Enter while blocked must NOT call ApproveAndStartRun and sets exact inline error.
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if len(fc.approveStartCalls) != 0 {
		t.Fatalf("expected 0 ApproveAndStartRun calls while missing inputs exist, got %d", len(fc.approveStartCalls))
	}
	wantMissingErr := "Cannot start run: resolve missing inputs first (commit & press [r] to re-check, or toggle [d] include-dirty)."
	if !m.statusErr || m.statusMsg != wantMissingErr {
		t.Fatalf("unexpected blocked Enter error: err=%v msg=%q, want %q", m.statusErr, m.statusMsg, wantMissingErr)
	}

	// Small terminal sizes MUST NOT overflow vertically even with 5 missing inputs + error banner.
	for _, sz := range [][2]int{{40, 16}, {60, 18}, {80, 24}} {
		_, _ = m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
		sv := m.View()
		if gotLines := len(strings.Split(sv, "\n")); gotLines > sz[1] {
			t.Fatalf("ModalPlanReview overflowed at %dx%d: %d > %d:\n%s", sz[0], sz[1], gotLines, sz[1], sv)
		}
	}
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	// 2) Press [d] -> flips include_dirty=true and enters loading state; Enter while loading is guarded locally.
	oldSeq := m.planPreflightSeq
	_, cmdToggle := m.Update(keyMsg("d"))
	if !m.planIncludeDirty || !m.planPreflightLoading || m.planPreflightSeq != oldSeq+1 {
		t.Fatalf("expected [d] to toggle includeDirty=true and start loading preflight, got dirty=%v loading=%v seq=%d",
			m.planIncludeDirty, m.planPreflightLoading, m.planPreflightSeq)
	}
	if !strings.Contains(m.View(), "Pre-flight: checking inputs...") {
		t.Fatalf("expected loading indicator in ModalPlanReview:\n%s", m.View())
	}
	_, cmdBlockedLoading := m.Update(keyMsg("enter"))
	drainCmd(m, cmdBlockedLoading)
	if len(fc.approveStartCalls) != 0 || m.statusMsg != "Pre-flight check still running; wait a moment." {
		t.Fatalf("expected Enter blocked while loading, calls=%d msg=%q", len(fc.approveStartCalls), m.statusMsg)
	}

	// Complete [d] preflight -> clean response clears block.
	drainCmd(m, cmdToggle)
	if m.planPreflightLoading || len(m.planPreflight.GetMissingInputs()) != 0 {
		t.Fatalf("expected clean preflight after [d], loading=%v missing=%v", m.planPreflightLoading, m.planPreflight.GetMissingInputs())
	}
	if len(fc.preflightCalls) != 2 || !fc.preflightCalls[1].GetIncludeDirty() {
		t.Fatalf("expected 2nd PreflightPlan call with include_dirty=true, got %+v", fc.preflightCalls)
	}

	// 3) Stale out-of-order pre-flight responses (old seq, mismatched includeDirty, mismatched planPath) MUST be dropped.
	curSeq := m.planPreflightSeq
	_, _ = m.Update(planPreflightMsg{
		seq:          oldSeq,
		planPath:     m.planReviewPath,
		includeDirty: true,
		resp:         &cartv1.PreflightPlanResponse{MissingInputs: missingFive},
	})
	_, _ = m.Update(planPreflightMsg{
		seq:          curSeq,
		planPath:     m.planReviewPath,
		includeDirty: false,
		resp:         &cartv1.PreflightPlanResponse{MissingInputs: missingFive},
	})
	_, _ = m.Update(planPreflightMsg{
		seq:          curSeq,
		planPath:     "other.star",
		includeDirty: true,
		resp:         &cartv1.PreflightPlanResponse{MissingInputs: missingFive},
	})
	if len(m.planPreflight.GetMissingInputs()) != 0 {
		t.Fatalf("stale pre-flight response polluted current ModalPlanReview state: %+v", m.planPreflight)
	}

	// 4) Pre-flight RPC error -> displays error, blocks Enter locally; [r] re-checks and recovers.
	mu.Lock()
	mode = "error"
	mu.Unlock()
	_, cmd = m.Update(keyMsg("r"))
	drainCmd(m, cmd)
	if m.planPreflightErr == "" || !strings.Contains(m.View(), "Pre-flight check failed:") || !strings.Contains(m.View(), "(press [r] to retry)") {
		t.Fatalf("expected preflight RPC error rendered, err=%q view:\n%s", m.planPreflightErr, m.View())
	}
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if len(fc.approveStartCalls) != 0 || m.statusMsg != "Pre-flight check failed; press [r] to retry." {
		t.Fatalf("expected Enter blocked on preflight error, calls=%d msg=%q", len(fc.approveStartCalls), m.statusMsg)
	}

	// 5) Non-blocking dirty_inputs warnings (4 items -> 3 rendered + "... (+1 more)") still allow Enter.
	mu.Lock()
	mode = "dirty"
	mu.Unlock()
	_, cmd = m.Update(keyMsg("r"))
	drainCmd(m, cmd)
	v = m.View()
	for _, want := range []string{"! d1: dirty a.go", "! d3: dirty c.go", "... (+1 more)", "Enter: Approve & Run"} {
		if !strings.Contains(v, want) {
			t.Fatalf("expected dirty warning view to contain %q, got:\n%s", want, v)
		}
	}
	if strings.Contains(v, "! d4:") {
		t.Fatalf("expected dirty warnings capped at 3 items, got:\n%s", v)
	}

	// Pressing Enter with only non-blocking dirty_inputs warnings MUST call ApproveAndStartRun.
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalNone || len(fc.approveStartCalls) != 1 || !fc.approveStartCalls[0].GetIncludeDirty() {
		t.Fatalf("expected ApproveAndStartRun allowed with non-blocking dirty warnings, modal=%v calls=%+v", m.modal, fc.approveStartCalls)
	}

	// Verify SpecGitStatus.String() coverage.
	for _, st := range []SpecGitStatus{
		SpecGitUnknown, SpecGitNotRepo, SpecGitOutsideRepo, SpecGitCommitted,
		SpecGitStaged, SpecGitUntracked, SpecGitModified, SpecGitIgnored,
	} {
		if fmt.Sprint(st) == "" {
			t.Fatalf("empty String() for SpecGitStatus(%d)", st)
		}
	}
}

func TestModelADRsFooterOpenListNavigationValidationErrorsAndRefresh(t *testing.T) {
	repo := t.TempDir()
	fc := newFakeCartClient()
	// Intentionally unsorted to verify ModalADRs sorts deterministically by ID ascending.
	fc.adrs = []*cartv1.ADRInfo{
		{Id: "2026-12-18-use-grpc", Path: "docs/adr/2026-12-18-use-grpc.md", Title: "Use gRPC Control Plane", Status: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED, Date: "2026-12-18"},
		{Id: "2026-12-16-adr-support", Path: "docs/adr/2026-12-16-adr-support.md", Title: "ADR Support", Status: cartv1.ADRStatus_ADR_STATUS_PROPOSED, Date: "2026-12-16"},
		{Id: "2026-12-17-embedded-nats", Path: "docs/adr/2026-12-17-embedded-nats.md", Title: "Use Embedded NATS", Status: cartv1.ADRStatus_ADR_STATUS_APPROVED, Date: "2026-12-17"},
	}
	fc.adrValidationErrors = []*cartv1.ADRValidationError{
		{Path: "docs/adr/bad-name.md", Message: "filename does not match YYYY-MM-DD-<slug>.md"},
	}

	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	mainView := m.View()
	if !strings.Contains(mainView, "A:ADRs") {
		t.Fatalf("expected footer hint 'A:ADRs' in main view, got:\n%s", mainView)
	}

	// Press 'A' -> fetches ListADRs and opens ModalADRs.
	_, cmd := m.Update(keyMsg("A"))
	drainCmd(m, cmd)
	if m.modal != ModalADRs {
		t.Fatalf("expected ModalADRs after pressing A, got %v", m.modal)
	}
	if len(fc.listADRsCalls) != 1 || fc.listADRsCalls[0].GetRepoDir() != repo {
		t.Fatalf("expected 1 ListADRs call for %q, got %+v", repo, fc.listADRsCalls)
	}
	if len(m.adrs) != 3 || m.adrs[0].GetId() != "2026-12-16-adr-support" || m.adrs[1].GetId() != "2026-12-17-embedded-nats" || m.adrs[2].GetId() != "2026-12-18-use-grpc" {
		t.Fatalf("expected ADRs sorted by ID ascending, got %+v", m.adrs)
	}

	v := m.View()
	for _, want := range []string{
		"[PROPOSED]", "[APPROVED]", "[IMPLEMENTED]",
		"2026-12-16", "ADR Support",
		"2026-12-17", "Use Embedded NATS",
		"2026-12-18", "Use gRPC Control Plane",
		"Validation errors (1):", "docs/adr/bad-name.md",
		"--commit=false",
		"n: new ADR",
	} {
		if !strings.Contains(v, want) {
			t.Fatalf("expected ModalADRs view to contain %q, got:\n%s", want, v)
		}
	}
	if strings.Contains(v, "n: propose") {
		t.Fatalf("expected ModalADRs view not to contain stale 'n: propose', got:\n%s", v)
	}

	// Navigation via j/k/up/down with clamping.
	_, _ = m.Update(keyMsg("j"))
	if m.adrCursor != 1 {
		t.Fatalf("expected adrCursor=1 after j, got %d", m.adrCursor)
	}
	_, _ = m.Update(keyMsg("down"))
	if m.adrCursor != 2 {
		t.Fatalf("expected adrCursor=2 after down, got %d", m.adrCursor)
	}
	_, _ = m.Update(keyMsg("j")) // clamped at end
	if m.adrCursor != 2 {
		t.Fatalf("expected adrCursor clamped at 2, got %d", m.adrCursor)
	}
	_, _ = m.Update(keyMsg("k"))
	if m.adrCursor != 1 {
		t.Fatalf("expected adrCursor=1 after k, got %d", m.adrCursor)
	}
	_, _ = m.Update(keyMsg("up"))
	if m.adrCursor != 0 {
		t.Fatalf("expected adrCursor=0 after up, got %d", m.adrCursor)
	}

	// Move to cursor 1 and press 'r' -> refreshes and preserves selected ADR ID.
	_, _ = m.Update(keyMsg("j"))
	_, cmd = m.Update(keyMsg("r"))
	drainCmd(m, cmd)
	if len(fc.listADRsCalls) != 2 {
		t.Fatalf("expected 2 ListADRs calls after refresh, got %d", len(fc.listADRsCalls))
	}
	if m.adrCursor != 1 || m.selectedADR().GetId() != "2026-12-17-embedded-nats" {
		t.Fatalf("expected refresh to preserve selected ADR cursor 1, got cursor=%d", m.adrCursor)
	}

	// Esc closes ModalADRs.
	_, _ = m.Update(keyMsg("esc"))
	if m.modal != ModalNone {
		t.Fatalf("expected ModalNone after Esc, got %v", m.modal)
	}
}

func TestModelADRsTransitionsAndCommitToggleInManagerAndReview(t *testing.T) {
	repo := t.TempDir()
	fc := newFakeCartClient()
	fc.adrs = []*cartv1.ADRInfo{
		{Id: "2026-12-16-first", Path: "docs/adr/2026-12-16-first.md", Title: "First ADR", Status: cartv1.ADRStatus_ADR_STATUS_PROPOSED, Date: "2026-12-16"},
		{Id: "2026-12-17-second", Path: "docs/adr/2026-12-17-second.md", Title: "Second ADR", Status: cartv1.ADRStatus_ADR_STATUS_PROPOSED, Date: "2026-12-17"},
		{Id: "2026-12-18-third", Path: "docs/adr/2026-12-18-third.md", Title: "Third ADR", Status: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED, Date: "2026-12-18"},
	}

	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	_, cmd := m.Update(keyMsg("A"))
	drainCmd(m, cmd)
	if m.adrCommit {
		t.Fatal("expected adrCommit=false by default")
	}

	// Invalid transition: 'i' on proposed ADR must NOT call TransitionADR.
	_, cmd = m.Update(keyMsg("i"))
	drainCmd(m, cmd)
	if len(fc.transitionADRCalls) != 0 || !m.statusErr {
		t.Fatalf("expected 'i' on proposed ADR blocked, calls=%d err=%v msg=%q", len(fc.transitionADRCalls), m.statusErr, m.statusMsg)
	}

	// Approve proposed ADR in ModalADRs with default commit=false.
	_, cmd = m.Update(keyMsg("a"))
	drainCmd(m, cmd)
	if len(fc.transitionADRCalls) != 1 {
		t.Fatalf("expected 1 TransitionADR call, got %d", len(fc.transitionADRCalls))
	}
	req0 := fc.transitionADRCalls[0]
	if req0.GetId() != "2026-12-16-first" || req0.GetTargetStatus() != cartv1.ADRStatus_ADR_STATUS_APPROVED || req0.GetCommit() {
		t.Fatalf("unexpected approve TransitionADR request: %+v", req0)
	}
	if m.adrs[0].GetStatus() != cartv1.ADRStatus_ADR_STATUS_APPROVED {
		t.Fatalf("expected first ADR updated to APPROVED, got %v", m.adrs[0].GetStatus())
	}

	// Pressing 'a' again on now-approved ADR is blocked.
	_, cmd = m.Update(keyMsg("a"))
	drainCmd(m, cmd)
	if len(fc.transitionADRCalls) != 1 || !m.statusErr {
		t.Fatalf("expected 'a' on approved ADR blocked, calls=%d err=%v", len(fc.transitionADRCalls), m.statusErr)
	}

	// Toggle commit flag via 'c' and mark first ADR implemented via 'i'.
	_, _ = m.Update(keyMsg("c"))
	if !m.adrCommit || !strings.Contains(m.View(), "--commit=true") {
		t.Fatalf("expected adrCommit=true and rendered in view, commit=%v view:\n%s", m.adrCommit, m.View())
	}
	_, cmd = m.Update(keyMsg("i"))
	drainCmd(m, cmd)
	if len(fc.transitionADRCalls) != 2 {
		t.Fatalf("expected 2 TransitionADR calls, got %d", len(fc.transitionADRCalls))
	}
	req1 := fc.transitionADRCalls[1]
	if req1.GetId() != "2026-12-16-first" || req1.GetTargetStatus() != cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED || !req1.GetCommit() {
		t.Fatalf("unexpected implement TransitionADR request: %+v", req1)
	}
	if !strings.Contains(m.statusMsg, "committed") {
		t.Fatalf("expected committed status message, got %q", m.statusMsg)
	}

	// Move to second ADR (still proposed) and open ModalADRReview via Enter.
	_, _ = m.Update(keyMsg("j"))
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalADRReview || m.adrReviewInfo.GetId() != "2026-12-17-second" {
		t.Fatalf("expected ModalADRReview for 2026-12-17-second, got modal=%v info=%+v", m.modal, m.adrReviewInfo)
	}
	if !strings.Contains(m.View(), "a: Approve") || strings.Contains(m.View(), "i: Implement") {
		t.Fatalf("expected ModalADRReview footer for proposed ADR to offer Approve only, got:\n%s", m.View())
	}

	// Toggle commit back to false in ModalADRReview and approve via 'a'.
	_, _ = m.Update(keyMsg("c"))
	if m.adrCommit {
		t.Fatal("expected 'c' in ModalADRReview to toggle adrCommit back to false")
	}
	_, cmd = m.Update(keyMsg("a"))
	drainCmd(m, cmd)
	if len(fc.transitionADRCalls) != 3 {
		t.Fatalf("expected 3 TransitionADR calls, got %d", len(fc.transitionADRCalls))
	}
	req2 := fc.transitionADRCalls[2]
	if req2.GetId() != "2026-12-17-second" || req2.GetTargetStatus() != cartv1.ADRStatus_ADR_STATUS_APPROVED || req2.GetCommit() {
		t.Fatalf("unexpected review approve request: %+v", req2)
	}
	if m.modal != ModalADRReview || m.adrReviewInfo.GetStatus() != cartv1.ADRStatus_ADR_STATUS_APPROVED {
		t.Fatalf("expected ModalADRReview refreshed to APPROVED, modal=%v status=%v", m.modal, m.adrReviewInfo.GetStatus())
	}
	reviewView := m.View()
	if !strings.Contains(reviewView, "i: Implement") || !strings.Contains(reviewView, "p: Plan") {
		t.Fatalf("expected ModalADRReview for approved ADR to offer Implement and Plan, got:\n%s", reviewView)
	}

	// Transition error keeps modal open and renders error.
	fc.transitionADRErr = errors.New("git hook rejected commit")
	_, cmd = m.Update(keyMsg("i"))
	drainCmd(m, cmd)
	if m.modal != ModalADRReview || !m.statusErr || !strings.Contains(m.View(), "git hook rejected commit") {
		t.Fatalf("expected transition error shown in ModalADRReview, modal=%v err=%v view:\n%s", m.modal, m.statusErr, m.View())
	}
	fc.transitionADRErr = nil

	// Now succeed implementing from ModalADRReview with commit=true.
	_, _ = m.Update(keyMsg("c"))
	_, cmd = m.Update(keyMsg("i"))
	drainCmd(m, cmd)
	if m.adrReviewInfo.GetStatus() != cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED {
		t.Fatalf("expected ADR transitioned to IMPLEMENTED in ModalADRReview, got %v", m.adrReviewInfo.GetStatus())
	}
	if !fc.transitionADRCalls[len(fc.transitionADRCalls)-1].GetCommit() {
		t.Fatalf("expected commit=true on implement TransitionADR call")
	}
}

func TestModelADRReviewScrollEditorPlanHandoffAndBack(t *testing.T) {
	repo := t.TempDir()
	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	adrID := "2026-12-17-use-nats"
	adrRel := "docs/adr/2026-12-17-use-nats.md"
	var longContent strings.Builder
	longContent.WriteString("---\ntitle: Use NATS\nstatus: approved\ndate: 2026-12-17\n---\n\n")
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&longContent, "Line %02d: detailed architecture notes with\ttabs and long text 0123456789abcdef\n", i)
	}
	fc.adrs = []*cartv1.ADRInfo{
		{Id: adrID, Path: adrRel, Title: "Use NATS", Status: cartv1.ADRStatus_ADR_STATUS_APPROVED, Date: "2026-12-17"},
		{Id: "2026-12-18-draft", Path: "docs/adr/2026-12-18-draft.md", Title: "Draft ADR", Status: cartv1.ADRStatus_ADR_STATUS_PROPOSED, Date: "2026-12-18"},
	}
	fc.adrContents[adrID] = longContent.String()

	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = fe
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})

	// Open ModalADRs -> Enter -> ModalADRReview for approved ADR.
	_, cmd := m.Update(keyMsg("A"))
	drainCmd(m, cmd)
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalADRReview || m.adrReviewScroll != 0 {
		t.Fatalf("expected ModalADRReview at scroll 0, got modal=%v scroll=%d", m.modal, m.adrReviewScroll)
	}
	vTop := m.View()
	if !strings.Contains(vTop, "more lines") || !strings.Contains(vTop, "Line 01:") {
		t.Fatalf("expected top of scrollable ADR preview, got:\n%s", vTop)
	}

	// Scroll down via j / pgdown / G and back up via k / g.
	_, _ = m.Update(keyMsg("j"))
	if m.adrReviewScroll != 1 {
		t.Fatalf("expected adrReviewScroll=1 after j, got %d", m.adrReviewScroll)
	}
	_, _ = m.Update(keyMsg("G"))
	vBottom := m.View()
	if !strings.Contains(vBottom, "Line 40:") {
		t.Fatalf("expected bottom of ADR preview after G, got:\n%s", vBottom)
	}
	_, _ = m.Update(keyMsg("g"))
	if m.adrReviewScroll != 0 {
		t.Fatalf("expected adrReviewScroll=0 after g, got %d", m.adrReviewScroll)
	}

	// Edit in $EDITOR ('e') -> creates parent dir if needed, launches EditFile, reloads via GetADR on exit.
	expectedFull := filepath.Join(repo, filepath.FromSlash(adrRel))
	fe.onEditHook = func(_ string) {
		fc.mu.Lock()
		fc.adrContents[adrID] = "---\ntitle: Use NATS\nstatus: approved\ndate: 2026-12-17\n---\n\n# Updated via editor\n"
		fc.mu.Unlock()
	}
	_, cmd = m.Update(keyMsg("e"))
	drainCmd(m, cmd)
	if len(fe.editedFiles) != 1 || fe.editedFiles[0] != expectedFull {
		t.Fatalf("expected EditFile(%q), got %+v", expectedFull, fe.editedFiles)
	}
	if m.modal != ModalADRReview || !strings.Contains(m.adrReviewContent, "Updated via editor") {
		t.Fatalf("expected reloaded ADR content via GetADR after editor exit, modal=%v content=%q", m.modal, m.adrReviewContent)
	}

	// Press 'p' on approved ADR in local mode -> opens ModalPlan with this ADR pre-selected.
	_, _ = m.Update(keyMsg("p"))
	if m.modal != ModalPlan {
		t.Fatalf("expected ModalPlan after pressing 'p' on approved ADR, got %v", m.modal)
	}
	if got := m.selectedADRList(); len(got) != 1 || got[0] != adrID {
		t.Fatalf("expected pre-selected ADR %q in ModalPlan, got %+v", adrID, got)
	}
	if !strings.Contains(m.View(), adrID) {
		t.Fatalf("expected ModalPlan view to display pre-selected ADR %q, got:\n%s", adrID, m.View())
	}

	// Launching planner passes AdrIds on StartPTY(PTY_KIND_PLANNING).
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if len(fc.startPTYCalls) != 1 {
		t.Fatalf("expected 1 StartPTY call, got %d", len(fc.startPTYCalls))
	}
	planReq := fc.startPTYCalls[0]
	if planReq.GetKind() != cartv1.PTYKind_PTY_KIND_PLANNING || len(planReq.GetAdrIds()) != 1 || planReq.GetAdrIds()[0] != adrID {
		t.Fatalf("expected PLANNING StartPTY with AdrIds=[%q], got %+v", adrID, planReq)
	}

	// Reopening ModalPlan from ModalPlanReview preserves pre-selected ADR.
	_, _ = m.Update(keyMsg("p"))
	if m.modal != ModalPlan || len(m.selectedADRList()) != 1 || m.selectedADRList()[0] != adrID {
		t.Fatalf("expected reopening ModalPlan to preserve pre-selected ADR, modal=%v adrs=%+v", m.modal, m.selectedADRList())
	}
	_, _ = m.Update(keyMsg("esc"))

	// Open proposed ADR in ModalADRReview -> 'p' must be blocked, Esc returns to ModalADRs.
	_, cmd = m.Update(keyMsg("A"))
	drainCmd(m, cmd)
	_, _ = m.Update(keyMsg("j")) // 2026-12-18-draft (proposed)
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalADRReview || m.adrReviewInfo.GetStatus() != cartv1.ADRStatus_ADR_STATUS_PROPOSED {
		t.Fatalf("expected ModalADRReview for proposed ADR, got modal=%v info=%+v", m.modal, m.adrReviewInfo)
	}
	_, _ = m.Update(keyMsg("p"))
	if m.modal != ModalADRReview || !m.statusErr {
		t.Fatalf("expected 'p' blocked on proposed ADR, got modal=%v err=%v msg=%q", m.modal, m.statusErr, m.statusMsg)
	}
	_, cmd = m.Update(keyMsg("esc"))
	drainCmd(m, cmd)
	if m.modal != ModalADRs {
		t.Fatalf("expected Esc in ModalADRReview to return to ModalADRs, got %v", m.modal)
	}
}

func TestModelADRProposeFlowAutoPathLockHarnessAndReviewOnExit(t *testing.T) {
	repo := t.TempDir()
	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	fixedNow := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = fe
	m.nowFn = func() time.Time { return fixedNow }
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	// Open ModalADRs -> press 'n' -> opens ModalADRPropose with auto-generated path.
	_, cmd := m.Update(keyMsg("A"))
	drainCmd(m, cmd)
	_, _ = m.Update(keyMsg("n"))
	if m.modal != ModalADRPropose || !m.adrPathAuto || m.adrProposeFocusField != 0 {
		t.Fatalf("expected ModalADRPropose field 0 in auto mode, got modal=%v auto=%v field=%d", m.modal, m.adrPathAuto, m.adrProposeFocusField)
	}
	if got := m.adrPathInput.Value(); got != "docs/adr/2026-12-18-adr.md" {
		t.Fatalf("expected initial auto ADR path 'docs/adr/2026-12-18-adr.md', got %q", got)
	}
	proposeView := m.View()
	for _, want := range []string{
		"New ADR (StartPTY ADR_PROPOSE)",
		"ADR harness:",
		"Enter: launch New ADR PTY",
	} {
		if !strings.Contains(proposeView, want) {
			t.Fatalf("expected ModalADRPropose view at 120x34 to contain %q, got:\n%s", want, proposeView)
		}
	}
	for _, stale := range []string{
		"Propose New ADR",
		"Propose harness:",
		"launch ADR propose PTY",
	} {
		if strings.Contains(proposeView, stale) {
			t.Fatalf("expected ModalADRPropose view at 120x34 not to contain stale %q, got:\n%s", stale, proposeView)
		}
	}

	// Typing topic in Field 0 live-updates Field 1 via adr.GeneratePath (with collision handling).
	if err := os.MkdirAll(filepath.Join(repo, "docs/adr"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs/adr/2026-12-18-use-sqlite.md"), []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}
	typeString(m, "Use SQLite")
	if got := m.adrPathInput.Value(); got != "docs/adr/2026-12-18-use-sqlite-2.md" {
		t.Fatalf("expected collision-free live ADR path 'docs/adr/2026-12-18-use-sqlite-2.md', got %q", got)
	}

	// Blink routing and Shift+Tab / Tab cycling (0 -> 3 -> 2 -> 1 -> 0).
	if _, bcmd := m.Update(textinput.Blink()); bcmd == nil {
		t.Fatal("expected non-nil blink cmd on ModalADRPropose field 0")
	}
	_, _ = m.Update(keyMsg("shift+tab"))
	if m.adrProposeFocusField != 3 {
		t.Fatalf("expected adrProposeFocusField=3 after Shift+Tab, got %d", m.adrProposeFocusField)
	}
	if focusedHarnessView := m.View(); !strings.Contains(focusedHarnessView, "▸ ADR harness:") || strings.Contains(focusedHarnessView, "Propose harness:") {
		t.Fatalf("expected focused ADR harness label in ModalADRPropose, got:\n%s", focusedHarnessView)
	}
	if _, bcmd := m.Update(textinput.Blink()); bcmd != nil {
		t.Fatal("expected nil blink cmd on ModalADRPropose harness selector (field 3)")
	}
	_, _ = m.Update(keyMsg("right")) // agy -> claude
	_, _ = m.Update(keyMsg("shift+tab"))
	if m.adrProposeFocusField != 2 {
		t.Fatalf("expected adrProposeFocusField=2 after Shift+Tab, got %d", m.adrProposeFocusField)
	}
	if _, bcmd := m.Update(textinput.Blink()); bcmd != nil {
		t.Fatal("expected nil blink cmd on ModalADRPropose ADR picker (field 2)")
	}
	_, _ = m.Update(keyMsg("shift+tab"))
	if m.adrProposeFocusField != 1 {
		t.Fatalf("expected adrProposeFocusField=1 after Shift+Tab, got %d", m.adrProposeFocusField)
	}
	if _, bcmd := m.Update(textinput.Blink()); bcmd == nil {
		t.Fatal("expected non-nil blink cmd on ModalADRPropose field 1")
	}

	// Cursor movement in Field 1 does NOT lock adrPathAuto; editing Field 1 locks it.
	_, _ = m.Update(keyMsg("left"))
	_, _ = m.Update(keyMsg("right"))
	if !m.adrPathAuto {
		t.Fatal("expected cursor movement in Field 1 not to lock adrPathAuto")
	}
	_, _ = m.Update(keyMsg("ctrl+u"))
	typeString(m, "docs/adr/2026-12-18-custom-storage.md")
	if m.adrPathAuto {
		t.Fatal("expected manual edit in Field 1 to lock adrPathAuto")
	}
	_, _ = m.Update(keyMsg("shift+tab")) // back to field 0
	typeString(m, " v2")
	if got := m.adrPathInput.Value(); got != "docs/adr/2026-12-18-custom-storage.md" {
		t.Fatalf("expected locked ADR path preserved while typing in Field 0, got %q", got)
	}

	// StartPTY error keeps ModalADRPropose open with error displayed.
	fc.startPTYErr = errors.New("harness not ready")
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalADRPropose || !m.statusErr || !strings.Contains(m.View(), "harness not ready") {
		t.Fatalf("expected StartPTY error shown in ModalADRPropose, modal=%v err=%v view:\n%s", m.modal, m.statusErr, m.View())
	}
	if !strings.Contains(m.statusMsg, "Start New ADR PTY failed:") || strings.Contains(m.statusMsg, "Start ADR propose PTY failed:") {
		t.Fatalf("expected Start New ADR PTY failed error message, got %q", m.statusMsg)
	}
	fc.startPTYErr = nil

	// Simulate PTY creating the ADR so GetADR succeeds on exit and opens ModalADRReview.
	targetID := "2026-12-18-custom-storage"
	targetPath := "docs/adr/2026-12-18-custom-storage.md"
	fe.onAttachHook = func(_ string) {
		fc.mu.Lock()
		fc.adrs = append(fc.adrs, &cartv1.ADRInfo{
			Id:     targetID,
			Path:   targetPath,
			Title:  "Custom Storage",
			Status: cartv1.ADRStatus_ADR_STATUS_PROPOSED,
			Date:   "2026-12-18",
		})
		fc.adrContents[targetID] = "---\ntitle: Custom Storage\nstatus: proposed\ndate: 2026-12-18\n---\n\n# Custom Storage\n"
		fc.mu.Unlock()
	}

	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	lastReq := fc.startPTYCalls[len(fc.startPTYCalls)-1]
	if lastReq.GetKind() != cartv1.PTYKind_PTY_KIND_ADR_PROPOSE || lastReq.GetHarness() != "claude" || lastReq.GetAdrPath() != targetPath || lastReq.GetPrompt() != "Use SQLite v2" {
		t.Fatalf("unexpected ADR_PROPOSE StartPTY request: %+v", lastReq)
	}
	if m.modal != ModalADRReview || m.adrReviewErr != "" || m.adrReviewInfo.GetId() != targetID || !strings.Contains(m.adrReviewContent, "# Custom Storage") {
		t.Fatalf("expected ModalADRReview loaded with generated ADR, modal=%v err=%q info=%+v content=%q", m.modal, m.adrReviewErr, m.adrReviewInfo, m.adrReviewContent)
	}

	// Return to ModalADRs, open ModalADRPropose again, clear Field 1, launch without creating file -> ModalADRReview error state.
	_, cmd = m.Update(keyMsg("esc"))
	drainCmd(m, cmd)
	_, _ = m.Update(keyMsg("n"))
	typeString(m, "Missing Proposal")
	_, _ = m.Update(keyMsg("tab"))
	_, _ = m.Update(keyMsg("ctrl+u")) // blank -> falls back to adr.GeneratePath
	fe.onAttachHook = nil
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	fallbackReq := fc.startPTYCalls[len(fc.startPTYCalls)-1]
	if fallbackReq.GetAdrPath() != "docs/adr/2026-12-18-missing-proposal.md" {
		t.Fatalf("expected blank Field 1 fallback path 'docs/adr/2026-12-18-missing-proposal.md', got %q", fallbackReq.GetAdrPath())
	}
	if m.modal != ModalADRReview || m.adrReviewErr == "" || !strings.Contains(m.View(), "Failed to load ADR") {
		t.Fatalf("expected ModalADRReview error state for missing proposed ADR, modal=%v err=%q view:\n%s", m.modal, m.adrReviewErr, m.View())
	}

	// Esc from ModalADRPropose returns to ModalADRs.
	_, cmd = m.Update(keyMsg("esc"))
	drainCmd(m, cmd)
	_, _ = m.Update(keyMsg("n"))
	if m.modal != ModalADRPropose {
		t.Fatalf("expected ModalADRPropose, got %v", m.modal)
	}
	_, _ = m.Update(keyMsg("esc"))
	if m.modal != ModalADRs {
		t.Fatalf("expected Esc in ModalADRPropose to return to ModalADRs, got %v", m.modal)
	}
}

func TestModelADRRemoteModeAllowsRPCAndGuardsLocalActions(t *testing.T) {
	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	fc.adrs = []*cartv1.ADRInfo{
		{Id: "2026-12-17-remote-prop", Path: "docs/adr/2026-12-17-remote-prop.md", Title: "Remote Proposal", Status: cartv1.ADRStatus_ADR_STATUS_PROPOSED, Date: "2026-12-17"},
	}

	m := NewModel(fc, Config{RepoDir: "/remote/repo", PlanPath: "plan.star", IsRemote: true})
	m.exec = fe
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	// 'A' works remotely over gRPC.
	_, cmd := m.Update(keyMsg("A"))
	drainCmd(m, cmd)
	if m.modal != ModalADRs || len(m.adrs) != 1 {
		t.Fatalf("expected ModalADRs loaded remotely, modal=%v adrs=%d", m.modal, len(m.adrs))
	}

	// 'n' (new ADR) is blocked with remote-mode notice.
	_, _ = m.Update(keyMsg("n"))
	if m.modal != ModalADRs || !m.statusErr || !strings.Contains(strings.ToLower(m.statusMsg), "remote") || !strings.Contains(m.statusMsg, "creating a new ADR") || strings.Contains(m.statusMsg, "proposing a new ADR") {
		t.Fatalf("expected remote guard for 'n' in ModalADRs mentioning 'creating a new ADR', modal=%v err=%v msg=%q", m.modal, m.statusErr, m.statusMsg)
	}
	if len(fc.startPTYCalls) != 0 {
		t.Fatalf("expected 0 StartPTY calls when remote guard blocks 'n', got %d", len(fc.startPTYCalls))
	}

	// 'a' (approve) works remotely over gRPC.
	_, cmd = m.Update(keyMsg("a"))
	drainCmd(m, cmd)
	if len(fc.transitionADRCalls) != 1 || m.adrs[0].GetStatus() != cartv1.ADRStatus_ADR_STATUS_APPROVED {
		t.Fatalf("expected remote approve to succeed, calls=%d status=%v", len(fc.transitionADRCalls), m.adrs[0].GetStatus())
	}

	// 'Enter' opens ModalADRReview remotely via GetADR.
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalADRReview || m.adrReviewInfo.GetId() != "2026-12-17-remote-prop" {
		t.Fatalf("expected remote ModalADRReview opened, modal=%v info=%+v", m.modal, m.adrReviewInfo)
	}

	// 'e' ($EDITOR) and 'p' (Plan) are blocked with remote-mode notice.
	_, cmd = m.Update(keyMsg("e"))
	drainCmd(m, cmd)
	if len(fe.editedFiles) != 0 || !m.statusErr || !strings.Contains(strings.ToLower(m.statusMsg), "remote") {
		t.Fatalf("expected remote guard for 'e' in ModalADRReview, edited=%v err=%v msg=%q", fe.editedFiles, m.statusErr, m.statusMsg)
	}
	m.setStatus("", false)
	_, _ = m.Update(keyMsg("p"))
	if m.modal != ModalADRReview || !m.statusErr || !strings.Contains(strings.ToLower(m.statusMsg), "remote") {
		t.Fatalf("expected remote guard for 'p' in ModalADRReview, modal=%v err=%v msg=%q", m.modal, m.statusErr, m.statusMsg)
	}

	// 'i' (implement) works remotely in ModalADRReview too.
	_, cmd = m.Update(keyMsg("i"))
	drainCmd(m, cmd)
	if len(fc.transitionADRCalls) != 2 || m.adrReviewInfo.GetStatus() != cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED {
		t.Fatalf("expected remote implement to succeed in ModalADRReview, calls=%d status=%v", len(fc.transitionADRCalls), m.adrReviewInfo.GetStatus())
	}
}

func TestModelADRModalsRenderCleanlyAtZeroAndNarrowSizes(t *testing.T) {
	fc := newFakeCartClient()
	m := NewModel(fc, Config{RepoDir: "/tmp/repo", PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	m.adrs = []*cartv1.ADRInfo{
		{Id: "2026-12-16-one", Path: "docs/adr/2026-12-16-one.md", Title: "Long ADR Title One With Extra Details 0123456789", Status: cartv1.ADRStatus_ADR_STATUS_PROPOSED, Date: "2026-12-16"},
		{Id: "2026-12-17-two", Path: "docs/adr/2026-12-17-two.md", Title: "Long ADR Title Two With Extra Details 0123456789", Status: cartv1.ADRStatus_ADR_STATUS_APPROVED, Date: "2026-12-17"},
		{Id: "2026-12-18-three", Path: "docs/adr/2026-12-18-three.md", Title: "Long ADR Title Three With Extra Details 0123456789", Status: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED, Date: "2026-12-18"},
	}
	m.adrValidationErrors = []*cartv1.ADRValidationError{
		{Path: "docs/adr/bad1.md", Message: "missing title field in frontmatter"},
		{Path: "docs/adr/bad2.md", Message: "unknown status deprecated"},
		{Path: "docs/adr/bad3.md", Message: "nested subdirectory forbidden"},
		{Path: "docs/adr/bad4.md", Message: "symlink forbidden"},
	}

	var longADR strings.Builder
	for i := 0; i < 50; i++ {
		longADR.WriteString("\t\t- Long ADR line with tabs and text 0123456789abcdefghijklmnopqrstuvwxyz\n")
	}

	sizes := [][2]int{{0, 0}, {40, 16}, {60, 18}, {80, 24}, {140, 40}}
	for _, sz := range sizes {
		if sz[0] > 0 || sz[1] > 0 {
			_, _ = m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
			if m.adrPathInput.Width != m.textInput.Width {
				t.Fatalf("expected resizeViewport to sync adrPathInput.Width (%d) with textInput (%d)", m.adrPathInput.Width, m.textInput.Width)
			}
		}

		// ModalADRs with validation errors + error banner
		m.modal = ModalADRs
		m.setStatus("Sample ADR transition error", true)
		v := m.View()
		if v == "" || !strings.Contains(v, "Validation errors") {
			t.Fatalf("ModalADRs failed to render cleanly at %dx%d:\n%s", sz[0], sz[1], v)
		}
		if sz[1] > 0 {
			if gotLines := len(strings.Split(v, "\n")); gotLines > sz[1] {
				t.Fatalf("ModalADRs overflowed vertically at %dx%d: %d > %d:\n%s", sz[0], sz[1], gotLines, sz[1], v)
			}
		}

		// ModalADRReview with long content + error banner
		m.modal = ModalADRReview
		m.adrReviewID = "2026-12-17-two"
		m.adrReviewPath = "docs/adr/2026-12-17-two.md"
		m.adrReviewInfo = m.adrs[1]
		m.adrReviewContent = longADR.String()
		m.adrReviewErr = ""
		m.adrReviewScroll = 0
		m.setStatus("Sample review error banner", true)
		v = m.View()
		if v == "" {
			t.Fatalf("ModalADRReview rendered empty at %dx%d", sz[0], sz[1])
		}
		if sz[1] > 0 {
			if gotLines := len(strings.Split(v, "\n")); gotLines > sz[1] {
				t.Fatalf("ModalADRReview overflowed vertically at %dx%d: %d > %d:\n%s", sz[0], sz[1], gotLines, sz[1], v)
			}
		}

		// ModalADRPropose
		m.openADRProposeModal("")
		v = m.View()
		if v == "" || !strings.Contains(v, "New ADR") {
			t.Fatalf("ModalADRPropose failed to render cleanly at %dx%d:\n%s", sz[0], sz[1], v)
		}
		if strings.Contains(v, "Propose New ADR") {
			t.Fatalf("ModalADRPropose rendered stale 'Propose New ADR' at %dx%d:\n%s", sz[0], sz[1], v)
		}
	}
}

func TestModelADRNewADREmptyStateAndPTYErrorNotices(t *testing.T) {
	// Local mode empty state in ModalADRs displays renamed hint and footer.
	fc := newFakeCartClient()
	m := NewModel(fc, Config{RepoDir: t.TempDir(), PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	_, cmd := m.Update(keyMsg("A"))
	drainCmd(m, cmd)
	if m.modal != ModalADRs {
		t.Fatalf("expected ModalADRs, got %v", m.modal)
	}
	v := m.View()
	for _, want := range []string{
		"n: new ADR",
		"(no ADRs yet — press 'n' to create a new ADR)",
	} {
		if !strings.Contains(v, want) {
			t.Fatalf("expected local empty ModalADRs view to contain %q, got:\n%s", want, v)
		}
	}
	for _, stale := range []string{
		"n: propose",
		"press 'n' to propose one",
	} {
		if strings.Contains(v, stale) {
			t.Fatalf("expected local empty ModalADRs view not to contain stale %q, got:\n%s", stale, v)
		}
	}

	// Remote mode empty state in ModalADRs preserves '(no ADRs found)' while using updated footer.
	mRemote := NewModel(fc, Config{RepoDir: "/remote/repo", PlanPath: "plan.star", IsRemote: true})
	mRemote.exec = &fakeExecFactory{}
	drainCmd(mRemote, mRemote.Init())
	_, _ = mRemote.Update(tea.WindowSizeMsg{Width: 120, Height: 34})
	_, cmd = mRemote.Update(keyMsg("A"))
	drainCmd(mRemote, cmd)
	vRemote := mRemote.View()
	if !strings.Contains(vRemote, "(no ADRs found)") || !strings.Contains(vRemote, "n: new ADR") || strings.Contains(vRemote, "n: propose") {
		t.Fatalf("unexpected remote empty ModalADRs view:\n%s", vRemote)
	}

	// adrProposePTYStartedMsg and adrProposePTYExitedMsg error notices use 'New ADR PTY' phrasing.
	m.openADRProposeModal("")
	_, _ = m.Update(adrProposePTYStartedMsg{err: errors.New("dial failed")})
	if m.modal != ModalADRPropose || !m.statusErr || !strings.Contains(m.statusMsg, "Start New ADR PTY failed:") || strings.Contains(m.statusMsg, "Start ADR propose PTY failed:") {
		t.Fatalf("unexpected adrProposePTYStartedMsg error state: modal=%v err=%v msg=%q", m.modal, m.statusErr, m.statusMsg)
	}

	m.setStatus("", false)
	_, cmd = m.Update(adrProposePTYExitedMsg{
		adrPath:  "docs/adr/2026-12-19-new-topic.md",
		exitCode: 1,
		err:      errors.New("pty stream closed"),
	})
	drainCmd(m, cmd)
	if !m.statusErr || !strings.Contains(m.statusMsg, "New ADR PTY error:") || strings.Contains(m.statusMsg, "ADR propose PTY error:") {
		t.Fatalf("unexpected adrProposePTYExitedMsg error state: err=%v msg=%q", m.statusErr, m.statusMsg)
	}
}

func TestModelADRPickerModalAnalyzeMultiSelectAndForwarding(t *testing.T) {
	repo := t.TempDir()
	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	// Unsorted mix of PROPOSED, APPROVED, and IMPLEMENTED ADRs.
	fc.adrs = []*cartv1.ADRInfo{
		{Id: "2026-12-19-zeta-approved", Path: "docs/adr/2026-12-19-zeta-approved.md", Title: "Zeta Approved", Status: cartv1.ADRStatus_ADR_STATUS_APPROVED, Date: "2026-12-19"},
		{Id: "2026-12-16-secret-proposed", Path: "docs/adr/2026-12-16-secret-proposed.md", Title: "Secret Proposal", Status: cartv1.ADRStatus_ADR_STATUS_PROPOSED, Date: "2026-12-16"},
		{Id: "2026-12-17-alpha-approved", Path: "docs/adr/2026-12-17-alpha-approved.md", Title: "Alpha Approved", Status: cartv1.ADRStatus_ADR_STATUS_APPROVED, Date: "2026-12-17"},
		{Id: "2026-12-15-already-impl", Path: "docs/adr/2026-12-15-already-impl.md", Title: "Already Implemented", Status: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED, Date: "2026-12-15"},
		{Id: "2026-12-18-mid-approved", Path: "docs/adr/2026-12-18-mid-approved.md", Title: "Mid Approved", Status: cartv1.ADRStatus_ADR_STATUS_APPROVED, Date: "2026-12-18"},
	}

	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = fe
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	// Press 's' -> opens ModalAnalyze and fetches ListADRs.
	_, cmd := m.Update(keyMsg("s"))
	drainCmd(m, cmd)
	if m.modal != ModalAnalyze {
		t.Fatalf("expected ModalAnalyze, got %v", m.modal)
	}
	if len(fc.listADRsCalls) != 1 || fc.listADRsCalls[0].GetRepoDir() != repo {
		t.Fatalf("expected ListADRs called once on ModalAnalyze open, got %+v", fc.listADRsCalls)
	}

	// Only the 3 APPROVED ADRs appear in approvedADRs(), sorted ascending; Proposed & Implemented never appear.
	approved := m.approvedADRs()
	if len(approved) != 3 ||
		approved[0].GetId() != "2026-12-17-alpha-approved" ||
		approved[1].GetId() != "2026-12-18-mid-approved" ||
		approved[2].GetId() != "2026-12-19-zeta-approved" {
		t.Fatalf("unexpected approvedADRs: %+v", approved)
	}

	// Space on field 0 types into topic input instead of toggling an ADR.
	typeString(m, "Add ADR")
	if m.textInput.Value() != "Add ADR" || len(m.selectedADRList()) != 0 {
		t.Fatalf("expected Space in topic input to type normally, val=%q selected=%v", m.textInput.Value(), m.selectedADRList())
	}

	// Cycle focus via down/up/tab/shift+tab: 0 -> 1 -> 2 -> 3 -> 0 -> 3.
	_, _ = m.Update(keyMsg("down"))
	if m.analyzeFocusField != 1 {
		t.Fatalf("expected analyzeFocusField=1 after down, got %d", m.analyzeFocusField)
	}
	_, _ = m.Update(keyMsg("down"))
	if m.analyzeFocusField != 2 {
		t.Fatalf("expected analyzeFocusField=2 after down, got %d", m.analyzeFocusField)
	}
	_, _ = m.Update(keyMsg("down"))
	if m.analyzeFocusField != 3 {
		t.Fatalf("expected analyzeFocusField=3 after down, got %d", m.analyzeFocusField)
	}
	_, _ = m.Update(keyMsg("down"))
	if m.analyzeFocusField != 0 {
		t.Fatalf("expected analyzeFocusField=0 wrap after down, got %d", m.analyzeFocusField)
	}
	_, _ = m.Update(keyMsg("up"))
	if m.analyzeFocusField != 3 {
		t.Fatalf("expected analyzeFocusField=3 (ADR picker) wrap after up, got %d", m.analyzeFocusField)
	}

	// Verify Proposed and Implemented ADRs never appear while cycling across all picker items.
	for i := 0; i < 4; i++ {
		v := m.View()
		if !strings.Contains(v, "All Implemented ADRs are automatically included") {
			t.Fatalf("expected auto-include note in ModalAnalyze view:\n%s", v)
		}
		if strings.Contains(v, "2026-12-16-secret-proposed") || strings.Contains(v, "Secret Proposal") {
			t.Fatalf("Proposed ADR leaked into ModalAnalyze picker view:\n%s", v)
		}
		if strings.Contains(v, "2026-12-15-already-impl") || strings.Contains(v, "Already Implemented") {
			t.Fatalf("Implemented ADR leaked into ModalAnalyze picker choices:\n%s", v)
		}
		_, _ = m.Update(keyMsg("right"))
	}

	// Cursor is now at index 1 (mid). Move left -> 0 (alpha), left -> wraps to 2 (zeta), toggle ON via tea.KeySpace.
	_, _ = m.Update(keyMsg("left"))
	_, _ = m.Update(keyMsg("left"))
	if m.adrPickerCursor != 2 {
		t.Fatalf("expected adrPickerCursor=2 after wrapping left, got %d", m.adrPickerCursor)
	}
	_, _ = m.Update(keyMsg("space"))
	// Move right -> wraps to 0 (alpha), toggle ON via rune " ", then toggle mid ON and back OFF.
	_, _ = m.Update(keyMsg("right"))
	_, _ = m.Update(keyMsg(" "))
	_, _ = m.Update(keyMsg("right"))
	_, _ = m.Update(keyMsg("space"))
	_, _ = m.Update(keyMsg("space")) // toggle OFF

	gotSel := m.selectedADRList()
	if len(gotSel) != 2 || gotSel[0] != "2026-12-17-alpha-approved" || gotSel[1] != "2026-12-19-zeta-approved" {
		t.Fatalf("expected sorted selected ADRs [alpha, zeta], got %+v", gotSel)
	}
	v := m.View()
	if !strings.Contains(v, "2026-12-17-alpha-approved") || !strings.Contains(v, "2026-12-19-zeta-approved") {
		t.Fatalf("expected selected ADRs displayed in ModalAnalyze view:\n%s", v)
	}

	// Submit -> StartPTY(PTY_KIND_ANALYSIS) receives deterministically sorted AdrIds.
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if len(fc.startPTYCalls) != 1 {
		t.Fatalf("expected 1 StartPTY call, got %d", len(fc.startPTYCalls))
	}
	req := fc.startPTYCalls[0]
	if req.GetKind() != cartv1.PTYKind_PTY_KIND_ANALYSIS {
		t.Fatalf("expected PTY_KIND_ANALYSIS, got %v", req.GetKind())
	}
	if len(req.GetAdrIds()) != 2 || req.GetAdrIds()[0] != "2026-12-17-alpha-approved" || req.GetAdrIds()[1] != "2026-12-19-zeta-approved" {
		t.Fatalf("expected sorted AdrIds [alpha, zeta], got %+v", req.GetAdrIds())
	}

	// Reopening ModalAnalyze from ModalSpecReview preserves selected Approved ADRs and refreshes ListADRs.
	_, cmd = m.Update(keyMsg("s"))
	drainCmd(m, cmd)
	if m.modal != ModalAnalyze || len(fc.listADRsCalls) != 2 {
		t.Fatalf("expected ModalAnalyze reopened with ListADRs refresh, modal=%v calls=%d", m.modal, len(fc.listADRsCalls))
	}
	if sel := m.selectedADRList(); len(sel) != 2 || sel[0] != "2026-12-17-alpha-approved" || sel[1] != "2026-12-19-zeta-approved" {
		t.Fatalf("expected reopened ModalAnalyze to preserve selected ADRs, got %+v", sel)
	}
}

func TestModelADRPickerModalPlanPreselectMultiSelectAndForwarding(t *testing.T) {
	repo := t.TempDir()
	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	fc.adrs = []*cartv1.ADRInfo{
		{Id: "2026-12-16-proposed-only", Path: "docs/adr/2026-12-16-proposed-only.md", Title: "Unapproved Draft", Status: cartv1.ADRStatus_ADR_STATUS_PROPOSED, Date: "2026-12-16"},
		{Id: "2026-12-17-first-approved", Path: "docs/adr/2026-12-17-first-approved.md", Title: "First Approved", Status: cartv1.ADRStatus_ADR_STATUS_APPROVED, Date: "2026-12-17"},
		{Id: "2026-12-18-second-approved", Path: "docs/adr/2026-12-18-second-approved.md", Title: "Second Approved", Status: cartv1.ADRStatus_ADR_STATUS_APPROVED, Date: "2026-12-18"},
		{Id: "2026-12-19-impl-done", Path: "docs/adr/2026-12-19-impl-done.md", Title: "Already Done", Status: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED, Date: "2026-12-19"},
	}

	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = fe
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	// Open ModalADRs -> select 2026-12-18-second-approved (index 2 in sorted m.adrs) -> Enter -> ModalADRReview -> press 'p'.
	_, cmd := m.Update(keyMsg("A"))
	drainCmd(m, cmd)
	_, _ = m.Update(keyMsg("down")) // index 1: first-approved
	_, _ = m.Update(keyMsg("down")) // index 2: second-approved
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalADRReview || m.adrReviewInfo.GetId() != "2026-12-18-second-approved" {
		t.Fatalf("expected ModalADRReview for second-approved, got modal=%v info=%+v", m.modal, m.adrReviewInfo)
	}

	callsBefore := len(fc.listADRsCalls)
	_, cmd = m.Update(keyMsg("p"))
	drainCmd(m, cmd)
	if m.modal != ModalPlan {
		t.Fatalf("expected ModalPlan after pressing 'p' in ModalADRReview, got %v", m.modal)
	}
	if len(fc.listADRsCalls) != callsBefore+1 {
		t.Fatalf("expected ListADRs fetched on ModalPlan open, before=%d after=%d", callsBefore, len(fc.listADRsCalls))
	}
	// Pre-selected ADR should be checked and highlighted at cursor index 1 (second-approved).
	if m.adrPickerCursor != 1 {
		t.Fatalf("expected adrPickerCursor positioned on pre-selected second-approved (1), got %d", m.adrPickerCursor)
	}
	if sel := m.selectedADRList(); len(sel) != 1 || sel[0] != "2026-12-18-second-approved" {
		t.Fatalf("expected second-approved pre-selected, got %+v", sel)
	}
	v := m.View()
	if !strings.Contains(v, "[x] 2026-12-18-second-approved") || !strings.Contains(v, "All Implemented ADRs are automatically included") {
		t.Fatalf("expected checked pre-selected ADR and auto-include note in ModalPlan view:\n%s", v)
	}
	if strings.Contains(v, "2026-12-16-proposed-only") || strings.Contains(v, "Unapproved Draft") {
		t.Fatalf("Proposed ADR leaked into ModalPlan view:\n%s", v)
	}

	// Cycle via up/down to field 4 (Related Approved ADRs): 0 -> up -> 4 (ADRs) -> up -> 3 (harness) -> down -> 4 (ADRs).
	_, _ = m.Update(keyMsg("up"))
	if m.planFocusField != 4 {
		t.Fatalf("expected planFocusField=4 after up from 0, got %d", m.planFocusField)
	}
	_, _ = m.Update(keyMsg("up"))
	if m.planFocusField != 3 {
		t.Fatalf("expected planFocusField=3 after up from 4, got %d", m.planFocusField)
	}
	_, _ = m.Update(keyMsg("down"))
	if m.planFocusField != 4 {
		t.Fatalf("expected planFocusField=4 after down from 3, got %d", m.planFocusField)
	}

	// Move left to first-approved (index 0) and toggle ON with Space -> both approved ADRs selected!
	_, _ = m.Update(keyMsg("left"))
	if m.adrPickerCursor != 0 {
		t.Fatalf("expected adrPickerCursor=0 after left, got %d", m.adrPickerCursor)
	}
	_, _ = m.Update(keyMsg("space"))
	if sel := m.selectedADRList(); len(sel) != 2 || sel[0] != "2026-12-17-first-approved" || sel[1] != "2026-12-18-second-approved" {
		t.Fatalf("expected both approved ADRs selected and sorted, got %+v", sel)
	}

	// Submit -> StartPTY(PTY_KIND_PLANNING) forwards both sorted AdrIds.
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if len(fc.startPTYCalls) != 1 {
		t.Fatalf("expected 1 StartPTY call, got %d", len(fc.startPTYCalls))
	}
	req := fc.startPTYCalls[0]
	if req.GetKind() != cartv1.PTYKind_PTY_KIND_PLANNING {
		t.Fatalf("expected PTY_KIND_PLANNING, got %v", req.GetKind())
	}
	if len(req.GetAdrIds()) != 2 || req.GetAdrIds()[0] != "2026-12-17-first-approved" || req.GetAdrIds()[1] != "2026-12-18-second-approved" {
		t.Fatalf("expected PLANNING AdrIds [first-approved, second-approved], got %+v", req.GetAdrIds())
	}
}

func TestModelADRPickerModalADRProposeMultiSelectAndForwarding(t *testing.T) {
	repo := t.TempDir()
	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	fc.adrs = []*cartv1.ADRInfo{
		{Id: "2026-12-16-draft-hidden", Path: "docs/adr/2026-12-16-draft-hidden.md", Title: "Hidden Draft", Status: cartv1.ADRStatus_ADR_STATUS_PROPOSED, Date: "2026-12-16"},
		{Id: "2026-12-18-beta-approved", Path: "docs/adr/2026-12-18-beta-approved.md", Title: "Beta Approved", Status: cartv1.ADRStatus_ADR_STATUS_APPROVED, Date: "2026-12-18"},
		{Id: "2026-12-17-alpha-approved", Path: "docs/adr/2026-12-17-alpha-approved.md", Title: "Alpha Approved", Status: cartv1.ADRStatus_ADR_STATUS_APPROVED, Date: "2026-12-17"},
		{Id: "2026-12-15-impl-auto", Path: "docs/adr/2026-12-15-impl-auto.md", Title: "Auto Implemented", Status: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED, Date: "2026-12-15"},
	}

	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = fe
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	// Open ModalADRs -> press 'n' -> opens ModalADRPropose and fetches ListADRs.
	_, cmd := m.Update(keyMsg("A"))
	drainCmd(m, cmd)
	callsBefore := len(fc.listADRsCalls)
	_, cmd = m.Update(keyMsg("n"))
	drainCmd(m, cmd)
	if m.modal != ModalADRPropose {
		t.Fatalf("expected ModalADRPropose, got %v", m.modal)
	}
	if len(fc.listADRsCalls) != callsBefore+1 {
		t.Fatalf("expected ListADRs fetched on ModalADRPropose open, before=%d after=%d", callsBefore, len(fc.listADRsCalls))
	}

	// Move to ADR picker (field 2) via down/down.
	_, _ = m.Update(keyMsg("down"))
	_, _ = m.Update(keyMsg("down"))
	if m.adrProposeFocusField != 2 {
		t.Fatalf("expected adrProposeFocusField=2, got %d", m.adrProposeFocusField)
	}

	// Select beta (index 1) first, then alpha (index 0) -> forwarded AdrIds must still be sorted [alpha, beta].
	_, _ = m.Update(keyMsg("right"))
	_, _ = m.Update(keyMsg("space"))
	_, _ = m.Update(keyMsg("left"))
	_, _ = m.Update(keyMsg(" "))

	v := m.View()
	if !strings.Contains(v, "All Implemented ADRs are automatically included") {
		t.Fatalf("expected auto-include note in ModalADRPropose view:\n%s", v)
	}
	if strings.Contains(v, "2026-12-16-draft-hidden") || strings.Contains(v, "Hidden Draft") {
		t.Fatalf("Proposed ADR leaked into ModalADRPropose view:\n%s", v)
	}
	if strings.Contains(v, "2026-12-15-impl-auto") || strings.Contains(v, "Auto Implemented") {
		t.Fatalf("Implemented ADR leaked into ModalADRPropose picker view:\n%s", v)
	}

	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if len(fc.startPTYCalls) != 1 {
		t.Fatalf("expected 1 StartPTY call, got %d", len(fc.startPTYCalls))
	}
	req := fc.startPTYCalls[0]
	if req.GetKind() != cartv1.PTYKind_PTY_KIND_ADR_PROPOSE {
		t.Fatalf("expected PTY_KIND_ADR_PROPOSE, got %v", req.GetKind())
	}
	if len(req.GetAdrIds()) != 2 || req.GetAdrIds()[0] != "2026-12-17-alpha-approved" || req.GetAdrIds()[1] != "2026-12-18-beta-approved" {
		t.Fatalf("expected sorted ADR_PROPOSE AdrIds [alpha, beta], got %+v", req.GetAdrIds())
	}
}

func TestModelADRPickerEmptyStateProposedExcludedAndStaleSelectionPruned(t *testing.T) {
	repo := t.TempDir()
	fc := newFakeCartClient()
	fe := &fakeExecFactory{}
	// Only PROPOSED and IMPLEMENTED ADRs exist (zero APPROVED ADRs).
	fc.adrs = []*cartv1.ADRInfo{
		{Id: "2026-12-16-only-proposed", Path: "docs/adr/2026-12-16-only-proposed.md", Title: "Only Proposed", Status: cartv1.ADRStatus_ADR_STATUS_PROPOSED, Date: "2026-12-16"},
		{Id: "2026-12-17-only-impl", Path: "docs/adr/2026-12-17-only-impl.md", Title: "Only Implemented", Status: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED, Date: "2026-12-17"},
	}

	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = fe
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	checkEmptyPicker := func(name string, openFn func(), adrField int) {
		t.Helper()
		openFn()
		v := m.View()
		if !strings.Contains(v, "(none available — all Implemented ADRs auto-included)") {
			t.Fatalf("%s: expected empty-state text in view:\n%s", name, v)
		}
		if !strings.Contains(v, "All Implemented ADRs are automatically included") {
			t.Fatalf("%s: expected auto-include note in view:\n%s", name, v)
		}
		if strings.Contains(v, "2026-12-16-only-proposed") || strings.Contains(v, "Only Proposed") {
			t.Fatalf("%s: Proposed ADR must never appear in picker view:\n%s", name, v)
		}
		// Navigate to ADR picker field and press left/right/space -> must remain empty with no panic.
		for i := 0; i < adrField; i++ {
			_, _ = m.Update(keyMsg("tab"))
		}
		_, _ = m.Update(keyMsg("left"))
		_, _ = m.Update(keyMsg("right"))
		_, _ = m.Update(keyMsg("space"))
		if sel := m.selectedADRList(); len(sel) != 0 {
			t.Fatalf("%s: expected 0 selected ADRs when no Approved ADRs exist, got %+v", name, sel)
		}
		_, _ = m.Update(keyMsg("esc"))
	}

	checkEmptyPicker("ModalAnalyze", func() {
		_, cmd := m.Update(keyMsg("s"))
		drainCmd(m, cmd)
	}, 3)

	checkEmptyPicker("ModalPlan", func() {
		_, cmd := m.Update(keyMsg("p"))
		drainCmd(m, cmd)
	}, 4)

	checkEmptyPicker("ModalADRPropose", func() {
		_, cmd := m.Update(keyMsg("A"))
		drainCmd(m, cmd)
		_, cmd = m.Update(keyMsg("n"))
		drainCmd(m, cmd)
	}, 2)
	_, _ = m.Update(keyMsg("esc")) // close ModalADRs

	// Verify stale pre-selection is pruned if the ADR is no longer APPROVED when ListADRs returns.
	cmd := m.openPlanModalWithADRs("", []string{"2026-12-16-only-proposed", "2026-12-17-only-impl"})
	drainCmd(m, cmd)
	if sel := m.selectedADRList(); len(sel) != 0 {
		t.Fatalf("expected non-approved ADRs pruned from selection on ListADRs load, got %+v", sel)
	}
}

func TestStartPTYCmdsSortAndDeduplicateADRIds(t *testing.T) {
	fc := newFakeCartClient()
	unsorted := []string{"2026-12-19-z", " 2026-12-17-a ", "", "2026-12-19-z", "2026-12-18-m"}
	want := []string{"2026-12-17-a", "2026-12-18-m", "2026-12-19-z"}

	_ = startAnalysisPTYCmd(fc, "agy", "/repo", "goal", "docs/cart/spec.md", unsorted)()
	_ = startPlanningPTYCmd(fc, "agy", "/repo", "goal", "plan.star", "docs/cart/spec.md", unsorted)()
	_ = startADRProposePTYCmd(fc, "agy", "/repo", "topic", "docs/adr/2026-12-18-topic.md", unsorted)()

	if len(fc.startPTYCalls) != 3 {
		t.Fatalf("expected 3 StartPTY calls, got %d", len(fc.startPTYCalls))
	}
	wantKinds := []cartv1.PTYKind{
		cartv1.PTYKind_PTY_KIND_ANALYSIS,
		cartv1.PTYKind_PTY_KIND_PLANNING,
		cartv1.PTYKind_PTY_KIND_ADR_PROPOSE,
	}
	for i, req := range fc.startPTYCalls {
		if req.GetKind() != wantKinds[i] {
			t.Fatalf("call %d: expected kind %v, got %v", i, wantKinds[i], req.GetKind())
		}
		got := req.GetAdrIds()
		if len(got) != len(want) {
			t.Fatalf("call %d: expected AdrIds %v, got %v", i, want, got)
		}
		for j := range want {
			if got[j] != want[j] {
				t.Fatalf("call %d: expected AdrIds[%d]=%q, got %q (full=%v)", i, j, want[j], got[j], got)
			}
		}
	}
}

func TestUnwrapRPCError(t *testing.T) {
	if got := unwrapRPCError(nil); got != "" {
		t.Fatalf("unwrapRPCError(nil) = %q, want empty", got)
	}
	grpcErr := status.Error(codes.InvalidArgument, "starlark eval plan.star: plan.star:534:26: keyword argument may not follow *args")
	if got := unwrapRPCError(grpcErr); got != "starlark eval plan.star: plan.star:534:26: keyword argument may not follow *args" {
		t.Fatalf("unwrapRPCError(grpcErr) = %q", got)
	}
	if strings.Contains(unwrapRPCError(grpcErr), "rpc error: code = InvalidArgument desc = ") {
		t.Fatalf("expected gRPC prefix stripped, got %q", unwrapRPCError(grpcErr))
	}

	blankGRPC := status.Error(codes.InvalidArgument, "   ")
	if got := unwrapRPCError(blankGRPC); got != blankGRPC.Error() {
		t.Fatalf("unwrapRPCError(blankGRPC) = %q, want fallback %q", got, blankGRPC.Error())
	}

	okStatusErr := status.Error(codes.OK, "ignored")
	if got := unwrapRPCError(okStatusErr); got != "" {
		t.Fatalf("unwrapRPCError(codes.OK) = %q, want empty", got)
	}

	plainErr := errors.New("read plan.star: no such file or directory")
	if got := unwrapRPCError(plainErr); got != plainErr.Error() {
		t.Fatalf("unwrapRPCError(plainErr) = %q, want %q", got, plainErr.Error())
	}
}

func TestWrapTextNormalizationWhitespaceAndHardBreak(t *testing.T) {
	// Normalizes \r\n, \r, and \t (two spaces), preserves blank lines, and prefers whitespace breaks.
	got := wrapText("alpha beta gamma\r\n\r\n\tindented line\rdelta", 12)
	want := []string{"alpha beta", "gamma", "", "  indented", "line", "delta"}
	if len(got) != len(want) {
		t.Fatalf("wrapText lines = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("wrapText[%d] = %q, want %q (all=%#v)", i, got[i], want[i], got)
		}
		if w := lipgloss.Width(got[i]); w > 12 {
			t.Fatalf("wrapText[%d] visual width %d > 12: %q", i, w, got[i])
		}
	}

	// Hard-breaks unbroken tokens exceeding maxW without losing characters.
	longToken := strings.Repeat("abcdefghij", 12) // 120 chars
	wrapped := wrapText("prefix "+longToken, 30)
	if len(wrapped) < 5 {
		t.Fatalf("expected long token wrapped across >=5 lines, got %#v", wrapped)
	}
	for i, line := range wrapped {
		if w := lipgloss.Width(line); w > 30 {
			t.Fatalf("wrapped[%d] width %d > 30: %q", i, w, line)
		}
	}
	rejoined := strings.Join(wrapped, "")
	if !strings.Contains(rejoined, longToken) {
		t.Fatalf("expected all characters of long token preserved after hard-break, got %q", rejoined)
	}

	// Wide Unicode characters respect visual cell width.
	cjk := wrapText("日本語テスト文字", 6)
	for i, line := range cjk {
		if w := lipgloss.Width(line); w > 6 {
			t.Fatalf("cjk[%d] visual width %d > 6: %q", i, w, line)
		}
	}
}

func TestModelPlanReviewErrorUnwrapWrappingAndViewportBounds(t *testing.T) {
	repo := t.TempDir()
	planFile := filepath.Join(repo, "plan.star")
	if err := os.WriteFile(planFile, []byte("invalid starlark\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fc := newFakeCartClient()
	longPathToken := "/very/long/unbroken/path/segment/" + strings.Repeat("component_", 18) + "plan.star:534:26"
	var bt strings.Builder
	bt.WriteString("starlark eval plan.star: plan(root) failed: Traceback (most recent call last):\r\n")
	bt.WriteString("\t" + longPathToken + ": in plan\r\n")
	for i := 1; i <= 14; i++ {
		fmt.Fprintf(&bt, "  plan.star:%d:5: in helper_frame_%02d (keyword argument may not follow *args)\n", i*10, i)
	}
	bt.WriteString("Error in join: join requires at least 2 snapshot arguments")
	fc.evalErr = status.Error(codes.InvalidArgument, bt.String())

	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	// Trigger evaluation via ModalRunPlan -> ModalPlanReview error state.
	_, _ = m.Update(keyMsg("n"))
	_, cmd := m.Update(keyMsg("enter"))
	drainCmd(m, cmd)

	if m.modal != ModalPlanReview {
		t.Fatalf("expected ModalPlanReview, got %v", m.modal)
	}
	if strings.Contains(m.planReviewErr, "rpc error: code = InvalidArgument desc = ") {
		t.Fatalf("expected gRPC status prefix stripped from planReviewErr, got %q", m.planReviewErr)
	}
	if !strings.Contains(m.planReviewErr, "starlark eval plan.star:") || !strings.Contains(m.planReviewErr, "Traceback (most recent call last):") {
		t.Fatalf("expected unwrapped Starlark backtrace in planReviewErr, got %q", m.planReviewErr)
	}

	// Verify narrow & short viewports (80x16, 60x12, 40x12) with and without transient status error banner.
	for _, withStatusErr := range []bool{false, true} {
		if withStatusErr {
			m.setStatus("Remote mode (CART_REMOTE): sample transient error banner", true)
		} else {
			m.setStatus("", false)
		}
		for _, sz := range [][2]int{{80, 16}, {60, 12}, {40, 12}} {
			_, _ = m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
			v := m.View()
			lines := strings.Split(v, "\n")
			if len(lines) > sz[1] {
				t.Fatalf("ModalPlanReview error overflowed vertically at %dx%d (statusErr=%v): %d > %d:\n%s",
					sz[0], sz[1], withStatusErr, len(lines), sz[1], v)
			}
			for i, line := range lines {
				if w := lipgloss.Width(line); w > sz[0] {
					t.Fatalf("ModalPlanReview error line %d overflowed width at %dx%d (statusErr=%v): %d > %d: %q",
						i, sz[0], sz[1], withStatusErr, w, sz[0], line)
				}
			}
			if strings.Contains(v, "rpc error:") {
				t.Fatalf("raw gRPC prefix leaked into view at %dx%d:\n%s", sz[0], sz[1], v)
			}
			for _, want := range []string{
				"Plan Review:",
				"Evaluation failed:",
				"... (+",
				"more lines)",
				"r: Re-evaluate",
				"Esc: close",
				"╔",
				"╚",
			} {
				if !strings.Contains(v, want) {
					t.Fatalf("expected %q in ModalPlanReview error view at %dx%d (statusErr=%v):\n%s",
						want, sz[0], sz[1], withStatusErr, v)
				}
			}
			// Collapse modal borders and whitespace to verify wrapped footer hints are all intact.
			innerText := strings.Join(strings.Fields(strings.NewReplacer("╔", " ", "╗", " ", "╚", " ", "╝", " ", "═", " ", "║", " ").Replace(v)), " ")
			for _, want := range []string{
				"r: Re-evaluate",
				"p: Re-open Planner",
				"e: Edit in $EDITOR",
				"Esc: close",
			} {
				if !strings.Contains(innerText, want) {
					t.Fatalf("expected footer hint %q in ModalPlanReview error view at %dx%d (statusErr=%v):\n%s",
						want, sz[0], sz[1], withStatusErr, v)
				}
			}
			// Verify box border alignment: top and bottom borders exist and have identical width <= sz[0].
			var topW, botW int
			for _, line := range lines {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "╔") && strings.HasSuffix(trimmed, "╗") {
					topW = lipgloss.Width(trimmed)
				}
				if strings.HasPrefix(trimmed, "╚") && strings.HasSuffix(trimmed, "╝") {
					botW = lipgloss.Width(trimmed)
				}
			}
			if topW == 0 || botW == 0 || topW != botW || topW > sz[0] {
				t.Fatalf("modal borders misaligned at %dx%d (statusErr=%v): topW=%d botW=%d\n%s",
					sz[0], sz[1], withStatusErr, topW, botW, v)
			}
		}
	}

	// Also verify availErrLines == 1 fallback does not emit "... (+N more lines)" and renders safely.
	m.setStatus("status error", true)
	tiny := m.renderModal(uiLayout{w: 60, h: 9, modalW: 52})
	if !strings.Contains(tiny, "Evaluation failed:") || !strings.Contains(tiny, "starlark eval plan.star:") {
		t.Fatalf("expected first error line rendered when availErrLines==1:\n%s", tiny)
	}
	if strings.Contains(tiny, "more lines)") {
		t.Fatalf("did not expect overflow indicator when availErrLines==1:\n%s", tiny)
	}
}

func TestModelPlanReviewReevaluateRecoveryFromErrorState(t *testing.T) {
	repo := t.TempDir()
	customRel := "custom/my.star"
	customAbs := filepath.Join(repo, filepath.FromSlash(customRel))
	if err := os.MkdirAll(filepath.Dir(customAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(customAbs, []byte("broken\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fc := newFakeCartClient()
	fc.evalErr = status.Error(codes.InvalidArgument, "starlark eval my.star: my.star:1:1: syntax error")

	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 28})

	// Open review for custom/my.star in error state.
	drainCmd(m, evalPlanFileCmd(fc, repo, customRel))
	if m.modal != ModalPlanReview || m.planReviewErr == "" || m.planEval != nil || m.planReviewPath != customRel {
		t.Fatalf("expected ModalPlanReview error for %q, got modal=%v err=%q eval=%+v path=%q",
			customRel, m.modal, m.planReviewErr, m.planEval, m.planReviewPath)
	}
	if len(fc.preflightCalls) != 0 {
		t.Fatalf("expected 0 preflight calls on failed eval, got %d", len(fc.preflightCalls))
	}

	// Set a transient status error; pressing 'r' must clear it and re-evaluate custom/my.star.
	m.setStatus("previous transient error", true)
	if err := os.WriteFile(customAbs, []byte("def plan(root):\n    return root\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fc.evalErr = nil

	_, cmd := m.Update(keyMsg("r"))
	if m.statusMsg != "" || m.statusErr {
		t.Fatalf("expected 'r' in error state to clear transient status, got msg=%q err=%v", m.statusMsg, m.statusErr)
	}
	drainCmd(m, cmd)

	if m.modal != ModalPlanReview || m.planReviewErr != "" || m.planEval == nil {
		t.Fatalf("expected clean transition to valid ModalPlanReview after 'r', got modal=%v err=%q eval=%+v",
			m.modal, m.planReviewErr, m.planEval)
	}
	if len(fc.preflightCalls) != 1 || fc.preflightCalls[0].GetFilename() != "my.star" {
		t.Fatalf("expected PreflightPlan triggered for my.star after recovery, got %+v", fc.preflightCalls)
	}
	v := m.View()
	if !strings.Contains(v, "Graph Digest: digest-new") || !strings.Contains(v, "Enter: Approve & Run") {
		t.Fatalf("expected valid preview and Approve & Run footer after recovery:\n%s", v)
	}

	// Pressing 'r' when m.planEval == nil (even if planReviewErr == "") also triggers re-evaluation.
	m.planEval = nil
	m.planReviewErr = ""
	_, cmd = m.Update(keyMsg("r"))
	drainCmd(m, cmd)
	if m.planEval == nil || m.planReviewErr != "" {
		t.Fatalf("expected 'r' with planEval==nil to re-evaluate plan, got eval=%+v err=%q", m.planEval, m.planReviewErr)
	}
}

func TestModelPlanReviewReopenPlannerPreservesContextAndPrefillsRepairGoal(t *testing.T) {
	repo := t.TempDir()
	customRel := "custom/my.star"
	customAbs := filepath.Join(repo, filepath.FromSlash(customRel))
	if err := os.MkdirAll(filepath.Dir(customAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(customAbs, []byte("def plan(root):\n    return root\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fc := newFakeCartClient()
	fc.adrs = []*cartv1.ADRInfo{
		{Id: "2026-12-17-adr-a", Path: "docs/adr/2026-12-17-adr-a.md", Title: "ADR A", Status: cartv1.ADRStatus_ADR_STATUS_APPROVED, Date: "2026-12-17"},
		{Id: "2026-12-18-adr-b", Path: "docs/adr/2026-12-18-adr-b.md", Title: "ADR B", Status: cartv1.ADRStatus_ADR_STATUS_APPROVED, Date: "2026-12-18"},
	}
	longErr := "starlark eval my.star: plan(root) failed:\r\n\tmy.star:534:26: keyword argument may not follow *args\n" +
		strings.Repeat("detail_frame_context ", 25)
	fc.evalErr = status.Error(codes.InvalidArgument, longErr)

	fe := &fakeExecFactory{}
	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = fe
	drainCmd(m, m.Init())
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})

	// Seed prior planning context (spec path + selected ADRs) while cfg.PlanPath remains "plan.star".
	m.lastPlanSpecPath = "docs/cart/2026-12-18-feature-spec.md"
	m.lastPlanSelectedADRs = []string{"2026-12-17-adr-a", "2026-12-18-adr-b"}

	// Evaluate custom/my.star -> ModalPlanReview error state.
	drainCmd(m, evalPlanFileCmd(fc, repo, customRel))
	if m.modal != ModalPlanReview || m.planReviewErr == "" {
		t.Fatalf("expected ModalPlanReview error state, got modal=%v err=%q", m.modal, m.planReviewErr)
	}

	// Press 'p' -> opens ModalPlan preserving custom/my.star, spec path, ADRs, and pre-filled single-line repair goal.
	_, cmd := m.Update(keyMsg("p"))
	drainCmd(m, cmd)

	if m.modal != ModalPlan {
		t.Fatalf("expected ModalPlan after pressing 'p', got %v", m.modal)
	}
	if got := m.planPathInput.Value(); got != customRel {
		t.Fatalf("expected planPathInput preserved as %q, got %q", customRel, got)
	}
	if got := m.specPathInput.Value(); got != "docs/cart/2026-12-18-feature-spec.md" {
		t.Fatalf("expected specPathInput preserved, got %q", got)
	}
	if sel := m.selectedADRList(); len(sel) != 2 || sel[0] != "2026-12-17-adr-a" || sel[1] != "2026-12-18-adr-b" {
		t.Fatalf("expected selected ADRs preserved, got %+v", sel)
	}

	goal := m.textInput.Value()
	wantPrefix := "Fix evaluation error in " + customRel + ": "
	if !strings.HasPrefix(goal, wantPrefix) {
		t.Fatalf("expected repair goal prefixed with %q, got %q", wantPrefix, goal)
	}
	if strings.ContainsAny(goal, "\n\r\t") {
		t.Fatalf("expected single-line sanitized repair goal without newlines/tabs, got %q", goal)
	}
	if !strings.HasSuffix(goal, "...") {
		t.Fatalf("expected long repair goal capped with '...' suffix, got %q", goal)
	}
	errPart := strings.TrimPrefix(goal, wantPrefix)
	if len([]rune(errPart)) > maxRepairGoalErrRunes {
		t.Fatalf("expected compact error portion <= %d runes, got %d: %q", maxRepairGoalErrRunes, len([]rune(errPart)), errPart)
	}
	if !strings.Contains(errPart, "my.star:534:26: keyword argument may not follow *args") {
		t.Fatalf("expected repair goal to retain file:line and cause, got %q", errPart)
	}
	if pos := m.textInput.Position(); pos != len([]rune(goal)) {
		t.Fatalf("expected cursor at end of repair goal (%d), got %d", len([]rune(goal)), pos)
	}

	// Launching planner forwards the repair goal, custom plan path, spec path, and ADRs.
	fc.evalErr = nil
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if len(fc.startPTYCalls) != 1 {
		t.Fatalf("expected 1 StartPTY call, got %d", len(fc.startPTYCalls))
	}
	req := fc.startPTYCalls[0]
	if req.GetKind() != cartv1.PTYKind_PTY_KIND_PLANNING ||
		req.GetPrompt() != goal ||
		req.GetPlanPath() != customRel ||
		req.GetSpecPath() != "docs/cart/2026-12-18-feature-spec.md" ||
		len(req.GetAdrIds()) != 2 {
		t.Fatalf("unexpected repair PLANNING StartPTY request: %+v", req)
	}

	// Now in valid ModalPlanReview (m.planReviewErr == "") with a distinct custom review path:
	// pressing 'p' keeps m.textInput empty while still preserving m.planReviewPath.
	m.cfg.PlanPath = "plan.star"
	m.planReviewPath = "other/valid.star"
	_, cmd = m.Update(keyMsg("p"))
	drainCmd(m, cmd)
	if m.modal != ModalPlan {
		t.Fatalf("expected ModalPlan from valid review, got %v", m.modal)
	}
	if m.textInput.Value() != "" {
		t.Fatalf("expected empty textInput when reopening planner from valid review, got %q", m.textInput.Value())
	}
	if m.planPathInput.Value() != "other/valid.star" {
		t.Fatalf("expected planPathInput preserved as 'other/valid.star' on valid review, got %q", m.planPathInput.Value())
	}

	// Empty m.planReviewPath falls back to m.cfg.PlanPath in planPathInput and repair goal.
	m.modal = ModalPlanReview
	m.planReviewPath = ""
	m.planReviewErr = "starlark eval plan.star: unexpected EOF"
	_, cmd = m.Update(keyMsg("p"))
	drainCmd(m, cmd)
	if m.modal != ModalPlan || m.planPathInput.Value() != "plan.star" {
		t.Fatalf("expected empty planReviewPath fallback to cfg.PlanPath 'plan.star', modal=%v path=%q", m.modal, m.planPathInput.Value())
	}
	if !strings.HasPrefix(m.textInput.Value(), "Fix evaluation error in plan.star: ") {
		t.Fatalf("expected repair goal using fallback plan path, got %q", m.textInput.Value())
	}

	// Remote mode continues blocking 'p' and 'e' in ModalPlanReview error state.
	mRemote := NewModel(fc, Config{RepoDir: "/remote/repo", PlanPath: "plan.star", IsRemote: true})
	mRemote.exec = &fakeExecFactory{}
	drainCmd(mRemote, mRemote.Init())
	_, _ = mRemote.Update(tea.WindowSizeMsg{Width: 60, Height: 12})
	mRemote.modal = ModalPlanReview
	mRemote.planReviewPath = customRel
	mRemote.planReviewErr = "starlark eval my.star: syntax error"

	_, _ = mRemote.Update(keyMsg("p"))
	if mRemote.modal != ModalPlanReview || !mRemote.statusErr || !strings.Contains(strings.ToLower(mRemote.statusMsg), "remote") {
		t.Fatalf("expected remote guard for 'p' in ModalPlanReview error state, modal=%v err=%v msg=%q",
			mRemote.modal, mRemote.statusErr, mRemote.statusMsg)
	}
	vRemote := mRemote.View()
	if gotLines := len(strings.Split(vRemote, "\n")); gotLines > 12 {
		t.Fatalf("expected remote ModalPlanReview error with status banner within 12 rows, got %d:\n%s", gotLines, vRemote)
	}
	mRemote.setStatus("", false)
	_, _ = mRemote.Update(keyMsg("e"))
	if mRemote.modal != ModalPlanReview || !mRemote.statusErr || !strings.Contains(strings.ToLower(mRemote.statusMsg), "remote") {
		t.Fatalf("expected remote guard for 'e' in ModalPlanReview error state, modal=%v err=%v msg=%q",
			mRemote.modal, mRemote.statusErr, mRemote.statusMsg)
	}
}

func TestModelHeaderOCIBadgeAcrossViewports(t *testing.T) {
	cases := []struct {
		name      string
		sandbox   *cartv1.SandboxStatus
		wantBadge string
	}{
		{
			name:      "nil sandbox shows oci:off",
			sandbox:   nil,
			wantBadge: "oci:off",
		},
		{
			name:      "unavailable runtime shows oci:off",
			sandbox:   &cartv1.SandboxStatus{Runtime: "podman", Available: false, Detail: "not found"},
			wantBadge: "oci:off",
		},
		{
			name:      "rootless podman shows oci:podman(rootless)",
			sandbox:   &cartv1.SandboxStatus{Runtime: "podman", Available: true, Rootless: true, Version: "5.3.0"},
			wantBadge: "oci:podman(rootless)",
		},
		{
			name:      "rootful docker shows oci:docker",
			sandbox:   &cartv1.SandboxStatus{Runtime: "docker", Available: true, Rootless: false, Version: "27.0.0"},
			wantBadge: "oci:docker",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fc := newFakeCartClient()
			fc.sandbox = tc.sandbox
			m := NewModel(fc, Config{RepoDir: "/tmp/repo", PlanPath: "plan.star"})
			m.exec = &fakeExecFactory{}
			drainCmd(m, m.Init())

			for _, sz := range [][2]int{{80, 24}, {140, 40}} {
				_, _ = m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
				v := m.View()
				lines := strings.Split(v, "\n")
				if len(lines) > sz[1] {
					t.Fatalf("View() at %dx%d overflowed: %d > %d", sz[0], sz[1], len(lines), sz[1])
				}
				if !strings.Contains(lines[0], "cart tui") || !strings.Contains(lines[0], tc.wantBadge) {
					t.Fatalf("expected header line 0 at %dx%d to contain 'cart tui' and %q, got: %q", sz[0], sz[1], tc.wantBadge, lines[0])
				}
			}
		})
	}
}

func TestModelNodesPaneModeBadgesAndResolvedImageDigest(t *testing.T) {
	fc := newFakeCartClient()
	fc.runs = []*cartv1.RunSummary{{RunId: "run-iso", Status: cartv1.RunStatus_RUN_STATUS_PAUSED}}
	fc.runDetails["run-iso"] = &cartv1.GetRunResponse{
		Summary: fc.runs[0],
		Graph: &cartv1.GraphIR{
			Digest: "d-iso", RootId: "root", TargetId: "g-gate", Order: []string{"n-iso", "m-host", "j-join", "g-gate", "n-err"},
			Nodes: []*cartv1.NodeSpec{
				{Id: "n-iso", Kind: cartv1.NodeKind_NODE_KIND_NODE, BaseId: "root", Executor: "claude", Mode: cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED},
				{Id: "m-host", Kind: cartv1.NodeKind_NODE_KIND_MERGE, BaseId: "root", Executor: "agy", Mode: cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED},
				{Id: "j-join", Kind: cartv1.NodeKind_NODE_KIND_JOIN},
				{Id: "g-gate", Kind: cartv1.NodeKind_NODE_KIND_GATE, BaseId: "j-join", Prompt: "Check diff carefully"},
				{Id: "n-err", Kind: cartv1.NodeKind_NODE_KIND_NODE, BaseId: "g-gate", Executor: "claude", Mode: cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED},
			},
		},
		Nodes: []*cartv1.NodeState{
			{
				Id:                  "n-iso",
				Kind:                cartv1.NodeKind_NODE_KIND_NODE,
				Status:              cartv1.NodeStatus_NODE_STATUS_PASSED,
				Attempt:             1,
				Executor:            "claude",
				Mode:                cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED,
				Image:               "cart-sandbox:local",
				ResolvedImageDigest: "sha256:abcdef0123456789abcdef0123456789",
				ExportedBranch:      "cart/run-iso/n-iso",
			},
			{
				Id:       "m-host",
				Kind:     cartv1.NodeKind_NODE_KIND_MERGE,
				Status:   cartv1.NodeStatus_NODE_STATUS_RUNNING,
				Attempt:  1,
				Executor: "agy",
				Mode:     cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED,
			},
			{
				Id:     "j-join",
				Kind:   cartv1.NodeKind_NODE_KIND_JOIN,
				Status: cartv1.NodeStatus_NODE_STATUS_PASSED,
			},
			{
				Id:     "g-gate",
				Kind:   cartv1.NodeKind_NODE_KIND_GATE,
				Status: cartv1.NodeStatus_NODE_STATUS_AWAITING_HUMAN,
			},
			{
				Id:                  "n-err",
				Kind:                cartv1.NodeKind_NODE_KIND_NODE,
				Status:              cartv1.NodeStatus_NODE_STATUS_PAUSED_FAILED,
				Attempt:             1,
				Executor:            "claude",
				Mode:                cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED,
				ResolvedImageDigest: "sha256:99999999999999999999",
				LastError:           "oracle exited 1",
			},
		},
	}

	m := NewModel(fc, Config{RepoDir: "/tmp/repo", PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	// Focus Nodes pane.
	_, _ = m.Update(keyMsg("tab"))

	for _, sz := range [][2]int{{80, 24}, {140, 40}} {
		_, _ = m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
		m.nodeCursor = 0 // n-iso selected
		v := m.View()
		lines := strings.Split(v, "\n")
		if len(lines) > sz[1] {
			t.Fatalf("View() at %dx%d overflowed: %d > %d", sz[0], sz[1], len(lines), sz[1])
		}
		if !strings.Contains(v, "[ISO]") || !strings.Contains(v, "[HOST]") {
			t.Fatalf("expected [ISO] and [HOST] badges at %dx%d, got:\n%s", sz[0], sz[1], v)
		}
		if !strings.Contains(v, "sha256:abcdef012345") {
			t.Fatalf("expected resolved image digest in detail line for n-iso at %dx%d, got:\n%s", sz[0], sz[1], v)
		}

		// Wide viewport shows join & gate rows too: verify join/gate have no [ISO]/[HOST]/[UNSP].
		if sz[0] >= 140 {
			for _, ln := range lines {
				if (strings.Contains(ln, "j-join") || strings.Contains(ln, "g-gate")) && (strings.Contains(ln, "[ISO]") || strings.Contains(ln, "[HOST]") || strings.Contains(ln, "[UNSP]")) {
					t.Fatalf("join/gate row must not display mode badge: %q", ln)
				}
			}
		}

		// Gate prompt takes precedence over image digest.
		m.nodeCursor = 3 // g-gate
		vGate := m.View()
		if !strings.Contains(vGate, "gate prompt: Check diff carefully") {
			t.Fatalf("expected gate prompt detail at %dx%d, got:\n%s", sz[0], sz[1], vGate)
		}

		// Error takes precedence over resolved image digest.
		m.nodeCursor = 4 // n-err
		vErr := m.View()
		if !strings.Contains(vErr, "error: oracle exited 1") || strings.Contains(vErr, "sha256:999999999999") {
			t.Fatalf("expected error detail to take precedence over digest at %dx%d, got:\n%s", sz[0], sz[1], vErr)
		}
	}
}

func TestModelDoctorSandboxStatusAndDualModeLogin(t *testing.T) {
	fc := newFakeCartClient()
	fc.sandbox = &cartv1.SandboxStatus{
		Runtime:            "podman",
		Binary:             "/usr/bin/podman",
		Version:            "5.3.0",
		Available:          true,
		Rootless:           true,
		DefaultImage:       "cart-sandbox:local",
		DefaultImageReady:  true,
		DefaultImageDigest: "sha256:1234567890abcdef1234567890abcdef",
		Platform:           "linux/amd64",
	}
	fc.harnesses = []*cartv1.HarnessStatus{
		{
			Name:               "agy",
			Binary:             "agy",
			Installed:          true,
			Ready:              true,
			RiskAcked:          true,
			MaxConcurrency:     1,
			Detail:             "1.4.12",
			IsolatedInstalled:  true,
			IsolatedReady:      true,
			IsolatedDetail:     "ok in cart-sandbox:local",
			ProfileInitialized: true,
		},
		{
			Name:               "claude",
			Binary:             "claude",
			Installed:          true,
			Ready:              false,
			RiskAcked:          false,
			MaxConcurrency:     2,
			Detail:             "not logged in",
			IsolatedInstalled:  true,
			IsolatedReady:      false,
			IsolatedDetail:     "run cart login claude",
			ProfileInitialized: false,
		},
	}

	fe := &fakeExecFactory{}
	m := NewModel(fc, Config{RepoDir: "/tmp/repo", PlanPath: "plan.star"})
	m.exec = fe
	beforeInit := time.Now()
	drainCmd(m, m.Init())

	// Verify doctorCmd uses a ~30s RPC timeout (above the 15s default).
	fc.mu.Lock()
	dl := fc.doctorLastDeadline
	fc.mu.Unlock()
	if dl.Sub(beforeInit) < 25*time.Second {
		t.Fatalf("expected doctorCmd timeout >= 25s (30s target), got deadline delta %v", dl.Sub(beforeInit))
	}

	_, cmd := m.Update(keyMsg("d"))
	drainCmd(m, cmd)
	if m.modal != ModalDoctor {
		t.Fatalf("expected ModalDoctor, got %v", m.modal)
	}

	for _, sz := range [][2]int{{80, 24}, {140, 40}} {
		_, _ = m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
		v := m.View()
		lines := strings.Split(v, "\n")
		if len(lines) > sz[1] {
			t.Fatalf("ModalDoctor overflowed vertically at %dx%d: %d > %d:\n%s", sz[0], sz[1], len(lines), sz[1], v)
		}
		for _, want := range []string{
			"Sandbox: podman 5.3.0 (rootless)",
			"cart-sandbox:local",
			"sha256:1234567890ab",
			"host=ok",
			"iso=ok",
			"prof=yes",
			"host=off",
			"iso=off",
			"prof=no",
			"l: Login (isolated)",
			"L: Login (host)",
		} {
			if !strings.Contains(v, want) {
				t.Fatalf("expected ModalDoctor at %dx%d to contain %q, got:\n%s", sz[0], sz[1], want, v)
			}
		}
	}

	// Verify unavailable sandbox state renders cleanly too.
	fc.sandbox = &cartv1.SandboxStatus{Runtime: "none", Available: false, Detail: "podman/docker not found"}
	_, cmd = m.Update(keyMsg("r"))
	drainCmd(m, cmd)
	vUnavail := m.View()
	if !strings.Contains(vUnavail, "Sandbox: unavailable") || !strings.Contains(vUnavail, "podman/docker not found") {
		t.Fatalf("expected unavailable sandbox status in ModalDoctor, got:\n%s", vUnavail)
	}

	// Select `claude` (index 1), test `l` (isolated) and `L` (unisolated/host).
	_, _ = m.Update(keyMsg("down"))
	_, cmd = m.Update(keyMsg("l"))
	drainCmd(m, cmd)
	_, cmd = m.Update(keyMsg("L"))
	drainCmd(m, cmd)

	if len(fc.startPTYCalls) != 2 {
		t.Fatalf("expected 2 StartPTY login calls (l and L), got %d: %+v", len(fc.startPTYCalls), fc.startPTYCalls)
	}
	isoCall := fc.startPTYCalls[0]
	if isoCall.GetKind() != cartv1.PTYKind_PTY_KIND_VENDOR_LOGIN ||
		isoCall.GetHarness() != "claude" ||
		isoCall.GetMode() != cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED {
		t.Fatalf("expected `l` to invoke isolated login PTY for claude, got %+v", isoCall)
	}
	hostCall := fc.startPTYCalls[1]
	if hostCall.GetKind() != cartv1.PTYKind_PTY_KIND_VENDOR_LOGIN ||
		hostCall.GetHarness() != "claude" ||
		hostCall.GetMode() != cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED {
		t.Fatalf("expected `L` to invoke unisolated login PTY for claude, got %+v", hostCall)
	}
}

func TestModelPlanReviewSandboxErrorsBlockingAndWarnings(t *testing.T) {
	repo := t.TempDir()
	planPath := filepath.Join(repo, "plan.star")
	if err := os.WriteFile(planPath, []byte("def plan(root):\n    return root\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fc := newFakeCartClient()
	fc.evalResp = &cartv1.EvalPlanResponse{
		Graph:   &cartv1.GraphIR{Digest: "digest-sb", RootId: "root", TargetId: "build", Order: []string{"build"}},
		Preview: "Graph Digest: digest-sb\nTarget: build (1 nodes)\n  [node]  build (after: root) mode=isolated executor=claude\n",
	}

	sbErrors := []*cartv1.SandboxIssue{
		{
			Kind:   cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_RUNTIME_UNAVAILABLE,
			Detail: "no OCI runtime found (install podman or docker)",
		},
		{
			NodeId: "build",
			Kind:   cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_IMAGE_MISSING,
			Image:  "cart-sandbox:local",
			Detail: "image cart-sandbox:local not found locally",
		},
	}
	sbWarnings := []*cartv1.SandboxIssue{
		{
			Kind:   cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_ROOTLESS_DOCKER_UID_WARNING,
			Detail: "rootless docker remaps subordinate UIDs",
		},
	}

	fc.preflightResp = &cartv1.PreflightPlanResponse{
		GraphDigest:     "digest-sb",
		SandboxErrors:   sbErrors,
		SandboxWarnings: sbWarnings,
	}

	m := NewModel(fc, Config{RepoDir: repo, PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	_, _ = m.Update(keyMsg("n"))
	_, cmd := m.Update(keyMsg("enter"))
	drainCmd(m, cmd)

	if m.modal != ModalPlanReview {
		t.Fatalf("expected ModalPlanReview, got %v", m.modal)
	}

	// Verify blocking sandbox_errors disable Enter and render cleanly on narrow & wide viewports.
	for _, sz := range [][2]int{{80, 24}, {140, 40}} {
		_, _ = m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
		v := m.View()
		lines := strings.Split(v, "\n")
		if len(lines) > sz[1] {
			t.Fatalf("ModalPlanReview with sandbox_errors overflowed at %dx%d: %d > %d:\n%s", sz[0], sz[1], len(lines), sz[1], v)
		}
		if !strings.Contains(v, "no OCI runtime found") {
			t.Fatalf("expected sandbox error rendered at %dx%d, got:\n%s", sz[0], sz[1], v)
		}
		if strings.Contains(v, "Enter: Approve & Run") {
			t.Fatalf("expected Enter: Approve & Run omitted while sandbox_errors exist at %dx%d, got:\n%s", sz[0], sz[1], v)
		}
	}

	// Pressing Enter while blocked by sandbox_errors must NOT call ApproveAndStartRun.
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if len(fc.approveStartCalls) != 0 {
		t.Fatalf("expected 0 ApproveAndStartRun calls while sandbox_errors exist, got %d", len(fc.approveStartCalls))
	}
	if !m.statusErr || !strings.Contains(strings.ToLower(m.statusMsg), "sandbox") {
		t.Fatalf("expected sandbox blocking error status, got err=%v msg=%q", m.statusErr, m.statusMsg)
	}

	// Switch to non-blocking sandbox_warnings only -> re-check (`r`) -> Enter IS enabled and starts run.
	fc.preflightResp = &cartv1.PreflightPlanResponse{
		GraphDigest:     "digest-sb",
		SandboxWarnings: sbWarnings,
	}
	_, cmd = m.Update(keyMsg("r"))
	drainCmd(m, cmd)

	vWarn := m.View()
	if !strings.Contains(vWarn, "rootless docker remaps") || !strings.Contains(vWarn, "Enter: Approve & Run") {
		t.Fatalf("expected non-blocking sandbox warning with Enter enabled, got:\n%s", vWarn)
	}
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if len(fc.approveStartCalls) != 1 || fc.approveStartCalls[0].GetExpectedDigest() != "digest-sb" {
		t.Fatalf("expected ApproveAndStartRun called after sandbox_errors resolved, got %+v", fc.approveStartCalls)
	}
}

func TestModelQuickRunToggleFieldsSynthesisAndReviewFlow(t *testing.T) {
	fc := newFakeCartClient()
	fc.adrs = []*cartv1.ADRInfo{
		{
			Id:     "2026-12-19-agent-isolated-run",
			Path:   "docs/adr/2026-12-19-agent-isolated-run.md",
			Title:  "Two-Mode Agent Execution",
			Status: cartv1.ADRStatus_ADR_STATUS_APPROVED,
			Date:   "2026-12-19",
		},
		{
			Id:     "2026-12-18-git-snapshot-backend",
			Path:   "docs/adr/2026-12-18-git-snapshot-backend.md",
			Title:  "Git Snapshot Backend",
			Status: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED,
			Date:   "2026-12-18",
		},
	}

	m := NewModel(fc, Config{RepoDir: "/tmp/repo", PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	// Press `n` -> ModalRunPlan; verify tab header and toggle to ModalQuickRun and back.
	_, _ = m.Update(keyMsg("n"))
	if m.modal != ModalRunPlan {
		t.Fatalf("expected ModalRunPlan on 'n', got %v", m.modal)
	}
	if v := m.View(); !strings.Contains(v, "Run plan.star") || !strings.Contains(v, "Single-Task Run") {
		t.Fatalf("expected mode tabs in ModalRunPlan, got:\n%s", v)
	}

	_, cmd := m.Update(keyMsg("tab"))
	drainCmd(m, cmd)
	if m.modal != ModalQuickRun {
		t.Fatalf("expected Tab in ModalRunPlan to open ModalQuickRun, got %v", m.modal)
	}
	// Ctrl+T toggles back to ModalRunPlan and back to ModalQuickRun.
	_, _ = m.Update(keyMsg("ctrl+t"))
	if m.modal != ModalRunPlan {
		t.Fatalf("expected Ctrl+T in ModalQuickRun to return to ModalRunPlan, got %v", m.modal)
	}
	_, cmd = m.Update(keyMsg("ctrl+t"))
	drainCmd(m, cmd)
	if m.modal != ModalQuickRun {
		t.Fatalf("expected Ctrl+T in ModalRunPlan to open ModalQuickRun, got %v", m.modal)
	}

	// Empty submission fails client-side validation with inline error.
	_, _ = m.Update(keyMsg("enter"))
	if m.modal != ModalQuickRun || !m.statusErr || len(fc.synthesizeCalls) != 0 {
		t.Fatalf("expected validation error on empty quick run submit, modal=%v err=%v calls=%d", m.modal, m.statusErr, len(fc.synthesizeCalls))
	}

	// Field 0: Goal
	typeString(m, "Fix parser edge case")
	// Field 1: Inputs (comma-separated)
	_, _ = m.Update(keyMsg("tab"))
	typeString(m, "a.go, b.go")
	// Field 2: AllowWrite (comma-separated)
	_, _ = m.Update(keyMsg("tab"))
	typeString(m, "a.go")
	// Field 3: Executor (agy -> claude)
	_, _ = m.Update(keyMsg("tab"))
	_, _ = m.Update(keyMsg("right"))
	// Field 4: Oracle
	_, _ = m.Update(keyMsg("tab"))
	typeString(m, "cd cartd && go test ./...")
	// Field 5: Mode — verify toggling to unisolated disables oracle_network and image.
	_, _ = m.Update(keyMsg("tab"))
	if m.quickMode != cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED {
		t.Fatalf("expected default quickMode=ISOLATED, got %v", m.quickMode)
	}
	// First enable oracle_network in isolated mode, then switch to unisolated and verify it clears & stays disabled.
	_, _ = m.Update(keyMsg("tab")) // field 6 (oracle_network)
	_, _ = m.Update(keyMsg("space"))
	if !m.quickOracleNetwork {
		t.Fatalf("expected Space to enable oracle_network in isolated mode")
	}
	_, _ = m.Update(keyMsg("shift+tab")) // back to field 5 (mode)
	_, _ = m.Update(keyMsg("right"))     // switch to unisolated
	if m.quickMode != cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED || m.quickOracleNetwork {
		t.Fatalf("expected unisolated mode to clear oracle_network, mode=%v net=%v", m.quickMode, m.quickOracleNetwork)
	}
	_, _ = m.Update(keyMsg("tab")) // field 6 (oracle_network) while unisolated
	_, _ = m.Update(keyMsg("space"))
	if m.quickOracleNetwork {
		t.Fatalf("expected oracle_network disabled when mode == unisolated")
	}
	if vUniso := m.View(); !strings.Contains(vUniso, "disabled in unisolated mode") {
		t.Fatalf("expected disabled hint in unisolated mode, got:\n%s", vUniso)
	}
	// Toggle back to isolated mode.
	_, _ = m.Update(keyMsg("shift+tab")) // field 5 (mode)
	_, _ = m.Update(keyMsg("left"))      // back to isolated
	_, _ = m.Update(keyMsg("tab"))       // field 6 (oracle_network)
	_, _ = m.Update(keyMsg("space"))     // enable oracle_network
	// Field 7: Image
	_, _ = m.Update(keyMsg("tab"))
	typeString(m, "my-go:1.27")
	// Field 8: Approved ADRs picker
	_, _ = m.Update(keyMsg("tab"))
	_, _ = m.Update(keyMsg("space")) // select 2026-12-19-agent-isolated-run

	// Render ModalQuickRun across narrow (80x24) and wide (140x40) viewports and check bounds.
	for _, sz := range [][2]int{{80, 24}, {140, 40}} {
		_, _ = m.Update(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
		v := m.View()
		lines := strings.Split(v, "\n")
		if len(lines) > sz[1] {
			t.Fatalf("ModalQuickRun overflowed vertically at %dx%d: %d > %d:\n%s", sz[0], sz[1], len(lines), sz[1], v)
		}
		for i, ln := range lines {
			if w := lipgloss.Width(ln); w > sz[0] {
				t.Fatalf("ModalQuickRun line %d overflowed width at %dx%d: %d > %d: %q", i, sz[0], sz[1], w, sz[0], ln)
			}
		}
		if !strings.Contains(v, "Single-Task Run") || !strings.Contains(v, "2026-12-19-agent-isolated-run") {
			t.Fatalf("expected ModalQuickRun content at %dx%d, got:\n%s", sz[0], sz[1], v)
		}
	}

	// Submit -> calls SynthesizePlan -> opens ModalPlanReview -> triggers PreflightPlan.
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)

	if len(fc.synthesizeCalls) != 1 {
		t.Fatalf("expected 1 SynthesizePlan call, got %d", len(fc.synthesizeCalls))
	}
	task := fc.synthesizeCalls[0].GetTask()
	if task.GetGoal() != "Fix parser edge case" ||
		strings.Join(task.GetInputs(), ",") != "a.go,b.go" ||
		strings.Join(task.GetAllowWrite(), ",") != "a.go" ||
		task.GetExecutor() != "claude" ||
		strings.Join(task.GetOracles(), ",") != "cd cartd && go test ./..." ||
		task.GetMode() != cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED ||
		!task.GetOracleNetwork() ||
		task.GetImage() != "my-go:1.27" ||
		strings.Join(task.GetAdrs(), ",") != "2026-12-19-agent-isolated-run" {
		t.Fatalf("unexpected SynthesizePlan task spec: %+v", task)
	}
	if m.modal != ModalPlanReview || !m.planReviewSynthesized || m.planReviewPath != "synthesized-task.star" {
		t.Fatalf("expected ModalPlanReview for synthesized plan, got modal=%v synth=%v path=%q", m.modal, m.planReviewSynthesized, m.planReviewPath)
	}
	if len(fc.preflightCalls) != 1 || fc.preflightCalls[0].GetFilename() != "synthesized-task.star" {
		t.Fatalf("expected PreflightPlan called for synthesized-task.star, got %+v", fc.preflightCalls)
	}

	// Pressing `e` from synthesized ModalPlanReview returns to ModalQuickRun preserving fields.
	_, _ = m.Update(keyMsg("e"))
	if m.modal != ModalQuickRun || m.quickGoalInput.Value() != "Fix parser edge case" {
		t.Fatalf("expected 'e' on synthesized review to reopen ModalQuickRun with preserved goal, modal=%v goal=%q", m.modal, m.quickGoalInput.Value())
	}

	// Re-submit and Approve & Run (`enter` -> `enter`).
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalPlanReview {
		t.Fatalf("expected ModalPlanReview on second synthesize, got %v", m.modal)
	}
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalNone {
		t.Fatalf("expected modal closed after ApproveAndStartRun, got %v", m.modal)
	}
	if len(fc.approveStartCalls) != 1 ||
		fc.approveStartCalls[0].GetFilename() != "synthesized-task.star" ||
		fc.approveStartCalls[0].GetExpectedDigest() != "digest-synth" {
		t.Fatalf("unexpected ApproveAndStartRun call for synthesized plan: %+v", fc.approveStartCalls)
	}

	// Verify SynthesizePlan RPC error stays in ModalQuickRun and shows error message.
	fc.synthesizeErr = status.Error(codes.InvalidArgument, "invalid image ref")
	_, _ = m.Update(keyMsg("n"))
	_, cmd = m.Update(keyMsg("tab"))
	drainCmd(m, cmd)
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	if m.modal != ModalQuickRun || !m.statusErr || !strings.Contains(m.statusMsg, "invalid image ref") {
		t.Fatalf("expected SynthesizePlan error to keep ModalQuickRun open with error, modal=%v err=%v msg=%q", m.modal, m.statusErr, m.statusMsg)
	}

	// Verify unisolated submission strips image and oracle_network.
	fc.synthesizeErr = nil
	m.quickMode = cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED
	m.quickOracleNetwork = true // even if somehow set, submit must force false
	m.quickImageInput.SetValue("should-be-omitted:1")
	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)
	lastTask := fc.synthesizeCalls[len(fc.synthesizeCalls)-1].GetTask()
	if lastTask.GetMode() != cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED || lastTask.GetOracleNetwork() || lastTask.GetImage() != "" {
		t.Fatalf("expected unisolated submit to clear oracle_network and image, got %+v", lastTask)
	}
}

func TestModelNodesPaneHistoricalUnspecifiedModeRendersUNSP(t *testing.T) {
	fc := newFakeCartClient()
	fc.runs = []*cartv1.RunSummary{{RunId: "run-hist", Status: cartv1.RunStatus_RUN_STATUS_PAUSED}}
	graph := &cartv1.GraphIR{
		Digest: "d-hist", RootId: "root", TargetId: "g-gate", Order: []string{"n-unsp", "m-unsp", "j-join", "g-gate"},
		Nodes: []*cartv1.NodeSpec{
			{Id: "n-unsp", Kind: cartv1.NodeKind_NODE_KIND_NODE, BaseId: "root", Executor: "claude", Mode: cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED},
			{Id: "m-unsp", Kind: cartv1.NodeKind_NODE_KIND_MERGE, BaseId: "root", Executor: "agy", Mode: cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED},
			{Id: "j-join", Kind: cartv1.NodeKind_NODE_KIND_JOIN, Mode: cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED},
			{Id: "g-gate", Kind: cartv1.NodeKind_NODE_KIND_GATE, BaseId: "j-join", Prompt: "Review historical run"},
		},
	}
	nodes := []*cartv1.NodeState{
		{
			Id:       "n-unsp",
			Kind:     cartv1.NodeKind_NODE_KIND_NODE,
			Status:   cartv1.NodeStatus_NODE_STATUS_PAUSED_BLOCKED,
			Attempt:  1,
			Executor: "claude",
			Mode:     cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED,
		},
		{
			Id:       "m-unsp",
			Kind:     cartv1.NodeKind_NODE_KIND_MERGE,
			Status:   cartv1.NodeStatus_NODE_STATUS_PASSED,
			Attempt:  1,
			Executor: "agy",
			Mode:     cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED,
		},
		{
			Id:     "j-join",
			Kind:   cartv1.NodeKind_NODE_KIND_JOIN,
			Status: cartv1.NodeStatus_NODE_STATUS_PASSED,
		},
		{
			Id:     "g-gate",
			Kind:   cartv1.NodeKind_NODE_KIND_GATE,
			Status: cartv1.NodeStatus_NODE_STATUS_AWAITING_HUMAN,
		},
	}
	fc.runDetails["run-hist"] = &cartv1.GetRunResponse{
		Summary: fc.runs[0],
		Graph:   graph,
		Nodes:   nodes,
	}

	// Verify effectiveNodeMode never falls back to EXECUTION_MODE_ISOLATED.
	for _, n := range nodes {
		if got := effectiveNodeMode(n, graph); got != cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED {
			t.Fatalf("effectiveNodeMode(%s) = %v, want EXECUTION_MODE_UNSPECIFIED", n.GetId(), got)
		}
	}
	if got := effectiveNodeMode(nil, graph); got != cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED {
		t.Fatalf("effectiveNodeMode(nil) = %v, want EXECUTION_MODE_UNSPECIFIED", got)
	}

	m := NewModel(fc, Config{RepoDir: "/tmp/repo", PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())
	_, _ = m.Update(keyMsg("tab")) // focus Nodes pane
	_, _ = m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})

	// Check each row as both selected and unselected.
	for cursor := 0; cursor < len(nodes); cursor++ {
		m.nodeCursor = cursor
		v := m.View()
		if strings.Contains(v, "[ISO]") {
			t.Fatalf("cursor=%d: historical unspecified nodes must NEVER render [ISO], got:\n%s", cursor, v)
		}
		if strings.Contains(v, "[HOST]") {
			t.Fatalf("cursor=%d: historical unspecified nodes must not render [HOST], got:\n%s", cursor, v)
		}

		var sawNode, sawMerge, sawJoin, sawGate bool
		for _, ln := range strings.Split(v, "\n") {
			switch {
			case strings.Contains(ln, "n-unsp"):
				sawNode = true
				if !strings.Contains(ln, "[UNSP]") {
					t.Fatalf("cursor=%d: expected [UNSP] on NODE row %q", cursor, ln)
				}
			case strings.Contains(ln, "m-unsp"):
				sawMerge = true
				if !strings.Contains(ln, "[UNSP]") {
					t.Fatalf("cursor=%d: expected [UNSP] on MERGE row %q", cursor, ln)
				}
			case strings.Contains(ln, "j-join"):
				sawJoin = true
				if strings.Contains(ln, "[UNSP]") || strings.Contains(ln, "[ISO]") || strings.Contains(ln, "[HOST]") {
					t.Fatalf("cursor=%d: JOIN row must not display mode badge: %q", cursor, ln)
				}
			case strings.Contains(ln, "g-gate"):
				sawGate = true
				if strings.Contains(ln, "[UNSP]") || strings.Contains(ln, "[ISO]") || strings.Contains(ln, "[HOST]") {
					t.Fatalf("cursor=%d: GATE row must not display mode badge: %q", cursor, ln)
				}
			}
		}
		if !sawNode || !sawMerge || !sawJoin || !sawGate {
			t.Fatalf("cursor=%d: missing expected node rows (node=%v merge=%v join=%v gate=%v) in:\n%s", cursor, sawNode, sawMerge, sawJoin, sawGate, v)
		}
	}
}

func TestModelPlanEvaluatedRejectsUnspecifiedExecutionMode(t *testing.T) {
	cases := []struct {
		name   string
		nodeID string
		kind   cartv1.NodeKind
	}{
		{name: "node_unspecified", nodeID: "build-step", kind: cartv1.NodeKind_NODE_KIND_NODE},
		{name: "merge_unspecified", nodeID: "merge-step", kind: cartv1.NodeKind_NODE_KIND_MERGE},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fc := newFakeCartClient()
			m := NewModel(fc, Config{RepoDir: t.TempDir(), PlanPath: "plan.star"})
			m.exec = &fakeExecFactory{}
			drainCmd(m, m.Init())

			// Seed stale evaluation/preflight state to verify planEvaluatedMsg clears it.
			m.planEval = &cartv1.EvalPlanResponse{Preview: "stale"}
			m.planPreflightSeq = 7
			m.planPreflightLoading = true
			m.planPreflight = &cartv1.PreflightPlanResponse{GraphDigest: "stale-digest"}
			m.planPreflightErr = "stale-err"

			_, cmd := m.Update(planEvaluatedMsg{
				planPath: "plan.star",
				source:   []byte("def plan(root):\n    return root\n"),
				resp: &cartv1.EvalPlanResponse{
					Graph: &cartv1.GraphIR{
						Digest:   "digest-stale-daemon",
						RootId:   "root",
						TargetId: tc.nodeID,
						Order:    []string{tc.nodeID},
						Nodes: []*cartv1.NodeSpec{
							{
								Id:   tc.nodeID,
								Kind: tc.kind,
								Mode: cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED,
							},
						},
					},
					Preview: "stale preview",
				},
			})
			if cmd != nil {
				t.Fatalf("expected nil cmd when execution mode validation fails, got non-nil cmd")
			}

			if m.modal != ModalPlanReview {
				t.Fatalf("expected ModalPlanReview, got %v", m.modal)
			}
			if m.planEval != nil {
				t.Fatalf("expected m.planEval == nil, got %+v", m.planEval)
			}
			if m.planReviewErr == "" || !strings.Contains(m.planReviewErr, tc.nodeID) || !strings.Contains(m.planReviewErr, "restart cartd") {
				t.Fatalf("expected planReviewErr mentioning %q and restarting cartd, got %q", tc.nodeID, m.planReviewErr)
			}
			if m.planPreflightSeq != 8 {
				t.Fatalf("expected planPreflightSeq incremented to 8, got %d", m.planPreflightSeq)
			}
			if m.planPreflightLoading || m.planPreflight != nil || m.planPreflightErr != "" {
				t.Fatalf("expected preflight state cleared, got loading=%v pf=%+v err=%q", m.planPreflightLoading, m.planPreflight, m.planPreflightErr)
			}
			if len(fc.preflightCalls) != 0 {
				t.Fatalf("expected 0 PreflightPlan calls, got %d", len(fc.preflightCalls))
			}

			// View must display the evaluation error and omit Approve & Run.
			_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
			v := m.View()
			if !strings.Contains(v, "Evaluation failed:") || !strings.Contains(v, tc.nodeID) {
				t.Fatalf("expected ModalPlanReview error view mentioning %q, got:\n%s", tc.nodeID, v)
			}
			if strings.Contains(v, "Enter: Approve & Run") {
				t.Fatalf("expected Enter: Approve & Run omitted in error view, got:\n%s", v)
			}

			// Pressing Enter must stay blocked and never call ApproveAndStartRun.
			_, enterCmd := m.Update(keyMsg("enter"))
			drainCmd(m, enterCmd)
			if len(fc.approveStartCalls) != 0 {
				t.Fatalf("expected 0 ApproveAndStartRun calls on Enter, got %d", len(fc.approveStartCalls))
			}
			if m.modal != ModalPlanReview {
				t.Fatalf("expected to remain in ModalPlanReview after blocked Enter, got %v", m.modal)
			}
		})
	}
}

func TestModelPlanSynthesizedRejectsUnspecifiedExecutionMode(t *testing.T) {
	fc := newFakeCartClient()
	fc.synthesizeResp = &cartv1.SynthesizePlanResponse{
		Filename: "synthesized-task.star",
		Source:   []byte("def plan(root):\n    return root\n"),
		Graph: &cartv1.GraphIR{
			Digest:   "digest-synth-stale",
			RootId:   "root",
			TargetId: "task",
			Order:    []string{"task"},
			Nodes: []*cartv1.NodeSpec{
				{
					Id:   "task",
					Kind: cartv1.NodeKind_NODE_KIND_NODE,
					Mode: cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED,
				},
			},
		},
		Preview: "stale preview",
	}

	m := NewModel(fc, Config{RepoDir: t.TempDir(), PlanPath: "plan.star"})
	m.exec = &fakeExecFactory{}
	drainCmd(m, m.Init())

	// Open Quick Run modal, fill required fields, and submit.
	_, _ = m.Update(keyMsg("n"))
	_, cmd := m.Update(keyMsg("tab"))
	drainCmd(m, cmd)
	if m.modal != ModalQuickRun {
		t.Fatalf("expected ModalQuickRun, got %v", m.modal)
	}
	m.quickGoalInput.SetValue("Fix bug")
	m.quickOracleInput.SetValue("go test ./...")

	_, cmd = m.Update(keyMsg("enter"))
	drainCmd(m, cmd)

	if len(fc.synthesizeCalls) != 1 {
		t.Fatalf("expected 1 SynthesizePlan call, got %d", len(fc.synthesizeCalls))
	}
	if m.modal != ModalQuickRun {
		t.Fatalf("expected to stay out of ModalPlanReview (in ModalQuickRun), got %v", m.modal)
	}
	if !m.statusErr || !strings.HasPrefix(m.statusMsg, "SynthesizePlan failed: ") || !strings.Contains(m.statusMsg, "task") || !strings.Contains(m.statusMsg, "restart cartd") {
		t.Fatalf("expected SynthesizePlan validation error status, got err=%v msg=%q", m.statusErr, m.statusMsg)
	}
	if m.planEval != nil {
		t.Fatalf("expected m.planEval == nil, got %+v", m.planEval)
	}
	if len(fc.preflightCalls) != 0 {
		t.Fatalf("expected 0 PreflightPlan calls, got %d", len(fc.preflightCalls))
	}
	if len(fc.approveStartCalls) != 0 {
		t.Fatalf("expected 0 ApproveAndStartRun calls, got %d", len(fc.approveStartCalls))
	}
}
