package tui

import (
	"context"
	"io"
	"os"
	"os/exec"

	tea "github.com/charmbracelet/bubbletea"
	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
	"github.com/faultysegment/cart/cartd/internal/rpc"
	"github.com/faultysegment/cart/cartd/internal/snapshot"
)

// Config configures the interactive cart TUI session.
type Config struct {
	RepoDir  string
	PlanPath string
	SpecPath string
	IsRemote bool
}

// FocusPane tracks which main pane currently receives navigation keys.
type FocusPane int

const (
	PaneRuns FocusPane = iota
	PaneNodes
	PaneInspector
)

// InspectorTab selects which detail view is rendered in the bottom inspector pane.
type InspectorTab int

const (
	TabEvents InspectorTab = iota
	TabLog
	TabDiffPlan
)

// ModalKind identifies the active modal dialog, if any.
type ModalKind int

const (
	ModalNone ModalKind = iota
	ModalAnalyze
	ModalSpecReview
	ModalPlan
	ModalRunPlan
	ModalQuickRun
	ModalPlanReview
	ModalRetryHint
	ModalCompleteIntervention
	ModalConfirmReject
	ModalApply
	ModalConfirmClean
	ModalDoctor
	ModalADRs
	ModalADRReview
	ModalADRPropose
)

// ExecFactory abstracts full-screen terminal handoff (tea.Exec) so TUI flows remain deterministically testable.
type ExecFactory interface {
	AttachPTY(sessionID string, onDone func(exitCode int, err error) tea.Msg) tea.Cmd
	EditFile(path string, onDone func(err error) tea.Msg) tea.Cmd
}

type applyBranchFunc func(ctx context.Context, repoDir, sourceBranch, targetBranch string, opts snapshot.ApplyOptions) (*snapshot.ApplyResult, error)

type ptyExecCommand struct {
	ctx       context.Context
	client    cartv1.CartServiceClient
	sessionID string
	stdin     io.Reader
	stdout    io.Writer
	stderr    io.Writer
	exitCode  int
}

func (c *ptyExecCommand) SetStdin(r io.Reader)  { c.stdin = r }
func (c *ptyExecCommand) SetStdout(w io.Writer) { c.stdout = w }
func (c *ptyExecCommand) SetStderr(w io.Writer) { c.stderr = w }

func (c *ptyExecCommand) Run() error {
	stdinFile, _ := c.stdin.(*os.File)
	if stdinFile == nil {
		stdinFile = os.Stdin
	}
	stdout := c.stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	code, err := rpc.AttachPTYInteractive(c.ctx, c.client, c.sessionID, stdinFile, stdout)
	c.exitCode = code
	return err
}

type defaultExecFactory struct {
	ctx    context.Context
	client cartv1.CartServiceClient
}

func (f *defaultExecFactory) AttachPTY(sessionID string, onDone func(int, error) tea.Msg) tea.Cmd {
	cmd := &ptyExecCommand{
		ctx:       f.ctx,
		client:    f.client,
		sessionID: sessionID,
	}
	return tea.Exec(cmd, func(err error) tea.Msg {
		return onDone(cmd.exitCode, err)
	})
}

func (f *defaultExecFactory) EditFile(path string, onDone func(error) tea.Msg) tea.Cmd {
	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		editor = "vi"
	}
	c := exec.Command(editor, path)
	return tea.ExecProcess(c, func(err error) tea.Msg {
		return onDone(err)
	})
}

// Internal Bubble Tea messages produced by async commands.
type runsLoadedMsg struct {
	runs []*cartv1.RunSummary
	err  error
}

type runDetailMsg struct {
	runID string
	resp  *cartv1.GetRunResponse
	err   error
}

type doctorLoadedMsg struct {
	harnesses []*cartv1.HarnessStatus
	sandbox   *cartv1.SandboxStatus
	err       error
}

type blobLoadedMsg struct {
	sha  string
	data string
	err  error
}

type diffLoadedMsg struct {
	key  string
	text string
}

type runEventMsg struct {
	runID  string
	subGen uint64
	event  *cartv1.RunEvent
	subCh  <-chan tea.Msg
}

type runStreamEndedMsg struct {
	runID string
	err   error
}

type analyzePTYStartedMsg struct {
	sessionID string
	specPath  string
	err       error
}

type analyzePTYExitedMsg struct {
	specPath string
	exitCode int
	err      error
}

type specEditorExitedMsg struct {
	specPath string
	err      error
}

type specLoadedMsg struct {
	specPath  string
	content   string
	gitStatus SpecGitStatus
	err       error
}

type specCommittedMsg struct {
	specPath  string
	relPath   string
	gitStatus SpecGitStatus
	err       error
}

type planPTYStartedMsg struct {
	sessionID string
	planPath  string
	err       error
}

type planPTYExitedMsg struct {
	planPath string
	exitCode int
	err      error
}

type editorExitedMsg struct {
	planPath string
	err      error
}

type planEvaluatedMsg struct {
	planPath string
	source   []byte
	resp     *cartv1.EvalPlanResponse
	err      error
}

type planSynthesizedMsg struct {
	resp *cartv1.SynthesizePlanResponse
	err  error
}

type planPreflightMsg struct {
	seq          uint64
	planPath     string
	includeDirty bool
	resp         *cartv1.PreflightPlanResponse
	err          error
}

type runStartedMsg struct {
	runID string
	err   error
}

type humanActionResultMsg struct {
	action    cartv1.HumanActionKind
	runID     string
	nodeID    string
	sessionID string
	detail    string
	err       error
}

type interventionPTYExitedMsg struct {
	runID     string
	nodeID    string
	sessionID string
	worktree  string
	exitCode  int
	err       error
}

type applyResultMsg struct {
	res *snapshot.ApplyResult
	err error
}

type cleanResultMsg struct {
	runID string
	err   error
}

type ackResultMsg struct {
	harness string
	err     error
}

type loginPTYStartedMsg struct {
	harness   string
	mode      cartv1.ExecutionMode
	sessionID string
	err       error
}

type loginPTYExitedMsg struct {
	harness string
	mode    cartv1.ExecutionMode
	err     error
}

type adrsLoadedMsg struct {
	adrs             []*cartv1.ADRInfo
	validationErrors []*cartv1.ADRValidationError
	err              error
}

type adrLoadedMsg struct {
	id      string
	info    *cartv1.ADRInfo
	content string
	err     error
}

type adrTransitionedMsg struct {
	id           string
	targetStatus cartv1.ADRStatus
	commit       bool
	resp         *cartv1.TransitionADRResponse
	err          error
}

type adrProposePTYStartedMsg struct {
	sessionID string
	adrPath   string
	err       error
}

type adrProposePTYExitedMsg struct {
	adrPath  string
	exitCode int
	err      error
}

type adrEditorExitedMsg struct {
	id      string
	adrPath string
	err     error
}
