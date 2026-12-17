package cartd_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
	"github.com/faultysegment/cart/cartd/internal/rpc"
	"github.com/faultysegment/cart/cartd/internal/snapshot"
	"github.com/faultysegment/cart/cartd/internal/tui"
	"google.golang.org/grpc"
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
