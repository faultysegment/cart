package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
	"github.com/faultysegment/cart/cartd/internal/adr"
	"github.com/faultysegment/cart/cartd/internal/plan"
	"github.com/faultysegment/cart/cartd/internal/rpc"
	"github.com/faultysegment/cart/cartd/internal/snapshot"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Model implements tea.Model for the interactive cart dogfooding TUI.
type Model struct {
	ctx     context.Context
	client  cartv1.CartServiceClient
	cfg     Config
	exec    ExecFactory
	applyFn applyBranchFunc
	nowFn   func() time.Time

	width  int
	height int

	focus        FocusPane
	inspectorTab InspectorTab
	viewport     viewport.Model

	runs         []*cartv1.RunSummary
	runCursor    int
	currentRun   *cartv1.GetRunResponse
	nodeCursor   int
	pendingRunID string

	harnesses []*cartv1.HarnessStatus
	sandbox   *cartv1.SandboxStatus

	events      []*cartv1.RunEvent
	eventSeqSet map[uint64]bool
	subRunID    string
	subGen      uint64
	subCancel   context.CancelFunc

	blobSHA     string
	blobContent string
	diffKey     string
	diffContent string

	statusMsg string
	statusErr bool

	// Modal state
	modal     ModalKind
	textInput textinput.Model

	// Analysis & Spec Review modal fields
	specPathInput       textinput.Model
	specPathAuto        bool
	analyzeFocusField   int // 0=topic, 1=spec_path, 2=harness, 3=adrs
	specReviewPath      string
	specReviewContent   string
	specReviewErr       string
	specGitStatus       SpecGitStatus
	specCommitting      bool
	lastSessionSpecPath string

	// Plan modal fields
	planPathInput        textinput.Model
	planFocusField       int // 0=goal, 1=spec_path, 2=plan_path, 3=harness, 4=adrs
	planHarnesses        []string
	planHarnessIdx       int
	lastPlanSpecPath     string
	planReviewPath        string
	planReviewSource      []byte
	planReviewSynthesized bool
	planEval              *cartv1.EvalPlanResponse
	planReviewErr         string
	planIncludeDirty      bool
	planRevalidate        bool
	planPreflightSeq      uint64
	planPreflightLoading  bool
	planPreflight         *cartv1.PreflightPlanResponse
	planPreflightErr      string

	// Single-Task Quick Run modal fields
	quickFocusField      int // 0=goal, 1=inputs, 2=allow_write, 3=executor, 4=oracle, 5=mode, 6=oracle_network, 7=image, 8=adrs
	quickGoalInput       textinput.Model
	quickInputsInput     textinput.Model
	quickAllowWriteInput textinput.Model
	quickOracleInput     textinput.Model
	quickImageInput      textinput.Model
	quickExecutors       []string
	quickExecutorIdx     int
	quickMode            cartv1.ExecutionMode
	quickOracleNetwork   bool

	// Intervention modal fields
	interventionRunID     string
	interventionNodeID    string
	interventionSessionID string
	interventionWorktree  string
	interventionErr       string

	// Apply modal fields
	applyFFOnly bool

	// Doctor modal cursor
	doctorCursor int

	// ADR manager, review, and propose modal fields
	adrs                 []*cartv1.ADRInfo
	adrValidationErrors  []*cartv1.ADRValidationError
	adrsLoading          bool
	adrsErr              string
	adrCursor            int
	adrCommit            bool
	adrReviewID          string
	adrReviewPath        string
	adrReviewInfo        *cartv1.ADRInfo
	adrReviewContent     string
	adrReviewErr         string
	adrReviewScroll      int
	adrPathInput         textinput.Model
	adrPathAuto          bool
	adrProposeFocusField int // 0=topic, 1=adr_path, 2=adrs, 3=harness

	// Related Approved ADRs picker state shared across Analyze, Plan, and Propose modals
	adrPickerCursor         int
	selectedADRs            map[string]bool
	lastAnalyzeSelectedADRs []string
	lastPlanSelectedADRs    []string
}

// NewModel constructs a Bubble Tea Model wired to client and cfg.
func NewModel(client cartv1.CartServiceClient, cfg Config) *Model {
	cfg.PlanPath = strings.TrimSpace(cfg.PlanPath)
	if cfg.PlanPath == "" {
		cfg.PlanPath = "plan.star"
	}
	cfg.SpecPath = strings.TrimSpace(cfg.SpecPath)
	ctx := context.Background()

	ti := textinput.New()
	ti.CharLimit = 512
	ti.Width = 56

	si := textinput.New()
	si.CharLimit = 256
	si.Width = 56
	si.Placeholder = "docs/cart/YYYY-MM-DD-topic-spec.md"
	si.SetValue(cfg.SpecPath)

	pi := textinput.New()
	pi.CharLimit = 256
	pi.Width = 56
	pi.Placeholder = "plan.star"
	pi.SetValue(cfg.PlanPath)

	ai := textinput.New()
	ai.CharLimit = 256
	ai.Width = 56
	ai.Placeholder = "docs/adr/YYYY-MM-DD-topic.md"

	qg := textinput.New()
	qg.Prompt = ""
	qg.CharLimit = 512
	qg.Width = 48
	qg.Placeholder = "Describe the single task goal..."

	qi := textinput.New()
	qi.Prompt = ""
	qi.CharLimit = 512
	qi.Width = 48
	qi.Placeholder = "comma-separated globs (optional)"

	qw := textinput.New()
	qw.Prompt = ""
	qw.CharLimit = 512
	qw.Width = 48
	qw.Placeholder = "comma-separated globs (empty = read-only)"

	qo := textinput.New()
	qo.Prompt = ""
	qo.CharLimit = 512
	qo.Width = 48
	qo.Placeholder = "e.g. cd cartd && go test ./..."

	qimg := textinput.New()
	qimg.Prompt = ""
	qimg.CharLimit = 256
	qimg.Width = 48
	qimg.Placeholder = "optional OCI image ref (isolated only)"

	vp := viewport.New(76, 10)

	return &Model{
		ctx:                  ctx,
		client:               client,
		cfg:                  cfg,
		exec:                 &defaultExecFactory{ctx: ctx, client: client},
		applyFn:              snapshot.ApplyBranch,
		nowFn:                time.Now,
		viewport:             vp,
		eventSeqSet:          make(map[uint64]bool),
		textInput:            ti,
		specPathInput:        si,
		planPathInput:        pi,
		adrPathInput:         ai,
		quickGoalInput:       qg,
		quickInputsInput:     qi,
		quickAllowWriteInput: qw,
		quickOracleInput:     qo,
		quickImageInput:      qimg,
		planHarnesses:        []string{"agy", "claude", "mock", "shell"},
		quickExecutors:       []string{"agy", "claude", "mock"},
		quickMode:            cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED,
		selectedADRs:         make(map[string]bool),
	}
}

// Run launches the full-screen Bubble Tea TUI until the user quits or ctx is canceled.
func Run(ctx context.Context, client cartv1.CartServiceClient, cfg Config) error {
	m := NewModel(client, cfg)
	m.ctx = ctx
	m.exec = &defaultExecFactory{ctx: ctx, client: client}
	defer m.stopSubscription()

	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithContext(ctx))
	_, err := p.Run()
	return err
}

func (m *Model) Init() tea.Cmd {
	return tea.Batch(
		listRunsCmd(m.client),
		doctorCmd(m.client),
	)
}

func (m *Model) stopSubscription() {
	if m.subCancel != nil {
		m.subCancel()
		m.subCancel = nil
	}
	m.subRunID = ""
	m.subGen++
}

func (m *Model) selectedRunID() string {
	if m.runCursor >= 0 && m.runCursor < len(m.runs) {
		return m.runs[m.runCursor].GetRunId()
	}
	return ""
}

func (m *Model) selectedNode() *cartv1.NodeState {
	if m.currentRun == nil {
		return nil
	}
	nodes := m.currentRun.GetNodes()
	if m.nodeCursor >= 0 && m.nodeCursor < len(nodes) {
		return nodes[m.nodeCursor]
	}
	return nil
}

func (m *Model) setStatus(msg string, isErr bool) {
	m.statusMsg = msg
	m.statusErr = isErr
}

func (m *Model) now() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

func (m *Model) fallbackSpecPath(primary string) string {
	if s := strings.TrimSpace(primary); s != "" {
		return s
	}
	if s := strings.TrimSpace(m.cfg.SpecPath); s != "" {
		return s
	}
	return plan.DefaultSpecFallback
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.resizeViewport()
		return m, nil

	case runsLoadedMsg:
		if msg.err != nil {
			m.setStatus("ListRuns failed: "+msg.err.Error(), true)
			return m, nil
		}
		targetID := m.selectedRunID()
		if m.pendingRunID != "" {
			targetID = m.pendingRunID
		}
		m.runs = msg.runs
		m.runCursor = 0
		if targetID != "" {
			for i, r := range m.runs {
				if r.GetRunId() == targetID {
					m.runCursor = i
					if targetID == m.pendingRunID {
						m.pendingRunID = ""
					}
					break
				}
			}
		}
		return m, m.onRunSelectionChanged()

	case runDetailMsg:
		if msg.err != nil {
			if msg.runID == m.selectedRunID() {
				m.setStatus("GetRun failed: "+msg.err.Error(), true)
			}
			return m, nil
		}
		if msg.runID != m.selectedRunID() {
			return m, nil
		}
		m.currentRun = msg.resp
		if n := len(m.currentRun.GetNodes()); n == 0 {
			m.nodeCursor = 0
		} else if m.nodeCursor >= n {
			m.nodeCursor = n - 1
		}
		return m, m.refreshInspectorContent()

	case doctorLoadedMsg:
		if msg.err != nil {
			m.setStatus("Doctor failed: "+msg.err.Error(), true)
			return m, nil
		}
		m.harnesses = msg.harnesses
		m.sandbox = msg.sandbox
		m.refreshPlannerHarnessChoices()
		return m, nil

	case runEventMsg:
		// Review Focus #1: drop stale events from any previously selected or re-selected run subscription.
		if msg.runID != m.selectedRunID() || msg.subGen != m.subGen {
			return m, nil
		}
		if msg.event != nil && !m.eventSeqSet[msg.event.GetSeq()] {
			m.eventSeqSet[msg.event.GetSeq()] = true
			m.events = append(m.events, msg.event)
			if m.inspectorTab == TabEvents {
				m.syncEventsViewport()
			}
		}
		var cmds []tea.Cmd
		if msg.subCh != nil {
			cmds = append(cmds, waitForNextEventCmd(msg.subCh))
		}
		cmds = append(cmds, getRunCmd(m.client, msg.runID), listRunsCmd(m.client))
		return m, tea.Batch(cmds...)

	case runStreamEndedMsg:
		// Silently ignore expected stream closes or test stubs unless still focused and unexpected.
		return m, nil

	case blobLoadedMsg:
		node := m.selectedNode()
		if node == nil || node.GetLastLogBlob() != msg.sha {
			return m, nil
		}
		if msg.err != nil {
			m.blobSHA = msg.sha
			m.blobContent = fmt.Sprintf("Failed to load blob %s: %v", msg.sha, msg.err)
		} else {
			m.blobSHA = msg.sha
			m.blobContent = msg.data
		}
		if m.inspectorTab == TabLog {
			m.viewport.SetContent(m.blobContent)
			m.viewport.GotoTop()
		}
		return m, nil

	case diffLoadedMsg:
		if msg.key != m.expectedDiffKey() {
			return m, nil
		}
		m.diffKey = msg.key
		m.diffContent = msg.text
		if m.inspectorTab == TabDiffPlan {
			m.viewport.SetContent(m.diffContent)
			m.viewport.GotoTop()
		}
		return m, nil

	case analyzePTYStartedMsg:
		if msg.err != nil {
			m.setStatus("Start analysis PTY failed: "+msg.err.Error(), true)
			m.modal = ModalNone
			return m, nil
		}
		m.modal = ModalNone
		specPath := msg.specPath
		return m, m.exec.AttachPTY(msg.sessionID, func(code int, err error) tea.Msg {
			return analyzePTYExitedMsg{specPath: specPath, exitCode: code, err: err}
		})

	case analyzePTYExitedMsg:
		if msg.err != nil {
			m.setStatus("Analysis PTY error: "+msg.err.Error(), true)
		}
		m.specReviewPath = msg.specPath
		return m, loadSpecFileCmd(m.cfg.RepoDir, msg.specPath, m.cfg.IsRemote)

	case specEditorExitedMsg:
		if msg.err != nil {
			m.setStatus("Editor error: "+msg.err.Error(), true)
		}
		m.specReviewPath = msg.specPath
		return m, loadSpecFileCmd(m.cfg.RepoDir, msg.specPath, m.cfg.IsRemote)

	case specLoadedMsg:
		m.modal = ModalSpecReview
		m.specReviewPath = msg.specPath
		m.specCommitting = false
		if msg.err != nil {
			m.specReviewContent = ""
			m.specReviewErr = msg.err.Error()
			m.specGitStatus = SpecGitUnknown
		} else {
			m.specReviewContent = msg.content
			m.specReviewErr = ""
			m.specGitStatus = msg.gitStatus
			if strings.TrimSpace(msg.content) != "" && strings.TrimSpace(msg.specPath) != "" {
				m.lastSessionSpecPath = strings.TrimSpace(msg.specPath)
			}
		}
		return m, nil

	case specCommittedMsg:
		m.specCommitting = false
		if msg.err != nil {
			m.modal = ModalSpecReview
			m.specGitStatus = msg.gitStatus
			m.setStatus("Auto-commit spec failed: "+msg.err.Error(), true)
			return m, nil
		}
		m.specGitStatus = SpecGitCommitted
		cmd := m.openPlanModal(msg.specPath)
		rel := msg.relPath
		if rel == "" {
			rel = msg.specPath
		}
		m.setStatus("Committed spec "+rel, false)
		return m, cmd

	case planPTYStartedMsg:
		if msg.err != nil {
			m.setStatus("Start planning PTY failed: "+msg.err.Error(), true)
			m.modal = ModalNone
			return m, nil
		}
		m.modal = ModalNone
		planPath := msg.planPath
		return m, m.exec.AttachPTY(msg.sessionID, func(code int, err error) tea.Msg {
			return planPTYExitedMsg{planPath: planPath, exitCode: code, err: err}
		})

	case planPTYExitedMsg:
		if msg.err != nil {
			m.setStatus("Planning PTY error: "+msg.err.Error(), true)
		}
		m.diffKey = ""
		m.planReviewPath = msg.planPath
		return m, evalPlanFileCmd(m.client, m.cfg.RepoDir, msg.planPath)

	case editorExitedMsg:
		if msg.err != nil {
			m.setStatus("Editor error: "+msg.err.Error(), true)
		}
		m.diffKey = ""
		m.planReviewPath = msg.planPath
		return m, evalPlanFileCmd(m.client, m.cfg.RepoDir, msg.planPath)

	case planEvaluatedMsg:
		m.modal = ModalPlanReview
		m.planReviewPath = msg.planPath
		m.planReviewSource = msg.source
		m.planReviewSynthesized = false
		if msg.err != nil {
			m.planEval = nil
			m.planReviewErr = unwrapRPCError(msg.err)
			m.planPreflightSeq++
			m.planPreflightLoading = false
			m.planPreflight = nil
			m.planPreflightErr = ""
			return m, nil
		}
		if err := rpc.ValidateGraphExecutionModes(msg.resp.GetGraph()); err != nil {
			m.planEval = nil
			m.planReviewErr = err.Error()
			m.planPreflightSeq++
			m.planPreflightLoading = false
			m.planPreflight = nil
			m.planPreflightErr = ""
			return m, nil
		}
		m.planEval = msg.resp
		m.planReviewErr = ""
		return m, m.startPlanPreflight()

	case planSynthesizedMsg:
		if msg.err != nil {
			m.setStatus("SynthesizePlan failed: "+unwrapRPCError(msg.err), true)
			return m, nil
		}
		if err := rpc.ValidateGraphExecutionModes(msg.resp.GetGraph()); err != nil {
			m.setStatus("SynthesizePlan failed: "+err.Error(), true)
			return m, nil
		}
		m.modal = ModalPlanReview
		m.planReviewSynthesized = true
		m.planReviewPath = strings.TrimSpace(msg.resp.GetFilename())
		if m.planReviewPath == "" {
			m.planReviewPath = "synthesized-task.star"
		}
		m.planReviewSource = msg.resp.GetSource()
		m.planEval = &cartv1.EvalPlanResponse{
			Graph:   msg.resp.GetGraph(),
			Preview: msg.resp.GetPreview(),
		}
		m.planReviewErr = ""
		m.setStatus("", false)
		return m, m.startPlanPreflight()

	case planPreflightMsg:
		if m.modal != ModalPlanReview ||
			msg.seq != m.planPreflightSeq ||
			msg.includeDirty != m.planIncludeDirty ||
			msg.planPath != m.planReviewPath {
			return m, nil
		}
		m.planPreflightLoading = false
		if msg.err != nil {
			m.planPreflight = nil
			m.planPreflightErr = msg.err.Error()
			return m, nil
		}
		m.planPreflight = msg.resp
		m.planPreflightErr = ""
		return m, nil

	case runStartedMsg:
		if msg.err != nil {
			m.setStatus("Start run failed: "+msg.err.Error(), true)
			return m, nil
		}
		m.modal = ModalNone
		m.pendingRunID = msg.runID
		m.setStatus("Started run "+msg.runID, false)
		return m, listRunsCmd(m.client)

	case humanActionResultMsg:
		if msg.err != nil {
			if msg.action == cartv1.HumanActionKind_HUMAN_ACTION_KIND_COMPLETE_PTY_INTERVENTION {
				// Keep Complete Intervention modal open so the user sees the exact boundary/Oracle error and can press [i] to re-open shell!
				m.modal = ModalCompleteIntervention
				m.interventionErr = msg.err.Error()
				return m, nil
			}
			m.setStatus("Human action failed: "+msg.err.Error(), true)
			return m, nil
		}
		switch msg.action {
		case cartv1.HumanActionKind_HUMAN_ACTION_KIND_START_PTY_INTERVENTION:
			m.modal = ModalNone
			m.interventionRunID = msg.runID
			m.interventionNodeID = msg.nodeID
			m.interventionSessionID = msg.sessionID
			m.interventionWorktree = msg.detail
			m.interventionErr = ""
			return m, m.exec.AttachPTY(msg.sessionID, func(code int, err error) tea.Msg {
				return interventionPTYExitedMsg{
					runID:     msg.runID,
					nodeID:    msg.nodeID,
					sessionID: msg.sessionID,
					worktree:  msg.detail,
					exitCode:  code,
					err:       err,
				}
			})
		case cartv1.HumanActionKind_HUMAN_ACTION_KIND_COMPLETE_PTY_INTERVENTION:
			m.modal = ModalNone
			m.interventionSessionID = ""
			m.interventionWorktree = ""
			m.interventionErr = ""
			m.setStatus("Human snapshot verified and accepted", false)
		default:
			m.modal = ModalNone
			m.setStatus(msg.detail, false)
		}
		return m, tea.Batch(listRunsCmd(m.client), getRunCmd(m.client, m.selectedRunID()))

	case interventionPTYExitedMsg:
		m.modal = ModalCompleteIntervention
		m.interventionRunID = msg.runID
		m.interventionNodeID = msg.nodeID
		m.interventionSessionID = msg.sessionID
		m.interventionWorktree = msg.worktree
		if msg.err != nil {
			m.interventionErr = msg.err.Error()
		}
		return m, nil

	case applyResultMsg:
		if msg.err != nil {
			m.setStatus("Apply failed: "+msg.err.Error(), true)
			return m, nil
		}
		m.modal = ModalNone
		switch msg.res.Action {
		case "created":
			m.setStatus(fmt.Sprintf("Created branch %s (git checkout %s)", msg.res.TargetBranch, msg.res.TargetBranch), false)
		case "up-to-date":
			m.setStatus(fmt.Sprintf("Branch %s is already up to date", msg.res.TargetBranch), false)
		default:
			m.setStatus(fmt.Sprintf("Fast-forwarded %s to %s", msg.res.TargetBranch, msg.res.SourceBranch), false)
		}
		return m, nil

	case cleanResultMsg:
		m.modal = ModalNone
		if msg.err != nil {
			m.setStatus("Clean failed: "+msg.err.Error(), true)
			return m, nil
		}
		m.setStatus("Cleaned exported branches for "+msg.runID, false)
		return m, listRunsCmd(m.client)

	case ackResultMsg:
		if msg.err != nil {
			m.setStatus("Ack failed: "+msg.err.Error(), true)
			return m, nil
		}
		m.setStatus("Acknowledged legal/ToS risk for "+msg.harness, false)
		return m, doctorCmd(m.client)

	case loginPTYStartedMsg:
		if msg.err != nil {
			m.setStatus("Start login PTY failed: "+msg.err.Error(), true)
			return m, nil
		}
		harness := msg.harness
		mode := msg.mode
		return m, m.exec.AttachPTY(msg.sessionID, func(_ int, err error) tea.Msg {
			return loginPTYExitedMsg{harness: harness, mode: mode, err: err}
		})

	case loginPTYExitedMsg:
		if msg.err != nil {
			m.setStatus("Login PTY error: "+msg.err.Error(), true)
		} else {
			modeLabel := ""
			switch msg.mode {
			case cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED:
				modeLabel = " (isolated)"
			case cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED:
				modeLabel = " (host)"
			}
			m.setStatus("Finished login session for "+msg.harness+modeLabel, false)
		}
		return m, doctorCmd(m.client)

	case adrsLoadedMsg:
		m.adrsLoading = false
		if msg.err != nil {
			m.adrsErr = msg.err.Error()
			m.setStatus("ListADRs failed: "+msg.err.Error(), true)
			return m, nil
		}
		m.adrsErr = ""
		prevID := ""
		if sel := m.selectedADR(); sel != nil {
			prevID = sel.GetId()
		}
		prevApproved := m.approvedADRs()
		prevPickerID := ""
		if m.adrPickerCursor >= 0 && m.adrPickerCursor < len(prevApproved) {
			prevPickerID = prevApproved[m.adrPickerCursor].GetId()
		}
		sorted := append([]*cartv1.ADRInfo(nil), msg.adrs...)
		sort.Slice(sorted, func(i, j int) bool {
			return sorted[i].GetId() < sorted[j].GetId()
		})
		m.adrs = sorted
		m.adrValidationErrors = msg.validationErrors
		if len(m.adrs) == 0 {
			m.adrCursor = 0
		} else {
			found := false
			if prevID != "" {
				for i, a := range m.adrs {
					if a.GetId() == prevID {
						m.adrCursor = i
						found = true
						break
					}
				}
			}
			if !found && m.adrCursor >= len(m.adrs) {
				m.adrCursor = len(m.adrs) - 1
			}
			if m.adrCursor < 0 {
				m.adrCursor = 0
			}
		}
		m.pruneSelectedADRs()
		m.syncADRPickerCursor(prevPickerID, len(prevApproved) == 0)
		return m, nil

	case adrLoadedMsg:
		m.modal = ModalADRReview
		m.adrReviewScroll = 0
		if msg.id != "" {
			m.adrReviewID = msg.id
		}
		if msg.err != nil {
			m.adrReviewInfo = nil
			m.adrReviewContent = ""
			m.adrReviewErr = msg.err.Error()
			if strings.TrimSpace(m.adrReviewPath) == "" && msg.id != "" {
				if norm, err := adr.NormalizeRef(msg.id); err == nil {
					m.adrReviewPath = adr.PathForID(norm)
				} else {
					m.adrReviewPath = msg.id
				}
			}
			return m, nil
		}
		m.adrReviewInfo = msg.info
		m.adrReviewContent = msg.content
		m.adrReviewErr = ""
		if msg.info != nil {
			m.adrReviewID = msg.info.GetId()
			if p := strings.TrimSpace(msg.info.GetPath()); p != "" {
				m.adrReviewPath = p
			}
			for i, a := range m.adrs {
				if a.GetId() == msg.info.GetId() {
					m.adrs[i] = msg.info
					break
				}
			}
		}
		return m, nil

	case adrTransitionedMsg:
		if msg.err != nil {
			m.setStatus("Transition ADR failed: "+msg.err.Error(), true)
			return m, nil
		}
		id := msg.id
		if msg.resp.GetInfo() != nil && msg.resp.GetInfo().GetId() != "" {
			id = msg.resp.GetInfo().GetId()
		}
		verb := "Updated"
		switch msg.targetStatus {
		case cartv1.ADRStatus_ADR_STATUS_APPROVED:
			verb = "Approved"
		case cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED:
			verb = "Marked implemented"
		}
		if msg.resp.GetCommitted() {
			sha := msg.resp.GetCommitSha()
			if len(sha) > 12 {
				sha = sha[:12]
			}
			if sha != "" {
				m.setStatus(fmt.Sprintf("%s ADR %s (committed %s)", verb, id, sha), false)
			} else {
				m.setStatus(fmt.Sprintf("%s ADR %s (committed)", verb, id), false)
			}
		} else {
			m.setStatus(fmt.Sprintf("%s ADR %s (updated in working tree)", verb, id), false)
		}
		if msg.resp.GetInfo() != nil {
			for i, a := range m.adrs {
				if a.GetId() == id {
					m.adrs[i] = msg.resp.GetInfo()
					break
				}
			}
			if m.modal == ModalADRReview && (m.adrReviewID == id || m.adrReviewInfo.GetId() == id) {
				m.adrReviewInfo = msg.resp.GetInfo()
			}
		}
		cmds := []tea.Cmd{listADRsCmd(m.client, m.cfg.RepoDir)}
		if m.modal == ModalADRReview && id != "" {
			cmds = append(cmds, getADRCmd(m.client, m.cfg.RepoDir, id))
		}
		return m, tea.Batch(cmds...)

	case adrProposePTYStartedMsg:
		if msg.err != nil {
			m.setStatus("Start New ADR PTY failed: "+msg.err.Error(), true)
			return m, nil
		}
		m.modal = ModalNone
		adrPath := msg.adrPath
		return m, m.exec.AttachPTY(msg.sessionID, func(code int, err error) tea.Msg {
			return adrProposePTYExitedMsg{adrPath: adrPath, exitCode: code, err: err}
		})

	case adrProposePTYExitedMsg:
		if msg.err != nil {
			m.setStatus("New ADR PTY error: "+msg.err.Error(), true)
		}
		ref := strings.TrimSpace(msg.adrPath)
		id := ref
		if norm, err := adr.NormalizeRef(ref); err == nil {
			id = norm
		}
		m.adrReviewID = id
		m.adrReviewPath = ref
		m.adrReviewScroll = 0
		return m, tea.Batch(
			listADRsCmd(m.client, m.cfg.RepoDir),
			getADRCmd(m.client, m.cfg.RepoDir, id),
		)

	case adrEditorExitedMsg:
		if msg.err != nil {
			m.setStatus("Editor error: "+msg.err.Error(), true)
		}
		m.adrReviewID = msg.id
		if msg.adrPath != "" {
			m.adrReviewPath = msg.adrPath
		}
		return m, tea.Batch(
			listADRsCmd(m.client, m.cfg.RepoDir),
			getADRCmd(m.client, m.cfg.RepoDir, msg.id),
		)

	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			m.stopSubscription()
			return m, tea.Quit
		}
		if m.modal != ModalNone {
			return m.handleModalKey(msg)
		}
		return m.handleMainKey(msg)
	}

	switch m.modal {
	case ModalAnalyze:
		return m, m.updateAnalyzeInput(msg)
	case ModalADRPropose:
		return m, m.updateADRProposeInput(msg)
	case ModalPlan:
		var cmd tea.Cmd
		switch m.planFocusField {
		case 0:
			m.textInput, cmd = m.textInput.Update(msg)
		case 1:
			m.specPathInput, cmd = m.specPathInput.Update(msg)
		case 2:
			m.planPathInput, cmd = m.planPathInput.Update(msg)
		}
		return m, cmd
	case ModalQuickRun:
		return m, m.updateQuickRunInput(msg)
	case ModalRunPlan, ModalRetryHint, ModalApply:
		var cmd tea.Cmd
		m.textInput, cmd = m.textInput.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m *Model) handleMainKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "q":
		m.stopSubscription()
		return m, tea.Quit

	case "tab":
		m.focus = (m.focus + 1) % 3
		return m, nil
	case "shift+tab":
		m.focus = (m.focus + 2) % 3
		return m, nil

	case "1":
		m.inspectorTab = TabEvents
		m.syncEventsViewport()
		return m, nil
	case "2":
		m.inspectorTab = TabLog
		return m, m.refreshInspectorContent()
	case "3":
		m.inspectorTab = TabDiffPlan
		return m, m.refreshInspectorContent()

	case "up", "k":
		switch m.focus {
		case PaneRuns:
			if m.runCursor > 0 {
				m.runCursor--
				return m, m.onRunSelectionChanged()
			}
		case PaneNodes:
			if m.nodeCursor > 0 {
				m.nodeCursor--
				return m, m.refreshInspectorContent()
			}
		case PaneInspector:
			m.viewport.LineUp(1)
		}
		return m, nil

	case "down", "j":
		switch m.focus {
		case PaneRuns:
			if m.runCursor+1 < len(m.runs) {
				m.runCursor++
				return m, m.onRunSelectionChanged()
			}
		case PaneNodes:
			if m.currentRun != nil && m.nodeCursor+1 < len(m.currentRun.GetNodes()) {
				m.nodeCursor++
				return m, m.refreshInspectorContent()
			}
		case PaneInspector:
			m.viewport.LineDown(1)
		}
		return m, nil

	case "pgup":
		m.viewport.HalfViewUp()
		return m, nil
	case "pgdown":
		m.viewport.HalfViewDown()
		return m, nil

	case "r":
		m.setStatus("Refreshing...", false)
		cmds := []tea.Cmd{listRunsCmd(m.client), doctorCmd(m.client)}
		if id := m.selectedRunID(); id != "" {
			cmds = append(cmds, getRunCmd(m.client, id))
		}
		return m, tea.Batch(cmds...)

	case "s":
		if m.cfg.IsRemote {
			m.setStatus("Remote mode (CART_REMOTE): LLM analysis into local spec file is disabled; use 'n' to submit a local plan.", true)
			return m, nil
		}
		return m, m.openAnalyzeModal(m.cfg.SpecPath)

	case "p":
		if m.cfg.IsRemote {
			m.setStatus("Remote mode (CART_REMOTE): LLM planning into local plan.star is disabled; use 'n' to submit a local plan.", true)
			return m, nil
		}
		return m, m.openPlanModal(m.lastSessionSpecPath)

	case "n":
		m.openRunPlanModal()
		return m, nil

	case "a":
		runID := m.selectedRunID()
		node := m.selectedNode()
		if runID == "" || node == nil {
			m.setStatus("No node selected", true)
			return m, nil
		}
		if node.GetKind() != cartv1.NodeKind_NODE_KIND_GATE || node.GetStatus() != cartv1.NodeStatus_NODE_STATUS_AWAITING_HUMAN {
			m.setStatus(fmt.Sprintf("Node %q is not an awaiting_human gate", node.GetId()), true)
			return m, nil
		}
		return m, humanActionCmd(m.client, &cartv1.HumanActionRequest{
			RunId:  runID,
			NodeId: node.GetId(),
			Action: cartv1.HumanActionKind_HUMAN_ACTION_KIND_APPROVE_GATE,
		})

	case "t":
		runID := m.selectedRunID()
		node := m.selectedNode()
		if runID == "" || node == nil {
			m.setStatus("No node selected", true)
			return m, nil
		}
		if node.GetStatus() != cartv1.NodeStatus_NODE_STATUS_PAUSED_FAILED && node.GetStatus() != cartv1.NodeStatus_NODE_STATUS_PAUSED_BLOCKED {
			m.setStatus(fmt.Sprintf("Node %q is not paused (status=%s)", node.GetId(), node.GetStatus().String()), true)
			return m, nil
		}
		m.modal = ModalRetryHint
		m.textInput.Placeholder = "Optional human hint for retry..."
		m.textInput.SetValue("")
		m.textInput.Focus()
		return m, nil

	case "i":
		runID := m.selectedRunID()
		node := m.selectedNode()
		if runID == "" || node == nil {
			m.setStatus("No node selected", true)
			return m, nil
		}
		st := node.GetStatus()
		if st != cartv1.NodeStatus_NODE_STATUS_PAUSED_FAILED && st != cartv1.NodeStatus_NODE_STATUS_PAUSED_BLOCKED && st != cartv1.NodeStatus_NODE_STATUS_AWAITING_HUMAN {
			m.setStatus(fmt.Sprintf("Node %q cannot be intervened in status %s", node.GetId(), st.String()), true)
			return m, nil
		}
		return m, humanActionCmd(m.client, &cartv1.HumanActionRequest{
			RunId:  runID,
			NodeId: node.GetId(),
			Action: cartv1.HumanActionKind_HUMAN_ACTION_KIND_START_PTY_INTERVENTION,
		})

	case "x":
		if m.selectedRunID() == "" {
			m.setStatus("No run selected", true)
			return m, nil
		}
		m.modal = ModalConfirmReject
		return m, nil

	case "m":
		if m.cfg.IsRemote {
			m.setStatus("Remote mode (CART_REMOTE): local git apply is disabled.", true)
			return m, nil
		}
		if m.currentRun == nil || m.currentRun.GetSummary().GetStatus() != cartv1.RunStatus_RUN_STATUS_COMPLETED || m.currentRun.GetSummary().GetFinalBranch() == "" {
			m.setStatus("Only completed runs with a final branch can be applied", true)
			return m, nil
		}
		m.setStatus("", false)
		m.modal = ModalApply
		m.applyFFOnly = false
		m.textInput.Placeholder = "target branch name (e.g. feat/my-change)"
		m.textInput.SetValue("")
		m.textInput.Focus()
		return m, nil

	case "c":
		if m.selectedRunID() == "" {
			m.setStatus("No run selected", true)
			return m, nil
		}
		m.setStatus("", false)
		m.modal = ModalConfirmClean
		return m, nil

	case "d":
		m.setStatus("", false)
		m.modal = ModalDoctor
		if m.doctorCursor >= len(m.harnesses) {
			m.doctorCursor = 0
		}
		return m, doctorCmd(m.client)

	case "A":
		m.setStatus("", false)
		m.modal = ModalADRs
		m.adrsLoading = true
		m.adrsErr = ""
		return m, listADRsCmd(m.client, m.cfg.RepoDir)
	}
	return m, nil
}

func (m *Model) handleModalKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	k := msg.String()

	switch m.modal {
	case ModalAnalyze:
		switch k {
		case "esc":
			m.modal = ModalNone
			return m, nil
		case "tab", "down":
			m.analyzeFocusField = (m.analyzeFocusField + 1) % 4
			m.syncAnalyzeModalFocus()
			return m, nil
		case "shift+tab", "up":
			m.analyzeFocusField = (m.analyzeFocusField + 3) % 4
			m.syncAnalyzeModalFocus()
			return m, nil
		case "left":
			if m.analyzeFocusField == 2 && len(m.planHarnesses) > 0 {
				m.planHarnessIdx = (m.planHarnessIdx + len(m.planHarnesses) - 1) % len(m.planHarnesses)
				return m, nil
			}
			if m.analyzeFocusField == 3 {
				m.moveADRPickerCursor(-1)
				return m, nil
			}
		case "right":
			if m.analyzeFocusField == 2 && len(m.planHarnesses) > 0 {
				m.planHarnessIdx = (m.planHarnessIdx + 1) % len(m.planHarnesses)
				return m, nil
			}
			if m.analyzeFocusField == 3 {
				m.moveADRPickerCursor(1)
				return m, nil
			}
		case "enter":
			topic := strings.TrimSpace(m.textInput.Value())
			specPath := strings.TrimSpace(m.specPathInput.Value())
			if specPath == "" {
				if m.cfg.SpecPath != "" {
					specPath = m.cfg.SpecPath
				} else {
					specPath = plan.GenerateSpecPath(m.cfg.RepoDir, topic, m.now())
				}
			}
			harness := ""
			if m.planHarnessIdx >= 0 && m.planHarnessIdx < len(m.planHarnesses) {
				if h := m.planHarnesses[m.planHarnessIdx]; h != "shell" {
					harness = h
				}
			}
			selectedADRs := m.selectedADRList()
			m.lastAnalyzeSelectedADRs = selectedADRs
			return m, startAnalysisPTYCmd(m.client, harness, m.cfg.RepoDir, topic, specPath, selectedADRs)
		}
		if (k == " " || msg.Type == tea.KeySpace) && m.analyzeFocusField == 3 {
			m.toggleHighlightedADR()
			return m, nil
		}
		return m, m.updateAnalyzeInput(msg)

	case ModalSpecReview:
		switch k {
		case "esc":
			m.specCommitting = false
			m.modal = ModalNone
			return m, nil
		case "s":
			if m.cfg.IsRemote {
				m.setStatus("Remote mode (CART_REMOTE): LLM analysis into local spec file is disabled.", true)
				return m, nil
			}
			m.specCommitting = false
			return m, m.openAnalyzeModalWithADRs(m.specReviewPath, m.lastAnalyzeSelectedADRs)
		case "e":
			if m.cfg.IsRemote {
				m.setStatus("Remote mode (CART_REMOTE): $EDITOR on remote files is disabled.", true)
				return m, nil
			}
			m.specCommitting = false
			m.setStatus("", false)
			specPath := m.fallbackSpecPath(m.specReviewPath)
			fullPath := resolveSpecPath(m.cfg.RepoDir, specPath)
			if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
				m.setStatus(fmt.Sprintf("Create spec directory failed: %v", err), true)
				return m, nil
			}
			return m, m.exec.EditFile(fullPath, func(err error) tea.Msg {
				return specEditorExitedMsg{specPath: specPath, err: err}
			})
		case "enter":
			if m.specReviewErr != "" || strings.TrimSpace(m.specReviewContent) == "" {
				return m, nil
			}
			if m.cfg.IsRemote {
				m.setStatus("Remote mode (CART_REMOTE): LLM planning into local plan.star is disabled.", true)
				return m, nil
			}
			if m.specCommitting {
				return m, nil
			}
			specPath := m.fallbackSpecPath(m.specReviewPath)
			if m.specGitStatus.NeedsCommit() {
				m.specCommitting = true
				m.setStatus("", false)
				return m, commitSpecFileCmd(m.cfg.RepoDir, specPath, m.specGitStatus)
			}
			return m, m.openPlanModal(specPath)
		}
		return m, nil

	case ModalPlan:
		switch k {
		case "esc":
			m.modal = ModalNone
			return m, nil
		case "tab", "down":
			m.planFocusField = (m.planFocusField + 1) % 5
			m.syncPlanModalFocus()
			return m, nil
		case "shift+tab", "up":
			m.planFocusField = (m.planFocusField + 4) % 5
			m.syncPlanModalFocus()
			return m, nil
		case "left":
			if m.planFocusField == 3 && len(m.planHarnesses) > 0 {
				m.planHarnessIdx = (m.planHarnessIdx + len(m.planHarnesses) - 1) % len(m.planHarnesses)
				return m, nil
			}
			if m.planFocusField == 4 {
				m.moveADRPickerCursor(-1)
				return m, nil
			}
		case "right":
			if m.planFocusField == 3 && len(m.planHarnesses) > 0 {
				m.planHarnessIdx = (m.planHarnessIdx + 1) % len(m.planHarnesses)
				return m, nil
			}
			if m.planFocusField == 4 {
				m.moveADRPickerCursor(1)
				return m, nil
			}
		case "enter":
			goal := strings.TrimSpace(m.textInput.Value())
			specPath := strings.TrimSpace(m.specPathInput.Value())
			planPath := strings.TrimSpace(m.planPathInput.Value())
			if planPath == "" {
				planPath = m.cfg.PlanPath
			}
			harness := ""
			if m.planHarnessIdx >= 0 && m.planHarnessIdx < len(m.planHarnesses) {
				if h := m.planHarnesses[m.planHarnessIdx]; h != "shell" {
					harness = h
				}
			}
			m.cfg.PlanPath = planPath
			m.lastPlanSpecPath = specPath
			selectedADRs := m.selectedADRList()
			m.lastPlanSelectedADRs = selectedADRs
			return m, startPlanningPTYCmd(m.client, harness, m.cfg.RepoDir, goal, planPath, specPath, selectedADRs)
		}
		if (k == " " || msg.Type == tea.KeySpace) && m.planFocusField == 4 {
			m.toggleHighlightedADR()
			return m, nil
		}
		var cmd tea.Cmd
		switch m.planFocusField {
		case 0:
			m.textInput, cmd = m.textInput.Update(msg)
		case 1:
			m.specPathInput, cmd = m.specPathInput.Update(msg)
		case 2:
			m.planPathInput, cmd = m.planPathInput.Update(msg)
		}
		return m, cmd

	case ModalRunPlan:
		switch k {
		case "esc":
			m.modal = ModalNone
			return m, nil
		case "tab", "ctrl+t":
			return m, m.openQuickRunModal()
		case "enter":
			planPath := strings.TrimSpace(m.textInput.Value())
			if planPath == "" {
				planPath = m.cfg.PlanPath
			}
			m.cfg.PlanPath = planPath
			return m, evalPlanFileCmd(m.client, m.cfg.RepoDir, planPath)
		}
		var cmd tea.Cmd
		m.textInput, cmd = m.textInput.Update(msg)
		return m, cmd

	case ModalQuickRun:
		switch k {
		case "esc":
			m.modal = ModalNone
			return m, nil
		case "ctrl+t":
			m.openRunPlanModal()
			return m, nil
		case "tab", "down":
			m.quickFocusField = (m.quickFocusField + 1) % 9
			m.syncQuickRunModalFocus()
			return m, nil
		case "shift+tab", "up":
			m.quickFocusField = (m.quickFocusField + 8) % 9
			m.syncQuickRunModalFocus()
			return m, nil
		case "left":
			switch m.quickFocusField {
			case 3:
				if len(m.quickExecutors) > 0 {
					m.quickExecutorIdx = (m.quickExecutorIdx + len(m.quickExecutors) - 1) % len(m.quickExecutors)
				}
				return m, nil
			case 5:
				m.toggleQuickRunMode()
				return m, nil
			case 6:
				if m.quickMode != cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED {
					m.quickOracleNetwork = !m.quickOracleNetwork
				}
				return m, nil
			case 8:
				m.moveADRPickerCursor(-1)
				return m, nil
			}
		case "right":
			switch m.quickFocusField {
			case 3:
				if len(m.quickExecutors) > 0 {
					m.quickExecutorIdx = (m.quickExecutorIdx + 1) % len(m.quickExecutors)
				}
				return m, nil
			case 5:
				m.toggleQuickRunMode()
				return m, nil
			case 6:
				if m.quickMode != cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED {
					m.quickOracleNetwork = !m.quickOracleNetwork
				}
				return m, nil
			case 8:
				m.moveADRPickerCursor(1)
				return m, nil
			}
		case "enter":
			goal := strings.TrimSpace(m.quickGoalInput.Value())
			if goal == "" {
				m.setStatus("Goal is required for Single-Task Run.", true)
				return m, nil
			}
			oracle := strings.TrimSpace(m.quickOracleInput.Value())
			if oracle == "" {
				m.setStatus("Oracle command is required for Single-Task Run.", true)
				return m, nil
			}
			executor := ""
			if m.quickExecutorIdx >= 0 && m.quickExecutorIdx < len(m.quickExecutors) {
				executor = strings.TrimSpace(m.quickExecutors[m.quickExecutorIdx])
			}
			if executor == "" {
				m.setStatus("Executor is required for Single-Task Run.", true)
				return m, nil
			}
			mode := m.quickMode
			if mode == cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED {
				mode = cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED
			}
			oracleNet := false
			image := ""
			if mode == cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED {
				oracleNet = m.quickOracleNetwork
				image = strings.TrimSpace(m.quickImageInput.Value())
			}
			m.setStatus("", false)
			return m, synthesizePlanCmd(m.client, &cartv1.SingleTaskSpec{
				Goal:          goal,
				Inputs:        parseCommaList(m.quickInputsInput.Value()),
				AllowWrite:    parseCommaList(m.quickAllowWriteInput.Value()),
				Executor:      executor,
				Oracles:       []string{oracle},
				Adrs:          m.selectedADRList(),
				Mode:          mode,
				Image:         image,
				OracleNetwork: oracleNet,
			})
		}
		if k == " " || msg.Type == tea.KeySpace {
			switch m.quickFocusField {
			case 5:
				m.toggleQuickRunMode()
				return m, nil
			case 6:
				if m.quickMode != cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED {
					m.quickOracleNetwork = !m.quickOracleNetwork
				}
				return m, nil
			case 8:
				m.toggleHighlightedADR()
				return m, nil
			}
		}
		return m, m.updateQuickRunInput(msg)

	case ModalPlanReview:
		switch k {
		case "esc":
			m.modal = ModalNone
			m.planPreflightSeq++
			m.planPreflightLoading = false
			return m, nil
		case "d":
			m.planIncludeDirty = !m.planIncludeDirty
			m.setStatus("", false)
			if m.planReviewErr == "" && m.planEval != nil {
				return m, m.startPlanPreflight()
			}
			return m, nil
		case "r":
			m.setStatus("", false)
			if m.planReviewErr == "" && m.planEval != nil {
				return m, m.startPlanPreflight()
			}
			planPath := strings.TrimSpace(m.planReviewPath)
			if planPath == "" {
				planPath = m.cfg.PlanPath
			}
			return m, evalPlanFileCmd(m.client, m.cfg.RepoDir, planPath)
		case "v":
			m.planRevalidate = !m.planRevalidate
			return m, nil
		case "p":
			if m.cfg.IsRemote {
				m.setStatus("Remote mode (CART_REMOTE): LLM planning into local plan.star is disabled.", true)
				return m, nil
			}
			m.planPreflightSeq++
			m.planPreflightLoading = false
			planPath := strings.TrimSpace(m.planReviewPath)
			if planPath == "" {
				planPath = m.cfg.PlanPath
			}
			initialGoal := ""
			if m.planReviewErr != "" {
				initialGoal = buildPlanRepairGoal(planPath, m.planReviewErr)
			}
			return m, m.openPlanModalWithOptions(m.lastPlanSpecPath, planPath, initialGoal, m.lastPlanSelectedADRs)
		case "e":
			if m.planReviewSynthesized {
				m.modal = ModalQuickRun
				m.setStatus("", false)
				m.syncQuickRunModalFocus()
				return m, nil
			}
			if m.cfg.IsRemote {
				m.setStatus("Remote mode (CART_REMOTE): $EDITOR on remote files is disabled.", true)
				return m, nil
			}
			m.setStatus("", false)
			fullPath := resolvePlanPath(m.cfg.RepoDir, m.planReviewPath)
			planPath := m.planReviewPath
			return m, m.exec.EditFile(fullPath, func(err error) tea.Msg {
				return editorExitedMsg{planPath: planPath, err: err}
			})
		case "enter":
			if m.planReviewErr != "" || m.planEval == nil {
				return m, nil
			}
			if m.planPreflightLoading {
				m.setStatus("Pre-flight check still running; wait a moment.", true)
				return m, nil
			}
			if m.planPreflightErr != "" {
				m.setStatus("Pre-flight check failed; press [r] to retry.", true)
				return m, nil
			}
			if len(m.planPreflight.GetMissingInputs()) > 0 {
				m.setStatus("Cannot start run: resolve missing inputs first (commit & press [r] to re-check, or toggle [d] include-dirty).", true)
				return m, nil
			}
			if len(m.planPreflight.GetSandboxErrors()) > 0 {
				m.setStatus("Cannot start run: resolve sandbox errors first (check OCI runtime & image in Doctor, then press [r] to re-check).", true)
				return m, nil
			}
			return m, approveAndStartRunCmd(
				m.client,
				m.cfg.RepoDir,
				m.planReviewPath,
				m.planReviewSource,
				m.planEval.GetGraph().GetDigest(),
				m.planIncludeDirty,
				m.planRevalidate,
			)
		}
		return m, nil

	case ModalRetryHint:
		switch k {
		case "esc":
			m.modal = ModalNone
			return m, nil
		case "enter":
			runID := m.selectedRunID()
			node := m.selectedNode()
			hint := strings.TrimSpace(m.textInput.Value())
			m.modal = ModalNone
			if runID == "" || node == nil {
				return m, nil
			}
			return m, humanActionCmd(m.client, &cartv1.HumanActionRequest{
				RunId:  runID,
				NodeId: node.GetId(),
				Action: cartv1.HumanActionKind_HUMAN_ACTION_KIND_RETRY_WITH_HINT,
				Hint:   hint,
			})
		}
		var cmd tea.Cmd
		m.textInput, cmd = m.textInput.Update(msg)
		return m, cmd

	case ModalCompleteIntervention:
		switch k {
		case "esc":
			m.modal = ModalNone
			m.interventionSessionID = ""
			m.interventionWorktree = ""
			m.interventionErr = ""
			return m, nil
		case "enter":
			return m, humanActionCmd(m.client, &cartv1.HumanActionRequest{
				RunId:     m.interventionRunID,
				NodeId:    m.interventionNodeID,
				SessionId: m.interventionSessionID,
				Action:    cartv1.HumanActionKind_HUMAN_ACTION_KIND_COMPLETE_PTY_INTERVENTION,
			})
		case "i":
			return m, humanActionCmd(m.client, &cartv1.HumanActionRequest{
				RunId:     m.interventionRunID,
				NodeId:    m.interventionNodeID,
				SessionId: m.interventionSessionID,
				Action:    cartv1.HumanActionKind_HUMAN_ACTION_KIND_START_PTY_INTERVENTION,
			})
		}
		return m, nil

	case ModalConfirmReject:
		switch k {
		case "y", "Y", "enter":
			runID := m.selectedRunID()
			nodeID := ""
			if n := m.selectedNode(); n != nil {
				nodeID = n.GetId()
			}
			m.modal = ModalNone
			return m, humanActionCmd(m.client, &cartv1.HumanActionRequest{
				RunId:  runID,
				NodeId: nodeID,
				Action: cartv1.HumanActionKind_HUMAN_ACTION_KIND_REJECT_TO_REPLAN,
			})
		case "n", "N", "esc":
			m.modal = ModalNone
		}
		return m, nil

	case ModalApply:
		switch k {
		case "esc":
			m.modal = ModalNone
			return m, nil
		case "ctrl+f":
			m.applyFFOnly = !m.applyFFOnly
			return m, nil
		case "enter":
			target := strings.TrimSpace(m.textInput.Value())
			if target == "" {
				m.setStatus("Target branch name is required", true)
				return m, nil
			}
			if m.currentRun == nil {
				m.modal = ModalNone
				return m, nil
			}
			repoDir := m.cfg.RepoDir
			if m.currentRun.GetSummary().GetRepoDir() != "" {
				repoDir = m.currentRun.GetSummary().GetRepoDir()
			}
			return m, applyBranchCmd(
				m.applyFn,
				repoDir,
				m.currentRun.GetSummary().GetFinalBranch(),
				target,
				snapshot.ApplyOptions{FFOnly: m.applyFFOnly},
			)
		}
		var cmd tea.Cmd
		m.textInput, cmd = m.textInput.Update(msg)
		return m, cmd

	case ModalConfirmClean:
		switch k {
		case "y", "Y", "enter":
			runID := m.selectedRunID()
			repoDir := m.cfg.RepoDir
			if m.currentRun != nil && m.currentRun.GetSummary().GetRepoDir() != "" {
				repoDir = m.currentRun.GetSummary().GetRepoDir()
			}
			m.modal = ModalNone
			return m, cleanRunCmd(m.client, runID, repoDir)
		case "n", "N", "esc":
			m.modal = ModalNone
		}
		return m, nil

	case ModalDoctor:
		switch k {
		case "esc", "q":
			m.modal = ModalNone
			return m, nil
		case "up":
			if m.doctorCursor > 0 {
				m.doctorCursor--
			}
			return m, nil
		case "down":
			if m.doctorCursor+1 < len(m.harnesses) {
				m.doctorCursor++
			}
			return m, nil
		case "k":
			if m.doctorCursor >= 0 && m.doctorCursor < len(m.harnesses) {
				return m, ackHarnessCmd(m.client, m.harnesses[m.doctorCursor].GetName())
			}
		case "l":
			if m.doctorCursor >= 0 && m.doctorCursor < len(m.harnesses) {
				return m, startIsolatedLoginPTYCmd(m.client, m.harnesses[m.doctorCursor].GetName(), m.cfg.RepoDir)
			}
		case "L":
			if m.doctorCursor >= 0 && m.doctorCursor < len(m.harnesses) {
				return m, startUnisolatedLoginPTYCmd(m.client, m.harnesses[m.doctorCursor].GetName(), m.cfg.RepoDir)
			}
		case "r":
			return m, doctorCmd(m.client)
		}
		return m, nil

	case ModalADRs:
		switch k {
		case "esc", "q":
			m.modal = ModalNone
			return m, nil
		case "up", "k":
			if m.adrCursor > 0 {
				m.adrCursor--
			}
			return m, nil
		case "down", "j":
			if m.adrCursor+1 < len(m.adrs) {
				m.adrCursor++
			}
			return m, nil
		case "enter":
			sel := m.selectedADR()
			if sel == nil {
				return m, nil
			}
			m.setStatus("", false)
			m.adrReviewID = sel.GetId()
			m.adrReviewPath = sel.GetPath()
			m.adrReviewInfo = sel
			m.adrReviewScroll = 0
			return m, getADRCmd(m.client, m.cfg.RepoDir, sel.GetId())
		case "n":
			if m.cfg.IsRemote {
				m.setStatus("Remote mode (CART_REMOTE): creating a new ADR via local PTY is disabled.", true)
				return m, nil
			}
			return m, m.openADRProposeModal("")
		case "a":
			sel := m.selectedADR()
			if sel == nil {
				m.setStatus("No ADR selected", true)
				return m, nil
			}
			if sel.GetStatus() != cartv1.ADRStatus_ADR_STATUS_PROPOSED {
				m.setStatus(fmt.Sprintf("ADR %q is %s; only proposed ADRs can be approved", sel.GetId(), adrStatusLabel(sel.GetStatus())), true)
				return m, nil
			}
			m.setStatus("", false)
			return m, transitionADRCmd(m.client, m.cfg.RepoDir, sel.GetId(), cartv1.ADRStatus_ADR_STATUS_APPROVED, m.adrCommit)
		case "i":
			sel := m.selectedADR()
			if sel == nil {
				m.setStatus("No ADR selected", true)
				return m, nil
			}
			if sel.GetStatus() != cartv1.ADRStatus_ADR_STATUS_APPROVED {
				m.setStatus(fmt.Sprintf("ADR %q is %s; only approved ADRs can be marked implemented", sel.GetId(), adrStatusLabel(sel.GetStatus())), true)
				return m, nil
			}
			m.setStatus("", false)
			return m, transitionADRCmd(m.client, m.cfg.RepoDir, sel.GetId(), cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED, m.adrCommit)
		case "c":
			m.adrCommit = !m.adrCommit
			return m, nil
		case "r":
			m.setStatus("", false)
			m.adrsLoading = true
			m.adrsErr = ""
			return m, listADRsCmd(m.client, m.cfg.RepoDir)
		}
		return m, nil

	case ModalADRReview:
		switch k {
		case "esc":
			m.setStatus("", false)
			m.modal = ModalADRs
			return m, listADRsCmd(m.client, m.cfg.RepoDir)
		case "up", "k":
			if m.adrReviewScroll > 0 {
				m.adrReviewScroll--
			}
			return m, nil
		case "down", "j":
			maxScroll := m.adrReviewMaxScroll()
			if m.adrReviewScroll < maxScroll {
				m.adrReviewScroll++
			}
			return m, nil
		case "pgup":
			m.adrReviewScroll -= 10
			if m.adrReviewScroll < 0 {
				m.adrReviewScroll = 0
			}
			return m, nil
		case "pgdown":
			maxScroll := m.adrReviewMaxScroll()
			m.adrReviewScroll += 10
			if m.adrReviewScroll > maxScroll {
				m.adrReviewScroll = maxScroll
			}
			return m, nil
		case "g", "home":
			m.adrReviewScroll = 0
			return m, nil
		case "G", "end":
			m.adrReviewScroll = m.adrReviewMaxScroll()
			return m, nil
		case "c":
			m.adrCommit = !m.adrCommit
			return m, nil
		case "a":
			if m.adrReviewInfo == nil {
				return m, nil
			}
			if m.adrReviewInfo.GetStatus() != cartv1.ADRStatus_ADR_STATUS_PROPOSED {
				m.setStatus(fmt.Sprintf("ADR %q is %s; only proposed ADRs can be approved", m.adrReviewInfo.GetId(), adrStatusLabel(m.adrReviewInfo.GetStatus())), true)
				return m, nil
			}
			m.setStatus("", false)
			return m, transitionADRCmd(m.client, m.cfg.RepoDir, m.adrReviewInfo.GetId(), cartv1.ADRStatus_ADR_STATUS_APPROVED, m.adrCommit)
		case "i":
			if m.adrReviewInfo == nil {
				return m, nil
			}
			if m.adrReviewInfo.GetStatus() != cartv1.ADRStatus_ADR_STATUS_APPROVED {
				m.setStatus(fmt.Sprintf("ADR %q is %s; only approved ADRs can be marked implemented", m.adrReviewInfo.GetId(), adrStatusLabel(m.adrReviewInfo.GetStatus())), true)
				return m, nil
			}
			m.setStatus("", false)
			return m, transitionADRCmd(m.client, m.cfg.RepoDir, m.adrReviewInfo.GetId(), cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED, m.adrCommit)
		case "p":
			if m.cfg.IsRemote {
				m.setStatus("Remote mode (CART_REMOTE): LLM planning into local plan.star is disabled.", true)
				return m, nil
			}
			if m.adrReviewInfo == nil {
				return m, nil
			}
			if m.adrReviewInfo.GetStatus() != cartv1.ADRStatus_ADR_STATUS_APPROVED {
				m.setStatus(fmt.Sprintf("ADR %q is %s; only approved ADRs can be pre-selected for planning", m.adrReviewInfo.GetId(), adrStatusLabel(m.adrReviewInfo.GetStatus())), true)
				return m, nil
			}
			return m, m.openPlanModalWithADRs(m.lastSessionSpecPath, []string{m.adrReviewInfo.GetId()})
		case "e":
			if m.cfg.IsRemote {
				m.setStatus("Remote mode (CART_REMOTE): $EDITOR on remote files is disabled.", true)
				return m, nil
			}
			adrPath := strings.TrimSpace(m.adrReviewPath)
			if adrPath == "" && m.adrReviewInfo != nil {
				adrPath = strings.TrimSpace(m.adrReviewInfo.GetPath())
			}
			if adrPath == "" && m.adrReviewID != "" {
				if norm, err := adr.NormalizeRef(m.adrReviewID); err == nil {
					adrPath = adr.PathForID(norm)
				}
			}
			if adrPath == "" {
				m.setStatus("Cannot determine ADR file path to edit", true)
				return m, nil
			}
			fullPath := resolveRepoPath(m.cfg.RepoDir, adrPath)
			if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
				m.setStatus(fmt.Sprintf("Create ADR directory failed: %v", err), true)
				return m, nil
			}
			id := m.adrReviewID
			if id == "" {
				if norm, err := adr.NormalizeRef(adrPath); err == nil {
					id = norm
				} else {
					id = adrPath
				}
			}
			m.setStatus("", false)
			return m, m.exec.EditFile(fullPath, func(err error) tea.Msg {
				return adrEditorExitedMsg{id: id, adrPath: adrPath, err: err}
			})
		}
		return m, nil

	case ModalADRPropose:
		switch k {
		case "esc":
			m.setStatus("", false)
			m.modal = ModalADRs
			return m, nil
		case "tab", "down":
			m.adrProposeFocusField = (m.adrProposeFocusField + 1) % 4
			m.syncADRProposeModalFocus()
			return m, nil
		case "shift+tab", "up":
			m.adrProposeFocusField = (m.adrProposeFocusField + 3) % 4
			m.syncADRProposeModalFocus()
			return m, nil
		case "left":
			if m.adrProposeFocusField == 2 {
				m.moveADRPickerCursor(-1)
				return m, nil
			}
			if m.adrProposeFocusField == 3 && len(m.planHarnesses) > 0 {
				m.planHarnessIdx = (m.planHarnessIdx + len(m.planHarnesses) - 1) % len(m.planHarnesses)
				return m, nil
			}
		case "right":
			if m.adrProposeFocusField == 2 {
				m.moveADRPickerCursor(1)
				return m, nil
			}
			if m.adrProposeFocusField == 3 && len(m.planHarnesses) > 0 {
				m.planHarnessIdx = (m.planHarnessIdx + 1) % len(m.planHarnesses)
				return m, nil
			}
		case "enter":
			topic := strings.TrimSpace(m.textInput.Value())
			adrPath := strings.TrimSpace(m.adrPathInput.Value())
			if adrPath == "" {
				adrPath = adr.GeneratePath(m.cfg.RepoDir, topic, m.now())
			}
			harness := ""
			if m.planHarnessIdx >= 0 && m.planHarnessIdx < len(m.planHarnesses) {
				if h := m.planHarnesses[m.planHarnessIdx]; h != "shell" {
					harness = h
				}
			}
			selectedADRs := m.selectedADRList()
			m.setStatus("", false)
			return m, startADRProposePTYCmd(m.client, harness, m.cfg.RepoDir, topic, adrPath, selectedADRs)
		}
		if (k == " " || msg.Type == tea.KeySpace) && m.adrProposeFocusField == 2 {
			m.toggleHighlightedADR()
			return m, nil
		}
		return m, m.updateADRProposeInput(msg)
	}
	return m, nil
}

func (m *Model) openAnalyzeModal(specPath string) tea.Cmd {
	return m.openAnalyzeModalWithADRs(specPath, nil)
}

func (m *Model) openAnalyzeModalWithADRs(specPath string, preselectedADRs []string) tea.Cmd {
	m.setStatus("", false)
	m.modal = ModalAnalyze
	m.analyzeFocusField = 0
	m.textInput.Placeholder = "Optional topic or feature to analyze..."
	m.textInput.SetValue("")
	specPath = strings.TrimSpace(specPath)
	if specPath != "" {
		m.specPathAuto = false
	} else {
		specPath = plan.GenerateSpecPath(m.cfg.RepoDir, "", m.now())
		m.specPathAuto = true
	}
	m.specPathInput.Placeholder = "docs/cart/YYYY-MM-DD-topic-spec.md"
	m.specPathInput.SetValue(specPath)
	m.specPathInput.CursorEnd()
	m.initADRPickerSelection(preselectedADRs)
	m.refreshPlannerHarnessChoices()
	m.syncAnalyzeModalFocus()
	return m.fetchADRsForPicker()
}

func (m *Model) updateAnalyzeInput(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	switch m.analyzeFocusField {
	case 0:
		prev := m.textInput.Value()
		m.textInput, cmd = m.textInput.Update(msg)
		if m.specPathAuto && m.textInput.Value() != prev {
			m.specPathInput.SetValue(plan.GenerateSpecPath(m.cfg.RepoDir, m.textInput.Value(), m.now()))
			m.specPathInput.CursorEnd()
		}
	case 1:
		prev := m.specPathInput.Value()
		m.specPathInput, cmd = m.specPathInput.Update(msg)
		if m.specPathInput.Value() != prev {
			m.specPathAuto = false
		}
	}
	return cmd
}

func (m *Model) syncAnalyzeModalFocus() {
	switch m.analyzeFocusField {
	case 0:
		m.textInput.Focus()
		m.specPathInput.Blur()
	case 1:
		m.textInput.Blur()
		m.specPathInput.Focus()
	default:
		m.textInput.Blur()
		m.specPathInput.Blur()
	}
	m.planPathInput.Blur()
	m.adrPathInput.Blur()
}

func (m *Model) selectedADR() *cartv1.ADRInfo {
	if m.adrCursor >= 0 && m.adrCursor < len(m.adrs) {
		return m.adrs[m.adrCursor]
	}
	return nil
}

func (m *Model) approvedADRs() []*cartv1.ADRInfo {
	var out []*cartv1.ADRInfo
	for _, a := range m.adrs {
		if a != nil && a.GetStatus() == cartv1.ADRStatus_ADR_STATUS_APPROVED && strings.TrimSpace(a.GetId()) != "" {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].GetId() < out[j].GetId()
	})
	return out
}

func (m *Model) fetchADRsForPicker() tea.Cmd {
	m.adrsLoading = true
	m.adrsErr = ""
	if m.client == nil {
		m.adrsLoading = false
		return nil
	}
	return listADRsCmd(m.client, m.cfg.RepoDir)
}

func (m *Model) initADRPickerSelection(preselected []string) {
	m.selectedADRs = make(map[string]bool, len(preselected))
	for _, id := range preselected {
		if id = strings.TrimSpace(id); id != "" {
			m.selectedADRs[id] = true
		}
	}
	m.adrPickerCursor = 0
	if len(m.selectedADRs) > 0 {
		for i, a := range m.approvedADRs() {
			if m.selectedADRs[a.GetId()] {
				m.adrPickerCursor = i
				break
			}
		}
	}
}

func (m *Model) clampADRPickerCursor() {
	approved := m.approvedADRs()
	if len(approved) == 0 {
		m.adrPickerCursor = 0
		return
	}
	if m.adrPickerCursor < 0 {
		m.adrPickerCursor = 0
	} else if m.adrPickerCursor >= len(approved) {
		m.adrPickerCursor = len(approved) - 1
	}
}

func (m *Model) syncADRPickerCursor(prevPickerID string, hadNoneBefore bool) {
	approved := m.approvedADRs()
	if len(approved) == 0 {
		m.adrPickerCursor = 0
		return
	}
	if prevPickerID != "" {
		for i, a := range approved {
			if a.GetId() == prevPickerID {
				m.adrPickerCursor = i
				return
			}
		}
	}
	if hadNoneBefore && len(m.selectedADRs) > 0 {
		for i, a := range approved {
			if m.selectedADRs[a.GetId()] {
				m.adrPickerCursor = i
				return
			}
		}
	}
	m.clampADRPickerCursor()
}

func (m *Model) moveADRPickerCursor(delta int) {
	approved := m.approvedADRs()
	if len(approved) == 0 {
		m.adrPickerCursor = 0
		return
	}
	m.clampADRPickerCursor()
	n := len(approved)
	m.adrPickerCursor = (m.adrPickerCursor + delta%n + n) % n
}

func (m *Model) toggleHighlightedADR() {
	approved := m.approvedADRs()
	if len(approved) == 0 {
		return
	}
	m.clampADRPickerCursor()
	id := approved[m.adrPickerCursor].GetId()
	if m.selectedADRs == nil {
		m.selectedADRs = make(map[string]bool)
	}
	if m.selectedADRs[id] {
		delete(m.selectedADRs, id)
	} else {
		m.selectedADRs[id] = true
	}
}

func (m *Model) pruneSelectedADRs() {
	if len(m.selectedADRs) == 0 {
		return
	}
	approved := make(map[string]bool)
	for _, a := range m.approvedADRs() {
		approved[a.GetId()] = true
	}
	for id := range m.selectedADRs {
		if !approved[id] {
			delete(m.selectedADRs, id)
		}
	}
}

func (m *Model) selectedADRList() []string {
	if len(m.selectedADRs) == 0 {
		return nil
	}
	var nonApproved map[string]bool
	if len(m.adrs) > 0 {
		nonApproved = make(map[string]bool, len(m.adrs))
		for _, a := range m.adrs {
			if a != nil && a.GetStatus() != cartv1.ADRStatus_ADR_STATUS_APPROVED {
				nonApproved[a.GetId()] = true
			}
		}
	}
	ids := make([]string, 0, len(m.selectedADRs))
	for id, ok := range m.selectedADRs {
		id = strings.TrimSpace(id)
		if ok && id != "" && !nonApproved[id] {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	return ids
}

func (m *Model) openADRProposeModal(adrPath string) tea.Cmd {
	m.setStatus("", false)
	m.modal = ModalADRPropose
	m.adrProposeFocusField = 0
	m.textInput.Placeholder = "Optional ADR topic or title..."
	m.textInput.SetValue("")
	adrPath = strings.TrimSpace(adrPath)
	if adrPath != "" {
		m.adrPathAuto = false
	} else {
		adrPath = adr.GeneratePath(m.cfg.RepoDir, "", m.now())
		m.adrPathAuto = true
	}
	m.adrPathInput.Placeholder = "docs/adr/YYYY-MM-DD-topic.md"
	m.adrPathInput.SetValue(adrPath)
	m.adrPathInput.CursorEnd()
	m.initADRPickerSelection(nil)
	m.refreshPlannerHarnessChoices()
	m.syncADRProposeModalFocus()
	return m.fetchADRsForPicker()
}

func (m *Model) updateADRProposeInput(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	switch m.adrProposeFocusField {
	case 0:
		prev := m.textInput.Value()
		m.textInput, cmd = m.textInput.Update(msg)
		if m.adrPathAuto && m.textInput.Value() != prev {
			m.adrPathInput.SetValue(adr.GeneratePath(m.cfg.RepoDir, m.textInput.Value(), m.now()))
			m.adrPathInput.CursorEnd()
		}
	case 1:
		prev := m.adrPathInput.Value()
		m.adrPathInput, cmd = m.adrPathInput.Update(msg)
		if m.adrPathInput.Value() != prev {
			m.adrPathAuto = false
		}
	}
	return cmd
}

func (m *Model) syncADRProposeModalFocus() {
	switch m.adrProposeFocusField {
	case 0:
		m.textInput.Focus()
		m.adrPathInput.Blur()
	case 1:
		m.textInput.Blur()
		m.adrPathInput.Focus()
	default:
		m.textInput.Blur()
		m.adrPathInput.Blur()
	}
	m.specPathInput.Blur()
	m.planPathInput.Blur()
}

func (m *Model) adrReviewMaxScroll() int {
	lay := computeLayout(m.width, m.height)
	avail := m.adrReviewAvailPreview(lay)
	_, _, _, maxScroll := adrPreviewWindow(m.adrReviewContent, m.adrReviewScroll, avail)
	return maxScroll
}

func (m *Model) startPlanPreflight() tea.Cmd {
	m.planPreflightSeq++
	m.planPreflightLoading = true
	m.planPreflight = nil
	m.planPreflightErr = ""
	return preflightPlanCmd(
		m.client,
		m.cfg.RepoDir,
		m.planReviewPath,
		m.planReviewSource,
		m.planIncludeDirty,
		m.planPreflightSeq,
	)
}

func (m *Model) openPlanModal(specPath string) tea.Cmd {
	return m.openPlanModalWithADRs(specPath, nil)
}

func (m *Model) openPlanModalWithADRs(specPath string, preselectedADRs []string) tea.Cmd {
	return m.openPlanModalWithOptions(specPath, m.cfg.PlanPath, "", preselectedADRs)
}

func (m *Model) openPlanModalWithOptions(specPath, planPath, initialGoal string, preselectedADRs []string) tea.Cmd {
	m.setStatus("", false)
	m.modal = ModalPlan
	m.planFocusField = 0
	m.textInput.Placeholder = "Optional task description (e.g. Add README.md)..."
	m.textInput.SetValue(initialGoal)
	m.textInput.CursorEnd()
	m.specPathInput.Placeholder = "Optional spec file (e.g. docs/cart/YYYY-MM-DD-topic-spec.md)"
	m.specPathInput.SetValue(specPath)
	m.specPathInput.CursorEnd()
	planPath = strings.TrimSpace(planPath)
	if planPath == "" {
		planPath = m.cfg.PlanPath
	}
	m.planPathInput.Placeholder = "plan.star"
	m.planPathInput.SetValue(planPath)
	m.planPathInput.CursorEnd()
	m.initADRPickerSelection(preselectedADRs)
	m.refreshPlannerHarnessChoices()
	m.syncPlanModalFocus()
	return m.fetchADRsForPicker()
}

const maxRepairGoalErrRunes = 300

func buildPlanRepairGoal(planPath, evalErr string) string {
	compact := strings.Join(strings.Fields(sanitizeSingleLine(evalErr)), " ")
	if compact == "" {
		return ""
	}
	if runes := []rune(compact); len(runes) > maxRepairGoalErrRunes {
		compact = strings.TrimRight(string(runes[:maxRepairGoalErrRunes-3]), " ") + "..."
	}
	return fmt.Sprintf("Fix evaluation error in %s: %s", planPath, compact)
}

func unwrapRPCError(err error) string {
	if err == nil {
		return ""
	}
	if st, ok := status.FromError(err); ok && st.Code() != codes.OK && strings.TrimSpace(st.Message()) != "" {
		return st.Message()
	}
	return err.Error()
}

func (m *Model) syncPlanModalFocus() {
	switch m.planFocusField {
	case 0:
		m.textInput.Focus()
		m.specPathInput.Blur()
		m.planPathInput.Blur()
	case 1:
		m.textInput.Blur()
		m.specPathInput.Focus()
		m.planPathInput.Blur()
	case 2:
		m.textInput.Blur()
		m.specPathInput.Blur()
		m.planPathInput.Focus()
	default:
		m.textInput.Blur()
		m.specPathInput.Blur()
		m.planPathInput.Blur()
	}
	m.adrPathInput.Blur()
}

func (m *Model) refreshPlannerHarnessChoices() {
	var choices []string
	defaultIdx := -1
	for _, h := range m.harnesses {
		choices = append(choices, h.GetName())
		if defaultIdx == -1 && h.GetReady() && h.GetName() != "mock" {
			defaultIdx = len(choices) - 1
		}
	}
	if len(choices) == 0 {
		choices = []string{"agy", "claude", "mock"}
	}
	choices = append(choices, "shell")
	if defaultIdx == -1 {
		if len(m.harnesses) > 0 {
			defaultIdx = len(choices) - 1
		} else {
			defaultIdx = 0
		}
	}
	m.planHarnesses = choices
	if m.planHarnessIdx < 0 || m.planHarnessIdx >= len(m.planHarnesses) {
		m.planHarnessIdx = defaultIdx
	} else if m.modal != ModalPlan && m.modal != ModalAnalyze && m.modal != ModalADRPropose {
		m.planHarnessIdx = defaultIdx
	}
	m.refreshQuickExecutorChoices()
}

func (m *Model) refreshQuickExecutorChoices() {
	var choices []string
	defaultIdx := -1
	for _, h := range m.harnesses {
		choices = append(choices, h.GetName())
		if defaultIdx == -1 && (h.GetIsolatedReady() || h.GetReady()) && h.GetName() != "mock" {
			defaultIdx = len(choices) - 1
		}
	}
	if len(choices) == 0 {
		choices = []string{"agy", "claude", "mock"}
	}
	if defaultIdx == -1 {
		for i, name := range choices {
			if name != "mock" {
				defaultIdx = i
				break
			}
		}
		if defaultIdx == -1 {
			defaultIdx = 0
		}
	}
	m.quickExecutors = choices
	if m.quickExecutorIdx < 0 || m.quickExecutorIdx >= len(m.quickExecutors) {
		m.quickExecutorIdx = defaultIdx
	} else if m.modal != ModalQuickRun {
		m.quickExecutorIdx = defaultIdx
	}
}

func (m *Model) openRunPlanModal() {
	m.setStatus("", false)
	m.modal = ModalRunPlan
	m.textInput.Placeholder = "plan.star"
	m.textInput.SetValue(m.cfg.PlanPath)
	m.textInput.CursorEnd()
	m.textInput.Focus()
	m.blurQuickRunInputs()
}

func (m *Model) openQuickRunModal() tea.Cmd {
	m.setStatus("", false)
	m.modal = ModalQuickRun
	m.quickFocusField = 0
	if m.quickMode == cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED {
		m.quickMode = cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED
	}
	m.initADRPickerSelection(nil)
	m.refreshQuickExecutorChoices()
	m.syncQuickRunModalFocus()
	return m.fetchADRsForPicker()
}

func (m *Model) toggleQuickRunMode() {
	if m.quickMode == cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED {
		m.quickMode = cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED
	} else {
		m.quickMode = cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED
		m.quickOracleNetwork = false
	}
	m.syncQuickRunModalFocus()
}

func (m *Model) blurQuickRunInputs() {
	m.quickGoalInput.Blur()
	m.quickInputsInput.Blur()
	m.quickAllowWriteInput.Blur()
	m.quickOracleInput.Blur()
	m.quickImageInput.Blur()
}

func (m *Model) syncQuickRunModalFocus() {
	m.textInput.Blur()
	m.specPathInput.Blur()
	m.planPathInput.Blur()
	m.adrPathInput.Blur()
	m.blurQuickRunInputs()
	switch m.quickFocusField {
	case 0:
		m.quickGoalInput.Focus()
	case 1:
		m.quickInputsInput.Focus()
	case 2:
		m.quickAllowWriteInput.Focus()
	case 4:
		m.quickOracleInput.Focus()
	case 7:
		if m.quickMode != cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED {
			m.quickImageInput.Focus()
		}
	}
}

func (m *Model) updateQuickRunInput(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	switch m.quickFocusField {
	case 0:
		m.quickGoalInput, cmd = m.quickGoalInput.Update(msg)
	case 1:
		m.quickInputsInput, cmd = m.quickInputsInput.Update(msg)
	case 2:
		m.quickAllowWriteInput, cmd = m.quickAllowWriteInput.Update(msg)
	case 4:
		m.quickOracleInput, cmd = m.quickOracleInput.Update(msg)
	case 7:
		if m.quickMode != cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED {
			m.quickImageInput, cmd = m.quickImageInput.Update(msg)
		}
	}
	return cmd
}

func parseCommaList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (m *Model) onRunSelectionChanged() tea.Cmd {
	runID := m.selectedRunID()
	if runID == "" {
		m.stopSubscription()
		m.currentRun = nil
		m.events = nil
		m.eventSeqSet = make(map[uint64]bool)
		return m.refreshInspectorContent()
	}
	if runID == m.subRunID && m.currentRun != nil {
		return getRunCmd(m.client, runID)
	}
	m.stopSubscription()
	m.nodeCursor = 0
	m.events = nil
	m.eventSeqSet = make(map[uint64]bool)
	m.blobSHA = ""
	m.blobContent = ""
	m.diffKey = ""
	m.diffContent = ""
	m.subRunID = runID
	m.subGen++
	gen := m.subGen

	cancel, subCh := startEventSubscription(m.ctx, m.client, runID, gen)
	m.subCancel = cancel
	return tea.Batch(
		getRunCmd(m.client, runID),
		waitForNextEventCmd(subCh),
		m.refreshInspectorContent(),
	)
}

func (m *Model) expectedDiffKey() string {
	node := m.selectedNode()
	if node != nil {
		return fmt.Sprintf("%s:%s:%s:%s:%s", m.selectedRunID(), node.GetId(), node.GetStatus().String(), node.GetExportedBranch(), m.cfg.PlanPath)
	}
	return fmt.Sprintf("%s:none:%s", m.selectedRunID(), m.cfg.PlanPath)
}

func (m *Model) refreshInspectorContent() tea.Cmd {
	switch m.inspectorTab {
	case TabEvents:
		m.syncEventsViewport()
		return nil

	case TabLog:
		node := m.selectedNode()
		if node == nil || node.GetLastLogBlob() == "" {
			m.blobSHA = ""
			m.blobContent = "(no executor or oracle log blob for selected node)"
			m.viewport.SetContent(m.blobContent)
			return nil
		}
		if node.GetLastLogBlob() == m.blobSHA {
			m.viewport.SetContent(m.blobContent)
			return nil
		}
		return getBlobCmd(m.client, node.GetLastLogBlob())

	case TabDiffPlan:
		node := m.selectedNode()
		key := m.expectedDiffKey()
		if key == m.diffKey && m.diffContent != "" {
			m.viewport.SetContent(m.diffContent)
			return nil
		}
		return loadDiffOrPlanCmd(m.cfg.IsRemote, m.cfg.RepoDir, m.cfg.PlanPath, m.currentRun, node, key)
	}
	return nil
}

func (m *Model) syncEventsViewport() {
	if len(m.events) == 0 {
		m.viewport.SetContent("(waiting for run events...)")
		return
	}
	wasAtBottom := m.viewport.AtBottom()
	var b strings.Builder
	for _, ev := range m.events {
		fmt.Fprintf(&b, "[%d] %-18s %s\n", ev.GetSeq(), ev.GetType(), summarizeEventPayload(ev.GetPayloadJson()))
	}
	m.viewport.SetContent(b.String())
	if wasAtBottom {
		m.viewport.GotoBottom()
	}
}

func summarizeEventPayload(raw []byte) string {
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return string(raw)
	}
	var parts []string
	if v, ok := fields["node_id"].(string); ok && v != "" {
		parts = append(parts, "node="+v)
	}
	if v, ok := fields["attempt"].(float64); ok && v > 0 {
		parts = append(parts, fmt.Sprintf("att=%.0f", v))
	}
	if v, ok := fields["passed"].(bool); ok {
		parts = append(parts, fmt.Sprintf("passed=%v", v))
	}
	if v, ok := fields["cache_hit"].(bool); ok && v {
		parts = append(parts, "cache_hit=true")
	}
	if v, ok := fields["branch"].(string); ok && v != "" {
		parts = append(parts, "branch="+v)
	}
	if v, ok := fields["action"].(string); ok && v != "" {
		parts = append(parts, "action="+v)
	}
	if v, ok := fields["summary"].(string); ok && v != "" {
		firstLine := strings.SplitN(v, "\n", 2)[0]
		if len(firstLine) > 72 {
			firstLine = firstLine[:72] + "..."
		}
		parts = append(parts, firstLine)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "  ")
}

func (m *Model) resizeViewport() {
	lay := computeLayout(m.width, m.height)
	m.viewport.Width = lay.vpW
	m.viewport.Height = lay.vpH
	inputW := lay.modalW - 12
	if inputW > 56 {
		inputW = 56
	}
	if inputW < 20 {
		inputW = 20
	}
	m.textInput.Width = inputW
	m.specPathInput.Width = inputW
	m.planPathInput.Width = inputW
	m.adrPathInput.Width = inputW

	quickW := (lay.modalW - 6) - 16
	if quickW > 56 {
		quickW = 56
	}
	if quickW < 14 {
		quickW = 14
	}
	m.quickGoalInput.Width = quickW
	m.quickInputsInput.Width = quickW
	m.quickAllowWriteInput.Width = quickW
	m.quickOracleInput.Width = quickW
	m.quickImageInput.Width = quickW
}
