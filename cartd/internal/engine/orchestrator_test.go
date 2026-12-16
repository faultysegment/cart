package engine

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/faultysegment/cart/cartd/internal/config"
	"github.com/faultysegment/cart/cartd/internal/plan"
	"github.com/faultysegment/cart/cartd/internal/runner"
	"github.com/faultysegment/cart/cartd/internal/store"
)

func initRepoForEngine(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	for _, sub := range []string{"a", "b", "c"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, sub, "file.txt"), []byte("init-"+sub+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runCmd(t, dir, "git", "init", "-b", "main")
	runCmd(t, dir, "git", "add", "-A")
	runCmd(t, dir, "git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init")
	return dir
}

func runCmd(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v failed: %v\n%s", name, args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

type funcRunner struct {
	fn func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error)
}

func (f *funcRunner) Run(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
	return f.fn(ctx, req)
}

func waitUntil(t *testing.T, timeout time.Duration, check func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting: %s", msg)
}

func TestOrchestratorUnackedHarnessFailsFast(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	orch := NewOrchestrator(cfg, st, runner.NewLocalSubprocessRunner(), runner.DefaultRegistry())
	g, err := plan.Eval("unacked.star", []byte(`
def plan(root):
    return node(id="n1", base=root, goal="x", inputs=[], allow_write=["a/**"], executor="agy", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orch.StartRun(ctx, initRepoForEngine(t), g, StartOptions{}); err == nil {
		t.Fatal("expected StartRun with unacknowledged harness agy to fail fast")
	}
}

func TestOrchestratorPerHarnessConcurrencyLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	cfg.Harnesses["h1"] = &config.HarnessConfig{Name: "h1", Binary: "mock", MaxConcurrency: 1, RiskAcked: true}
	cfg.Harnesses["h2"] = &config.HarnessConfig{Name: "h2", Binary: "mock", MaxConcurrency: 2, RiskAcked: true}

	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := runner.DefaultRegistry()
	reg.Register(&customMockAdapter{name: "h1"})
	reg.Register(&customMockAdapter{name: "h2"})

	var h1InFlight atomic.Int32
	var h1MaxSeen atomic.Int32
	var overlapWithH2 atomic.Bool
	var h2Active atomic.Int32

	realRunner := runner.NewLocalSubprocessRunner()
	r := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		if len(req.Command) > 0 && req.Command[0] == "mock-exec" {
			hName := req.Command[1]
			targetFile := req.Command[2]
			if hName == "h1" {
				cur := h1InFlight.Add(1)
				if cur > h1MaxSeen.Load() {
					h1MaxSeen.Store(cur)
				}
				time.Sleep(120 * time.Millisecond)
				if h2Active.Load() > 0 {
					overlapWithH2.Store(true)
				}
				_ = os.WriteFile(filepath.Join(req.Dir, targetFile), []byte("edited-"+hName+"\n"), 0o644)
				h1InFlight.Add(-1)
				return &runner.ProcessResult{ExitCode: 0, Output: []byte("ok")}, nil
			}
			h2Active.Add(1)
			time.Sleep(120 * time.Millisecond)
			if h1InFlight.Load() > 0 {
				overlapWithH2.Store(true)
			}
			_ = os.WriteFile(filepath.Join(req.Dir, targetFile), []byte("edited-"+hName+"\n"), 0o644)
			h2Active.Add(-1)
			return &runner.ProcessResult{ExitCode: 0, Output: []byte("ok")}, nil
		}
		return realRunner.Run(ctx, req)
	}}

	orch := NewOrchestrator(cfg, st, r, reg)
	if err := orch.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()

	g, err := plan.Eval("conc.star", []byte(`
def plan(root):
    n1 = node(id="n1", base=root, goal="a/file.txt", inputs=[], allow_write=["a/**"], executor="h1", oracle=cmd("true"), retries=0)
    n2 = node(id="n2", base=root, goal="b/file.txt", inputs=[], allow_write=["b/**"], executor="h1", oracle=cmd("true"), retries=0)
    n3 = node(id="n3", base=root, goal="c/file.txt", inputs=[], allow_write=["c/**"], executor="h2", oracle=cmd("true"), retries=0)
    return join(n1, n2, n3)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}

	runID, err := orch.StartRun(ctx, initRepoForEngine(t), g, StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, runID)
		return err == nil && rs.Status == RunCompleted
	}, "concurrency run completion")

	if h1MaxSeen.Load() != 1 {
		t.Fatalf("expected h1 max_concurrency=1 strictly enforced, saw %d concurrent", h1MaxSeen.Load())
	}
	if !overlapWithH2.Load() {
		t.Fatal("expected h2 to run concurrently alongside h1")
	}
}

func TestOrchestratorPrefixReplayAndRevalidate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := runner.DefaultRegistry()
	reg.Register(&customMockAdapter{name: "mock"})
	var step1Execs atomic.Int32
	var step2Execs atomic.Int32
	realRunner := runner.NewLocalSubprocessRunner()
	r := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		if len(req.Command) > 0 && req.Command[0] == "mock-exec" {
			goal := req.Command[2]
			if strings.Contains(goal, "step1") {
				step1Execs.Add(1)
				_ = os.WriteFile(filepath.Join(req.Dir, "a", "file.txt"), []byte("step1-done\n"), 0o644)
			} else {
				step2Execs.Add(1)
				_ = os.WriteFile(filepath.Join(req.Dir, "b", "file.txt"), []byte(goal+"\n"), 0o644)
			}
			return &runner.ProcessResult{ExitCode: 0, Output: []byte("ok")}, nil
		}
		return realRunner.Run(ctx, req)
	}}

	orch := NewOrchestrator(cfg, st, r, reg)
	if err := orch.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()

	repo := initRepoForEngine(t)
	g1, err := plan.Eval("p1.star", []byte(`
def plan(root):
    s1 = node(id="s1", base=root, goal="step1", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
    return node(id="s2", base=s1, goal="step2-v1", inputs=[], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}
	r1, err := orch.StartRun(ctx, repo, g1, StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, r1)
		return err == nil && rs.Status == RunCompleted
	}, "first run")

	// Revised plan: s1 unchanged, s2 changed -> s1 MUST replay with 0 new executions!
	g2, err := plan.Eval("p2.star", []byte(`
def plan(root):
    s1 = node(id="s1", base=root, goal="step1", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
    return node(id="s2", base=s1, goal="step2-v2", inputs=[], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}
	r2, err := orch.StartRun(ctx, repo, g2, StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, r2)
		return err == nil && rs.Status == RunCompleted
	}, "second run with prefix replay")

	if step1Execs.Load() != 1 || step2Execs.Load() != 2 {
		t.Fatalf("expected step1=1 (replayed) and step2=2, got step1=%d step2=%d", step1Execs.Load(), step2Execs.Load())
	}

	// Revalidate=true MUST bypass replay and re-execute s1.
	r3, err := orch.StartRun(ctx, repo, g2, StartOptions{Revalidate: true})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, r3)
		return err == nil && rs.Status == RunCompleted
	}, "third run with revalidate")

	if step1Execs.Load() != 2 {
		t.Fatalf("expected revalidate=true to re-run step1, got %d executions", step1Execs.Load())
	}
}

func TestOrchestratorCrashRecoveryAndGateFinishByHand(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	stateDir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = stateDir
	repo := initRepoForEngine(t)

	g, err := plan.Eval("rec.star", []byte(`
def plan(root):
    s1 = node(id="s1", base=root, goal="do-s1", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("test -f a/ok.txt"), retries=0)
    return gate(id="g1", base=s1, prompt="check s1")
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}

	// Seed an interrupted run (PlanFrozen + AttemptStarted with no terminal event) before starting Orchestrator.
	st1, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	orch1 := NewOrchestrator(cfg, st1, runner.NewLocalSubprocessRunner(), runner.DefaultRegistry())
	runID, err := orch1.SeedInterruptedRunForTest(ctx, repo, g, "s1")
	if err != nil {
		t.Fatal(err)
	}
	st1.Close()

	// Reopen store + orchestrator: RecoverRuns must re-dispatch s1; mock fails oracle -> PausedFailed.
	st2, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	reg := runner.DefaultRegistry()
	reg.Register(&customMockAdapter{name: "mock"})
	realRunner := runner.NewLocalSubprocessRunner()
	r := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		if len(req.Command) > 0 && req.Command[0] == "mock-exec" {
			// Intentionally do NOT create a/ok.txt so oracle fails and node pauses.
			return &runner.ProcessResult{ExitCode: 0, Output: []byte("incomplete")}, nil
		}
		return realRunner.Run(ctx, req)
	}}

	orch2 := NewOrchestrator(cfg, st2, r, reg)
	if err := orch2.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch2.Stop()
	if err := orch2.RecoverRuns(ctx); err != nil {
		t.Fatalf("RecoverRuns: %v", err)
	}

	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch2.GetRunState(ctx, runID)
		return err == nil && rs.Nodes["s1"].Status == StatusPausedFailed
	}, "recovered node pauses on failed oracle")

	// Human finishes by hand inside paused node's worktree -> cartd checks allow_write + Oracle -> advances to gate!
	wtDir, err := orch2.PreparePausedNodeWorktree(ctx, runID, "s1")
	if err != nil {
		t.Fatalf("PreparePausedNodeWorktree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "a", "ok.txt"), []byte("fixed by human\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := orch2.CompletePausedNodeByHand(ctx, runID, "s1", wtDir); err != nil {
		t.Fatalf("CompletePausedNodeByHand: %v", err)
	}

	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch2.GetRunState(ctx, runID)
		return err == nil && rs.Nodes["g1"].Status == StatusAwaitingHuman
	}, "gate awaiting human after hand fix")

	if err := orch2.HandleHumanAction(ctx, runID, "g1", HumanAction{Kind: ActionApproveGate}); err != nil {
		t.Fatalf("approve gate: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch2.GetRunState(ctx, runID)
		return err == nil && rs.Status == RunCompleted
	}, "run completed after gate approval")

	// Verify run metadata persisted cleanly.
	runs, err := orch2.ListRuns(ctx)
	if err != nil || len(runs) != 1 || runs[0].Status != RunCompleted {
		raw, _ := json.Marshal(runs)
		t.Fatalf("unexpected ListRuns: %s err=%v", string(raw), err)
	}
}

func TestOrchestratorDuplicateEventNoDoubleFoldAndVerifyingRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	stateDir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = stateDir
	repo := initRepoForEngine(t)

	g, err := plan.Eval("dup.star", []byte(`
def plan(root):
    return node(id="s1", base=root, goal="do-s1", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=1)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	orch := NewOrchestrator(cfg, st, runner.NewLocalSubprocessRunner(), runner.DefaultRegistry())
	runID, err := orch.SeedInterruptedRunForTest(ctx, repo, g, "s1")
	if err != nil {
		t.Fatal(err)
	}

	// Duplicate boundary failure with identical msgID must NOT burn retries twice!
	failEv := Event{Type: EventBoundaryChecked, RunID: runID, NodeID: "s1", Attempt: 1, Passed: false, Summary: "oops"}
	if err := orch.applyAndDispatch(ctx, runID, runID+":s1:1:boundary", failEv); err != nil {
		t.Fatal(err)
	}
	if err := orch.applyAndDispatch(ctx, runID, runID+":s1:1:boundary", failEv); err != nil {
		t.Fatal(err)
	}
	rs, err := orch.GetRunState(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if rs.Nodes["s1"].Status != StatusRetrying || rs.Nodes["s1"].RetriesLeft != 0 {
		t.Fatalf("duplicate event must not double-fold into PausedFailed, got %+v", rs.Nodes["s1"])
	}

	// Also mark node as StatusVerifying (CandidateCaptured) and restart -> RecoverRuns must complete it!
	capEv := Event{Type: EventCandidateCaptured, RunID: runID, NodeID: "s1", Attempt: 2, SnapshotSHA: rs.RootTreeSHA}
	if err := orch.applyAndDispatch(ctx, runID, runID+":s1:2:captured", capEv); err != nil {
		t.Fatal(err)
	}
	st.Close()

	st2, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	orch2 := NewOrchestrator(cfg, st2, runner.NewLocalSubprocessRunner(), runner.DefaultRegistry())
	if err := orch2.RecoverRuns(ctx); err != nil {
		t.Fatalf("RecoverRuns: %v", err)
	}
	if err := orch2.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch2.Stop()

	waitUntil(t, 10*time.Second, func() bool {
		cur, err := orch2.GetRunState(ctx, runID)
		return err == nil && cur.Status == RunCompleted
	}, "StatusVerifying recovered node completion")
}

func TestCompletePausedNodeByHandPreservesWorktreeOnFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := runner.DefaultRegistry()
	reg.Register(&customMockAdapter{name: "mock"})
	realRunner := runner.NewLocalSubprocessRunner()
	r := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		if len(req.Command) > 0 && req.Command[0] == "mock-exec" {
			return &runner.ProcessResult{ExitCode: 0, Output: []byte("no file")}, nil
		}
		return realRunner.Run(ctx, req)
	}}
	orch := NewOrchestrator(cfg, st, r, reg)
	if err := orch.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()

	g, err := plan.Eval("hand.star", []byte(`
def plan(root):
    return node(id="s1", base=root, goal="make ok", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("test -f a/ok.txt"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}
	runID, err := orch.StartRun(ctx, initRepoForEngine(t), g, StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, runID)
		return err == nil && rs.Nodes["s1"].Status == StatusPausedFailed
	}, "node pauses")

	wtDir, err := orch.PreparePausedNodeWorktree(ctx, runID, "s1")
	if err != nil {
		t.Fatal(err)
	}
	// First hand-complete fails oracle (no a/ok.txt yet) -> worktree MUST still exist!
	if err := orch.CompletePausedNodeByHand(ctx, runID, "s1", wtDir); err == nil {
		t.Fatal("expected hand completion without a/ok.txt to fail oracle")
	}
	if _, err := os.Stat(wtDir); err != nil {
		t.Fatalf("failed CompletePausedNodeByHand must preserve human worktree, stat err=%v", err)
	}
	// Human fixes the file and re-submits -> passes and cleans up worktree!
	if err := os.WriteFile(filepath.Join(wtDir, "a", "ok.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := orch.CompletePausedNodeByHand(ctx, runID, "s1", wtDir); err != nil {
		t.Fatalf("second hand completion failed: %v", err)
	}
	if _, err := os.Stat(wtDir); !os.IsNotExist(err) {
		t.Fatalf("accepted CompletePausedNodeByHand should clean up worktree")
	}
}

func TestOrchestratorMergeReplayKeyTracksCandidates(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := runner.DefaultRegistry()
	reg.Register(&customMockAdapter{name: "mock"})
	var mergeCalls atomic.Int32
	realRunner := runner.NewLocalSubprocessRunner()
	r := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		if len(req.Command) > 0 && req.Command[0] == "mock-exec" {
			goal := req.Command[2]
			switch {
			case strings.HasPrefix(goal, "candA"):
				_ = os.WriteFile(filepath.Join(req.Dir, "a", "file.txt"), []byte(goal+"\n"), 0o644)
			case strings.HasPrefix(goal, "candB"):
				_ = os.WriteFile(filepath.Join(req.Dir, "a", "file.txt"), []byte(goal+"\n"), 0o644)
			default:
				mergeCalls.Add(1)
				_ = os.WriteFile(filepath.Join(req.Dir, "a", "file.txt"), []byte("merged\n"), 0o644)
			}
			return &runner.ProcessResult{ExitCode: 0, Output: []byte("ok")}, nil
		}
		return realRunner.Run(ctx, req)
	}}

	orch := NewOrchestrator(cfg, st, r, reg)
	if err := orch.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()

	repo := initRepoForEngine(t)
	makePlan := func(aGoal string) *plan.GraphIR {
		g, err := plan.Eval("m.star", []byte(`
def plan(root):
    ca = node(id="ca", base=root, goal="`+aGoal+`", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
    cb = node(id="cb", base=root, goal="candB", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
    return merge(id="m1", base=root, candidates=[ca, cb], goal="pick best", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
		if err != nil {
			t.Fatal(err)
		}
		return g
	}

	r1, err := orch.StartRun(ctx, repo, makePlan("candA-v1"), StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, r1)
		return err == nil && rs.Status == RunCompleted
	}, "merge run 1")

	r2, err := orch.StartRun(ctx, repo, makePlan("candA-v2"), StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, r2)
		return err == nil && rs.Status == RunCompleted
	}, "merge run 2")

	if mergeCalls.Load() != 2 {
		t.Fatalf("expected merge node to re-run when candidate changed, got %d calls", mergeCalls.Load())
	}
}

type customMockAdapter struct {
	name string
}

func (c *customMockAdapter) Name() string { return c.name }
func (c *customMockAdapter) CheckReady(_ context.Context, bin string) runner.ReadinessStatus {
	return runner.ReadinessStatus{Name: c.name, Binary: bin, Installed: true, Ready: true}
}
func (c *customMockAdapter) LoginCommand(bin string) []string       { return []string{"true"} }
func (c *customMockAdapter) PlanCommand(bin, _ string) []string     { return []string{"true"} }
func (c *customMockAdapter) BuildExecCommand(_, prompt, _ string) []string {
	// Extract goal line for deterministic test dispatch.
	goal := prompt
	for _, line := range strings.Split(prompt, "\n") {
		if strings.HasPrefix(line, "Goal: ") {
			goal = strings.TrimPrefix(line, "Goal: ")
			break
		}
	}
	return []string{"mock-exec", c.name, goal}
}
