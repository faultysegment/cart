package cartd_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
	"github.com/faultysegment/cart/cartd/internal/rpc"
	"github.com/faultysegment/cart/cartd/internal/snapshot"
	"github.com/faultysegment/cart/cartd/internal/tui"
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

	// Wait for Unix socket to appear.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sockPath); err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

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

	sockDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(sockDeadline) {
		if c, err := net.DialTimeout("unix", sockPath, 50*time.Millisecond); err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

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
