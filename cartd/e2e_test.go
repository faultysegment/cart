package cartd_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
	"github.com/faultysegment/cart/cartd/internal/config"
	"github.com/faultysegment/cart/cartd/internal/engine"
	"github.com/faultysegment/cart/cartd/internal/ptymgr"
	"github.com/faultysegment/cart/cartd/internal/rpc"
	"github.com/faultysegment/cart/cartd/internal/runner"
	"github.com/faultysegment/cart/cartd/internal/snapshot"
	"github.com/faultysegment/cart/cartd/internal/store"
	"github.com/faultysegment/cart/cartd/internal/tui"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func runBin(t *testing.T, dir string, env []string, bin string, args ...string) string {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v failed: %v\n%s", bin, args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func runBinSeparate(t *testing.T, dir string, env []string, bin string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.String(), stderr.String(), 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return stdout.String(), stderr.String(), exitErr.ExitCode()
	}
	t.Fatalf("%s %v failed to execute: %v\nstdout:\n%s\nstderr:\n%s", bin, args, err, stdout.String(), stderr.String())
	return "", "", -1
}

func waitForDaemonSocket(t *testing.T, sockPath string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.DialTimeout("unix", sockPath, 50*time.Millisecond); err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for cartd unix socket %q", sockPath)
}

func TestEndToEndPrototypeWorkflow(t *testing.T) {
	// Build both pure-Go CGO_ENABLED=0 binaries into temp dir.
	binDir := t.TempDir()
	cartdBin := filepath.Join(binDir, "cartd")
	cartBin := filepath.Join(binDir, "cart")

	buildEnv := []string{"CGO_ENABLED=0", "GOPROXY=off"}
	runBin(t, ".", buildEnv, "go", "build", "-o", cartdBin, "./cmd/cartd")
	runBin(t, ".", buildEnv, "go", "build", "-o", cartBin, "./cmd/cart")

	// Prepare isolated repo, state dir, config, and deterministic mock script.
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	stateDir := filepath.Join(tmp, "state")
	sockPath := filepath.Join(tmp, "cartd.sock")
	cfgPath := filepath.Join(tmp, "config.json")
	counterFile := filepath.Join(tmp, "mock-calls.log")

	for _, sub := range []string{"pkg/auth", "pkg/billing", "cmd/app"} {
		if err := os.MkdirAll(filepath.Join(repoDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, sub, "init.txt"), []byte("base\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runBin(t, repoDir, nil, "git", "init", "-b", "main")
	runBin(t, repoDir, nil, "git", "add", "-A")
	runBin(t, repoDir, nil, "git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init")

	// Deterministic mock script:
	// - On node "auth" attempt 1: violates allow_write by touching pkg/billing/illegal.txt (triggers retry!)
	// - On node "auth" attempt 2: writes pkg/auth/token.txt cleanly
	// - On node "billing": writes pkg/billing/invoice.txt cleanly
	// - On node "wire": writes cmd/app/wired.txt cleanly
	mockScript := `
prompt="$1"
echo "$prompt" | head -n 1 >> "` + counterFile + `"
if echo "$prompt" | grep -q "Node: auth (attempt 1)"; then
  echo "oops" > pkg/billing/illegal.txt
elif echo "$prompt" | grep -q "Node: auth"; then
  echo "auth-ok" > pkg/auth/token.txt
elif echo "$prompt" | grep -q "Node: billing"; then
  echo "billing-ok" > pkg/billing/invoice.txt
elif echo "$prompt" | grep -q "Node: wire"; then
  echo "$prompt" | grep "Goal:" > cmd/app/wired.txt
fi
`
	daemonEnv := []string{
		"CART_MOCK_CMD=" + mockScript,
		"PATH=" + binDir + ":" + os.Getenv("PATH"),
	}
	cliEnv := []string{
		"CART_SOCKET=" + sockPath,
		"CART_CONFIG=" + cfgPath,
		"CART_STATE_DIR=" + stateDir,
		"CART_MOCK_CMD=" + mockScript,
		"CART_DAEMON_BIN=" + cartdBin,
	}

	// Start cartd explicitly in background so test owns shutdown cleanly.
	daemonCmd := exec.Command(cartdBin, "--socket", sockPath, "--state-dir", stateDir, "--config", cfgPath)
	daemonCmd.Env = append(os.Environ(), daemonEnv...)
	if err := daemonCmd.Start(); err != nil {
		t.Fatalf("start cartd: %v", err)
	}
	defer func() {
		_ = daemonCmd.Process.Signal(os.Interrupt)
		_, _ = daemonCmd.Process.Wait()
	}()

	// Wait for Unix socket to accept connections.
	waitForDaemonSocket(t, sockPath)

	// 1. Doctor & Ack
	docOut := runBin(t, repoDir, cliEnv, cartBin, "doctor")
	if !strings.Contains(docOut, "agy") || !strings.Contains(docOut, "claude") || !strings.Contains(docOut, "mock") {
		t.Fatalf("unexpected doctor output:\n%s", docOut)
	}
	runBin(t, repoDir, cliEnv, cartBin, "ack", "agy")

	// 2. Write & eval plan.star
	planFile := filepath.Join(tmp, "plan.star")
	planV1 := `
def plan(root):
    auth = node(
        id = "auth",
        base = root,
        goal = "implement auth",
        inputs = ["pkg/auth/**"],
        allow_write = ["pkg/auth/**"],
        executor = "mock",
        oracle = hermetic(cmd("test -f pkg/auth/token.txt"), toolchain = ["echo v1"]),
        retries = 2,
        mode = "unisolated",
    )
    billing = node(
        id = "billing",
        base = root,
        goal = "implement billing",
        inputs = ["pkg/billing/**"],
        allow_write = ["pkg/billing/**"],
        executor = "mock",
        oracle = hermetic(cmd("test -f pkg/billing/invoice.txt"), toolchain = ["echo v1"]),
        retries = 1,
        mode = "unisolated",
    )
    joined = join(auth, billing)
    reviewed = gate(
        id = "review-join",
        base = joined,
        prompt = "Review auth + billing before wiring",
        inspect = ["pkg/auth/**", "pkg/billing/**"],
    )
    return node(
        id = "wire",
        base = reviewed,
        goal = "wire v1",
        inputs = ["cmd/app/**", "pkg/auth/**", "pkg/billing/**"],
        allow_write = ["cmd/app/**"],
        executor = "mock",
        oracle = cmd("test -f cmd/app/wired.txt"),
        retries = 1,
        mode = "unisolated",
    )
`
	if err := os.WriteFile(planFile, []byte(planV1), 0o644); err != nil {
		t.Fatal(err)
	}
	evalOut := runBin(t, repoDir, cliEnv, cartBin, "eval", planFile)
	if !strings.Contains(evalOut, "Graph Digest:") || !strings.Contains(evalOut, "review-join") {
		t.Fatalf("unexpected eval output:\n%s", evalOut)
	}

	// 3. Run plan (async / returns runID) -> reaches gate -> approve gate -> completes!
	runOut := runBin(t, repoDir, cliEnv, cartBin, "run", "--approve", planFile)
	var runID string
	for _, line := range strings.Split(runOut, "\n") {
		if strings.HasPrefix(line, "run_id=") {
			runID = strings.TrimSpace(strings.TrimPrefix(line, "run_id="))
		}
	}
	if runID == "" {
		t.Fatalf("could not parse run_id from:\n%s", runOut)
	}

	// Wait until gate reaches awaiting_human.
	gateDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(gateDeadline) {
		stOut := runBin(t, repoDir, cliEnv, cartBin, "status", runID)
		if strings.Contains(stOut, "review-join") && strings.Contains(stOut, "AWAITING_HUMAN") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	stGate := runBin(t, repoDir, cliEnv, cartBin, "status", runID)
	if !strings.Contains(stGate, "AWAITING_HUMAN") {
		t.Fatalf("expected gate awaiting human, got:\n%s", stGate)
	}

	// Approve gate and wait for completion.
	runBin(t, repoDir, cliEnv, cartBin, "approve", runID, "review-join")
	doneDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(doneDeadline) {
		stOut := runBin(t, repoDir, cliEnv, cartBin, "status", runID)
		if strings.Contains(stOut, "RUN_STATUS_COMPLETED") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	stDone := runBin(t, repoDir, cliEnv, cartBin, "status", runID)
	if !strings.Contains(stDone, "RUN_STATUS_COMPLETED") {
		t.Fatalf("expected completed run, got:\n%s", stDone)
	}

	// 4. Verify exported per-step branches exist and user's main branch & working tree are untouched.
	finalBranch := "cart/" + runID + "/wire"
	if got := runBin(t, repoDir, nil, "git", "show", finalBranch+":pkg/auth/token.txt"); got != "auth-ok" {
		t.Fatalf("final branch missing auth file: %q", got)
	}
	if got := runBin(t, repoDir, nil, "git", "show", finalBranch+":pkg/billing/invoice.txt"); got != "billing-ok" {
		t.Fatalf("final branch missing billing file: %q", got)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "pkg", "auth", "token.txt")); err == nil {
		t.Fatal("user working tree was mutated!")
	}

	// Verify `cart logs <run-id> --jsonl` outputs valid JSONL.
	jsonlOut := runBin(t, repoDir, cliEnv, cartBin, "logs", "--jsonl", runID)
	lines := strings.Split(strings.TrimSpace(jsonlOut), "\n")
	if len(lines) < 5 {
		t.Fatalf("expected >=5 JSONL events, got %d:\n%s", len(lines), jsonlOut)
	}
	for _, line := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("invalid JSONL line %q: %v", line, err)
		}
	}

	// Count mock calls before prefix replay (expected: auth attempt1 + auth attempt2 + billing + wire = 4).
	callsBeforeRaw, _ := os.ReadFile(counterFile)
	callsBefore := len(strings.Split(strings.TrimSpace(string(callsBeforeRaw)), "\n"))
	if callsBefore != 4 {
		t.Fatalf("expected 4 mock invocations in run 1 (including 1 retry), got %d:\n%s", callsBefore, string(callsBeforeRaw))
	}

	// 5. Edit tail (`wire v2`) and re-run -> auth and billing MUST replay from Run Log with 0 new invocations!
	planV2 := strings.Replace(planV1, "wire v1", "wire v2", 1)
	if err := os.WriteFile(planFile, []byte(planV2), 0o644); err != nil {
		t.Fatal(err)
	}
	runOut2 := runBin(t, repoDir, cliEnv, cartBin, "run", "--approve", planFile)
	var runID2 string
	for _, line := range strings.Split(runOut2, "\n") {
		if strings.HasPrefix(line, "run_id=") {
			runID2 = strings.TrimSpace(strings.TrimPrefix(line, "run_id="))
		}
	}
	gateDeadline2 := time.Now().Add(10 * time.Second)
	for time.Now().Before(gateDeadline2) {
		stOut := runBin(t, repoDir, cliEnv, cartBin, "status", runID2)
		if strings.Contains(stOut, "AWAITING_HUMAN") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	runBin(t, repoDir, cliEnv, cartBin, "approve", runID2, "review-join")
	doneDeadline2 := time.Now().Add(10 * time.Second)
	for time.Now().Before(doneDeadline2) {
		stOut := runBin(t, repoDir, cliEnv, cartBin, "status", runID2)
		if strings.Contains(stOut, "RUN_STATUS_COMPLETED") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	callsAfterRaw, _ := os.ReadFile(counterFile)
	callsAfter := len(strings.Split(strings.TrimSpace(string(callsAfterRaw)), "\n"))
	if callsAfter != 5 {
		t.Fatalf("expected exactly 1 new mock call (wire v2) after prefix replay, got total %d (was %d):\n%s",
			callsAfter, callsBefore, string(callsAfterRaw))
	}

	// 6. Clean exported branches.
	runBin(t, repoDir, cliEnv, cartBin, "clean", runID)
	if rem := runBin(t, repoDir, nil, "git", "branch", "--list", "cart/"+runID+"/*"); rem != "" {
		t.Fatalf("expected run 1 branches removed, still found: %q", rem)
	}
}

func TestEndToEndTUIPlanningAndGateApproval(t *testing.T) {
	binDir := t.TempDir()
	cartdBin := filepath.Join(binDir, "cartd")
	cartBin := filepath.Join(binDir, "cart")

	buildCartd := exec.Command("go", "build", "-o", cartdBin, "./cmd/cartd")
	buildCartd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCartd.CombinedOutput(); err != nil {
		t.Fatalf("build cartd: %v\n%s", err, string(out))
	}
	buildCart := exec.Command("go", "build", "-o", cartBin, "./cmd/cart")
	buildCart.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCart.CombinedOutput(); err != nil {
		t.Fatalf("build cart: %v\n%s", err, string(out))
	}

	// Verify `cart help` exposes `cart tui`.
	helpOut := runBin(t, binDir, nil, cartBin, "help")
	if !strings.Contains(helpOut, "cart tui") {
		t.Fatalf("expected `cart help` to list `cart tui`, got:\n%s", helpOut)
	}

	// Prepare test Git repo.
	repoDir := filepath.Join(t.TempDir(), "tui-repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runBin(t, repoDir, nil, "git", "init", "-b", "main")
	runBin(t, repoDir, nil, "git", "add", "-A")
	runBin(t, repoDir, nil, "git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init")

	stateDir := filepath.Join(t.TempDir(), "state")
	sockPath := filepath.Join(t.TempDir(), "cartd.sock")
	cfgPath := filepath.Join(t.TempDir(), "config.json")

	planScript := `cat <<'EOF' > plan.star
def plan(root):
    step = node(
        id="draft-doc",
        base=root,
        goal="write tui doc",
        inputs=["README.md"],
        allow_write=["README.md"],
        executor="mock",
        oracle=hermetic(cmd("grep -q 'tui-generated' README.md")),
        retries=0,
        mode="unisolated",
    )
    return gate(id="review-doc", base=step, prompt="Review README.md", inspect=["README.md"])
EOF
printf 'planned ok\n'
`
	execScript := `echo "tui-generated" >> README.md`

	daemonCmd := exec.Command(cartdBin, "--socket", sockPath, "--state-dir", stateDir, "--config", cfgPath)
	daemonCmd.Env = append(os.Environ(),
		"CART_MOCK_PLAN_CMD="+planScript,
		"CART_MOCK_CMD="+execScript,
	)
	if err := daemonCmd.Start(); err != nil {
		t.Fatalf("start cartd: %v", err)
	}
	defer func() {
		_ = daemonCmd.Process.Kill()
		_, _ = daemonCmd.Process.Wait()
	}()

	waitForDaemonSocket(t, sockPath)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client, conn, err := rpc.DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer conn.Close()

	// 1. Run planning PTY through cartd (writes plan.star into repoDir).
	planSess, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:     cartv1.PTYKind_PTY_KIND_PLANNING,
		Harness:  "mock",
		RepoDir:  repoDir,
		Rows:     24,
		Cols:     80,
		Prompt:   "write tui doc",
		PlanPath: "plan.star",
	})
	if err != nil {
		t.Fatalf("StartPTY(PLANNING): %v", err)
	}
	rPipe, wPipe, _ := os.Pipe()
	_ = wPipe.Close()
	defer rPipe.Close()
	var planOut bytes.Buffer
	code, err := rpc.AttachPTYInteractive(ctx, client, planSess.SessionId, rPipe, &planOut)
	if err != nil || code != 0 || !strings.Contains(planOut.String(), "planned ok") {
		t.Fatalf("AttachPTYInteractive(PLANNING): code=%d err=%v out=%q", code, err, planOut.String())
	}

	// 2. Drive tui.Model against live cartd: evaluate & approve plan.star -> wait for gate -> approve gate.
	planBytes, err := os.ReadFile(filepath.Join(repoDir, "plan.star"))
	if err != nil {
		t.Fatalf("planner did not write plan.star: %v", err)
	}
	evalResp, err := client.EvalPlan(ctx, &cartv1.EvalPlanRequest{Filename: "plan.star", Source: planBytes})
	if err != nil {
		t.Fatalf("EvalPlan: %v", err)
	}
	startResp, err := client.ApproveAndStartRun(ctx, &cartv1.ApproveAndStartRunRequest{
		RepoDir:        repoDir,
		Filename:       "plan.star",
		Source:         planBytes,
		ExpectedDigest: evalResp.GetGraph().GetDigest(),
	})
	if err != nil {
		t.Fatalf("ApproveAndStartRun: %v", err)
	}
	runID := startResp.GetRunId()

	// Wait for gate review-doc to reach AWAITING_HUMAN.
	gateDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(gateDeadline) {
		r, gerr := client.GetRun(ctx, &cartv1.GetRunRequest{RunId: runID})
		if gerr == nil && len(r.GetNodes()) == 2 && r.GetNodes()[1].GetStatus() == cartv1.NodeStatus_NODE_STATUS_AWAITING_HUMAN {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Instantiate live TUI Model, load run, move to gate node, press 'a' to approve!
	m := tui.NewModel(client, tui.Config{RepoDir: repoDir, PlanPath: "plan.star"})
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})

	// Execute Init commands (ListRuns + Doctor) synchronously until currentRun loads.
	drain := func(cmd tea.Cmd) {
		q := []tea.Cmd{cmd}
		for steps := 0; len(q) > 0 && steps < 16; steps++ {
			c := q[0]
			q = q[1:]
			if c == nil {
				continue
			}
			// Run with a short timeout guard so blocking event stream wait doesn't stall test.
			ch := make(chan tea.Msg, 1)
			go func(fn tea.Cmd) { ch <- fn() }(c)
			select {
			case msg := <-ch:
				if msg == nil {
					continue
				}
				if batch, ok := msg.(tea.BatchMsg); ok {
					q = append(q, batch...)
					continue
				}
				_, next := m.Update(msg)
				if next != nil {
					q = append(q, next)
				}
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	drain(m.Init())

	// Focus Nodes pane, move to review-doc (2nd node), press 'a' to approve gate.
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyDown})
	_, approveCmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")})
	drain(approveCmd)
	if v := m.View(); !strings.Contains(v, "draft-doc") {
		t.Fatalf("expected TUI View to render draft-doc node, got:\n%s", v)
	}

	// Wait for run completion and apply to new branch feat/tui-e2e.
	var finalBranch string
	doneDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(doneDeadline) {
		r, gerr := client.GetRun(ctx, &cartv1.GetRunRequest{RunId: runID})
		if gerr == nil && r.GetSummary().GetStatus() == cartv1.RunStatus_RUN_STATUS_COMPLETED {
			finalBranch = r.GetSummary().GetFinalBranch()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if finalBranch == "" {
		t.Fatalf("run %q did not complete after TUI gate approval", runID)
	}
	res, err := snapshot.ApplyBranch(ctx, repoDir, finalBranch, "feat/tui-e2e", snapshot.ApplyOptions{})
	if err != nil || res.Action != "created" {
		t.Fatalf("ApplyBranch(feat/tui-e2e): res=%+v err=%v", res, err)
	}
	if got := runBin(t, repoDir, nil, "git", "show", "feat/tui-e2e:README.md"); !strings.Contains(got, "tui-generated") {
		t.Fatalf("applied branch missing tui-generated content: %q", got)
	}
}

type tuiSyncMsg struct {
	done chan struct{}
}

type observableTUIModel struct {
	inner *tui.Model
	mu    sync.Mutex
	view  string
}

func (o *observableTUIModel) Init() tea.Cmd {
	return o.inner.Init()
}

func (o *observableTUIModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if s, ok := msg.(tuiSyncMsg); ok {
		v := o.inner.View()
		o.mu.Lock()
		o.view = v
		o.mu.Unlock()
		close(s.done)
		return o, nil
	}
	_, cmd := o.inner.Update(msg)
	v := o.inner.View()
	o.mu.Lock()
	o.view = v
	o.mu.Unlock()
	return o, cmd
}

func (o *observableTUIModel) View() string {
	return o.inner.View()
}

func (o *observableTUIModel) SnapshotView() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.view
}

type recordedPreflightCall struct {
	req  *cartv1.PreflightPlanRequest
	resp *cartv1.PreflightPlanResponse
	err  error
}

type recordedApproveCall struct {
	req  *cartv1.ApproveAndStartRunRequest
	resp *cartv1.ApproveAndStartRunResponse
	err  error
}

type recordingCartClient struct {
	cartv1.CartServiceClient
	mu             sync.Mutex
	startPTYReqs   []*cartv1.StartPTYRequest
	preflightCalls []recordedPreflightCall
	approveCalls   []recordedApproveCall
	doctorDone     chan struct{}
	doctorOnce     sync.Once
}

func (c *recordingCartClient) Doctor(ctx context.Context, req *cartv1.DoctorRequest, opts ...grpc.CallOption) (*cartv1.DoctorResponse, error) {
	resp, err := c.CartServiceClient.Doctor(ctx, req, opts...)
	c.doctorOnce.Do(func() { close(c.doctorDone) })
	return resp, err
}

func (c *recordingCartClient) StartPTY(ctx context.Context, req *cartv1.StartPTYRequest, opts ...grpc.CallOption) (*cartv1.StartPTYResponse, error) {
	c.mu.Lock()
	c.startPTYReqs = append(c.startPTYReqs, &cartv1.StartPTYRequest{
		Kind:     req.GetKind(),
		Harness:  req.GetHarness(),
		RunId:    req.GetRunId(),
		NodeId:   req.GetNodeId(),
		RepoDir:  req.GetRepoDir(),
		Rows:     req.GetRows(),
		Cols:     req.GetCols(),
		Prompt:   req.GetPrompt(),
		PlanPath: req.GetPlanPath(),
		SpecPath: req.GetSpecPath(),
	})
	c.mu.Unlock()
	return c.CartServiceClient.StartPTY(ctx, req, opts...)
}

func (c *recordingCartClient) PreflightPlan(ctx context.Context, req *cartv1.PreflightPlanRequest, opts ...grpc.CallOption) (*cartv1.PreflightPlanResponse, error) {
	resp, err := c.CartServiceClient.PreflightPlan(ctx, req, opts...)
	c.mu.Lock()
	c.preflightCalls = append(c.preflightCalls, recordedPreflightCall{
		req: &cartv1.PreflightPlanRequest{
			RepoDir:      req.GetRepoDir(),
			Filename:     req.GetFilename(),
			Source:       append([]byte(nil), req.GetSource()...),
			IncludeDirty: req.GetIncludeDirty(),
		},
		resp: resp,
		err:  err,
	})
	c.mu.Unlock()
	return resp, err
}

func (c *recordingCartClient) ApproveAndStartRun(ctx context.Context, req *cartv1.ApproveAndStartRunRequest, opts ...grpc.CallOption) (*cartv1.ApproveAndStartRunResponse, error) {
	resp, err := c.CartServiceClient.ApproveAndStartRun(ctx, req, opts...)
	c.mu.Lock()
	c.approveCalls = append(c.approveCalls, recordedApproveCall{
		req: &cartv1.ApproveAndStartRunRequest{
			RepoDir:        req.GetRepoDir(),
			Filename:       req.GetFilename(),
			Source:         append([]byte(nil), req.GetSource()...),
			ExpectedDigest: req.GetExpectedDigest(),
			IncludeDirty:   req.GetIncludeDirty(),
			Revalidate:     req.GetRevalidate(),
		},
		resp: resp,
		err:  err,
	})
	c.mu.Unlock()
	return resp, err
}

func (c *recordingCartClient) recordedStartPTY() []*cartv1.StartPTYRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*cartv1.StartPTYRequest(nil), c.startPTYReqs...)
}

func (c *recordingCartClient) recordedPreflights() []recordedPreflightCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]recordedPreflightCall(nil), c.preflightCalls...)
}

func (c *recordingCartClient) recordedApproves() []recordedApproveCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]recordedApproveCall(nil), c.approveCalls...)
}

func TestAnalysisToPlanningEndToEnd(t *testing.T) {
	binDir := t.TempDir()
	cartdBin := filepath.Join(binDir, "cartd")
	cartBin := filepath.Join(binDir, "cart")

	buildEnv := []string{"CGO_ENABLED=0", "GOPROXY=off"}
	runBin(t, ".", buildEnv, "go", "build", "-o", cartdBin, "./cmd/cartd")
	runBin(t, ".", buildEnv, "go", "build", "-o", cartBin, "./cmd/cart")

	// (c) Verify CLI help & --help output document --spec and the new subcommands.
	helpOut := runBin(t, binDir, nil, cartBin, "help")
	for _, want := range []string{
		"cart tui [--repo <dir>] [--plan <path>] [--spec <path>]",
		"cart analyze",
		"cart plan",
	} {
		if !strings.Contains(helpOut, want) {
			t.Fatalf("expected `cart help` to contain %q, got:\n%s", want, helpOut)
		}
	}
	for _, sub := range []string{"analyze", "plan", "tui"} {
		subHelp := runBin(t, binDir, nil, cartBin, sub, "--help")
		if !strings.Contains(subHelp, "--spec") {
			t.Fatalf("expected `cart %s --help` to document --spec, got:\n%s", sub, subHelp)
		}
	}

	// Prepare isolated Git repository and daemon temp files.
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "analysis-repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runBin(t, repoDir, nil, "git", "init", "-b", "main")
	runBin(t, repoDir, nil, "git", "add", "-A")
	runBin(t, repoDir, nil, "git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init")

	stateDir := filepath.Join(tmp, "state")
	sockPath := filepath.Join(tmp, "cartd.sock")
	cfgPath := filepath.Join(tmp, "config.json")
	analysisPromptFile := filepath.Join(tmp, "analysis-prompt.txt")
	cliPlanPromptFile := filepath.Join(tmp, "cli-plan-prompt.txt")
	tuiPlanPromptFile := filepath.Join(tmp, "tui-plan-prompt.txt")

	mockPlanScript := `
prompt="$1"
if printf '%s' "$prompt" | grep -q 'grill-with-doc'; then
  printf '%s' "$prompt" > "` + analysisPromptFile + `"
  cat <<'EOF' > design.md
# Feature Design Specification

## Goal
Add the requested feature to README.md.

## Acceptance Criteria
- README.md contains feature-complete.
EOF
  printf 'analysis ok\n'
elif printf '%s' "$prompt" | grep -q 'cli-plan.star'; then
  printf '%s' "$prompt" > "` + cliPlanPromptFile + `"
  test -f design.md
  cat <<'EOF' > cli-plan.star
def plan(root):
    return node(
        id="cli-feature",
        base=root,
        goal="implement feature from design.md via cli",
        inputs=["README.md", "design.md"],
        allow_write=["README.md"],
        executor="mock",
        oracle=hermetic(cmd("grep -q 'feature-complete' README.md")),
        retries=0,
        mode="unisolated",
    )
EOF
  printf 'cli planning ok\n'
elif printf '%s' "$prompt" | grep -q 'Approved specification:'; then
  printf '%s' "$prompt" > "` + tuiPlanPromptFile + `"
  test -f design.md
  cat <<'EOF' > plan.star
def plan(root):
    return node(
        id="implement-feature",
        base=root,
        goal="implement feature from design.md",
        inputs=["README.md", "design.md"],
        allow_write=["README.md"],
        executor="mock",
        oracle=hermetic(cmd("grep -q 'feature-complete' README.md")),
        retries=0,
        mode="unisolated",
    )
EOF
  printf 'tui planning ok\n'
else
  printf 'unexpected prompt: %s\n' "$prompt" >&2
  exit 1
fi
`

	daemonCmd := exec.Command(cartdBin, "--socket", sockPath, "--state-dir", stateDir, "--config", cfgPath)
	daemonCmd.Env = append(os.Environ(),
		"SHELL=/bin/sh",
		"CART_MOCK_PLAN_CMD="+mockPlanScript,
	)
	if err := daemonCmd.Start(); err != nil {
		t.Fatalf("start cartd: %v", err)
	}
	defer func() {
		_ = daemonCmd.Process.Signal(os.Interrupt)
		_, _ = daemonCmd.Process.Wait()
	}()

	waitForDaemonSocket(t, sockPath)

	cliEnv := []string{
		"CART_SOCKET=" + sockPath,
		"CART_CONFIG=" + cfgPath,
		"CART_STATE_DIR=" + stateDir,
		"CART_DAEMON_BIN=" + cartdBin,
	}

	// (a) Run `cart analyze --harness mock --spec design.md --repo <dir> "add feature"` via real CLI binary.
	analyzeOut := runBin(t, tmp, cliEnv, cartBin, "analyze", "--harness", "mock", "--spec", "design.md", "--repo", repoDir, "add feature")
	if !strings.Contains(analyzeOut, "analysis ok") {
		t.Fatalf("expected `cart analyze` output to contain 'analysis ok', got:\n%s", analyzeOut)
	}
	analysisPromptRaw, err := os.ReadFile(analysisPromptFile)
	if err != nil {
		t.Fatalf("read captured analysis prompt: %v", err)
	}
	analysisPrompt := string(analysisPromptRaw)
	for _, want := range []string{"grill-with-doc", "design.md", "add feature"} {
		if !strings.Contains(analysisPrompt, want) {
			t.Fatalf("expected analysis prompt to contain %q, got:\n%s", want, analysisPrompt)
		}
	}
	specRaw, err := os.ReadFile(filepath.Join(repoDir, "design.md"))
	if err != nil {
		t.Fatalf("expected analysis session to write design.md: %v", err)
	}
	if !strings.Contains(string(specRaw), "# Feature Design Specification") {
		t.Fatalf("unexpected design.md contents:\n%s", string(specRaw))
	}

	// Also exercise `cart plan` CLI subcommand with --spec and verify its generated plan passes `cart eval`.
	cliPlanOut := runBin(t, tmp, cliEnv, cartBin, "plan", "--harness", "mock", "--plan", "cli-plan.star", "--spec", "design.md", "--repo", repoDir, "draft cli plan")
	if !strings.Contains(cliPlanOut, "cli planning ok") {
		t.Fatalf("expected `cart plan` output to contain 'cli planning ok', got:\n%s", cliPlanOut)
	}
	cliPlanPromptRaw, err := os.ReadFile(cliPlanPromptFile)
	if err != nil {
		t.Fatalf("read captured cli plan prompt: %v", err)
	}
	for _, want := range []string{"Approved specification:", "design.md", "cli-plan.star", "draft cli plan"} {
		if !strings.Contains(string(cliPlanPromptRaw), want) {
			t.Fatalf("expected cli plan prompt to contain %q, got:\n%s", want, string(cliPlanPromptRaw))
		}
	}
	cliEvalOut := runBin(t, tmp, cliEnv, cartBin, "eval", filepath.Join(repoDir, "cli-plan.star"))
	if !strings.Contains(cliEvalOut, "Graph Digest:") || !strings.Contains(cliEvalOut, "cli-feature") {
		t.Fatalf("unexpected `cart eval cli-plan.star` output:\n%s", cliEvalOut)
	}

	// Verify `--harness shell` and relative `--repo .` resolve against the CLI cwd and spawn $SHELL cleanly.
	shellCmd := exec.Command(cartBin, "analyze", "--harness", "shell", "--repo", ".")
	shellCmd.Dir = repoDir
	shellCmd.Env = append(os.Environ(), cliEnv...)
	shellCmd.Stdin = strings.NewReader("printf 'SHELL_%s PWD=%s\\n' READY \"$PWD\"; exit\n")
	shellOut, err := shellCmd.CombinedOutput()
	if err != nil || !strings.Contains(string(shellOut), "SHELL_READY") || !strings.Contains(string(shellOut), "PWD="+repoDir) {
		t.Fatalf("expected `cart analyze --harness shell --repo .` to spawn $SHELL in %q: err=%v out=%q", repoDir, err, string(shellOut))
	}

	// Verify invalid harness returns a clean error instead of spawning a PTY.
	badHarnessCmd := exec.Command(cartBin, "analyze", "--harness", "nonexistent-harness", "--repo", repoDir)
	badHarnessCmd.Dir = tmp
	badHarnessCmd.Env = append(os.Environ(), cliEnv...)
	badOut, badErr := badHarnessCmd.CombinedOutput()
	if badErr == nil || !strings.Contains(string(badOut), "unknown harness adapter") {
		t.Fatalf("expected invalid harness error for `cart analyze --harness nonexistent-harness`, err=%v out=%q", badErr, string(badOut))
	}

	// Verify Doctor fallback when no non-mock harness is ready falls back cleanly to $SHELL with a stderr notice.
	noReadyTmp := t.TempDir()
	noReadySock := filepath.Join(noReadyTmp, "cartd.sock")
	noReadyState := filepath.Join(noReadyTmp, "state")
	noReadyCfg := filepath.Join(noReadyTmp, "config.json")
	noReadyCfgJSON := `{"socket_path":"` + noReadySock + `","state_dir":"` + noReadyState + `","harnesses":{"agy":{"name":"agy","binary":"/nonexistent/agy","max_concurrency":1},"claude":{"name":"claude","binary":"/nonexistent/claude","max_concurrency":1},"mock":{"name":"mock","binary":"mock","max_concurrency":1,"risk_acked":true}}}`
	if err := os.WriteFile(noReadyCfg, []byte(noReadyCfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	noReadyDaemon := exec.Command(cartdBin, "--socket", noReadySock, "--state-dir", noReadyState, "--config", noReadyCfg)
	noReadyDaemon.Env = append(os.Environ(), "SHELL=/bin/sh")
	if err := noReadyDaemon.Start(); err != nil {
		t.Fatalf("start no-ready cartd: %v", err)
	}
	defer func() {
		_ = noReadyDaemon.Process.Signal(os.Interrupt)
		_, _ = noReadyDaemon.Process.Wait()
	}()
	waitForDaemonSocket(t, noReadySock)
	fallbackCmd := exec.Command(cartBin, "analyze", "--repo", repoDir)
	fallbackCmd.Dir = tmp
	fallbackCmd.Env = append(os.Environ(),
		"CART_SOCKET="+noReadySock,
		"CART_CONFIG="+noReadyCfg,
		"CART_STATE_DIR="+noReadyState,
		"CART_DAEMON_BIN="+cartdBin,
	)
	fallbackCmd.Stdin = strings.NewReader("printf 'DOCTOR_FALLBACK_%s\\n' OK; exit\n")
	fallbackOut, fallbackErr := fallbackCmd.CombinedOutput()
	if fallbackErr != nil || !strings.Contains(string(fallbackOut), "DOCTOR_FALLBACK_OK") || !strings.Contains(string(fallbackOut), "falling back to $SHELL") {
		t.Fatalf("expected Doctor fallback to $SHELL when no ready harness exists: err=%v out=%q", fallbackErr, string(fallbackOut))
	}

	// (b) Drive live tui.Model against cartd:
	//     ModalAnalyze -> StartPTY(ANALYSIS) -> ModalSpecReview (design.md) -> [Enter] Proceed to Plan ->
	//     ModalPlan -> StartPTY(PLANNING) -> ModalPlanReview (EvalPlan of plan.star).
	if err := os.Remove(filepath.Join(repoDir, "design.md")); err != nil {
		t.Fatalf("remove design.md before TUI analysis pass: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rawClient, conn, err := rpc.DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer conn.Close()

	recClient := &recordingCartClient{
		CartServiceClient: rawClient,
		doctorDone:        make(chan struct{}),
	}
	m := tui.NewModel(recClient, tui.Config{
		RepoDir:  repoDir,
		PlanPath: "plan.star",
		SpecPath: "design.md",
	})
	obs := &observableTUIModel{inner: m}

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer inR.Close()
	defer inW.Close()

	prog := tea.NewProgram(obs, tea.WithInput(inR), tea.WithOutput(io.Discard))
	progErrCh := make(chan error, 1)
	go func() {
		_, runErr := prog.Run()
		progErrCh <- runErr
	}()

	sendSync := func(msg tea.Msg) {
		t.Helper()
		prog.Send(msg)
		done := make(chan struct{})
		prog.Send(tuiSyncMsg{done: done})
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for TUI to process message %T", msg)
		}
	}
	waitView := func(substrs ...string) string {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			v := obs.SnapshotView()
			ok := true
			for _, s := range substrs {
				if !strings.Contains(v, s) {
					ok = false
					break
				}
			}
			if ok {
				return v
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for TUI view containing %v; last view:\n%s", substrs, obs.SnapshotView())
		return ""
	}

	select {
	case <-recClient.doctorDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for TUI Init Doctor RPC")
	}

	sendSync(tea.WindowSizeMsg{Width: 120, Height: 36})

	// Open ModalAnalyze (`s`), move to harness picker (Tab x2), select `< mock >`, launch analysis PTY.
	sendSync(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("s")})
	waitView("Analyze & Write Spec", "design.md")
	sendSync(tea.KeyMsg{Type: tea.KeyTab})
	sendSync(tea.KeyMsg{Type: tea.KeyTab})
	for i := 0; i < 6 && !strings.Contains(obs.SnapshotView(), "< mock >"); i++ {
		sendSync(tea.KeyMsg{Type: tea.KeyRight})
	}
	if !strings.Contains(obs.SnapshotView(), "< mock >") {
		t.Fatalf("could not select mock harness in ModalAnalyze:\n%s", obs.SnapshotView())
	}
	prog.Send(tea.KeyMsg{Type: tea.KeyEnter})

	// Wait for analysis PTY to finish writing design.md and land in ModalSpecReview.
	waitView("Spec Review: design.md", "# Feature Design Specification", "Proceed to Plan")

	// Press [Enter] in ModalSpecReview -> Proceed to Plan (ModalPlan pre-filled with design.md).
	sendSync(tea.KeyMsg{Type: tea.KeyEnter})
	waitView("Plan with LLM", "design.md")

	// Ensure `< mock >` harness is selected in ModalPlan and press [Enter] to launch StartPTY(PLANNING).
	if !strings.Contains(obs.SnapshotView(), "< mock >") {
		sendSync(tea.KeyMsg{Type: tea.KeyTab})
		sendSync(tea.KeyMsg{Type: tea.KeyTab})
		sendSync(tea.KeyMsg{Type: tea.KeyTab})
		for i := 0; i < 6 && !strings.Contains(obs.SnapshotView(), "< mock >"); i++ {
			sendSync(tea.KeyMsg{Type: tea.KeyRight})
		}
	}
	if !strings.Contains(obs.SnapshotView(), "< mock >") {
		t.Fatalf("could not select mock harness in ModalPlan:\n%s", obs.SnapshotView())
	}
	prog.Send(tea.KeyMsg{Type: tea.KeyEnter})

	// Wait for planning PTY to write plan.star and ModalPlanReview to show evaluated graph digest.
	waitView("Plan Review: plan.star", "Graph Digest:", "implement-feature")

	prog.Quit()
	select {
	case runErr := <-progErrCh:
		if runErr != nil {
			t.Fatalf("tea.Program.Run failed: %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tea.Program to quit")
	}

	// Verify recorded StartPTY calls from TUI included ANALYSIS and PLANNING with design.md.
	reqs := recClient.recordedStartPTY()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 TUI StartPTY calls (ANALYSIS + PLANNING), got %d: %+v", len(reqs), reqs)
	}
	if reqs[0].GetKind() != cartv1.PTYKind_PTY_KIND_ANALYSIS || reqs[0].GetSpecPath() != "design.md" || reqs[0].GetHarness() != "mock" {
		t.Fatalf("unexpected TUI ANALYSIS StartPTY request: %+v", reqs[0])
	}
	if reqs[1].GetKind() != cartv1.PTYKind_PTY_KIND_PLANNING || reqs[1].GetSpecPath() != "design.md" || reqs[1].GetPlanPath() != "plan.star" || reqs[1].GetHarness() != "mock" {
		t.Fatalf("unexpected TUI PLANNING StartPTY request: %+v", reqs[1])
	}

	// Verify planner prompt referenced design.md and generated plan.star passes EvalPlan.
	tuiPlanPromptRaw, err := os.ReadFile(tuiPlanPromptFile)
	if err != nil {
		t.Fatalf("read captured tui plan prompt: %v", err)
	}
	for _, want := range []string{"Approved specification:", "design.md", "plan.star"} {
		if !strings.Contains(string(tuiPlanPromptRaw), want) {
			t.Fatalf("expected TUI planner prompt to contain %q, got:\n%s", want, string(tuiPlanPromptRaw))
		}
	}

	planBytes, err := os.ReadFile(filepath.Join(repoDir, "plan.star"))
	if err != nil {
		t.Fatalf("expected planner to write plan.star: %v", err)
	}
	evalResp, err := rawClient.EvalPlan(ctx, &cartv1.EvalPlanRequest{
		Filename: "plan.star",
		Source:   planBytes,
	})
	if err != nil {
		t.Fatalf("EvalPlan(plan.star) failed: %v", err)
	}
	if evalResp.GetGraph().GetDigest() == "" || evalResp.GetGraph().GetTargetId() != "implement-feature" {
		t.Fatalf("unexpected EvalPlan result: %+v", evalResp)
	}
}

func TestDefaultAutoSpecPathEndToEnd(t *testing.T) {
	binDir := t.TempDir()
	cartdBin := filepath.Join(binDir, "cartd")
	cartBin := filepath.Join(binDir, "cart")

	buildEnv := []string{"CGO_ENABLED=0", "GOPROXY=off"}
	runBin(t, ".", buildEnv, "go", "build", "-o", cartdBin, "./cmd/cartd")
	runBin(t, ".", buildEnv, "go", "build", "-o", cartBin, "./cmd/cart")

	// Verify `cart analyze --help` and `cart tui --help` document the auto-generated docs/cart/ default.
	for _, sub := range []string{"analyze", "tui"} {
		subHelp := runBin(t, binDir, nil, cartBin, sub, "--help")
		if !strings.Contains(subHelp, "docs/cart/") {
			t.Fatalf("expected `cart %s --help` to document docs/cart/ default, got:\n%s", sub, subHelp)
		}
		if strings.Contains(subHelp, `(default "spec.md")`) {
			t.Fatalf("expected `cart %s --help` not to default --spec to spec.md, got:\n%s", sub, subHelp)
		}
	}

	// Prepare isolated Git repository and daemon temp files.
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "auto-spec-repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runBin(t, repoDir, nil, "git", "init", "-b", "main")
	runBin(t, repoDir, nil, "git", "add", "-A")
	runBin(t, repoDir, nil, "git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init")

	stateDir := filepath.Join(tmp, "state")
	sockPath := filepath.Join(tmp, "cartd.sock")
	cfgPath := filepath.Join(tmp, "config.json")
	analysisPromptFile := filepath.Join(tmp, "analysis-prompt.txt")
	tuiPlanPromptFile := filepath.Join(tmp, "tui-plan-prompt.txt")

	mockPlanScript := `
prompt="$1"
if printf '%s' "$prompt" | grep -q 'grill-with-doc'; then
  printf '%s' "$prompt" > "` + analysisPromptFile + `"
  spec_path=$(printf '%s\n' "$prompt" | head -n 1 | cut -d'` + "`" + `' -f2)
  if [ -z "$spec_path" ]; then
    printf 'failed to parse spec_path from analysis prompt\n' >&2
    exit 1
  fi
  mkdir -p "$(dirname "$spec_path")"
  cat <<EOF > "$spec_path"
# Auto-Generated Specification

Target: $spec_path

## Acceptance Criteria
- README.md contains auto-feature-complete.
EOF
  printf 'analysis ok: %s\n' "$spec_path"
elif printf '%s' "$prompt" | grep -q 'Approved specification:'; then
  printf '%s' "$prompt" > "` + tuiPlanPromptFile + `"
  spec_path=$(printf '%s\n' "$prompt" | grep '^Read ' | head -n 1 | cut -d'` + "`" + `' -f2)
  if [ -z "$spec_path" ] || [ ! -f "$spec_path" ]; then
    printf 'missing approved spec: %s\n' "$spec_path" >&2
    exit 1
  fi
  cat <<EOF > plan.star
def plan(root):
    return node(
        id="implement-auto-feature",
        base=root,
        goal="implement feature from $spec_path",
        inputs=["README.md", "$spec_path"],
        allow_write=["README.md"],
        executor="mock",
        oracle=hermetic(cmd("grep -q 'auto-feature-complete' README.md")),
        retries=0,
        mode="unisolated",
    )
EOF
  printf 'tui planning ok: %s\n' "$spec_path"
else
  printf 'unexpected prompt: %s\n' "$prompt" >&2
  exit 1
fi
`

	daemonCmd := exec.Command(cartdBin, "--socket", sockPath, "--state-dir", stateDir, "--config", cfgPath)
	daemonCmd.Env = append(os.Environ(),
		"SHELL=/bin/sh",
		"CART_MOCK_PLAN_CMD="+mockPlanScript,
	)
	if err := daemonCmd.Start(); err != nil {
		t.Fatalf("start cartd: %v", err)
	}
	defer func() {
		_ = daemonCmd.Process.Signal(os.Interrupt)
		_, _ = daemonCmd.Process.Wait()
	}()

	waitForDaemonSocket(t, sockPath)

	cliEnv := []string{
		"CART_SOCKET=" + sockPath,
		"CART_CONFIG=" + cfgPath,
		"CART_STATE_DIR=" + stateDir,
		"CART_DAEMON_BIN=" + cartdBin,
	}

	// Verify `cart analyze` does not eagerly create docs/cart/ before the session writes the spec.
	noopShell := exec.Command(cartBin, "analyze", "--harness", "shell", "--repo", repoDir, "Noop Check")
	noopShell.Dir = tmp
	noopShell.Env = append(os.Environ(), cliEnv...)
	noopShell.Stdin = strings.NewReader("exit 0\n")
	if out, err := noopShell.CombinedOutput(); err != nil {
		t.Fatalf("noop `cart analyze --harness shell` failed: %v\n%s", err, string(out))
	}
	if _, err := os.Stat(filepath.Join(repoDir, "docs", "cart")); !os.IsNotExist(err) {
		t.Fatalf("expected `cart analyze` NOT to eagerly create docs/cart/, stat err=%v", err)
	}

	// (a) `cart analyze --harness mock --repo <dir> "OAuth2 device flow"` without --spec resolves
	// docs/cart/<YYYY-MM-DD>-oauth2-device-flow-spec.md, embeds parent-dir & commit-only-spec
	// instructions, writes under docs/cart/, and a second run with the same topic resolves -2-spec.md
	// without overwriting the first.
	beforeDate1 := time.Now().Format("2006-01-02")
	analyzeOut1 := runBin(t, tmp, cliEnv, cartBin, "analyze", "--harness", "mock", "--repo", repoDir, "OAuth2 device flow")
	afterDate1 := time.Now().Format("2006-01-02")

	prompt1Raw, err := os.ReadFile(analysisPromptFile)
	if err != nil {
		t.Fatalf("read first captured analysis prompt: %v", err)
	}
	prompt1 := string(prompt1Raw)

	dateUsed1 := beforeDate1
	spec1 := "docs/cart/" + beforeDate1 + "-oauth2-device-flow-spec.md"
	if !strings.Contains(prompt1, spec1) && afterDate1 != beforeDate1 {
		dateUsed1 = afterDate1
		spec1 = "docs/cart/" + afterDate1 + "-oauth2-device-flow-spec.md"
	}
	if !strings.Contains(analyzeOut1, "analysis ok: "+spec1) {
		t.Fatalf("expected first `cart analyze` output to contain %q, got:\n%s", "analysis ok: "+spec1, analyzeOut1)
	}
	for _, want := range []string{
		"grill-with-doc",
		spec1,
		"OAuth2 device flow",
		"Create parent directories (e.g., `docs/cart/`)",
		"Once the user agrees the specification is complete",
		"stage and commit only `" + spec1 + "`",
		"git add -- " + spec1,
		"never stage or commit unrelated working-tree files",
	} {
		if !strings.Contains(prompt1, want) {
			t.Fatalf("expected first analysis prompt to contain %q, got:\n%s", want, prompt1)
		}
	}
	spec1Full := filepath.Join(repoDir, filepath.FromSlash(spec1))
	spec1Bytes, err := os.ReadFile(spec1Full)
	if err != nil {
		t.Fatalf("expected first analysis session to write %q: %v", spec1Full, err)
	}
	if !strings.Contains(string(spec1Bytes), "Target: "+spec1) {
		t.Fatalf("unexpected %s contents:\n%s", spec1, string(spec1Bytes))
	}

	// Second run with the same topic must resolve -2-spec.md without overwriting spec1.
	// If midnight rolled over between runs 1 and 2, run a 3rd invocation on the new date so
	// collision numbering (-2-spec.md) is always verified deterministically.
	analyzeOut2 := runBin(t, tmp, cliEnv, cartBin, "analyze", "--harness", "mock", "--repo", repoDir, "OAuth2 device flow")
	afterDate2 := time.Now().Format("2006-01-02")

	prompt2Raw, err := os.ReadFile(analysisPromptFile)
	if err != nil {
		t.Fatalf("read second captured analysis prompt: %v", err)
	}
	prompt2 := string(prompt2Raw)

	spec2 := "docs/cart/" + dateUsed1 + "-oauth2-device-flow-2-spec.md"
	rolledMidnight := afterDate2 != dateUsed1 && !strings.Contains(prompt2, spec2)
	if rolledMidnight {
		spec2 = "docs/cart/" + afterDate2 + "-oauth2-device-flow-spec.md"
	}
	if !strings.Contains(analyzeOut2, "analysis ok: "+spec2) {
		t.Fatalf("expected second `cart analyze` output to contain %q, got:\n%s", "analysis ok: "+spec2, analyzeOut2)
	}
	if !strings.Contains(prompt2, spec2) {
		t.Fatalf("expected second analysis prompt to contain %q, got:\n%s", spec2, prompt2)
	}
	spec2Full := filepath.Join(repoDir, filepath.FromSlash(spec2))
	spec2Bytes, err := os.ReadFile(spec2Full)
	if err != nil {
		t.Fatalf("expected second analysis session to write %q: %v", spec2Full, err)
	}
	if !strings.Contains(string(spec2Bytes), "Target: "+spec2) {
		t.Fatalf("unexpected %s contents:\n%s", spec2, string(spec2Bytes))
	}
	spec1After, err := os.ReadFile(spec1Full)
	if err != nil {
		t.Fatalf("re-read %q after second analysis: %v", spec1Full, err)
	}
	if !bytes.Equal(spec1After, spec1Bytes) {
		t.Fatalf("first spec %q was modified by second analysis run:\nbefore:\n%s\nafter:\n%s", spec1, string(spec1Bytes), string(spec1After))
	}
	if rolledMidnight {
		analyzeOut3 := runBin(t, tmp, cliEnv, cartBin, "analyze", "--harness", "mock", "--repo", repoDir, "OAuth2 device flow")
		spec3 := "docs/cart/" + afterDate2 + "-oauth2-device-flow-2-spec.md"
		if !strings.Contains(analyzeOut3, "analysis ok: "+spec3) {
			t.Fatalf("expected post-midnight collision run to produce %q, got:\n%s", spec3, analyzeOut3)
		}
		if _, err := os.Stat(filepath.Join(repoDir, filepath.FromSlash(spec3))); err != nil {
			t.Fatalf("expected collided spec %q on disk: %v", spec3, err)
		}
	}

	// (b) Live tui.Model configured with SpecPath: "" (auto mode):
	//     ModalAnalyze (`s`) -> type topic & verify live-previewed docs/cart/...-spec.md ->
	//     StartPTY(ANALYSIS) -> ModalSpecReview -> [Enter] Proceed to Plan -> ModalPlan ->
	//     StartPTY(PLANNING) -> ModalPlanReview (EvalPlan passes) -> [Esc] -> `p` auto-fills lastSessionSpecPath.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rawClient, conn, err := rpc.DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer conn.Close()

	recClient := &recordingCartClient{
		CartServiceClient: rawClient,
		doctorDone:        make(chan struct{}),
	}
	m := tui.NewModel(recClient, tui.Config{
		RepoDir:  repoDir,
		PlanPath: "plan.star",
		SpecPath: "",
	})
	obs := &observableTUIModel{inner: m}

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer inR.Close()
	defer inW.Close()

	prog := tea.NewProgram(obs, tea.WithInput(inR), tea.WithOutput(io.Discard))
	progErrCh := make(chan error, 1)
	go func() {
		_, runErr := prog.Run()
		progErrCh <- runErr
	}()

	sendSync := func(msg tea.Msg) {
		t.Helper()
		prog.Send(msg)
		done := make(chan struct{})
		prog.Send(tuiSyncMsg{done: done})
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for TUI to process message %T", msg)
		}
	}
	waitView := func(substrs ...string) string {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			v := obs.SnapshotView()
			ok := true
			for _, s := range substrs {
				if !strings.Contains(v, s) {
					ok = false
					break
				}
			}
			if ok {
				return v
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for TUI view containing %v; last view:\n%s", substrs, obs.SnapshotView())
		return ""
	}

	select {
	case <-recClient.doctorDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for TUI Init Doctor RPC")
	}

	sendSync(tea.WindowSizeMsg{Width: 120, Height: 36})

	// Open ModalAnalyze (`s`) in auto mode and verify default docs/cart/YYYY-MM-DD-spec.md preview.
	tuiDateBefore := time.Now().Format("2006-01-02")
	sendSync(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("s")})
	tuiDateOpenAfter := time.Now().Format("2006-01-02")
	wantInitialSpec := "docs/cart/" + tuiDateBefore + "-spec.md"
	if !strings.Contains(obs.SnapshotView(), wantInitialSpec) && tuiDateOpenAfter != tuiDateBefore {
		wantInitialSpec = "docs/cart/" + tuiDateOpenAfter + "-spec.md"
	}
	waitView("Analyze & Write Spec", wantInitialSpec)

	// Type topic and verify live-previewed docs/cart/YYYY-MM-DD-billing-retry-flow-spec.md.
	const tuiTopic = "Billing retry flow"
	for _, r := range tuiTopic {
		sendSync(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	tuiDateAfter := time.Now().Format("2006-01-02")
	tuiDateUsed := tuiDateBefore
	tuiSpecPath := "docs/cart/" + tuiDateBefore + "-billing-retry-flow-spec.md"
	if !strings.Contains(obs.SnapshotView(), tuiSpecPath) && tuiDateAfter != tuiDateBefore {
		tuiDateUsed = tuiDateAfter
		tuiSpecPath = "docs/cart/" + tuiDateAfter + "-billing-retry-flow-spec.md"
	}
	waitView("Analyze & Write Spec", tuiSpecPath)

	// Move to harness picker (Tab x2), select `< mock >`, launch analysis PTY.
	sendSync(tea.KeyMsg{Type: tea.KeyTab})
	sendSync(tea.KeyMsg{Type: tea.KeyTab})
	for i := 0; i < 6 && !strings.Contains(obs.SnapshotView(), "< mock >"); i++ {
		sendSync(tea.KeyMsg{Type: tea.KeyRight})
	}
	if !strings.Contains(obs.SnapshotView(), "< mock >") {
		t.Fatalf("could not select mock harness in ModalAnalyze:\n%s", obs.SnapshotView())
	}
	prog.Send(tea.KeyMsg{Type: tea.KeyEnter})

	// Wait for analysis PTY to write the auto-generated spec file and open ModalSpecReview.
	waitView("Spec Review: "+tuiSpecPath, "# Auto-Generated Specification", "Target: "+tuiSpecPath, "Proceed to Plan")

	if _, err := os.Stat(filepath.Join(repoDir, filepath.FromSlash(tuiSpecPath))); err != nil {
		t.Fatalf("expected TUI analysis spec file %q on disk: %v", tuiSpecPath, err)
	}

	// Press [Enter] in ModalSpecReview -> Proceed to Plan (ModalPlan pre-filled with tuiSpecPath).
	sendSync(tea.KeyMsg{Type: tea.KeyEnter})
	waitView("Plan with LLM", tuiSpecPath)

	// Ensure `< mock >` harness is selected in ModalPlan and press [Enter] to launch StartPTY(PLANNING).
	if !strings.Contains(obs.SnapshotView(), "< mock >") {
		sendSync(tea.KeyMsg{Type: tea.KeyTab})
		sendSync(tea.KeyMsg{Type: tea.KeyTab})
		sendSync(tea.KeyMsg{Type: tea.KeyTab})
		for i := 0; i < 6 && !strings.Contains(obs.SnapshotView(), "< mock >"); i++ {
			sendSync(tea.KeyMsg{Type: tea.KeyRight})
		}
	}
	if !strings.Contains(obs.SnapshotView(), "< mock >") {
		t.Fatalf("could not select mock harness in ModalPlan:\n%s", obs.SnapshotView())
	}
	prog.Send(tea.KeyMsg{Type: tea.KeyEnter})

	// Wait for planning PTY to write plan.star and ModalPlanReview to show evaluated graph digest.
	waitView("Plan Review: plan.star", "Graph Digest:", "implement-auto-feature")

	// Return to main screen (`Esc`) and press `p` -> verify ModalPlan auto-fills lastSessionSpecPath.
	sendSync(tea.KeyMsg{Type: tea.KeyEsc})
	waitView("cart tui", "Runs", "Graph & Nodes")
	sendSync(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("p")})
	waitView("Plan with LLM", tuiSpecPath)

	// Return to main screen (`Esc`) and press `s` again -> typing the same topic live-previews -2-spec.md.
	sendSync(tea.KeyMsg{Type: tea.KeyEsc})
	waitView("cart tui", "Runs", "Graph & Nodes")
	sendSync(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("s")})
	for _, r := range tuiTopic {
		sendSync(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	tuiDateSecondAfter := time.Now().Format("2006-01-02")
	wantSecondPreview := "docs/cart/" + tuiDateUsed + "-billing-retry-flow-2-spec.md"
	if !strings.Contains(obs.SnapshotView(), wantSecondPreview) && tuiDateSecondAfter != tuiDateUsed {
		wantSecondPreview = "docs/cart/" + tuiDateSecondAfter + "-billing-retry-flow-spec.md"
	}
	waitView("Analyze & Write Spec", wantSecondPreview)

	prog.Quit()
	select {
	case runErr := <-progErrCh:
		if runErr != nil {
			t.Fatalf("tea.Program.Run failed: %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tea.Program to quit")
	}

	// Verify recorded StartPTY calls from TUI included ANALYSIS and PLANNING with tuiSpecPath.
	reqs := recClient.recordedStartPTY()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 TUI StartPTY calls (ANALYSIS + PLANNING), got %d: %+v", len(reqs), reqs)
	}
	if reqs[0].GetKind() != cartv1.PTYKind_PTY_KIND_ANALYSIS || reqs[0].GetSpecPath() != tuiSpecPath || reqs[0].GetPrompt() != tuiTopic || reqs[0].GetHarness() != "mock" {
		t.Fatalf("unexpected TUI ANALYSIS StartPTY request: %+v", reqs[0])
	}
	if reqs[1].GetKind() != cartv1.PTYKind_PTY_KIND_PLANNING || reqs[1].GetSpecPath() != tuiSpecPath || reqs[1].GetPlanPath() != "plan.star" || reqs[1].GetHarness() != "mock" {
		t.Fatalf("unexpected TUI PLANNING StartPTY request: %+v", reqs[1])
	}

	// Verify planner prompt referenced tuiSpecPath and generated plan.star passes EvalPlan.
	tuiPlanPromptRaw, err := os.ReadFile(tuiPlanPromptFile)
	if err != nil {
		t.Fatalf("read captured tui plan prompt: %v", err)
	}
	for _, want := range []string{"Approved specification:", tuiSpecPath, "plan.star"} {
		if !strings.Contains(string(tuiPlanPromptRaw), want) {
			t.Fatalf("expected TUI planner prompt to contain %q, got:\n%s", want, string(tuiPlanPromptRaw))
		}
	}

	planBytes, err := os.ReadFile(filepath.Join(repoDir, "plan.star"))
	if err != nil {
		t.Fatalf("expected planner to write plan.star: %v", err)
	}
	evalResp, err := rawClient.EvalPlan(ctx, &cartv1.EvalPlanRequest{
		Filename: "plan.star",
		Source:   planBytes,
	})
	if err != nil {
		t.Fatalf("EvalPlan(plan.star) failed: %v", err)
	}
	if evalResp.GetGraph().GetDigest() == "" || evalResp.GetGraph().GetTargetId() != "implement-auto-feature" {
		t.Fatalf("unexpected EvalPlan result: %+v", evalResp)
	}

	// (c) Verify slugless `cart analyze` (no --spec, no topic) resolves docs/cart/<YYYY-MM-DD>-spec.md.
	sluglessBefore := time.Now().Format("2006-01-02")
	sluglessOut := runBin(t, tmp, cliEnv, cartBin, "analyze", "--harness", "mock", "--repo", repoDir)
	sluglessAfter := time.Now().Format("2006-01-02")
	wantSlugless := "docs/cart/" + sluglessBefore + "-spec.md"
	if !strings.Contains(sluglessOut, "analysis ok: "+wantSlugless) && sluglessAfter != sluglessBefore {
		wantSlugless = "docs/cart/" + sluglessAfter + "-spec.md"
	}
	if !strings.Contains(sluglessOut, "analysis ok: "+wantSlugless) {
		t.Fatalf("expected slugless `cart analyze` output to contain %q, got:\n%s", "analysis ok: "+wantSlugless, sluglessOut)
	}
	if _, err := os.Stat(filepath.Join(repoDir, filepath.FromSlash(wantSlugless))); err != nil {
		t.Fatalf("expected slugless spec %q on disk: %v", wantSlugless, err)
	}
}

func TestPreflightStagedSpecRegressionEndToEnd(t *testing.T) {
	binDir := t.TempDir()
	cartdBin := filepath.Join(binDir, "cartd")
	cartBin := filepath.Join(binDir, "cart")

	buildEnv := []string{"CGO_ENABLED=0", "GOPROXY=off"}
	runBin(t, ".", buildEnv, "go", "build", "-o", cartdBin, "./cmd/cartd")
	runBin(t, ".", buildEnv, "go", "build", "-o", cartBin, "./cmd/cart")

	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	stateDir := filepath.Join(tmp, "state")
	sockPath := filepath.Join(tmp, "cartd.sock")
	cfgPath := filepath.Join(tmp, "config.json")
	counterFile := filepath.Join(tmp, "executor-calls.log")

	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runBin(t, repoDir, nil, "git", "init", "-b", "main")
	runBin(t, repoDir, nil, "git", "add", "-A")
	runBin(t, repoDir, nil, "git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init")

	// Create and stage a docs/cart/*-spec.md file without committing it.
	const specRel = "docs/cart/2026-12-17-repro-adr-spec.md"
	specFull := filepath.Join(repoDir, filepath.FromSlash(specRel))
	if err := os.MkdirAll(filepath.Dir(specFull), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(specFull, []byte("# Repro ADR Spec\nspec-v1-staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runBin(t, repoDir, nil, "git", "add", "--", specRel)

	// Plan referencing the staged-but-uncommitted spec in inputs.
	planFile := filepath.Join(tmp, "plan.star")
	planSrc := `
def plan(root):
    return node(
        id = "implement-spec",
        base = root,
        goal = "implement feature described in spec",
        inputs = ["` + specRel + `", "README.md"],
        allow_write = ["README.md"],
        executor = "mock",
        oracle = hermetic(cmd("grep -q 'spec-v' README.md")),
        retries = 0,
        mode = "unisolated",
    )
`
	if err := os.WriteFile(planFile, []byte(planSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	mockScript := `
echo "invoked" >> "` + counterFile + `"
if [ ! -f "` + specRel + `" ]; then
  echo "missing focus input ` + specRel + `" >&2
  exit 1
fi
grep 'spec-v' "` + specRel + `" >> README.md
`
	daemonCmd := exec.Command(cartdBin, "--socket", sockPath, "--state-dir", stateDir, "--config", cfgPath)
	daemonCmd.Env = append(os.Environ(),
		"CART_MOCK_CMD="+mockScript,
		"PATH="+binDir+":"+os.Getenv("PATH"),
	)
	if err := daemonCmd.Start(); err != nil {
		t.Fatalf("start cartd: %v", err)
	}
	defer func() {
		_ = daemonCmd.Process.Signal(os.Interrupt)
		_, _ = daemonCmd.Process.Wait()
	}()
	waitForDaemonSocket(t, sockPath)

	cliEnv := []string{
		"CART_SOCKET=" + sockPath,
		"CART_CONFIG=" + cfgPath,
		"CART_STATE_DIR=" + stateDir,
		"CART_DAEMON_BIN=" + cartdBin,
	}

	// 1. Preview mode (`cart run <plan.star>`) must exit non-zero with a clear staged-file diagnostic and 0 executor invocations.
	_, previewStderr, previewCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "run", planFile)
	if previewCode == 0 {
		t.Fatalf("expected `cart run` preview mode to exit non-zero for staged-not-committed spec, got exit 0; stderr:\n%s", previewStderr)
	}
	for _, want := range []string{specRel, "staged in your Git index", "git commit --only", "--include-dirty"} {
		if !strings.Contains(previewStderr, want) {
			t.Fatalf("expected `cart run` preview stderr to contain %q, got:\n%s", want, previewStderr)
		}
	}
	if _, err := os.Stat(counterFile); !os.IsNotExist(err) {
		raw, _ := os.ReadFile(counterFile)
		t.Fatalf("expected 0 executor invocations after preview failure, got:\n%s", string(raw))
	}
	if statusOut := runBin(t, repoDir, cliEnv, cartBin, "status"); statusOut != "" {
		t.Fatalf("expected 0 runs after preview failure, got:\n%s", statusOut)
	}

	// 2. Approve mode (`cart run --approve <plan.star>`) must fail fast with 0 executor invocations and 0 runs created.
	_, approveStderr, approveCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "run", "--approve", planFile)
	if approveCode == 0 {
		t.Fatalf("expected `cart run --approve` to exit non-zero for staged-not-committed spec, got exit 0; stderr:\n%s", approveStderr)
	}
	for _, want := range []string{specRel, "staged in your Git index", "git commit --only", "--include-dirty"} {
		if !strings.Contains(approveStderr, want) {
			t.Fatalf("expected `cart run --approve` stderr to contain %q, got:\n%s", want, approveStderr)
		}
	}
	if _, err := os.Stat(counterFile); !os.IsNotExist(err) {
		raw, _ := os.ReadFile(counterFile)
		t.Fatalf("expected 0 executor invocations after --approve fail-fast, got:\n%s", string(raw))
	}
	if statusOut := runBin(t, repoDir, cliEnv, cartBin, "status"); statusOut != "" {
		t.Fatalf("expected 0 runs after --approve fail-fast, got:\n%s", statusOut)
	}

	parseRunID := func(out string) string {
		t.Helper()
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "run_id=") {
				return strings.TrimSpace(strings.TrimPrefix(line, "run_id="))
			}
		}
		t.Fatalf("could not parse run_id from:\n%s", out)
		return ""
	}
	waitRunCompleted := func(runID string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			st := runBin(t, repoDir, cliEnv, cartBin, "status", runID)
			if strings.Contains(st, "RUN_STATUS_COMPLETED") {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("run %q did not complete; last status:\n%s", runID, runBin(t, repoDir, cliEnv, cartBin, "status", runID))
	}

	// 3. Running with `--include-dirty` must succeed and expose the staged spec inside the isolated attempt worktree.
	dirtyStdout, dirtyStderr, dirtyCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "run", "--approve", "--include-dirty", planFile)
	if dirtyCode != 0 {
		t.Fatalf("expected `cart run --approve --include-dirty` to succeed, exit=%d\nstdout:\n%s\nstderr:\n%s", dirtyCode, dirtyStdout, dirtyStderr)
	}
	dirtyRunID := parseRunID(dirtyStdout)
	waitRunCompleted(dirtyRunID)

	callsRaw, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read executor counter after --include-dirty run: %v", err)
	}
	if calls := len(strings.Split(strings.TrimSpace(string(callsRaw)), "\n")); calls != 1 {
		t.Fatalf("expected 1 executor call after --include-dirty run, got %d:\n%s", calls, string(callsRaw))
	}
	dirtyBranch := "cart/" + dirtyRunID + "/implement-spec"
	if got := runBin(t, repoDir, nil, "git", "show", dirtyBranch+":README.md"); !strings.Contains(got, "spec-v1-staged") {
		t.Fatalf("expected --include-dirty branch README.md to contain spec-v1-staged, got:\n%s", got)
	}
	if got := runBin(t, repoDir, nil, "git", "show", dirtyBranch+":"+specRel); !strings.Contains(got, "spec-v1-staged") {
		t.Fatalf("expected --include-dirty branch %s to contain spec-v1-staged, got:\n%s", specRel, got)
	}

	// 4. Commit the spec (updating content to spec-v2-committed so the clean HEAD run executes fresh) and run without --include-dirty.
	if err := os.WriteFile(specFull, []byte("# Repro ADR Spec\nspec-v2-committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runBin(t, repoDir, nil, "git", "add", "--", specRel)
	runBin(t, repoDir, nil, "git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--only", "-m", "docs(cart): add repro spec", "--", specRel)

	// Preview mode without --include-dirty now passes with exit 0.
	cleanPreviewOut, cleanPreviewErr, cleanPreviewCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "run", planFile)
	if cleanPreviewCode != 0 || !strings.Contains(cleanPreviewOut, "Re-run with --approve") {
		t.Fatalf("expected clean preview `cart run` to exit 0, code=%d\nstdout:\n%s\nstderr:\n%s", cleanPreviewCode, cleanPreviewOut, cleanPreviewErr)
	}

	// Approve mode without --include-dirty now succeeds against clean HEAD.
	cleanStdout, cleanStderr, cleanCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "run", "--approve", planFile)
	if cleanCode != 0 {
		t.Fatalf("expected clean `cart run --approve` after commit to succeed, exit=%d\nstdout:\n%s\nstderr:\n%s", cleanCode, cleanStdout, cleanStderr)
	}
	cleanRunID := parseRunID(cleanStdout)
	waitRunCompleted(cleanRunID)

	callsAfterRaw, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read executor counter after committed run: %v", err)
	}
	if calls := len(strings.Split(strings.TrimSpace(string(callsAfterRaw)), "\n")); calls != 2 {
		t.Fatalf("expected 2 total executor calls after committed run, got %d:\n%s", calls, string(callsAfterRaw))
	}
	cleanBranch := "cart/" + cleanRunID + "/implement-spec"
	if got := runBin(t, repoDir, nil, "git", "show", cleanBranch+":README.md"); !strings.Contains(got, "spec-v2-committed") {
		t.Fatalf("expected clean HEAD branch README.md to contain spec-v2-committed, got:\n%s", got)
	}
	if got := runBin(t, repoDir, nil, "git", "show", cleanBranch+":"+specRel); !strings.Contains(got, "spec-v2-committed") {
		t.Fatalf("expected clean HEAD branch %s to contain spec-v2-committed, got:\n%s", specRel, got)
	}
}

func TestTUIAnalyzeSpecAutoCommitPreflightAndRunEndToEnd(t *testing.T) {
	binDir := t.TempDir()
	cartdBin := filepath.Join(binDir, "cartd")

	buildEnv := []string{"CGO_ENABLED=0", "GOPROXY=off"}
	runBin(t, ".", buildEnv, "go", "build", "-o", cartdBin, "./cmd/cartd")

	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "tui-flow-repo")
	stateDir := filepath.Join(tmp, "state")
	sockPath := filepath.Join(tmp, "cartd.sock")
	cfgPath := filepath.Join(tmp, "config.json")

	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runBin(t, repoDir, nil, "git", "init", "-b", "main")
	runBin(t, repoDir, nil, "git", "config", "user.name", "Test User")
	runBin(t, repoDir, nil, "git", "config", "user.email", "test@example.com")
	runBin(t, repoDir, nil, "git", "add", "-A")
	runBin(t, repoDir, nil, "git", "commit", "-m", "init")

	// Stage an unrelated file in .git/index; ModalSpecReview auto-commit MUST leave it staged and uncommitted.
	if err := os.WriteFile(filepath.Join(repoDir, "unrelated.txt"), []byte("keep me staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runBin(t, repoDir, nil, "git", "add", "--", "unrelated.txt")

	const specRel = "docs/cart/2026-12-17-tui-flow-spec.md"

	mockPlanScript := `
prompt="$1"
if printf '%s' "$prompt" | grep -q 'grill-with-doc'; then
  mkdir -p "$(dirname "` + specRel + `")"
  cat <<'EOF' > "` + specRel + `"
# TUI Flow Specification

## Goal
Append tui-flow-ok to README.md.
EOF
  printf 'analysis ok\n'
elif printf '%s' "$prompt" | grep -q 'Approved specification:'; then
  test -f "` + specRel + `"
  cat <<'EOF' > plan.star
def plan(root):
    return node(
        id = "implement-tui-flow",
        base = root,
        goal = "implement feature from spec",
        inputs = ["README.md", "` + specRel + `"],
        allow_write = ["README.md"],
        executor = "mock",
        oracle = hermetic(cmd("grep -q 'tui-flow-ok' README.md")),
        retries = 0,
        mode = "unisolated",
    )
EOF
  printf 'planning ok\n'
else
  printf 'unexpected prompt: %s\n' "$prompt" >&2
  exit 1
fi
`
	mockExecScript := `
if [ ! -f "` + specRel + `" ]; then
  echo "missing spec ` + specRel + ` in worktree" >&2
  exit 1
fi
if [ -e "unrelated.txt" ]; then
  echo "unrelated staged file leaked into clean HEAD worktree" >&2
  exit 1
fi
echo "tui-flow-ok" >> README.md
`

	daemonCmd := exec.Command(cartdBin, "--socket", sockPath, "--state-dir", stateDir, "--config", cfgPath)
	daemonCmd.Env = append(os.Environ(),
		"SHELL=/bin/sh",
		"CART_MOCK_PLAN_CMD="+mockPlanScript,
		"CART_MOCK_CMD="+mockExecScript,
	)
	if err := daemonCmd.Start(); err != nil {
		t.Fatalf("start cartd: %v", err)
	}
	defer func() {
		_ = daemonCmd.Process.Signal(os.Interrupt)
		_, _ = daemonCmd.Process.Wait()
	}()
	waitForDaemonSocket(t, sockPath)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	rawClient, conn, err := rpc.DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer conn.Close()

	recClient := &recordingCartClient{
		CartServiceClient: rawClient,
		doctorDone:        make(chan struct{}),
	}
	m := tui.NewModel(recClient, tui.Config{
		RepoDir:  repoDir,
		PlanPath: "plan.star",
		SpecPath: specRel,
	})
	obs := &observableTUIModel{inner: m}

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer inR.Close()
	defer inW.Close()

	prog := tea.NewProgram(obs, tea.WithInput(inR), tea.WithOutput(io.Discard))
	progErrCh := make(chan error, 1)
	go func() {
		_, runErr := prog.Run()
		progErrCh <- runErr
	}()

	sendSync := func(msg tea.Msg) {
		t.Helper()
		prog.Send(msg)
		done := make(chan struct{})
		prog.Send(tuiSyncMsg{done: done})
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for TUI to process message %T", msg)
		}
	}
	waitCondition := func(desc string, pred func(view string) bool) string {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			v := obs.SnapshotView()
			if pred(v) {
				return v
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s; last view:\n%s", desc, obs.SnapshotView())
		return ""
	}
	waitView := func(substrs ...string) string {
		t.Helper()
		return waitCondition(strings.Join(substrs, ", "), func(v string) bool {
			for _, s := range substrs {
				if !strings.Contains(v, s) {
					return false
				}
			}
			return true
		})
	}

	select {
	case <-recClient.doctorDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for TUI Init Doctor RPC")
	}
	sendSync(tea.WindowSizeMsg{Width: 120, Height: 36})

	// 1. Analyze (`s`) -> select mock harness -> Enter -> ModalSpecReview.
	sendSync(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("s")})
	waitView("Analyze & Write Spec", specRel)
	sendSync(tea.KeyMsg{Type: tea.KeyTab})
	sendSync(tea.KeyMsg{Type: tea.KeyTab})
	for i := 0; i < 6 && !strings.Contains(obs.SnapshotView(), "< mock >"); i++ {
		sendSync(tea.KeyMsg{Type: tea.KeyRight})
	}
	if !strings.Contains(obs.SnapshotView(), "< mock >") {
		t.Fatalf("could not select mock harness in ModalAnalyze:\n%s", obs.SnapshotView())
	}
	prog.Send(tea.KeyMsg{Type: tea.KeyEnter})

	// 2. SpecReview shows untracked Git status & Commit & Proceed prompt.
	waitView(
		"Spec Review: "+specRel,
		"# TUI Flow Specification",
		"Git: untracked",
		"Enter: Commit & Proceed to Plan",
	)

	// 3. Press Enter -> auto-commits ONLY the spec file while preserving unrelated.txt staged in .git/index -> opens ModalPlan.
	prog.Send(tea.KeyMsg{Type: tea.KeyEnter})
	waitView("Plan with LLM", specRel)

	if subj := runBin(t, repoDir, nil, "git", "show", "-s", "--format=%s", "HEAD"); subj != "docs(cart): add spec 2026-12-17-tui-flow-spec.md" {
		t.Fatalf("unexpected auto-commit subject: %q", subj)
	}
	if committedFiles := runBin(t, repoDir, nil, "git", "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD"); committedFiles != specRel {
		t.Fatalf("expected auto-commit to include ONLY %q, got:\n%s", specRel, committedFiles)
	}
	if stagedFiles := runBin(t, repoDir, nil, "git", "diff", "--cached", "--name-only"); stagedFiles != "unrelated.txt" {
		t.Fatalf("expected unrelated.txt to remain staged in .git/index, got:\n%s", stagedFiles)
	}
	if specStatus := runBin(t, repoDir, nil, "git", "status", "--porcelain=v1", "--", specRel); specStatus != "" {
		t.Fatalf("expected spec %q to be committed and clean, got status %q", specRel, specStatus)
	}

	// 4. Plan -> select mock harness -> Enter -> ModalPlanReview with clean PreflightPlan.
	if !strings.Contains(obs.SnapshotView(), "< mock >") {
		sendSync(tea.KeyMsg{Type: tea.KeyTab})
		sendSync(tea.KeyMsg{Type: tea.KeyTab})
		sendSync(tea.KeyMsg{Type: tea.KeyTab})
		for i := 0; i < 6 && !strings.Contains(obs.SnapshotView(), "< mock >"); i++ {
			sendSync(tea.KeyMsg{Type: tea.KeyRight})
		}
	}
	if !strings.Contains(obs.SnapshotView(), "< mock >") {
		t.Fatalf("could not select mock harness in ModalPlan:\n%s", obs.SnapshotView())
	}
	prog.Send(tea.KeyMsg{Type: tea.KeyEnter})

	waitCondition("clean ModalPlanReview preflight", func(v string) bool {
		return strings.Contains(v, "Plan Review: plan.star") &&
			strings.Contains(v, "Graph Digest:") &&
			strings.Contains(v, "implement-tui-flow") &&
			strings.Contains(v, "include-dirty=false") &&
			strings.Contains(v, "Enter: Approve & Run") &&
			!strings.Contains(v, "Pre-flight: checking inputs...") &&
			!strings.Contains(v, "Pre-flight check failed") &&
			len(recClient.recordedPreflights()) > 0
	})

	preflights := recClient.recordedPreflights()
	lastPreflight := preflights[len(preflights)-1]
	if lastPreflight.err != nil {
		t.Fatalf("PreflightPlan RPC failed: %v", lastPreflight.err)
	}
	if lastPreflight.req.GetIncludeDirty() {
		t.Fatalf("expected PreflightPlan include_dirty=false, got true")
	}
	if len(lastPreflight.resp.GetMissingInputs()) != 0 || len(lastPreflight.resp.GetDirtyInputs()) != 0 {
		t.Fatalf("expected clean PreflightPlan response, got missing=%v dirty=%v",
			lastPreflight.resp.GetMissingInputs(), lastPreflight.resp.GetDirtyInputs())
	}

	// 5. Approve & Run (`Enter`) -> starts run with include_dirty=false and completes cleanly.
	prog.Send(tea.KeyMsg{Type: tea.KeyEnter})
	waitCondition("ApproveAndStartRun completed in TUI", func(v string) bool {
		return len(recClient.recordedApproves()) > 0 && strings.Contains(v, "Started run ")
	})

	approves := recClient.recordedApproves()
	if len(approves) != 1 {
		t.Fatalf("expected 1 ApproveAndStartRun call, got %d", len(approves))
	}
	if approves[0].err != nil {
		t.Fatalf("ApproveAndStartRun failed: %v", approves[0].err)
	}
	if approves[0].req.GetIncludeDirty() {
		t.Fatalf("expected ApproveAndStartRun include_dirty=false, got true")
	}
	runID := approves[0].resp.GetRunId()
	if runID == "" {
		t.Fatal("expected non-empty runID from ApproveAndStartRun")
	}

	var finalBranch string
	doneDeadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(doneDeadline) {
		r, gerr := rawClient.GetRun(ctx, &cartv1.GetRunRequest{RunId: runID})
		if gerr == nil && r.GetSummary().GetStatus() == cartv1.RunStatus_RUN_STATUS_COMPLETED {
			finalBranch = r.GetSummary().GetFinalBranch()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if finalBranch == "" {
		r, _ := rawClient.GetRun(ctx, &cartv1.GetRunRequest{RunId: runID})
		t.Fatalf("run %q did not complete; last state=%+v", runID, r)
	}

	prog.Quit()
	select {
	case runErr := <-progErrCh:
		if runErr != nil {
			t.Fatalf("tea.Program.Run failed: %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tea.Program to quit")
	}

	// Verify exported branch contains the spec and implementation, excludes unrelated.txt, and host repo index is preserved.
	if got := runBin(t, repoDir, nil, "git", "show", finalBranch+":README.md"); !strings.Contains(got, "tui-flow-ok") {
		t.Fatalf("expected final branch README.md to contain tui-flow-ok, got:\n%s", got)
	}
	if got := runBin(t, repoDir, nil, "git", "show", finalBranch+":"+specRel); !strings.Contains(got, "# TUI Flow Specification") {
		t.Fatalf("expected final branch %s to contain spec, got:\n%s", specRel, got)
	}
	if treeFiles := runBin(t, repoDir, nil, "git", "ls-tree", "-r", "--name-only", finalBranch); strings.Contains(treeFiles, "unrelated.txt") {
		t.Fatalf("expected final branch NOT to contain unrelated.txt, got tree:\n%s", treeFiles)
	}
	if stagedAfter := runBin(t, repoDir, nil, "git", "diff", "--cached", "--name-only"); stagedAfter != "unrelated.txt" {
		t.Fatalf("expected unrelated.txt to remain staged after full workflow, got:\n%s", stagedAfter)
	}
	readmeOnDisk, err := os.ReadFile(filepath.Join(repoDir, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(readmeOnDisk) != "init\n" {
		t.Fatalf("expected user working tree README.md untouched, got %q", string(readmeOnDisk))
	}
}

func TestCLIAnalyzeUncommittedSpecReminderEndToEnd(t *testing.T) {
	binDir := t.TempDir()
	cartdBin := filepath.Join(binDir, "cartd")
	cartBin := filepath.Join(binDir, "cart")

	buildEnv := []string{"CGO_ENABLED=0", "GOPROXY=off"}
	runBin(t, ".", buildEnv, "go", "build", "-o", cartdBin, "./cmd/cartd")
	runBin(t, ".", buildEnv, "go", "build", "-o", cartBin, "./cmd/cart")

	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "cli-analyze-repo")
	stateDir := filepath.Join(tmp, "state")
	sockPath := filepath.Join(tmp, "cartd.sock")
	cfgPath := filepath.Join(tmp, "config.json")

	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runBin(t, repoDir, nil, "git", "init", "-b", "main")
	runBin(t, repoDir, nil, "git", "add", "-A")
	runBin(t, repoDir, nil, "git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init")

	mockPlanScript := `
prompt="$1"
spec_path=$(printf '%s\n' "$prompt" | head -n 1 | cut -d'` + "`" + `' -f2)
if [ -z "$spec_path" ]; then
  echo "could not parse spec_path" >&2
  exit 1
fi
mkdir -p "$(dirname "$spec_path")"
cat <<EOF > "$spec_path"
# CLI Reminder Spec
Target: $spec_path
EOF
case "$spec_path" in
  *staged-spec.md)
    git add -- "$spec_path"
    ;;
esac
printf 'analysis ok: %s\n' "$spec_path"
`

	daemonCmd := exec.Command(cartdBin, "--socket", sockPath, "--state-dir", stateDir, "--config", cfgPath)
	daemonCmd.Env = append(os.Environ(),
		"SHELL=/bin/sh",
		"CART_MOCK_PLAN_CMD="+mockPlanScript,
	)
	if err := daemonCmd.Start(); err != nil {
		t.Fatalf("start cartd: %v", err)
	}
	defer func() {
		_ = daemonCmd.Process.Signal(os.Interrupt)
		_, _ = daemonCmd.Process.Wait()
	}()
	waitForDaemonSocket(t, sockPath)

	cliEnv := []string{
		"CART_SOCKET=" + sockPath,
		"CART_CONFIG=" + cfgPath,
		"CART_STATE_DIR=" + stateDir,
		"CART_DAEMON_BIN=" + cartdBin,
	}

	headBefore := runBin(t, repoDir, nil, "git", "rev-parse", "HEAD")

	// 1. Untracked spec written without committing -> non-mutating stderr reminder printed, file remains untracked on disk.
	const untrackedSpec = "docs/cart/2026-12-17-cli-untracked-spec.md"
	stdout1, stderr1, code1 := runBinSeparate(t, tmp, cliEnv, cartBin, "analyze", "--harness", "mock", "--spec", untrackedSpec, "--repo", repoDir, "write cli spec")
	if code1 != 0 {
		t.Fatalf("expected `cart analyze` exit 0, got %d\nstdout:\n%s\nstderr:\n%s", code1, stdout1, stderr1)
	}
	if !strings.Contains(stdout1, "analysis ok: "+untrackedSpec) {
		t.Fatalf("expected stdout to contain analysis output, got:\n%s", stdout1)
	}
	for _, want := range []string{
		`note: spec "` + untrackedSpec + `" is untracked (not committed to HEAD)`,
		"git add -- " + untrackedSpec,
		"git commit --only",
		"--include-dirty",
	} {
		if !strings.Contains(stderr1, want) {
			t.Fatalf("expected `cart analyze` stderr to contain %q, got:\n%s", want, stderr1)
		}
	}
	if headAfter1 := runBin(t, repoDir, nil, "git", "rev-parse", "HEAD"); headAfter1 != headBefore {
		t.Fatalf("expected `cart analyze` NOT to mutate HEAD (before=%s after=%s)", headBefore, headAfter1)
	}
	raw1, err := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(untrackedSpec)))
	if err != nil || !strings.Contains(string(raw1), "Target: "+untrackedSpec) {
		t.Fatalf("expected untracked spec on disk: err=%v content=%q", err, string(raw1))
	}
	porcelain1, _, pCode1 := runBinSeparate(t, repoDir, nil, "git", "status", "--porcelain=v1", "--", untrackedSpec)
	if pCode1 != 0 || strings.TrimRight(porcelain1, "\r\n") != "?? "+untrackedSpec {
		t.Fatalf("expected spec to remain untracked on disk, got code=%d porcelain=%q", pCode1, porcelain1)
	}

	// 2. Staged-but-uncommitted spec -> non-mutating stderr reminder reports staged status, file remains staged and HEAD unchanged.
	const stagedSpec = "docs/cart/2026-12-17-cli-staged-spec.md"
	stdout2, stderr2, code2 := runBinSeparate(t, tmp, cliEnv, cartBin, "analyze", "--harness", "mock", "--spec", stagedSpec, "--repo", repoDir, "write staged spec")
	if code2 != 0 {
		t.Fatalf("expected staged `cart analyze` exit 0, got %d\nstdout:\n%s\nstderr:\n%s", code2, stdout2, stderr2)
	}
	if !strings.Contains(stdout2, "analysis ok: "+stagedSpec) {
		t.Fatalf("expected stdout to contain staged analysis output, got:\n%s", stdout2)
	}
	for _, want := range []string{
		`note: spec "` + stagedSpec + `" is staged (not committed to HEAD)`,
		"git commit --only",
		"--include-dirty",
	} {
		if !strings.Contains(stderr2, want) {
			t.Fatalf("expected staged `cart analyze` stderr to contain %q, got:\n%s", want, stderr2)
		}
	}
	if headAfter2 := runBin(t, repoDir, nil, "git", "rev-parse", "HEAD"); headAfter2 != headBefore {
		t.Fatalf("expected staged `cart analyze` NOT to mutate HEAD (before=%s after=%s)", headBefore, headAfter2)
	}
	porcelain2, _, pCode2 := runBinSeparate(t, repoDir, nil, "git", "status", "--porcelain=v1", "--", stagedSpec)
	if pCode2 != 0 || strings.TrimRight(porcelain2, "\r\n") != "A  "+stagedSpec {
		t.Fatalf("expected staged spec to remain staged on disk, got code=%d porcelain=%q", pCode2, porcelain2)
	}
}

func TestADRSupportEndToEnd(t *testing.T) {
	// Build both pure-Go CGO_ENABLED=0 binaries once for all ADR end-to-end subtests.
	binDir := t.TempDir()
	cartdBin := filepath.Join(binDir, "cartd")
	cartBin := filepath.Join(binDir, "cart")

	buildEnv := []string{"CGO_ENABLED=0", "GOPROXY=off"}
	runBin(t, ".", buildEnv, "go", "build", "-o", cartdBin, "./cmd/cartd")
	runBin(t, ".", buildEnv, "go", "build", "-o", cartBin, "./cmd/cart")

	writeFile := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	initGitRepo := func(t *testing.T, repoDir string) {
		t.Helper()
		runBin(t, repoDir, nil, "git", "init", "-b", "main")
		runBin(t, repoDir, nil, "git", "config", "user.name", "Test User")
		runBin(t, repoDir, nil, "git", "config", "user.email", "test@example.com")
		runBin(t, repoDir, nil, "git", "add", "-A")
		runBin(t, repoDir, nil, "git", "commit", "-m", "init")
	}

	startDaemon := func(t *testing.T, extraEnv ...string) (sockPath, stateDir, cfgPath string) {
		t.Helper()
		dTmp := t.TempDir()
		stateDir = filepath.Join(dTmp, "state")
		sockPath = filepath.Join(dTmp, "cartd.sock")
		cfgPath = filepath.Join(dTmp, "config.json")

		daemonCmd := exec.Command(cartdBin, "--socket", sockPath, "--state-dir", stateDir, "--config", cfgPath)
		daemonCmd.Env = append(append(os.Environ(), "SHELL=/bin/sh"), extraEnv...)
		if err := daemonCmd.Start(); err != nil {
			t.Fatalf("start cartd: %v", err)
		}
		t.Cleanup(func() {
			_ = daemonCmd.Process.Signal(os.Interrupt)
			_, _ = daemonCmd.Process.Wait()
		})
		waitForDaemonSocket(t, sockPath)
		return sockPath, stateDir, cfgPath
	}

	t.Run("CLI_Smoke_And_Transitions", func(t *testing.T) {
		tmp := t.TempDir()
		repoDir := filepath.Join(tmp, "adr-cli-repo")
		if err := os.MkdirAll(repoDir, 0o755); err != nil {
			t.Fatal(err)
		}

		const (
			implID       = "2026-12-10-use-embedded-nats"
			implRel      = "docs/adr/" + implID + ".md"
			propNoComID  = "2026-12-15-adopt-adr-cli"
			propNoComRel = "docs/adr/" + propNoComID + ".md"
			propComID    = "2026-12-16-zero-cgo-policy"
			propComRel   = "docs/adr/" + propComID + ".md"
		)

		implContent := "---\ntitle: Use Embedded NATS JetStream\nstatus: implemented\ndate: 2026-12-10\nauthor: architect\n---\n\n# Use Embedded NATS JetStream\n\n## Decision\nBundle NATS JetStream inside cartd.\n"
		propNoComContent := "---\ntitle: Adopt ADR CLI Commands\nstatus: proposed\ndate: 2026-12-15\nowner: platform\n---\n\n# Adopt ADR CLI Commands\n\n## Context\nOperators manage ADRs from the CLI.\n"
		propComContent := "---\ntitle: Enforce Zero CGO Policy\nstatus: proposed\ndate: 2026-12-16\n---\n\n# Enforce Zero CGO Policy\n\n## Decision\nKeep all Go binaries CGO_ENABLED=0.\n"

		writeFile(t, filepath.Join(repoDir, "README.md"), "base readme\n")
		writeFile(t, filepath.Join(repoDir, "docs/adr/README.md"), "# ADRs\n\nGeneral ADR index.\n")
		writeFile(t, filepath.Join(repoDir, filepath.FromSlash(implRel)), implContent)
		writeFile(t, filepath.Join(repoDir, filepath.FromSlash(propNoComRel)), propNoComContent)
		writeFile(t, filepath.Join(repoDir, filepath.FromSlash(propComRel)), propComContent)
		initGitRepo(t, repoDir)

		sockPath, stateDir, cfgPath := startDaemon(t)
		cliEnv := []string{
			"CART_SOCKET=" + sockPath,
			"CART_CONFIG=" + cfgPath,
			"CART_STATE_DIR=" + stateDir,
			"CART_DAEMON_BIN=" + cartdBin,
		}

		// 1. `cart adr validate`: exit 0 on valid docs/adr/, non-zero on invalid docs/adr/.
		valOut, valErr, valCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "adr", "validate")
		if valCode != 0 || !strings.Contains(valOut, "OK: 3 ADRs validated") {
			t.Fatalf("expected valid `cart adr validate` exit 0 with 3 ADRs, code=%d\nstdout:\n%s\nstderr:\n%s", valCode, valOut, valErr)
		}

		badADRPath := filepath.Join(repoDir, "docs/adr/2026-12-17-broken.md")
		writeFile(t, badADRPath, "---\ntitle: Broken ADR\nstatus: bogus\ndate: 2026-12-17\n---\n\nBody.\n")
		badOut, badErr, badCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "adr", "validate")
		if badCode == 0 || !strings.Contains(badErr, "docs/adr/2026-12-17-broken.md") {
			t.Fatalf("expected invalid `cart adr validate` non-zero exit mentioning broken ADR, code=%d\nstdout:\n%s\nstderr:\n%s", badCode, badOut, badErr)
		}
		if err := os.Remove(badADRPath); err != nil {
			t.Fatalf("remove broken ADR: %v", err)
		}
		if _, _, code := runBinSeparate(t, repoDir, cliEnv, cartBin, "adr", "validate"); code != 0 {
			t.Fatalf("expected `cart adr validate` to recover to exit 0 after removing broken ADR, got %d", code)
		}

		// 2. `cart adr list` (table, --json, and --status filter).
		listTableOut, listTableErr, listTableCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "adr", "list")
		if listTableCode != 0 {
			t.Fatalf("`cart adr list` failed (code=%d): %s", listTableCode, listTableErr)
		}
		for _, want := range []string{"ID", "STATUS", "DATE", "TITLE", "PATH", implID, propNoComID, propComID, "implemented", "proposed"} {
			if !strings.Contains(listTableOut, want) {
				t.Fatalf("expected table output to contain %q, got:\n%s", want, listTableOut)
			}
		}
		if strings.Contains(listTableOut, "README.md") {
			t.Fatalf("expected docs/adr/README.md not to be listed as an ADR, got:\n%s", listTableOut)
		}

		listJSONOut, listJSONErr, listJSONCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "adr", "list", "--json")
		if listJSONCode != 0 {
			t.Fatalf("`cart adr list --json` failed (code=%d): %s", listJSONCode, listJSONErr)
		}
		var jsonRecords []struct {
			ID            string `json:"id"`
			Path          string `json:"path"`
			Title         string `json:"title"`
			Status        string `json:"status"`
			Date          string `json:"date"`
			ApprovedAt    string `json:"approved_at"`
			ImplementedAt string `json:"implemented_at"`
		}
		if err := json.Unmarshal([]byte(listJSONOut), &jsonRecords); err != nil {
			t.Fatalf("unmarshal `cart adr list --json`: %v\n%s", err, listJSONOut)
		}
		if len(jsonRecords) != 3 {
			t.Fatalf("expected 3 JSON ADR records, got %d: %+v", len(jsonRecords), jsonRecords)
		}
		if jsonRecords[0].ID != implID || jsonRecords[0].Status != "implemented" || jsonRecords[0].Path != implRel {
			t.Fatalf("unexpected first JSON ADR record: %+v", jsonRecords[0])
		}
		if jsonRecords[1].ID != propNoComID || jsonRecords[1].Status != "proposed" {
			t.Fatalf("unexpected second JSON ADR record: %+v", jsonRecords[1])
		}
		if jsonRecords[2].ID != propComID || jsonRecords[2].Status != "proposed" {
			t.Fatalf("unexpected third JSON ADR record: %+v", jsonRecords[2])
		}

		// 3. `cart adr show` (both canonical ID and repo-relative path).
		showOut, showErr, showCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "adr", "show", implID)
		if showCode != 0 || showOut != implContent {
			t.Fatalf("`cart adr show %s` mismatch: code=%d stderr=%q\ngot:\n%q\nwant:\n%q", implID, showCode, showErr, showOut, implContent)
		}
		showByPathOut, showByPathErr, showByPathCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "adr", "show", propNoComRel)
		if showByPathCode != 0 || showByPathOut != propNoComContent {
			t.Fatalf("`cart adr show %s` mismatch: code=%d stderr=%q", propNoComRel, showByPathCode, showByPathErr)
		}

		// 4. `cart adr approve` without `--commit`: updates working tree, prints reminder, leaves HEAD unchanged.
		headBeforeNoCom := runBin(t, repoDir, nil, "git", "rev-parse", "HEAD")
		appNoComOut, appNoComErr, appNoComCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "adr", "approve", propNoComID)
		if appNoComCode != 0 {
			t.Fatalf("`cart adr approve` (no commit) failed (code=%d): stdout=%q stderr=%q", appNoComCode, appNoComOut, appNoComErr)
		}
		if !strings.Contains(appNoComOut, "approved") || !strings.Contains(appNoComOut, "--include-dirty") {
			t.Fatalf("expected working-tree approval message with --include-dirty reminder, got:\n%s", appNoComOut)
		}
		if headAfterNoCom := runBin(t, repoDir, nil, "git", "rev-parse", "HEAD"); headAfterNoCom != headBeforeNoCom {
			t.Fatalf("expected `cart adr approve` without --commit not to advance HEAD (before=%s after=%s)", headBeforeNoCom, headAfterNoCom)
		}
		updatedNoComRaw, err := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(propNoComRel)))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"status: approved", "approved_at:", "owner: platform", "Operators manage ADRs from the CLI."} {
			if !strings.Contains(string(updatedNoComRaw), want) {
				t.Fatalf("expected approved ADR to contain %q, got:\n%s", want, string(updatedNoComRaw))
			}
		}

		// 5. `cart adr approve --commit`: commits ONLY target ADR, leaving unrelated staged and dirty files untouched.
		writeFile(t, filepath.Join(repoDir, "staged-unrelated.txt"), "staged content\n")
		runBin(t, repoDir, nil, "git", "add", "--", "staged-unrelated.txt")
		writeFile(t, filepath.Join(repoDir, "README.md"), "dirty unstaged readme\n")

		appComOut, appComErr, appComCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "adr", "approve", "--commit", propComID)
		if appComCode != 0 {
			t.Fatalf("`cart adr approve --commit` failed (code=%d): stdout=%q stderr=%q", appComCode, appComOut, appComErr)
		}
		if !strings.Contains(appComOut, "committed") || strings.Contains(appComOut, "--include-dirty") {
			t.Fatalf("unexpected `cart adr approve --commit` output:\n%s", appComOut)
		}
		if subj := runBin(t, repoDir, nil, "git", "show", "-s", "--format=%s", "HEAD"); subj != "adr: approve "+propComID {
			t.Fatalf("unexpected approve commit subject: %q", subj)
		}
		if committedFiles := runBin(t, repoDir, nil, "git", "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD"); committedFiles != propComRel {
			t.Fatalf("expected single-file approve commit touching ONLY %q, got:\n%s", propComRel, committedFiles)
		}
		if staged := runBin(t, repoDir, nil, "git", "diff", "--cached", "--name-only"); staged != "staged-unrelated.txt" {
			t.Fatalf("expected staged-unrelated.txt to remain staged untouched, got:\n%s", staged)
		}
		dirtyFiles := runBin(t, repoDir, nil, "git", "diff", "--name-only")
		for _, wantDirty := range []string{"README.md", propNoComRel} {
			if !strings.Contains(dirtyFiles, wantDirty) {
				t.Fatalf("expected %q to remain dirty in working tree, got:\n%s", wantDirty, dirtyFiles)
			}
		}
		if st := runBin(t, repoDir, nil, "git", "status", "--porcelain=v1", "--", propComRel); st != "" {
			t.Fatalf("expected %q to be clean after --commit, got %q", propComRel, st)
		}

		// 6. `cart adr implement` without `--commit` and with `--commit`.
		headBeforeImplNoCom := runBin(t, repoDir, nil, "git", "rev-parse", "HEAD")
		impNoComOut, impNoComErr, impNoComCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "adr", "implement", propNoComID)
		if impNoComCode != 0 {
			t.Fatalf("`cart adr implement` (no commit) failed (code=%d): stdout=%q stderr=%q", impNoComCode, impNoComOut, impNoComErr)
		}
		if !strings.Contains(impNoComOut, "implemented") || !strings.Contains(impNoComOut, "--include-dirty") {
			t.Fatalf("expected working-tree implement message with --include-dirty reminder, got:\n%s", impNoComOut)
		}
		if headAfterImplNoCom := runBin(t, repoDir, nil, "git", "rev-parse", "HEAD"); headAfterImplNoCom != headBeforeImplNoCom {
			t.Fatalf("expected `cart adr implement` without --commit not to advance HEAD")
		}
		impListOut, impListErr, impListCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "adr", "list", "--status", "implemented", "--json")
		if impListCode != 0 {
			t.Fatalf("`cart adr list --status implemented --json` failed: %s", impListErr)
		}
		if !strings.Contains(impListOut, propNoComID) || !strings.Contains(impListOut, `"implemented_at"`) {
			t.Fatalf("expected %s to appear as implemented with implemented_at, got:\n%s", propNoComID, impListOut)
		}

		impComOut, impComErr, impComCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "adr", "implement", "--commit", propComID)
		if impComCode != 0 {
			t.Fatalf("`cart adr implement --commit` failed (code=%d): stdout=%q stderr=%q", impComCode, impComOut, impComErr)
		}
		if !strings.Contains(impComOut, "committed") || strings.Contains(impComOut, "--include-dirty") {
			t.Fatalf("unexpected `cart adr implement --commit` output:\n%s", impComOut)
		}
		if subj := runBin(t, repoDir, nil, "git", "show", "-s", "--format=%s", "HEAD"); subj != "adr: implement "+propComID {
			t.Fatalf("unexpected implement commit subject: %q", subj)
		}
		if committedFiles := runBin(t, repoDir, nil, "git", "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD"); committedFiles != propComRel {
			t.Fatalf("expected single-file implement commit touching ONLY %q, got:\n%s", propComRel, committedFiles)
		}
		if staged := runBin(t, repoDir, nil, "git", "diff", "--cached", "--name-only"); staged != "staged-unrelated.txt" {
			t.Fatalf("expected staged-unrelated.txt to remain staged after implement --commit, got:\n%s", staged)
		}
		if dirtyAfter := runBin(t, repoDir, nil, "git", "diff", "--name-only"); !strings.Contains(dirtyAfter, "README.md") {
			t.Fatalf("expected README.md to remain dirty after implement --commit, got:\n%s", dirtyAfter)
		}

		// 7. `cart eval` on a plan using `adrs=[...]` (normalizes paths, deduplicates, sorts).
		planFile := filepath.Join(tmp, "adr-eval.star")
		planSrc := `
def plan(root):
    return node(
        id = "adr-step",
        base = root,
        goal = "implement with selected ADRs",
        inputs = ["README.md"],
        allow_write = ["README.md"],
        adrs = ["` + propComRel + `", "` + propNoComID + `", "` + propNoComID + `"],
        executor = "mock",
        oracle = cmd("true"),
        retries = 0,
        mode = "unisolated",
    )
`
		writeFile(t, planFile, planSrc)
		evalOut, evalErr, evalCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "eval", planFile)
		if evalCode != 0 {
			t.Fatalf("`cart eval` failed (code=%d): %s", evalCode, evalErr)
		}
		wantADRsPreview := "adrs=[" + propNoComID + " " + propComID + "]"
		if !strings.Contains(evalOut, "Graph Digest:") || !strings.Contains(evalOut, wantADRsPreview) {
			t.Fatalf("expected `cart eval` preview to contain %q, got:\n%s", wantADRsPreview, evalOut)
		}
	})

	t.Run("LiveDaemon_WorktreeHiding_Preservation_And_Boundaries", func(t *testing.T) {
		tmp := t.TempDir()
		repoDir := filepath.Join(tmp, "adr-workflow-repo")
		if err := os.MkdirAll(repoDir, 0o755); err != nil {
			t.Fatal(err)
		}

		const (
			implID       = "2026-12-10-embedded-nats"
			implRel      = "docs/adr/" + implID + ".md"
			selAppID     = "2026-12-11-selected-cache"
			selAppRel    = "docs/adr/" + selAppID + ".md"
			unselAppID   = "2026-12-12-unselected-ui"
			unselAppRel  = "docs/adr/" + unselAppID + ".md"
			proposedID   = "2026-12-13-proposed-draft"
			proposedRel  = "docs/adr/" + proposedID + ".md"
			adrReadmeRel = "docs/adr/README.md"
		)

		implContent := "---\ntitle: Use Embedded NATS\nstatus: implemented\ndate: 2026-12-10\n---\n\n# Use Embedded NATS\n\nImplemented architecture.\n"
		selAppContent := "---\ntitle: Selected Cache Design\nstatus: approved\ndate: 2026-12-11\n---\n\n# Selected Cache Design\n\nApproved for this task.\n"
		unselAppContent := "---\ntitle: Unselected UI Direction\nstatus: approved\ndate: 2026-12-12\n---\n\n# Unselected UI Direction\n\nUNSELECTED_SECRET_BYTES_12345\n"
		proposedContent := "---\ntitle: Proposed Draft Decision\nstatus: proposed\ndate: 2026-12-13\n---\n\n# Proposed Draft Decision\n\nPROPOSED_SECRET_BYTES_67890\n"
		readmeADRContent := "# Architecture Decision Records\n\nIndex file always visible.\n"

		writeFile(t, filepath.Join(repoDir, "README.md"), "initial\n")
		writeFile(t, filepath.Join(repoDir, filepath.FromSlash(adrReadmeRel)), readmeADRContent)
		writeFile(t, filepath.Join(repoDir, filepath.FromSlash(implRel)), implContent)
		writeFile(t, filepath.Join(repoDir, filepath.FromSlash(selAppRel)), selAppContent)
		writeFile(t, filepath.Join(repoDir, filepath.FromSlash(unselAppRel)), unselAppContent)
		writeFile(t, filepath.Join(repoDir, filepath.FromSlash(proposedRel)), proposedContent)
		initGitRepo(t, repoDir)

		capturedPromptFile := filepath.Join(tmp, "captured-exec-prompt.txt")
		mockExecScript := `
set -eu
prompt="$1"
if printf '%s' "$prompt" | grep -q "Node: verify-adr-visibility"; then
  printf '%s' "$prompt" > "` + capturedPromptFile + `"
  test -f "` + adrReadmeRel + `"
  test -f "` + implRel + `"
  test -f "` + selAppRel + `"
  test ! -e "` + unselAppRel + `"
  test ! -e "` + proposedRel + `"
  if [ -n "$(git status --porcelain)" ]; then
    echo "expected clean git status in filtered worktree" >&2
    git status --porcelain >&2
    exit 1
  fi
  if git ls-files docs/adr | grep -Eq '(` + unselAppID + `|` + proposedID + `)'; then
    echo "hidden ADR leaked into git index" >&2
    exit 1
  fi
  echo "adr-visibility-ok" >> README.md
elif printf '%s' "$prompt" | grep -q "Node: rogue-approved"; then
  cat <<'EOF' > docs/adr/2026-12-18-rogue-approved.md
---
title: Rogue Approved ADR
status: approved
date: 2026-12-18
---

# Rogue Approved ADR

Executor attempted to self-approve an ADR.
EOF
elif printf '%s' "$prompt" | grep -q "Node: rogue-implemented"; then
  cat <<'EOF' > docs/adr/2026-12-18-rogue-implemented.md
---
title: Rogue Implemented ADR
status: implemented
date: 2026-12-18
---

# Rogue Implemented ADR

Executor attempted to self-mark an ADR as implemented.
EOF
else
  echo "unexpected mock prompt: $prompt" >&2
  exit 1
fi
`
		sockPath, stateDir, cfgPath := startDaemon(t, "CART_MOCK_CMD="+mockExecScript)
		cliEnv := []string{
			"CART_SOCKET=" + sockPath,
			"CART_CONFIG=" + cfgPath,
			"CART_STATE_DIR=" + stateDir,
			"CART_DAEMON_BIN=" + cartdBin,
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		client, conn, err := rpc.DialUnix(ctx, sockPath)
		if err != nil {
			t.Fatalf("DialUnix: %v", err)
		}
		defer conn.Close()

		// 1. Hard worktree hiding + structured ADR index + transparent preservation + complete Oracle tree.
		visibilityPlanFile := filepath.Join(tmp, "visibility.star")
		visibilityPlanSrc := `
def plan(root):
    return node(
        id = "verify-adr-visibility",
        base = root,
        goal = "verify ADR worktree filtering and preservation",
        inputs = ["README.md"],
        allow_write = ["README.md"],
        adrs = ["` + selAppID + `"],
        executor = "mock",
        oracle = cmd("grep -q 'adr-visibility-ok' README.md && test -f ` + adrReadmeRel + ` && test -f ` + implRel + ` && test -f ` + selAppRel + ` && grep -q 'UNSELECTED_SECRET_BYTES_12345' ` + unselAppRel + ` && grep -q 'PROPOSED_SECRET_BYTES_67890' ` + proposedRel + `"),
        retries = 0,
        mode = "unisolated",
    )
`
		writeFile(t, visibilityPlanFile, visibilityPlanSrc)

		runOut, runErr, runCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "run", "--approve", visibilityPlanFile)
		if runCode != 0 {
			t.Fatalf("`cart run --approve` visibility plan failed (code=%d)\nstdout:\n%s\nstderr:\n%s", runCode, runOut, runErr)
		}
		var visRunID string
		for _, line := range strings.Split(runOut, "\n") {
			if strings.HasPrefix(line, "run_id=") {
				visRunID = strings.TrimSpace(strings.TrimPrefix(line, "run_id="))
			}
		}
		if visRunID == "" {
			t.Fatalf("could not parse run_id from:\n%s", runOut)
		}

		var finalBranch string
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			r, gerr := client.GetRun(ctx, &cartv1.GetRunRequest{RunId: visRunID})
			if gerr == nil && r.GetSummary().GetStatus() == cartv1.RunStatus_RUN_STATUS_COMPLETED {
				finalBranch = r.GetSummary().GetFinalBranch()
				break
			}
			if gerr == nil && (r.GetSummary().GetStatus() == cartv1.RunStatus_RUN_STATUS_PAUSED || r.GetSummary().GetStatus() == cartv1.RunStatus_RUN_STATUS_FAILED) {
				t.Fatalf("visibility run unexpectedly stopped/paused: %+v", r)
			}
			time.Sleep(50 * time.Millisecond)
		}
		if finalBranch == "" {
			r, _ := client.GetRun(ctx, &cartv1.GetRunRequest{RunId: visRunID})
			t.Fatalf("visibility run %q did not complete; last state=%+v", visRunID, r)
		}

		// Verify managed prompt contained the structured ADR index and omitted hidden ADRs.
		promptBytes, err := os.ReadFile(capturedPromptFile)
		if err != nil {
			t.Fatalf("read captured executor prompt: %v", err)
		}
		promptText := string(promptBytes)
		for _, want := range []string{
			"Implemented ADRs (binding architecture — read before making changes):",
			"- " + implID + " [implemented] — Use Embedded NATS (" + implRel + ")",
			"Selected Approved ADRs (approved, not yet implemented — relevant to this task):",
			"- " + selAppID + " [approved] — Selected Cache Design (" + selAppRel + ")",
		} {
			if !strings.Contains(promptText, want) {
				t.Fatalf("expected managed prompt to contain %q, got:\n%s", want, promptText)
			}
		}
		for _, forbidden := range []string{unselAppID, proposedID, "UNSELECTED_SECRET_BYTES_12345", "PROPOSED_SECRET_BYTES_67890"} {
			if strings.Contains(promptText, forbidden) {
				t.Fatalf("expected managed prompt NOT to contain hidden ADR %q, got:\n%s", forbidden, promptText)
			}
		}

		// Verify accepted snapshot preserves hidden ADRs byte-for-byte alongside the accepted edit.
		gitShowExact := func(refPath string) string {
			t.Helper()
			out, stderr, code := runBinSeparate(t, repoDir, nil, "git", "show", refPath)
			if code != 0 {
				t.Fatalf("git show %s failed (code=%d): %s", refPath, code, stderr)
			}
			return out
		}
		if got := gitShowExact(finalBranch + ":" + unselAppRel); got != unselAppContent {
			t.Fatalf("unselected approved ADR not preserved byte-for-byte in accepted snapshot:\ngot:  %q\nwant: %q", got, unselAppContent)
		}
		if got := gitShowExact(finalBranch + ":" + proposedRel); got != proposedContent {
			t.Fatalf("proposed ADR not preserved byte-for-byte in accepted snapshot:\ngot:  %q\nwant: %q", got, proposedContent)
		}
		if got := gitShowExact(finalBranch + ":" + implRel); got != implContent {
			t.Fatalf("implemented ADR not preserved byte-for-byte in accepted snapshot:\ngot:  %q\nwant: %q", got, implContent)
		}
		if got := gitShowExact(finalBranch + ":" + selAppRel); got != selAppContent {
			t.Fatalf("selected approved ADR not preserved byte-for-byte in accepted snapshot:\ngot:  %q\nwant: %q", got, selAppContent)
		}
		if got := gitShowExact(finalBranch + ":README.md"); !strings.Contains(got, "adr-visibility-ok") {
			t.Fatalf("accepted snapshot missing executor edit in README.md: %q", got)
		}

		// 2. Fail-fast rejection at StartRun when a plan references a proposed ADR.
		runsBefore, err := client.ListRuns(ctx, &cartv1.ListRunsRequest{})
		if err != nil {
			t.Fatalf("ListRuns before proposed rejection: %v", err)
		}
		proposedPlanFile := filepath.Join(tmp, "proposed-ref.star")
		proposedPlanSrc := `
def plan(root):
    return node(
        id = "uses-proposed",
        base = root,
        goal = "should fail fast before run creation",
        inputs = ["README.md"],
        allow_write = ["README.md"],
        adrs = ["` + proposedID + `"],
        executor = "mock",
        oracle = cmd("true"),
        retries = 0,
        mode = "unisolated",
    )
`
		writeFile(t, proposedPlanFile, proposedPlanSrc)

		_, startErr := client.ApproveAndStartRun(ctx, &cartv1.ApproveAndStartRunRequest{
			RepoDir:  repoDir,
			Filename: "proposed-ref.star",
			Source:   []byte(proposedPlanSrc),
		})
		if startErr == nil {
			t.Fatal("expected ApproveAndStartRun to fail fast when plan references a proposed ADR")
		}
		if status.Code(startErr) != codes.FailedPrecondition {
			t.Fatalf("expected FailedPrecondition for proposed ADR in StartRun, got %v: %v", status.Code(startErr), startErr)
		}
		if !strings.Contains(startErr.Error(), proposedID) || !strings.Contains(strings.ToLower(startErr.Error()), "proposed") {
			t.Fatalf("expected StartRun error to mention %q and proposed, got: %v", proposedID, startErr)
		}

		cliFailOut, cliFailErr, cliFailCode := runBinSeparate(t, repoDir, cliEnv, cartBin, "run", "--approve", proposedPlanFile)
		if cliFailCode == 0 || !strings.Contains(strings.ToLower(cliFailErr), "proposed") {
			t.Fatalf("expected CLI `cart run --approve` to reject proposed ADR, code=%d\nstdout:\n%s\nstderr:\n%s", cliFailCode, cliFailOut, cliFailErr)
		}

		runsAfter, err := client.ListRuns(ctx, &cartv1.ListRunsRequest{})
		if err != nil {
			t.Fatalf("ListRuns after proposed rejection: %v", err)
		}
		if len(runsAfter.GetRuns()) != len(runsBefore.GetRuns()) {
			t.Fatalf("expected no run to be persisted on fail-fast rejection: before=%d after=%d", len(runsBefore.GetRuns()), len(runsAfter.GetRuns()))
		}

		// 3. Host-side trust boundary rejection if untrusted executor creates an approved or implemented ADR.
		for _, tc := range []struct {
			nodeID     string
			wantStatus string
		}{
			{nodeID: "rogue-approved", wantStatus: "approved"},
			{nodeID: "rogue-implemented", wantStatus: "implemented"},
		} {
			rogueSrc := `
def plan(root):
    return node(
        id = "` + tc.nodeID + `",
        base = root,
        goal = "attempt forbidden ADR creation",
        inputs = ["README.md"],
        allow_write = ["docs/adr/**"],
        executor = "mock",
        oracle = cmd("true"),
        retries = 0,
        mode = "unisolated",
    )
`
			resp, err := client.ApproveAndStartRun(ctx, &cartv1.ApproveAndStartRunRequest{
				RepoDir:  repoDir,
				Filename: tc.nodeID + ".star",
				Source:   []byte(rogueSrc),
			})
			if err != nil {
				t.Fatalf("ApproveAndStartRun(%s): %v", tc.nodeID, err)
			}
			rogueRunID := resp.GetRunId()

			var pausedResp *cartv1.GetRunResponse
			pauseDeadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(pauseDeadline) {
				r, gerr := client.GetRun(ctx, &cartv1.GetRunRequest{RunId: rogueRunID})
				if gerr == nil && len(r.GetNodes()) == 1 {
					st := r.GetNodes()[0].GetStatus()
					if st == cartv1.NodeStatus_NODE_STATUS_PAUSED_FAILED {
						pausedResp = r
						break
					}
					if st == cartv1.NodeStatus_NODE_STATUS_PASSED {
						t.Fatalf("node %s unexpectedly passed host-side ADR trust boundary!", tc.nodeID)
					}
				}
				time.Sleep(50 * time.Millisecond)
			}
			if pausedResp == nil {
				r, _ := client.GetRun(ctx, &cartv1.GetRunRequest{RunId: rogueRunID})
				t.Fatalf("node %s did not pause on ADR boundary violation; last state=%+v", tc.nodeID, r)
			}
			if pausedResp.GetSummary().GetStatus() != cartv1.RunStatus_RUN_STATUS_PAUSED {
				t.Fatalf("expected run %s to be RUN_STATUS_PAUSED, got %v", rogueRunID, pausedResp.GetSummary().GetStatus())
			}
			lastErr := pausedResp.GetNodes()[0].GetLastError()
			if !strings.Contains(lastErr, "ADR boundary violation") || !strings.Contains(lastErr, tc.wantStatus) {
				t.Fatalf("expected LastError for %s to report ADR boundary violation for %q, got:\n%s", tc.nodeID, tc.wantStatus, lastErr)
			}
			if branch := pausedResp.GetNodes()[0].GetExportedBranch(); branch != "" {
				t.Fatalf("expected rejected node %s not to export a branch, got %q", tc.nodeID, branch)
			}
			// Verify via `cart logs --jsonl` that boundary check failed and oracle never executed.
			jsonlOut := runBin(t, repoDir, cliEnv, cartBin, "logs", "--jsonl", rogueRunID)
			if !strings.Contains(jsonlOut, `"type":"BoundaryChecked"`) {
				t.Fatalf("expected BoundaryChecked event in logs for %s:\n%s", tc.nodeID, jsonlOut)
			}
			if strings.Contains(jsonlOut, `"type":"OracleChecked"`) {
				t.Fatalf("expected OracleChecked NOT to fire after host-side ADR boundary rejection for %s:\n%s", tc.nodeID, jsonlOut)
			}
		}
	})

	t.Run("GRPC_StartPTY_ADRPropose_And_AccessControl", func(t *testing.T) {
		tmp := t.TempDir()
		repoDir := filepath.Join(tmp, "adr-grpc-repo")
		if err := os.MkdirAll(repoDir, 0o755); err != nil {
			t.Fatal(err)
		}

		const (
			implID      = "2026-12-10-embedded-nats"
			implRel     = "docs/adr/" + implID + ".md"
			selAppID    = "2026-12-11-selected-cache"
			selAppRel   = "docs/adr/" + selAppID + ".md"
			unselAppID  = "2026-12-12-unselected-ui"
			unselAppRel = "docs/adr/" + unselAppID + ".md"
			proposedID  = "2026-12-13-proposed-draft"
			proposedRel = "docs/adr/" + proposedID + ".md"
			newPropID   = "2026-12-18-transport-framing"
			newPropRel  = "docs/adr/" + newPropID + ".md"
		)

		writeFile(t, filepath.Join(repoDir, "README.md"), "grpc repo\n")
		writeFile(t, filepath.Join(repoDir, filepath.FromSlash(implRel)), "---\ntitle: Use Embedded NATS\nstatus: implemented\ndate: 2026-12-10\n---\n\n# Use Embedded NATS\n\nImplemented.\n")
		writeFile(t, filepath.Join(repoDir, filepath.FromSlash(selAppRel)), "---\ntitle: Selected Cache Design\nstatus: approved\ndate: 2026-12-11\n---\n\n# Selected Cache Design\n\nApproved.\n")
		writeFile(t, filepath.Join(repoDir, filepath.FromSlash(unselAppRel)), "---\ntitle: Unselected UI Direction\nstatus: approved\ndate: 2026-12-12\n---\n\n# Unselected UI Direction\n\nApproved but unselected.\n")
		writeFile(t, filepath.Join(repoDir, filepath.FromSlash(proposedRel)), "---\ntitle: Proposed Draft Decision\nstatus: proposed\ndate: 2026-12-13\n---\n\n# Proposed Draft Decision\n\nStill proposed.\n")
		initGitRepo(t, repoDir)

		proposePromptFile := filepath.Join(tmp, "propose-prompt.txt")
		mockPlanScript := `
set -eu
prompt="$1"
printf '%s' "$prompt" > "` + proposePromptFile + `"
mkdir -p docs/adr
cat <<'EOF' > "` + newPropRel + `"
---
title: Transport Framing Contract
status: proposed
date: 2026-12-18
---

# Transport Framing Contract

## Context
Need deterministic framing for control messages.

## Decision
Use length-prefixed Protobuf messages over gRPC.

## Consequences
Strict schema evolution.

## Alternatives Considered
Raw newline-delimited JSON.
EOF
printf 'adr propose ok\n'
`
		sockPath, _, _ := startDaemon(t, "CART_MOCK_PLAN_CMD="+mockPlanScript)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		client, conn, err := rpc.DialUnix(ctx, sockPath)
		if err != nil {
			t.Fatalf("DialUnix: %v", err)
		}
		defer conn.Close()

		// 1. Live gRPC ValidateADRs, ListADRs, GetADR, and TransitionADR precondition checks.
		valResp, err := client.ValidateADRs(ctx, &cartv1.ValidateADRsRequest{RepoDir: repoDir})
		if err != nil || !valResp.GetValid() || len(valResp.GetAdrs()) != 4 || len(valResp.GetErrors()) != 0 {
			t.Fatalf("ValidateADRs: resp=%+v err=%v", valResp, err)
		}
		listResp, err := client.ListADRs(ctx, &cartv1.ListADRsRequest{
			RepoDir:      repoDir,
			StatusFilter: cartv1.ADRStatus_ADR_STATUS_APPROVED,
		})
		if err != nil || len(listResp.GetAdrs()) != 2 {
			t.Fatalf("ListADRs(APPROVED): resp=%+v err=%v", listResp, err)
		}
		getResp, err := client.GetADR(ctx, &cartv1.GetADRRequest{RepoDir: repoDir, Id: selAppID})
		if err != nil || getResp.GetInfo().GetStatus() != cartv1.ADRStatus_ADR_STATUS_APPROVED || !strings.Contains(getResp.GetContent(), "Selected Cache Design") {
			t.Fatalf("GetADR(%s): resp=%+v err=%v", selAppID, getResp, err)
		}
		if _, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
			RepoDir:      repoDir,
			Id:           proposedID,
			TargetStatus: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED,
		}); status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("expected FailedPrecondition for proposed->implemented transition, got %v (%v)", status.Code(err), err)
		}

		// 2. StartPTY(PTY_KIND_ADR_PROPOSE) with valid approved adr_ids and explicit adr_path.
		sessResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
			Kind:    cartv1.PTYKind_PTY_KIND_ADR_PROPOSE,
			Harness: "mock",
			RepoDir: repoDir,
			Rows:    24,
			Cols:    80,
			Prompt:  "propose transport framing contract",
			AdrIds:  []string{selAppID},
			AdrPath: newPropRel,
		})
		if err != nil {
			t.Fatalf("StartPTY(PTY_KIND_ADR_PROPOSE): %v", err)
		}
		rPipe, wPipe, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		_ = wPipe.Close()
		defer rPipe.Close()
		var ptyOut bytes.Buffer
		exitCode, err := rpc.AttachPTYInteractive(ctx, client, sessResp.GetSessionId(), rPipe, &ptyOut)
		if err != nil || exitCode != 0 || !strings.Contains(ptyOut.String(), "adr propose ok") {
			t.Fatalf("AttachPTYInteractive(PTY_KIND_ADR_PROPOSE): code=%d err=%v out=%q", exitCode, err, ptyOut.String())
		}

		proposePromptRaw, err := os.ReadFile(proposePromptFile)
		if err != nil {
			t.Fatalf("read captured propose prompt: %v", err)
		}
		proposePrompt := string(proposePromptRaw)
		for _, want := range []string{
			newPropRel,
			"propose transport framing contract",
			"status: proposed",
			"Implemented ADRs (binding architecture — read before making changes):",
			"- " + implID + " [implemented] — Use Embedded NATS (" + implRel + ")",
			"Selected Approved ADRs (approved, not yet implemented — relevant to this task):",
			"- " + selAppID + " [approved] — Selected Cache Design (" + selAppRel + ")",
		} {
			if !strings.Contains(proposePrompt, want) {
				t.Fatalf("expected ADR propose prompt to contain %q, got:\n%s", want, proposePrompt)
			}
		}
		for _, forbidden := range []string{unselAppID, proposedID} {
			if strings.Contains(proposePrompt, forbidden) {
				t.Fatalf("expected ADR propose prompt NOT to include %q, got:\n%s", forbidden, proposePrompt)
			}
		}

		// Verify newly proposed ADR is valid and has PROPOSED status via gRPC.
		valAfter, err := client.ValidateADRs(ctx, &cartv1.ValidateADRsRequest{RepoDir: repoDir})
		if err != nil || !valAfter.GetValid() || len(valAfter.GetAdrs()) != 5 {
			t.Fatalf("ValidateADRs after propose: resp=%+v err=%v", valAfter, err)
		}
		getNew, err := client.GetADR(ctx, &cartv1.GetADRRequest{RepoDir: repoDir, Id: newPropID})
		if err != nil || getNew.GetInfo().GetStatus() != cartv1.ADRStatus_ADR_STATUS_PROPOSED {
			t.Fatalf("GetADR(%s): resp=%+v err=%v", newPropID, getNew, err)
		}

		// 3. StartPTY(PTY_KIND_ADR_PROPOSE) rejects invalid adr_path.
		if _, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
			Kind:    cartv1.PTYKind_PTY_KIND_ADR_PROPOSE,
			Harness: "mock",
			RepoDir: repoDir,
			Rows:    24,
			Cols:    80,
			AdrPath: "../escape.md",
		}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("expected InvalidArgument for invalid adr_path, got %v (%v)", status.Code(err), err)
		}

		// 4. StartPTY with adr_ids referencing a proposed ADR is rejected across ADR_PROPOSE, ANALYSIS, and PLANNING.
		for _, kind := range []cartv1.PTYKind{
			cartv1.PTYKind_PTY_KIND_ADR_PROPOSE,
			cartv1.PTYKind_PTY_KIND_ANALYSIS,
			cartv1.PTYKind_PTY_KIND_PLANNING,
		} {
			_, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
				Kind:    kind,
				Harness: "mock",
				RepoDir: repoDir,
				Rows:    24,
				Cols:    80,
				Prompt:  "should reject proposed adr",
				AdrIds:  []string{proposedID},
			})
			if err == nil {
				t.Fatalf("expected StartPTY(%v) to reject proposed ADR %q", kind, proposedID)
			}
			if status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("expected FailedPrecondition for StartPTY(%v) with proposed ADR, got %v: %v", kind, status.Code(err), err)
			}
			if !strings.Contains(strings.ToLower(err.Error()), "proposed") {
				t.Fatalf("expected StartPTY(%v) error to mention proposed, got: %v", kind, err)
			}
		}

		// 5. TransitionADR via gRPC without commit (proposed -> approved) and with commit (approved -> implemented).
		appResp, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
			RepoDir:      repoDir,
			Id:           newPropID,
			TargetStatus: cartv1.ADRStatus_ADR_STATUS_APPROVED,
			Commit:       false,
		})
		if err != nil || appResp.GetCommitted() || appResp.GetInfo().GetStatus() != cartv1.ADRStatus_ADR_STATUS_APPROVED || appResp.GetInfo().GetApprovedAt() == "" {
			t.Fatalf("TransitionADR(APPROVED, commit=false): resp=%+v err=%v", appResp, err)
		}
		impResp, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
			RepoDir:      repoDir,
			Id:           newPropID,
			TargetStatus: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED,
			Commit:       true,
		})
		if err != nil || !impResp.GetCommitted() || impResp.GetCommitSha() == "" || impResp.GetInfo().GetStatus() != cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED || impResp.GetInfo().GetImplementedAt() == "" {
			t.Fatalf("TransitionADR(IMPLEMENTED, commit=true): resp=%+v err=%v", impResp, err)
		}
	})
}

// e2eFakeOCIClient is a thread-safe fake runner.OCIClient for containerless fake-OCI e2e tests.
type e2eFakeOCIClient struct {
	mu           sync.Mutex
	rt           runner.OCIRuntimeInfo
	images       map[string]*runner.ImageInfo
	probeResults map[string]map[string]runner.ReadinessStatus
	detectCalls  int
	inspectCalls []string
	probeCalls   int
	forceRemoved []string
	realCLI      *runner.CLIOciClient
}

func newE2EFakeOCIClient(defaultDigest string) *e2eFakeOCIClient {
	return &e2eFakeOCIClient{
		rt: runner.OCIRuntimeInfo{
			Kind:      "podman",
			Binary:    "/usr/bin/podman",
			Version:   "5.2.0",
			Available: true,
			Rootless:  true,
			Detail:    "podman 5.2.0 (rootless)",
		},
		images: map[string]*runner.ImageInfo{
			config.DefaultSandboxImage: {
				Ref:      config.DefaultSandboxImage,
				Digest:   defaultDigest,
				Platform: "linux/amd64",
				User:     "1000:1000",
			},
		},
		probeResults: make(map[string]map[string]runner.ReadinessStatus),
		realCLI:      runner.NewCLIOciClient(),
	}
}

func (f *e2eFakeOCIClient) DetectRuntime(_ context.Context, _ string) runner.OCIRuntimeInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.detectCalls++
	return f.rt
}

func (f *e2eFakeOCIClient) InspectImage(_ context.Context, _ runner.OCIRuntimeInfo, ref string, _ string) (*runner.ImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inspectCalls = append(f.inspectCalls, ref)
	img, ok := f.images[ref]
	if !ok || img == nil {
		return nil, fmt.Errorf("sandbox image %q not found locally (pull_policy=never)", ref)
	}
	cp := *img
	return &cp, nil
}

func (f *e2eFakeOCIClient) ProbeHarnessesInImage(_ context.Context, _ runner.OCIRuntimeInfo, img *runner.ImageInfo, specs []runner.HarnessProbeSpec) map[string]runner.ReadinessStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probeCalls++
	out := make(map[string]runner.ReadinessStatus, len(specs))
	var byImg map[string]runner.ReadinessStatus
	if img != nil {
		byImg = f.probeResults[img.Ref]
	}
	for _, s := range specs {
		if byImg != nil {
			if st, ok := byImg[s.Name]; ok {
				out[s.Name] = st
				continue
			}
		}
		if s.Name == "mock" {
			out[s.Name] = runner.ReadinessStatus{
				Name:      "mock",
				Binary:    "/bin/sh",
				Installed: true,
				Ready:     true,
				Detail:    "built-in deterministic test harness (container sh)",
			}
			continue
		}
		out[s.Name] = runner.ReadinessStatus{
			Name:      s.Name,
			Binary:    s.ContainerBinary,
			Installed: false,
			Ready:     false,
			Detail:    "binary not found in image PATH",
		}
	}
	return out
}

func (f *e2eFakeOCIClient) BuildRunArgs(rt runner.OCIRuntimeInfo, req runner.ProcessRequest) ([]string, error) {
	return f.realCLI.BuildRunArgs(rt, req)
}

func (f *e2eFakeOCIClient) ForceRemove(_ context.Context, _ runner.OCIRuntimeInfo, containerName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forceRemoved = append(f.forceRemoved, containerName)
	return nil
}

func (f *e2eFakeOCIClient) DetectCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.detectCalls
}

type e2eFuncRunner struct {
	fn func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error)
}

func (r *e2eFuncRunner) Run(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
	return r.fn(ctx, req)
}

func findE2ESandboxMount(mounts []runner.SandboxMount, containerPath string) (runner.SandboxMount, bool) {
	for _, m := range mounts {
		if filepath.Clean(m.ContainerPath) == filepath.Clean(containerPath) {
			return m, true
		}
	}
	return runner.SandboxMount{}, false
}

func initE2EGitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for rel, content := range files {
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runBin(t, repoDir, nil, "git", "init", "-b", "main")
	runBin(t, repoDir, nil, "git", "add", "-A")
	runBin(t, repoDir, nil, "git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init")
	return repoDir
}

func startInProcessFakeOCIServer(
	t *testing.T,
	ociClient runner.OCIClient,
	hostRunner runner.Runner,
	containerRunner runner.Runner,
) (cartv1.CartServiceClient, *store.Store, string, func()) {
	t.Helper()
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	sockPath := filepath.Join(tmp, "cartd.sock")

	cfg := config.Default()
	cfg.StateDir = stateDir
	cfg.SocketPath = sockPath

	st, err := store.Open(stateDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	reg := runner.DefaultRegistry()
	orch := engine.NewOrchestrator(cfg, st, hostRunner, reg)
	orch.SetContainerBackend(ociClient, containerRunner)

	srvCtx, srvCancel := context.WithCancel(context.Background())
	if err := orch.StartWorkers(srvCtx); err != nil {
		srvCancel()
		st.Close()
		t.Fatalf("StartWorkers: %v", err)
	}

	ptyMgr := ptymgr.NewManager(ptymgr.DefaultReplayBytes)
	srv := rpc.NewServer(rpc.Deps{
		Config:       cfg,
		Store:        st,
		Orchestrator: orch,
		Registry:     reg,
		PTYManager:   ptyMgr,
		OCIClient:    ociClient,
	})

	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- srv.ServeUnix(srvCtx, sockPath)
	}()
	waitForDaemonSocket(t, sockPath)

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	client, conn, err := rpc.DialUnix(dialCtx, sockPath)
	dialCancel()
	if err != nil {
		srvCancel()
		ptyMgr.CloseAll()
		orch.Stop()
		st.Close()
		t.Fatalf("rpc.DialUnix: %v", err)
	}

	cleanup := func() {
		_ = conn.Close()
		srvCancel()
		select {
		case <-serveErrCh:
		case <-time.After(3 * time.Second):
		}
		ptyMgr.CloseAll()
		orch.Stop()
		st.Close()
	}
	return client, st, stateDir, cleanup
}

func waitRunTerminalRPC(t *testing.T, ctx context.Context, client cartv1.CartServiceClient, runID string, timeout time.Duration) *cartv1.GetRunResponse {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := client.GetRun(ctx, &cartv1.GetRunRequest{RunId: runID})
		if err == nil {
			switch resp.GetSummary().GetStatus() {
			case cartv1.RunStatus_RUN_STATUS_COMPLETED,
				cartv1.RunStatus_RUN_STATUS_PAUSED,
				cartv1.RunStatus_RUN_STATUS_STOPPED,
				cartv1.RunStatus_RUN_STATUS_FAILED:
				return resp
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	last, _ := client.GetRun(ctx, &cartv1.GetRunRequest{RunId: runID})
	t.Fatalf("timed out waiting for run %q to reach terminal/paused state; last=%+v", runID, last)
	return nil
}

func readAllStoreRunEvents(t *testing.T, ctx context.Context, st *store.Store, runID string) []engine.Event {
	t.Helper()
	stored, err := st.ReadEvents(ctx, runID, 1)
	if err != nil {
		t.Fatalf("store.ReadEvents(%s): %v", runID, err)
	}
	out := make([]engine.Event, 0, len(stored))
	for _, se := range stored {
		var ev engine.Event
		if err := json.Unmarshal(se.Payload, &ev); err != nil {
			t.Fatalf("unmarshal event seq %d: %v", se.Seq, err)
		}
		out = append(out, ev)
	}
	return out
}

func execCmdInDir(ctx context.Context, dir string, argv []string) (*runner.ProcessResult, error) {
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			return nil, err
		}
	}
	return &runner.ProcessResult{ExitCode: exitCode, Output: out}, nil
}

func assertContainsArg(t *testing.T, args []string, want string) {
	t.Helper()
	for _, a := range args {
		if a == want {
			return
		}
	}
	t.Fatalf("expected OCI run args to contain %q; got %v", want, args)
}

func assertContainsArgPrefix(t *testing.T, args []string, prefix string) {
	t.Helper()
	for _, a := range args {
		if strings.HasPrefix(a, prefix) {
			return
		}
	}
	t.Fatalf("expected OCI run args to contain prefix %q; got %v", prefix, args)
}

func TestFakeOCIIsolatedEndToEnd(t *testing.T) {
	t.Run("FailClosed_RuntimeMissing_ImageMissing_RootUser", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		repoDir := initE2EGitRepo(t, map[string]string{"README.md": "base\n"})
		digest := "sha256:" + strings.Repeat("a", 64)

		cases := []struct {
			name          string
			configure     func(oci *e2eFakeOCIClient)
			wantKind      cartv1.SandboxIssueKind
			wantAvailable bool
		}{
			{
				name: "runtime_unavailable",
				configure: func(oci *e2eFakeOCIClient) {
					oci.rt = runner.OCIRuntimeInfo{
						Available: false,
						Detail:    "podman: not found; docker: daemon stopped",
					}
				},
				wantKind:      cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_RUNTIME_UNAVAILABLE,
				wantAvailable: false,
			},
			{
				name: "image_missing",
				configure: func(oci *e2eFakeOCIClient) {
					delete(oci.images, config.DefaultSandboxImage)
				},
				wantKind:      cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_IMAGE_MISSING,
				wantAvailable: true,
			},
			{
				name: "image_user_empty_root",
				configure: func(oci *e2eFakeOCIClient) {
					oci.images[config.DefaultSandboxImage].User = ""
				},
				wantKind:      cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_IMAGE_INVALID,
				wantAvailable: true,
			},
			{
				name: "image_user_uid_zero",
				configure: func(oci *e2eFakeOCIClient) {
					oci.images[config.DefaultSandboxImage].User = "0:0"
				},
				wantKind:      cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_IMAGE_INVALID,
				wantAvailable: true,
			},
			{
				name: "image_user_root",
				configure: func(oci *e2eFakeOCIClient) {
					oci.images[config.DefaultSandboxImage].User = "root"
				},
				wantKind:      cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_IMAGE_INVALID,
				wantAvailable: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fakeOCI := newE2EFakeOCIClient(digest)
				tc.configure(fakeOCI)

				var containerCalls atomic.Int32
				hostRunner := &e2eFuncRunner{fn: func(context.Context, runner.ProcessRequest) (*runner.ProcessResult, error) {
					return nil, errors.New("host runner must not run on fail-closed isolated plan")
				}}
				containerRunner := &e2eFuncRunner{fn: func(context.Context, runner.ProcessRequest) (*runner.ProcessResult, error) {
					containerCalls.Add(1)
					return nil, errors.New("container runner must not run on fail-closed isolated plan")
				}}

				client, st, stateDir, cleanup := startInProcessFakeOCIServer(t, fakeOCI, hostRunner, containerRunner)
				defer cleanup()

				doc, err := client.Doctor(ctx, &cartv1.DoctorRequest{})
				if err != nil {
					t.Fatalf("Doctor: %v", err)
				}
				if doc.GetSandbox().GetAvailable() != tc.wantAvailable {
					t.Fatalf("Doctor sandbox.Available = %v, want %v (%+v)", doc.GetSandbox().GetAvailable(), tc.wantAvailable, doc.GetSandbox())
				}
				if doc.GetSandbox().GetDefaultImageReady() {
					t.Fatalf("expected Doctor sandbox.DefaultImageReady=false, got true (%+v)", doc.GetSandbox())
				}

				syn, err := client.SynthesizePlan(ctx, &cartv1.SynthesizePlanRequest{
					Task: &cartv1.SingleTaskSpec{
						Goal:       "isolated task that must fail closed",
						Inputs:     []string{"README.md"},
						AllowWrite: []string{"out.txt"},
						Executor:   "mock",
						Oracles:    []string{"test -f out.txt"},
						Mode:       cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED,
					},
				})
				if err != nil {
					t.Fatalf("SynthesizePlan: %v", err)
				}

				pf, err := client.PreflightPlan(ctx, &cartv1.PreflightPlanRequest{
					RepoDir:  repoDir,
					Filename: syn.GetFilename(),
					Source:   syn.GetSource(),
				})
				if err != nil {
					t.Fatalf("PreflightPlan: %v", err)
				}
				if len(pf.GetSandboxErrors()) == 0 || pf.GetSandboxErrors()[0].GetKind() != tc.wantKind {
					t.Fatalf("PreflightPlan sandbox_errors = %+v, want kind %v", pf.GetSandboxErrors(), tc.wantKind)
				}

				_, startErr := client.ApproveAndStartRun(ctx, &cartv1.ApproveAndStartRunRequest{
					RepoDir:        repoDir,
					Filename:       syn.GetFilename(),
					Source:         syn.GetSource(),
					ExpectedDigest: syn.GetGraph().GetDigest(),
				})
				if status.Code(startErr) != codes.FailedPrecondition {
					t.Fatalf("ApproveAndStartRun code=%v (err=%v), want FailedPrecondition", status.Code(startErr), startErr)
				}

				// Verify ZERO runs, ZERO persisted events, ZERO captured snapshots, ZERO container invocations.
				runsResp, err := client.ListRuns(ctx, &cartv1.ListRunsRequest{})
				if err != nil {
					t.Fatalf("ListRuns: %v", err)
				}
				if len(runsResp.GetRuns()) != 0 {
					t.Fatalf("expected 0 runs after fail-closed StartRun, got %d", len(runsResp.GetRuns()))
				}
				metas, err := st.ListRunMeta(ctx)
				if err != nil {
					t.Fatalf("st.ListRunMeta: %v", err)
				}
				if len(metas) != 0 {
					t.Fatalf("expected 0 JetStream run metas/events after fail-closed StartRun, got %d", len(metas))
				}
				if entries, err := os.ReadDir(filepath.Join(stateDir, "repos")); err == nil && len(entries) > 0 {
					t.Fatalf("expected 0 bare repos / snapshots captured on fail-closed StartRun, found %d", len(entries))
				}
				if containerCalls.Load() != 0 {
					t.Fatalf("expected 0 container invocations, got %d", containerCalls.Load())
				}
			})
		}
	})

	t.Run("SingleTask_Synthesize_Preflight_Run_Boundary_Oracle_Export", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()

		repoDir := initE2EGitRepo(t, map[string]string{
			"README.md": "initial-readme\n",
		})
		pinnedDigest := "sha256:" + strings.Repeat("b", 64)
		fakeOCI := newE2EFakeOCIClient(pinnedDigest)

		var (
			mu          sync.Mutex
			execCalls   int
			oracleCalls int
			execArgs    [][]string
			oracleArgs  [][]string
			runnerErr   string
		)
		recordErr := func(msg string) {
			mu.Lock()
			if runnerErr == "" {
				runnerErr = msg
			}
			mu.Unlock()
		}

		hostRunner := &e2eFuncRunner{fn: func(context.Context, runner.ProcessRequest) (*runner.ProcessResult, error) {
			recordErr("LocalSubprocessRunner must NEVER run for an isolated node or oracle")
			return nil, errors.New("unexpected host runner invocation")
		}}

		containerRunner := &e2eFuncRunner{fn: func(runCtx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
			if req.Sandbox == nil {
				recordErr("missing SandboxSpec on container runner")
				return nil, errors.New("missing SandboxSpec")
			}
			builtArgs, err := fakeOCI.BuildRunArgs(fakeOCI.rt, req)
			if err != nil {
				recordErr(fmt.Sprintf("BuildRunArgs failed: %v", err))
				return nil, err
			}
			wsMount, hasWS := findE2ESandboxMount(req.Sandbox.Mounts, "/workspace")
			if !hasWS || wsMount.ReadOnly {
				recordErr("missing rw /workspace mount")
				return nil, errors.New("missing /workspace mount")
			}
			if req.Sandbox.Image != pinnedDigest {
				recordErr(fmt.Sprintf("expected pinned digest %s, got %s", pinnedDigest, req.Sandbox.Image))
			}

			role := req.Sandbox.Labels["cart.role"]
			switch role {
			case "exec":
				mu.Lock()
				execCalls++
				attemptNum := execCalls
				execArgs = append(execArgs, builtArgs)
				mu.Unlock()

				if _, statErr := os.Lstat(filepath.Join(wsMount.HostPath, ".git")); !os.IsNotExist(statErr) {
					recordErr("materialized isolated workspace must not contain .git")
				}
				profMount, hasProf := findE2ESandboxMount(req.Sandbox.Mounts, "/home/cart")
				if !hasProf || profMount.ReadOnly {
					recordErr("executor container missing rw /home/cart profile mount")
				} else if fi, statErr := os.Stat(profMount.HostPath); statErr != nil || fi.Mode().Perm() != 0o700 {
					recordErr(fmt.Sprintf("expected 0700 profile dir, got err=%v fi=%v", statErr, fi))
				}
				if req.Sandbox.EphemeralHome || req.Sandbox.NetworkMode != "default" {
					recordErr(fmt.Sprintf("unexpected executor sandbox settings: ephemeral=%v net=%q", req.Sandbox.EphemeralHome, req.Sandbox.NetworkMode))
				}

				if attemptNum == 1 {
					// Attempt 1 intentionally violates allow_write to verify host-side boundary rejection before Oracle.
					if err := os.WriteFile(filepath.Join(wsMount.HostPath, "README.md"), []byte("illegal-edit\n"), 0o644); err != nil {
						return nil, err
					}
					return &runner.ProcessResult{ExitCode: 0, Output: []byte("attempt 1 out-of-bounds")}, nil
				}

				// Attempt 2 plants hostile .git entries (must be neutralized on host) and writes allowed out.txt.
				_ = os.MkdirAll(filepath.Join(wsMount.HostPath, ".git"), 0o755)
				_ = os.WriteFile(filepath.Join(wsMount.HostPath, ".git", "HEAD"), []byte("ref: refs/heads/evil\n"), 0o644)
				if err := os.WriteFile(filepath.Join(wsMount.HostPath, "out.txt"), []byte("isolated-ok\n"), 0o644); err != nil {
					return nil, err
				}
				return &runner.ProcessResult{ExitCode: 0, Output: []byte("attempt 2 ok")}, nil

			case "oracle":
				mu.Lock()
				oracleCalls++
				oracleArgs = append(oracleArgs, builtArgs)
				mu.Unlock()

				if !req.Sandbox.EphemeralHome {
					recordErr("oracle container must set EphemeralHome=true")
				}
				if req.Sandbox.NetworkMode != "none" {
					recordErr(fmt.Sprintf("oracle container expected network=none, got %q", req.Sandbox.NetworkMode))
				}
				if _, hasProf := findE2ESandboxMount(req.Sandbox.Mounts, "/home/cart"); hasProf {
					recordErr("oracle container must NOT bind-mount /home/cart profile")
				}
				if _, statErr := os.Lstat(filepath.Join(wsMount.HostPath, ".git")); !os.IsNotExist(statErr) {
					recordErr("oracle materialized workspace must not contain .git")
				}
				return execCmdInDir(runCtx, wsMount.HostPath, req.Command)

			default:
				recordErr(fmt.Sprintf("unexpected container role %q", role))
				return nil, fmt.Errorf("unexpected role %q", role)
			}
		}}

		client, st, _, cleanup := startInProcessFakeOCIServer(t, fakeOCI, hostRunner, containerRunner)
		defer cleanup()

		// Verify Doctor reports sandbox + mock isolated readiness.
		docResp, err := client.Doctor(ctx, &cartv1.DoctorRequest{})
		if err != nil {
			t.Fatalf("Doctor: %v", err)
		}
		if !docResp.GetSandbox().GetAvailable() || !docResp.GetSandbox().GetDefaultImageReady() || docResp.GetSandbox().GetDefaultImageDigest() != pinnedDigest {
			t.Fatalf("unexpected Doctor sandbox status: %+v", docResp.GetSandbox())
		}

		// 1. SynthesizePlan (UNSPECIFIED mode defaults to ISOLATED).
		synResp, err := client.SynthesizePlan(ctx, &cartv1.SynthesizePlanRequest{
			Task: &cartv1.SingleTaskSpec{
				Goal:       "create isolated output",
				Inputs:     []string{"README.md"},
				AllowWrite: []string{"out.txt"},
				Executor:   "mock",
				Oracles:    []string{"test -f out.txt && grep -q 'isolated-ok' out.txt"},
				Retries:    1,
				Mode:       cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED,
			},
		})
		if err != nil {
			t.Fatalf("SynthesizePlan: %v", err)
		}
		if synResp.GetFilename() != "synthesized-task.star" || synResp.GetGraph().GetTargetId() != "task" {
			t.Fatalf("unexpected SynthesizePlan response: filename=%q target=%q", synResp.GetFilename(), synResp.GetGraph().GetTargetId())
		}
		if !strings.Contains(synResp.GetPreview(), "mode=isolated") {
			t.Fatalf("expected synthesized preview to show mode=isolated, got:\n%s", synResp.GetPreview())
		}

		// 2. PreflightPlan passes cleanly.
		pfResp, err := client.PreflightPlan(ctx, &cartv1.PreflightPlanRequest{
			RepoDir:  repoDir,
			Filename: synResp.GetFilename(),
			Source:   synResp.GetSource(),
		})
		if err != nil {
			t.Fatalf("PreflightPlan: %v", err)
		}
		if len(pfResp.GetMissingInputs()) != 0 || len(pfResp.GetSandboxErrors()) != 0 {
			t.Fatalf("expected clean preflight, got missing=%+v sandbox_errors=%+v", pfResp.GetMissingInputs(), pfResp.GetSandboxErrors())
		}

		// 3. ApproveAndStartRun -> executes attempt 1 (boundary fail) -> retries attempt 2 -> containerized Oracle -> exports branch.
		startResp, err := client.ApproveAndStartRun(ctx, &cartv1.ApproveAndStartRunRequest{
			RepoDir:        repoDir,
			Filename:       synResp.GetFilename(),
			Source:         synResp.GetSource(),
			ExpectedDigest: synResp.GetGraph().GetDigest(),
		})
		if err != nil {
			t.Fatalf("ApproveAndStartRun: %v", err)
		}
		runID := startResp.GetRunId()

		finalRun := waitRunTerminalRPC(t, ctx, client, runID, 15*time.Second)

		mu.Lock()
		gotErr := runnerErr
		gotExecCalls := execCalls
		gotOracleCalls := oracleCalls
		gotExecArgs := append([][]string(nil), execArgs...)
		gotOracleArgs := append([][]string(nil), oracleArgs...)
		mu.Unlock()
		if gotErr != "" {
			t.Fatalf("fake container runner assertion failed: %s", gotErr)
		}

		if finalRun.GetSummary().GetStatus() != cartv1.RunStatus_RUN_STATUS_COMPLETED {
			t.Fatalf("expected RUN_STATUS_COMPLETED, got %v (nodes=%+v)", finalRun.GetSummary().GetStatus(), finalRun.GetNodes())
		}
		wantBranch := "cart/" + runID + "/task"
		if finalRun.GetSummary().GetFinalBranch() != wantBranch {
			t.Fatalf("final branch = %q, want %q", finalRun.GetSummary().GetFinalBranch(), wantBranch)
		}
		if len(finalRun.GetNodes()) != 1 {
			t.Fatalf("expected 1 node state, got %d", len(finalRun.GetNodes()))
		}
		ns := finalRun.GetNodes()[0]
		if ns.GetMode() != cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED || ns.GetResolvedImageDigest() != pinnedDigest || ns.GetAttempt() != 2 {
			t.Fatalf("unexpected task NodeState: mode=%v digest=%q attempt=%d", ns.GetMode(), ns.GetResolvedImageDigest(), ns.GetAttempt())
		}
		if gotExecCalls != 2 || gotOracleCalls != 1 {
			t.Fatalf("expected 2 executor calls (1 boundary retry) and 1 oracle call, got exec=%d oracle=%d", gotExecCalls, gotOracleCalls)
		}

		// Validate hardened OCI CLI arguments built for Executor and Oracle containers.
		for _, args := range append(gotExecArgs, gotOracleArgs...) {
			for _, want := range []string{"run", "--rm", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--init", "--entrypoint=", pinnedDigest} {
				assertContainsArg(t, args, want)
			}
			assertContainsArgPrefix(t, args, "--pids-limit=")
			assertContainsArgPrefix(t, args, "--memory=")
			assertContainsArgPrefix(t, args, "--cpus=")
			assertContainsArg(t, args, "--user")
		}
		assertContainsArg(t, gotOracleArgs[0], "--network=none")
		assertContainsArg(t, gotOracleArgs[0], "/home/cart:rw,nosuid,nodev,size=128m")

		// Verify exported branch content and untouched host working tree.
		if got := runBin(t, repoDir, nil, "git", "show", wantBranch+":out.txt"); got != "isolated-ok" {
			t.Fatalf("exported branch out.txt = %q, want %q", got, "isolated-ok")
		}
		if _, err := os.Stat(filepath.Join(repoDir, "out.txt")); !os.IsNotExist(err) {
			t.Fatalf("host working tree must remain untouched, found out.txt (err=%v)", err)
		}
		if raw, err := os.ReadFile(filepath.Join(repoDir, "README.md")); err != nil || string(raw) != "initial-readme\n" {
			t.Fatalf("host README.md unexpectedly mutated: err=%v content=%q", err, string(raw))
		}

		// Verify event stream sequence: attempt 1 boundary rejected with zero oracle run, attempt 2 boundary+oracle passed.
		evs := readAllStoreRunEvents(t, ctx, st, runID)
		var sawAtt1BoundaryFail, sawAtt1Oracle, sawAtt2BoundaryPass, sawAtt2OraclePass bool
		for _, ev := range evs {
			switch ev.Type {
			case engine.EventBoundaryChecked:
				if ev.Attempt == 1 && !ev.Passed {
					sawAtt1BoundaryFail = true
				}
				if ev.Attempt == 2 && ev.Passed {
					sawAtt2BoundaryPass = true
				}
			case engine.EventOracleChecked:
				if ev.Attempt == 1 {
					sawAtt1Oracle = true
				}
				if ev.Attempt == 2 && ev.Passed {
					sawAtt2OraclePass = true
				}
			}
		}
		if !sawAtt1BoundaryFail || sawAtt1Oracle || !sawAtt2BoundaryPass || !sawAtt2OraclePass {
			t.Fatalf("unexpected boundary/oracle event sequence: att1BoundaryFail=%v att1Oracle=%v att2BoundaryPass=%v att2OraclePass=%v",
				sawAtt1BoundaryFail, sawAtt1Oracle, sawAtt2BoundaryPass, sawAtt2OraclePass)
		}

		// Verify snapshot.ApplyBranch creates a clean local target branch.
		applyRes, err := snapshot.ApplyBranch(ctx, repoDir, wantBranch, "feat/fake-oci-task", snapshot.ApplyOptions{})
		if err != nil || applyRes.Action != "created" {
			t.Fatalf("ApplyBranch: res=%+v err=%v", applyRes, err)
		}
		if got := runBin(t, repoDir, nil, "git", "show", "feat/fake-oci-task:out.txt"); got != "isolated-ok" {
			t.Fatalf("applied branch out.txt = %q, want %q", got, "isolated-ok")
		}
	})

	t.Run("ImageDigest_Invalidates_EffectCache_And_ReplayIndex", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()

		repoDir := initE2EGitRepo(t, map[string]string{"README.md": "base\n"})
		digest1 := "sha256:" + strings.Repeat("1", 64)
		digest2 := "sha256:" + strings.Repeat("2", 64)
		fakeOCI := newE2EFakeOCIClient(digest1)

		var (
			mu          sync.Mutex
			execCount   int
			oracleCount int
			probeCount  int
			lastExecImg string
			lastOracImg string
			runnerErr   string
		)
		recordErr := func(msg string) {
			mu.Lock()
			if runnerErr == "" {
				runnerErr = msg
			}
			mu.Unlock()
		}

		hostRunner := &e2eFuncRunner{fn: func(context.Context, runner.ProcessRequest) (*runner.ProcessResult, error) {
			recordErr("host runner must NEVER be called for isolated hermetic oracle or toolchain probe")
			return nil, errors.New("unexpected host runner call")
		}}

		containerRunner := &e2eFuncRunner{fn: func(runCtx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
			if req.Sandbox == nil {
				recordErr("missing SandboxSpec")
				return nil, errors.New("missing SandboxSpec")
			}
			wsMount, hasWS := findE2ESandboxMount(req.Sandbox.Mounts, "/workspace")
			if !hasWS {
				recordErr("missing /workspace mount")
				return nil, errors.New("missing /workspace mount")
			}
			switch req.Sandbox.Labels["cart.role"] {
			case "exec":
				mu.Lock()
				execCount++
				lastExecImg = req.Sandbox.Image
				mu.Unlock()
				if err := os.WriteFile(filepath.Join(wsMount.HostPath, "out.txt"), []byte("cached-v1\n"), 0o644); err != nil {
					return nil, err
				}
				return &runner.ProcessResult{ExitCode: 0, Output: []byte("exec ok")}, nil

			case "oracle-probe":
				if req.Sandbox.NetworkMode != "none" || !req.Sandbox.EphemeralHome {
					recordErr(fmt.Sprintf("toolchain probe must run isolated with network=none & ephemeral home, got net=%q ephemeral=%v",
						req.Sandbox.NetworkMode, req.Sandbox.EphemeralHome))
				}
				mu.Lock()
				probeCount++
				mu.Unlock()
				return execCmdInDir(runCtx, wsMount.HostPath, req.Command)

			case "oracle":
				if req.Sandbox.NetworkMode != "none" || !req.Sandbox.EphemeralHome {
					recordErr(fmt.Sprintf("oracle must run isolated with network=none & ephemeral home, got net=%q ephemeral=%v",
						req.Sandbox.NetworkMode, req.Sandbox.EphemeralHome))
				}
				mu.Lock()
				oracleCount++
				lastOracImg = req.Sandbox.Image
				mu.Unlock()
				return execCmdInDir(runCtx, wsMount.HostPath, req.Command)

			default:
				recordErr(fmt.Sprintf("unexpected role %q", req.Sandbox.Labels["cart.role"]))
				return nil, errors.New("unexpected role")
			}
		}}

		client, st, _, cleanup := startInProcessFakeOCIServer(t, fakeOCI, hostRunner, containerRunner)
		defer cleanup()

		makePlan := func(goal string) []byte {
			return []byte(fmt.Sprintf(`
def plan(root):
    return node(
        id = "task",
        base = root,
        goal = %q,
        inputs = ["README.md"],
        allow_write = ["out.txt"],
        executor = "mock",
        oracle = hermetic(cmd("test -f out.txt && grep -q 'cached-v1' out.txt"), toolchain = ["echo tc-v1"]),
        retries = 0,
    )
`, goal))
		}
		planV1 := makePlan("produce cached-v1 (goal-A)")
		planV2 := makePlan("produce cached-v1 (goal-B)")

		runPlan := func(label string, src []byte) (string, []engine.Event) {
			t.Helper()
			resp, err := client.ApproveAndStartRun(ctx, &cartv1.ApproveAndStartRunRequest{
				RepoDir:  repoDir,
				Filename: label + ".star",
				Source:   src,
			})
			if err != nil {
				t.Fatalf("%s ApproveAndStartRun: %v", label, err)
			}
			fin := waitRunTerminalRPC(t, ctx, client, resp.GetRunId(), 15*time.Second)
			if fin.GetSummary().GetStatus() != cartv1.RunStatus_RUN_STATUS_COMPLETED {
				t.Fatalf("%s did not complete: status=%v nodes=%+v", label, fin.GetSummary().GetStatus(), fin.GetNodes())
			}
			return resp.GetRunId(), readAllStoreRunEvents(t, ctx, st, resp.GetRunId())
		}

		counts := func() (execs, probes, oracles int, execImg, oracImg, errMsg string) {
			mu.Lock()
			defer mu.Unlock()
			return execCount, probeCount, oracleCount, lastExecImg, lastOracImg, runnerErr
		}
		eventFlags := func(evs []engine.Event) (replayed bool, sawOracle bool, oracleCacheHit bool) {
			for _, ev := range evs {
				if ev.Type == engine.EventNodeAccepted && ev.Author == "replay" {
					replayed = true
				}
				if ev.Type == engine.EventOracleChecked {
					sawOracle = true
					oracleCacheHit = ev.CacheHit
				}
			}
			return replayed, sawOracle, oracleCacheHit
		}

		// Run 1 (planV1, digest1): cold execution populates both CART_EFFECT_CACHE and CART_REPLAY_INDEX.
		_, evs1 := runPlan("run1-d1-cold", planV1)
		e, p, o, eImg, oImg, rErr := counts()
		if rErr != "" {
			t.Fatalf("runner assertion failed: %s", rErr)
		}
		if e != 1 || p != 1 || o != 1 || eImg != digest1 || oImg != digest1 {
			t.Fatalf("run1: got exec=%d probe=%d oracle=%d eImg=%s oImg=%s, want 1/1/1 with %s", e, p, o, eImg, oImg, digest1)
		}
		if rep, sawO, hit := eventFlags(evs1); rep || !sawO || hit {
			t.Fatalf("run1: expected non-replayed cold oracle, got rep=%v sawO=%v hit=%v", rep, sawO, hit)
		}

		// Run 2 (planV1, digest1): hits CART_REPLAY_INDEX (zero new exec/probe/oracle).
		_, evs2 := runPlan("run2-d1-replay", planV1)
		e, p, o, _, _, _ = counts()
		if e != 1 || p != 1 || o != 1 {
			t.Fatalf("run2: expected prefix replay hit (1/1/1), got exec=%d probe=%d oracle=%d", e, p, o)
		}
		if rep, _, _ := eventFlags(evs2); !rep {
			t.Fatal("run2: expected NodeAccepted author=replay")
		}

		// Run 3 (planV2, digest1): goal differs so CART_REPLAY_INDEX misses, identical candTree hits CART_EFFECT_CACHE!
		_, evs3 := runPlan("run3-d1-effect-hit", planV2)
		e, p, o, _, _, _ = counts()
		if e != 2 || p != 2 || o != 1 {
			t.Fatalf("run3: expected exec=2 probe=2 oracle=1 (CART_EFFECT_CACHE hit), got exec=%d probe=%d oracle=%d", e, p, o)
		}
		if rep, sawO, hit := eventFlags(evs3); rep || !sawO || !hit {
			t.Fatalf("run3: expected hermetic CART_EFFECT_CACHE hit, got rep=%v sawO=%v hit=%v", rep, sawO, hit)
		}

		// Rebuild sandbox image -> digest changes from digest1 to digest2.
		fakeOCI.mu.Lock()
		fakeOCI.images[config.DefaultSandboxImage].Digest = digest2
		fakeOCI.mu.Unlock()

		// Run 4 (planV1, digest2): digest change MUST invalidate BOTH CART_REPLAY_INDEX and CART_EFFECT_CACHE!
		_, evs4 := runPlan("run4-d2-invalidated", planV1)
		e, p, o, eImg, oImg, rErr = counts()
		if rErr != "" {
			t.Fatalf("runner assertion failed: %s", rErr)
		}
		if e != 3 || p != 3 || o != 2 || eImg != digest2 || oImg != digest2 {
			t.Fatalf("run4: expected both replay and effect cache invalidated (3/3/2 with %s), got exec=%d probe=%d oracle=%d eImg=%s oImg=%s",
				digest2, e, p, o, eImg, oImg)
		}
		if rep, sawO, hit := eventFlags(evs4); rep || !sawO || hit {
			t.Fatalf("run4: expected cache miss on both replay and oracle under digest2, got rep=%v sawO=%v hit=%v", rep, sawO, hit)
		}

		// Run 5 (planV1, digest2): hits CART_REPLAY_INDEX under digest2.
		_, evs5 := runPlan("run5-d2-replay", planV1)
		e, p, o, _, _, _ = counts()
		if e != 3 || p != 3 || o != 2 {
			t.Fatalf("run5: expected prefix replay hit under digest2 (3/3/2), got exec=%d probe=%d oracle=%d", e, p, o)
		}
		if rep, _, _ := eventFlags(evs5); !rep {
			t.Fatal("run5: expected NodeAccepted author=replay under digest2")
		}

		// Run 6 (planV2, digest2): misses replay, hits CART_EFFECT_CACHE under digest2.
		_, evs6 := runPlan("run6-d2-effect-hit", planV2)
		e, p, o, _, _, _ = counts()
		if e != 4 || p != 4 || o != 2 {
			t.Fatalf("run6: expected CART_EFFECT_CACHE hit under digest2 (4/4/2), got exec=%d probe=%d oracle=%d", e, p, o)
		}
		if rep, sawO, hit := eventFlags(evs6); rep || !sawO || !hit {
			t.Fatalf("run6: expected hermetic CART_EFFECT_CACHE hit under digest2, got rep=%v sawO=%v hit=%v", rep, sawO, hit)
		}
	})

	t.Run("UnisolatedOnlyPlan_Succeeds_WhenRuntimeUnavailable", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		t.Setenv("CART_MOCK_CMD", "printf 'host-unisolated-ok\\n' > out.txt")
		repoDir := initE2EGitRepo(t, map[string]string{"README.md": "base\n"})

		fakeOCI := newE2EFakeOCIClient("sha256:" + strings.Repeat("9", 64))
		fakeOCI.rt = runner.OCIRuntimeInfo{
			Available: false,
			Detail:    "podman: not found; docker: daemon stopped",
		}
		containerRunner := &e2eFuncRunner{fn: func(context.Context, runner.ProcessRequest) (*runner.ProcessResult, error) {
			return nil, errors.New("container runner must NEVER be invoked for unisolated-only plan")
		}}

		client, _, _, cleanup := startInProcessFakeOCIServer(t, fakeOCI, runner.NewLocalSubprocessRunner(), containerRunner)
		defer cleanup()

		synResp, err := client.SynthesizePlan(ctx, &cartv1.SynthesizePlanRequest{
			Task: &cartv1.SingleTaskSpec{
				Goal:       "run host unisolated step without OCI runtime",
				Inputs:     []string{"README.md"},
				AllowWrite: []string{"out.txt"},
				Executor:   "mock",
				Oracles:    []string{"test -f out.txt && grep -q 'host-unisolated-ok' out.txt"},
				Mode:       cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED,
			},
		})
		if err != nil {
			t.Fatalf("SynthesizePlan(unisolated): %v", err)
		}
		if !strings.Contains(synResp.GetPreview(), "mode=unisolated [HOST]") {
			t.Fatalf("expected preview to tag mode=unisolated [HOST], got:\n%s", synResp.GetPreview())
		}

		pfResp, err := client.PreflightPlan(ctx, &cartv1.PreflightPlanRequest{
			RepoDir:  repoDir,
			Filename: synResp.GetFilename(),
			Source:   synResp.GetSource(),
		})
		if err != nil {
			t.Fatalf("PreflightPlan(unisolated): %v", err)
		}
		if len(pfResp.GetMissingInputs()) != 0 || len(pfResp.GetSandboxErrors()) != 0 || len(pfResp.GetSandboxWarnings()) != 0 {
			t.Fatalf("expected zero preflight issues for unisolated plan, got missing=%+v err=%+v warn=%+v",
				pfResp.GetMissingInputs(), pfResp.GetSandboxErrors(), pfResp.GetSandboxWarnings())
		}
		if fakeOCI.DetectCallCount() != 0 {
			t.Fatalf("expected 0 OCI DetectRuntime calls during unisolated PreflightPlan, got %d", fakeOCI.DetectCallCount())
		}

		startResp, err := client.ApproveAndStartRun(ctx, &cartv1.ApproveAndStartRunRequest{
			RepoDir:        repoDir,
			Filename:       synResp.GetFilename(),
			Source:         synResp.GetSource(),
			ExpectedDigest: synResp.GetGraph().GetDigest(),
		})
		if err != nil {
			t.Fatalf("ApproveAndStartRun(unisolated without OCI): %v", err)
		}

		finalRun := waitRunTerminalRPC(t, ctx, client, startResp.GetRunId(), 15*time.Second)
		if finalRun.GetSummary().GetStatus() != cartv1.RunStatus_RUN_STATUS_COMPLETED {
			t.Fatalf("expected RUN_STATUS_COMPLETED, got %v (nodes=%+v)", finalRun.GetSummary().GetStatus(), finalRun.GetNodes())
		}
		if len(finalRun.GetNodes()) != 1 || finalRun.GetNodes()[0].GetMode() != cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED {
			t.Fatalf("unexpected unisolated node state: %+v", finalRun.GetNodes())
		}
		wantBranch := "cart/" + startResp.GetRunId() + "/task"
		if got := runBin(t, repoDir, nil, "git", "show", wantBranch+":out.txt"); got != "host-unisolated-ok" {
			t.Fatalf("exported branch out.txt = %q, want %q", got, "host-unisolated-ok")
		}
		if fakeOCI.DetectCallCount() != 0 {
			t.Fatalf("expected 0 OCI DetectRuntime calls throughout unisolated run, got %d", fakeOCI.DetectCallCount())
		}
	})
}
