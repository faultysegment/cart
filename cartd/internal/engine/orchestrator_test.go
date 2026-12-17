package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/faultysegment/cart/cartd/internal/config"
	"github.com/faultysegment/cart/cartd/internal/plan"
	"github.com/faultysegment/cart/cartd/internal/runner"
	"github.com/faultysegment/cart/cartd/internal/snapshot"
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

func TestValidateGraphInputsClassificationOrderingAndDAGClosure(t *testing.T) {
	// Construct a GraphIR exercising:
	// - custom topological Order (z-first before a-second) for ordering test
	// - duplicate patterns on same node for deduplication test
	// - all 5 missing-input priorities: DIRECTORY > STAGED > UNTRACKED > IGNORED > ABSENT
	// - absent literal directory with uncommitted files note
	// - dirty inputs: literal modified + glob matching >3 dirty paths (+N more truncation)
	// - ancestor closure across node, join, gate, and merge (BaseID only, NOT CandidateIDs)
	// - node's own allow_write NOT excusing its own missing inputs
	// - gate.inspect ignored
	graph := &plan.GraphIR{
		Digest:   "digest-123",
		RootID:   "root",
		TargetID: "after-merge",
		Order:    []string{"z-first", "cand-a", "cand-b", "a-merge", "after-merge", "j-left", "j-right", "j-join", "after-join", "g1", "after-gate"},
		Nodes: map[string]plan.NodeIR{
			"z-first": {
				ID:         "z-first",
				Kind:       plan.KindNode,
				BaseID:     "root",
				Inputs:     []string{"absent.md", "docs/cart", "docs/cart", "docs/staged.md", "docs/untracked.md", "ignored.tmp", "uncommitted_dir", "a/file.txt", "docs/many/**"},
				AllowWrite: []string{"absent.md"}, // own allow_write MUST NOT excuse own missing input
			},
			"cand-a": {
				ID:         "cand-a",
				Kind:       plan.KindNode,
				BaseID:     "root",
				AllowWrite: []string{"cand/**"},
			},
			"cand-b": {
				ID:         "cand-b",
				Kind:       plan.KindNode,
				BaseID:     "root",
				AllowWrite: []string{"cand/**"},
			},
			"a-merge": {
				ID:           "a-merge",
				Kind:         plan.KindMerge,
				BaseID:       "root",
				CandidateIDs: []string{"cand-a", "cand-b"},
				// cand/foo.go is in cand-a's allow_write, NOT BaseID's closure -> MUST be flagged missing!
				Inputs:     []string{"cand/foo.go"},
				AllowWrite: []string{"merged/**"},
			},
			"after-merge": {
				ID:     "after-merge",
				Kind:   plan.KindNode,
				BaseID: "a-merge",
				// merged/out.go covered by a-merge.AllowWrite (allowed); cand/bar.go NOT covered (BaseID followed, not CandidateIDs).
				Inputs: []string{"merged/out.go", "cand/bar.go"},
			},
			"j-left": {
				ID:         "j-left",
				Kind:       plan.KindNode,
				BaseID:     "root",
				AllowWrite: []string{"left/**"},
			},
			"j-right": {
				ID:         "j-right",
				Kind:       plan.KindNode,
				BaseID:     "root",
				AllowWrite: []string{"right/**"},
			},
			"j-join": {
				ID:        "j-join",
				Kind:      plan.KindJoin,
				ParentIDs: []string{"j-left", "j-right"},
				LCAID:     "root",
			},
			"after-join": {
				ID:     "after-join",
				Kind:   plan.KindNode,
				BaseID: "j-join",
				// Both left/a.go and right/b.go covered via KindJoin ParentIDs closure.
				Inputs: []string{"left/a.go", "right/b.go"},
			},
			"g1": {
				ID:      "g1",
				Kind:    plan.KindGate,
				BaseID:  "root",
				Inspect: []string{"nonexistent-gate-inspect.md"},
			},
			"after-gate": {
				ID:     "after-gate",
				Kind:   plan.KindNode,
				BaseID: "g1",
				// Gate ancestor excuses missing input during preflight.
				Inputs: []string{"human/added-at-gate.md"},
			},
		},
	}

	snapFiles := []string{
		"a/file.txt",
		"docs/cart/existing.md",
		"docs/many/0.md",
	}
	st := &snapshot.WorktreeStatus{
		StagedAdded: []string{"docs/staged.md", "docs/many/1.md", "uncommitted_dir/draft.md"},
		Untracked:   []string{"docs/untracked.md", "docs/many/2.md", "docs/many/3.md"},
		Ignored:     []string{"ignored.tmp"},
		Modified:    []string{"a/file.txt", "docs/many/0.md"},
	}

	res := ValidateGraphInputs(graph, snapFiles, st, false)
	if res.GraphDigest != "digest-123" {
		t.Fatalf("expected GraphDigest digest-123, got %q", res.GraphDigest)
	}

	// Verify exact missing issues order: (graph.Order index, Pattern), deduplicated.
	type wantIssue struct {
		nodeID string
		pat    string
		kind   InputIssueKind
		substr string
	}
	wantMissing := []wantIssue{
		{"z-first", "absent.md", InputIssueAbsent, `input "absent.md" matches no files in the snapshot and no upstream node can create it`},
		{"z-first", "docs/cart", InputIssueDirectory, `input "docs/cart" is a directory in the snapshot; use "docs/cart/**" to match files inside it`},
		{"z-first", "docs/staged.md", InputIssueStaged, `git commit --only -- docs/staged.md`},
		{"z-first", "docs/untracked.md", InputIssueUntracked, `exists as an untracked file in your working tree`},
		{"z-first", "ignored.tmp", InputIssueIgnored, `ignored by .gitignore/.cartignore`},
		{"z-first", "uncommitted_dir", InputIssueAbsent, `uncommitted_dir/**`},
		{"a-merge", "cand/foo.go", InputIssueAbsent, `matches no files in the snapshot`},
		{"after-merge", "cand/bar.go", InputIssueAbsent, `matches no files in the snapshot`},
	}
	if len(res.MissingInputs) != len(wantMissing) {
		t.Fatalf("missing count mismatch: got %d (%+v), want %d", len(res.MissingInputs), res.MissingInputs, len(wantMissing))
	}
	for i, w := range wantMissing {
		got := res.MissingInputs[i]
		if got.NodeID != w.nodeID || got.Pattern != w.pat || got.Kind != w.kind {
			t.Errorf("missing[%d] mismatch: got (%s, %s, %s), want (%s, %s, %s)", i, got.NodeID, got.Pattern, got.Kind, w.nodeID, w.pat, w.kind)
		}
		if !strings.Contains(got.Detail, w.substr) {
			t.Errorf("missing[%d] detail %q missing expected substring %q", i, got.Detail, w.substr)
		}
	}

	// Verify dirty warnings (non-blocking), including (+1 more) truncation for 4 matched paths.
	if len(res.DirtyInputs) != 2 {
		t.Fatalf("expected 2 dirty warnings, got %d: %+v", len(res.DirtyInputs), res.DirtyInputs)
	}
	if res.DirtyInputs[0].Pattern != "a/file.txt" || res.DirtyInputs[0].Kind != InputIssueModified {
		t.Fatalf("unexpected dirty[0]: %+v", res.DirtyInputs[0])
	}
	if res.DirtyInputs[1].Pattern != "docs/many/**" || res.DirtyInputs[1].Kind != InputIssueModified {
		t.Fatalf("unexpected dirty[1]: %+v", res.DirtyInputs[1])
	}
	wantDirtyPaths := []string{"docs/many/0.md", "docs/many/1.md", "docs/many/2.md", "docs/many/3.md"}
	if !reflect.DeepEqual(res.DirtyInputs[1].MatchedPaths, wantDirtyPaths) {
		t.Fatalf("dirty[1] MatchedPaths=%v, want %v", res.DirtyInputs[1].MatchedPaths, wantDirtyPaths)
	}
	if !strings.Contains(res.DirtyInputs[1].Detail, "docs/many/0.md, docs/many/1.md, docs/many/2.md (+1 more)") {
		t.Fatalf("expected (+1 more) truncation in dirty detail, got: %q", res.DirtyInputs[1].Detail)
	}

	// Verify nil WorktreeStatus falls back cleanly to DIRECTORY / ABSENT without panicking or skipping.
	resNilStatus := ValidateGraphInputs(graph, snapFiles, nil, false)
	if len(resNilStatus.MissingInputs) != len(wantMissing) {
		t.Fatalf("expected same missing count with nil status, got %d vs %d", len(resNilStatus.MissingInputs), len(wantMissing))
	}
	if len(resNilStatus.DirtyInputs) != 0 {
		t.Fatalf("expected 0 dirty warnings with nil status, got %+v", resNilStatus.DirtyInputs)
	}
}

func TestOrchestratorStartRunPreflightRejectsMissingInputsFailFast(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	repo := initRepoForEngine(t)
	// Commit .gitignore and .cartignore into HEAD.
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("*.gitignored\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".cartignore"), []byte("*.cartignored\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, repo, "git", "add", ".gitignore", ".cartignore")
	runCmd(t, repo, "git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "add ignores")

	// Prepare working-tree states: staged-not-committed, untracked, gitignored, cartignored.
	if err := os.MkdirAll(filepath.Join(repo, "docs", "cart"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", "cart", "staged-spec.md"), []byte("# staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, repo, "git", "add", "docs/cart/staged-spec.md")
	if err := os.WriteFile(filepath.Join(repo, "docs", "cart", "untracked-spec.md"), []byte("# untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "secret.gitignored"), []byte("gi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "local.cartignored"), []byte("ci\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := runner.DefaultRegistry()
	reg.Register(&customMockAdapter{name: "mock"})
	var execCalls atomic.Int32
	realRunner := runner.NewLocalSubprocessRunner()
	r := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		if len(req.Command) > 0 && req.Command[0] == "mock-exec" {
			execCalls.Add(1)
			return &runner.ProcessResult{ExitCode: 0, Output: []byte("ok")}, nil
		}
		return realRunner.Run(ctx, req)
	}}
	orch := NewOrchestrator(cfg, st, r, reg)
	if err := orch.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()

	cases := []struct {
		name         string
		input        string
		includeDirty bool
		wantErr      bool
		wantSubstrs  []string
	}{
		{
			name:         "staged_clean_fails",
			input:        "docs/cart/staged-spec.md",
			includeDirty: false,
			wantErr:      true,
			wantSubstrs:  []string{"staged in your Git index", "git commit --only -- docs/cart/staged-spec.md", "--include-dirty"},
		},
		{
			name:         "untracked_clean_fails",
			input:        "docs/cart/untracked-spec.md",
			includeDirty: false,
			wantErr:      true,
			wantSubstrs:  []string{"untracked file in your working tree", "git add & commit", "--include-dirty"},
		},
		{
			name:         "gitignored_clean_fails",
			input:        "secret.gitignored",
			includeDirty: false,
			wantErr:      true,
			wantSubstrs:  []string{"ignored by .gitignore/.cartignore"},
		},
		{
			name:         "cartignored_clean_fails",
			input:        "local.cartignored",
			includeDirty: false,
			wantErr:      true,
			wantSubstrs:  []string{"ignored by .gitignore/.cartignore"},
		},
		{
			name:         "absent_clean_fails",
			input:        "docs/cart/does-not-exist.md",
			includeDirty: false,
			wantErr:      true,
			wantSubstrs:  []string{"matches no files in the snapshot and no upstream node can create it"},
		},
		{
			name:         "bare_directory_fails",
			input:        "a",
			includeDirty: false,
			wantErr:      true,
			wantSubstrs:  []string{`input "a" is a directory in the snapshot`, `"a/**"`},
		},
		{
			name:         "gitignored_dirty_still_fails",
			input:        "secret.gitignored",
			includeDirty: true,
			wantErr:      true,
			wantSubstrs:  []string{"ignored by .gitignore/.cartignore"},
		},
		{
			name:         "cartignored_dirty_still_fails",
			input:        "local.cartignored",
			includeDirty: true,
			wantErr:      true,
			wantSubstrs:  []string{"ignored by .gitignore/.cartignore"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, err := plan.Eval(tc.name+".star", []byte(`
def plan(root):
    return node(id="s1", base=root, goal="x", inputs=["`+tc.input+`"], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
			if err != nil {
				t.Fatal(err)
			}
			runID, err := orch.StartRun(ctx, repo, g, StartOptions{IncludeDirty: tc.includeDirty})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected StartRun to fail for %s, succeeded with runID=%s", tc.name, runID)
				}
				for _, sub := range tc.wantSubstrs {
					if !strings.Contains(err.Error(), sub) {
						t.Errorf("error %q missing expected substring %q", err.Error(), sub)
					}
				}
			}
		})
	}

	// Verify ZERO runs created in CART_RUNS and ZERO executor calls across all failed StartRun calls.
	runs, err := orch.ListRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 {
		t.Fatalf("expected 0 persisted runs after failed StartRun calls, got %d: %+v", len(runs), runs)
	}
	if execCalls.Load() != 0 {
		t.Fatalf("expected 0 executor calls after failed StartRun calls, got %d", execCalls.Load())
	}

	// Now verify include_dirty=true SUCCEEDS for both staged and untracked inputs!
	gDirtyOK, err := plan.Eval("dirty_ok.star", []byte(`
def plan(root):
    return node(id="s1", base=root, goal="x", inputs=["docs/cart/staged-spec.md", "docs/cart/untracked-spec.md"], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}
	runID, err := orch.StartRun(ctx, repo, gDirtyOK, StartOptions{IncludeDirty: true})
	if err != nil {
		t.Fatalf("expected StartRun(IncludeDirty=true) to succeed for staged+untracked inputs, got: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, runID)
		return err == nil && rs.Status == RunCompleted
	}, "dirty run completion")
}

func TestOrchestratorStartRunAllowsUpstreamAndGateAndPreDispatchBlocksWithoutExecutor(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	repo := initRepoForEngine(t)
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := runner.DefaultRegistry()
	reg.Register(&customMockAdapter{name: "mock"})
	var s1Calls, s2Calls, afterGateCalls, dirConsumerCalls atomic.Int32
	realRunner := runner.NewLocalSubprocessRunner()
	r := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		if len(req.Command) > 0 && req.Command[0] == "mock-exec" {
			goal := req.Command[2]
			switch goal {
			case "s1-skip-creating-output":
				s1Calls.Add(1)
				// Succeeds without creating gen/output.txt!
				return &runner.ProcessResult{ExitCode: 0, Output: []byte("ok")}, nil
			case "s2-needs-output":
				s2Calls.Add(1)
				return &runner.ProcessResult{ExitCode: 0, Output: []byte("should never run")}, nil
			case "after-gate-needs-file":
				afterGateCalls.Add(1)
				return &runner.ProcessResult{ExitCode: 0, Output: []byte("should never run")}, nil
			case "make-subdir":
				_ = os.MkdirAll(filepath.Join(req.Dir, "gen", "sub"), 0o755)
				_ = os.WriteFile(filepath.Join(req.Dir, "gen", "sub", "item.txt"), []byte("x\n"), 0o644)
				return &runner.ProcessResult{ExitCode: 0, Output: []byte("ok")}, nil
			case "dir-consumer":
				dirConsumerCalls.Add(1)
				return &runner.ProcessResult{ExitCode: 0, Output: []byte("should never run")}, nil
			}
		}
		return realRunner.Run(ctx, req)
	}}
	orch := NewOrchestrator(cfg, st, r, reg)
	if err := orch.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()

	// Case 1: Upstream node s1 has allow_write=["gen/**"], downstream s2 has inputs=["gen/output.txt"].
	// StartRun MUST pass preflight, s1 succeeds without creating gen/output.txt,
	// and s2 MUST transition to StatusPausedBlocked with EventAttemptBlocked and ZERO executor calls.
	g1, err := plan.Eval("upstream.star", []byte(`
def plan(root):
    s1 = node(id="s1", base=root, goal="s1-skip-creating-output", inputs=[], allow_write=["gen/**"], executor="mock", oracle=cmd("true"), retries=0)
    return node(id="s2", base=s1, goal="s2-needs-output", inputs=["gen/output.txt"], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}
	run1, err := orch.StartRun(ctx, repo, g1, StartOptions{})
	if err != nil {
		t.Fatalf("expected StartRun to allow upstream-covered input, got: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, run1)
		return err == nil && rs.Status == RunPaused && rs.Nodes["s2"].Status == StatusPausedBlocked
	}, "s2 paused blocked on pre-dispatch input check")

	if s1Calls.Load() != 1 {
		t.Fatalf("expected s1 to run once, got %d", s1Calls.Load())
	}
	if s2Calls.Load() != 0 {
		t.Fatalf("expected s2 executor to NEVER be invoked when pre-dispatch fails, got %d calls", s2Calls.Load())
	}
	rs1, err := orch.GetRunState(ctx, run1)
	if err != nil {
		t.Fatal(err)
	}
	wantPrefix := "Pre-dispatch input check failed: required focus input(s) missing from base snapshot ("
	if !strings.HasPrefix(rs1.Nodes["s2"].LastError, wantPrefix) ||
		!strings.Contains(rs1.Nodes["s2"].LastError, `"gen/output.txt"`) ||
		!strings.Contains(rs1.Nodes["s2"].LastError, "Intervene to add the missing file(s) or reject to replan.") {
		t.Fatalf("unexpected pre-dispatch blocked summary: %q", rs1.Nodes["s2"].LastError)
	}
	// Verify zero attempt worktrees exist for s2 in attempts dir.
	attemptEntries, _ := os.ReadDir(filepath.Join(cfg.StateDir, "attempts"))
	for _, entry := range attemptEntries {
		if strings.Contains(entry.Name(), run1+"-s2-") {
			t.Fatalf("expected zero worktree created for blocked s2, found %s", entry.Name())
		}
	}

	// Case 2: Gate ancestor allows StartRun; approving gate without adding file causes pre-dispatch block.
	g2, err := plan.Eval("gate.star", []byte(`
def plan(root):
    g = gate(id="g1", base=root, prompt="maybe add file")
    return node(id="n1", base=g, goal="after-gate-needs-file", inputs=["human/spec.md"], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}
	run2, err := orch.StartRun(ctx, repo, g2, StartOptions{})
	if err != nil {
		t.Fatalf("expected StartRun to allow missing input downstream of gate, got: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, run2)
		return err == nil && rs.Nodes["g1"].Status == StatusAwaitingHuman
	}, "gate awaiting human")
	if err := orch.HandleHumanAction(ctx, run2, "g1", HumanAction{Kind: ActionApproveGate}); err != nil {
		t.Fatalf("approve gate: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, run2)
		return err == nil && rs.Status == RunPaused && rs.Nodes["n1"].Status == StatusPausedBlocked
	}, "n1 blocked after gate approved without adding input")
	if afterGateCalls.Load() != 0 {
		t.Fatalf("expected 0 executor calls for n1 after gate, got %d", afterGateCalls.Load())
	}

	// Case 3: Upstream creates gen/sub/item.txt while downstream specifies bare dir inputs=["gen/sub"].
	// Pre-dispatch summary must include directory hint.
	g3, err := plan.Eval("dirhint.star", []byte(`
def plan(root):
    s1 = node(id="s1", base=root, goal="make-subdir", inputs=[], allow_write=["gen/**"], executor="mock", oracle=cmd("true"), retries=0)
    return node(id="s2", base=s1, goal="dir-consumer", inputs=["gen/sub"], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}
	run3, err := orch.StartRun(ctx, repo, g3, StartOptions{})
	if err != nil {
		t.Fatalf("expected StartRun to allow upstream-covered dir pattern, got: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, run3)
		return err == nil && rs.Nodes["s2"].Status == StatusPausedBlocked
	}, "s2 blocked with directory hint")
	if dirConsumerCalls.Load() != 0 {
		t.Fatalf("expected 0 executor calls for dir-consumer, got %d", dirConsumerCalls.Load())
	}
	rs3, err := orch.GetRunState(ctx, run3)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rs3.Nodes["s2"].LastError, `"gen/sub" (directory in snapshot; use "gen/sub/**")`) {
		t.Fatalf("expected directory hint in pre-dispatch summary, got: %q", rs3.Nodes["s2"].LastError)
	}

	// Case 4: Merge ancestor allow_write covers downstream input in StartRun, while merge node itself
	// follows BaseID (NOT CandidateIDs) so an input only covered by a candidate fails StartRun.
	gMergeBad, err := plan.Eval("merge_bad.star", []byte(`
def plan(root):
    ca = node(id="ca", base=root, goal="ca", inputs=[], allow_write=["cand/**"], executor="mock", oracle=cmd("true"), retries=0)
    cb = node(id="cb", base=root, goal="cb", inputs=[], allow_write=["cand/**"], executor="mock", oracle=cmd("true"), retries=0)
    return merge(id="m1", base=root, candidates=[ca, cb], goal="m1", inputs=["cand/only.txt"], allow_write=["merged/**"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orch.StartRun(ctx, repo, gMergeBad, StartOptions{}); err == nil {
		t.Fatal("expected StartRun to reject merge node requiring input only written by candidate (not BaseID)")
	}

	gMergeOK, err := plan.Eval("merge_ok.star", []byte(`
def plan(root):
    ca = node(id="ca", base=root, goal="s1-skip-creating-output", inputs=[], allow_write=["cand/**"], executor="mock", oracle=cmd("true"), retries=0)
    cb = node(id="cb", base=root, goal="s1-skip-creating-output", inputs=[], allow_write=["cand/**"], executor="mock", oracle=cmd("true"), retries=0)
    m1 = merge(id="m1", base=root, candidates=[ca, cb], goal="s1-skip-creating-output", inputs=[], allow_write=["merged/**"], executor="mock", oracle=cmd("true"), retries=0)
    return node(id="after-m1", base=m1, goal="s2-needs-output", inputs=["merged/out.txt"], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}
	run4, err := orch.StartRun(ctx, repo, gMergeOK, StartOptions{})
	if err != nil {
		t.Fatalf("expected StartRun to allow input covered by ancestor merge allow_write, got: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, run4)
		return err == nil && rs.Nodes["after-m1"].Status == StatusPausedBlocked
	}, "after-m1 blocked when merge did not create merged/out.txt")
}

func TestOrchestratorPreflightPlanDirtyWarningsAndZeroMutation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	repo := initRepoForEngine(t)
	// Modify tracked file locally so HEAD differs from working tree.
	if err := os.WriteFile(filepath.Join(repo, "a", "file.txt"), []byte("locally-modified\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	orch := NewOrchestrator(cfg, st, runner.NewLocalSubprocessRunner(), runner.DefaultRegistry())

	g, err := plan.Eval("dirty_warn.star", []byte(`
def plan(root):
    return node(id="s1", base=root, goal="read a", inputs=["a/file.txt"], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}

	headBefore := runCmd(t, repo, "git", "rev-parse", "HEAD")
	idxRawBefore, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	idxHashBefore := sha256.Sum256(idxRawBefore)

	// includeDirty=false -> 0 missing, 1 non-blocking dirty warning.
	resClean, err := orch.PreflightPlan(ctx, repo, g, false)
	if err != nil {
		t.Fatalf("PreflightPlan(false): %v", err)
	}
	if len(resClean.MissingInputs) != 0 {
		t.Fatalf("expected 0 missing inputs, got %+v", resClean.MissingInputs)
	}
	if len(resClean.DirtyInputs) != 1 {
		t.Fatalf("expected 1 dirty input warning, got %+v", resClean.DirtyInputs)
	}
	if resClean.DirtyInputs[0].Kind != InputIssueModified ||
		resClean.DirtyInputs[0].NodeID != "s1" ||
		resClean.DirtyInputs[0].Pattern != "a/file.txt" ||
		!strings.Contains(resClean.DirtyInputs[0].Detail, "HEAD version will be used unless committed or --include-dirty is enabled") {
		t.Fatalf("unexpected dirty input warning: %+v", resClean.DirtyInputs[0])
	}

	// includeDirty=true -> 0 missing, 0 dirty warnings.
	resDirty, err := orch.PreflightPlan(ctx, repo, g, true)
	if err != nil {
		t.Fatalf("PreflightPlan(true): %v", err)
	}
	if len(resDirty.MissingInputs) != 0 || len(resDirty.DirtyInputs) != 0 {
		t.Fatalf("expected clean preflight with includeDirty=true, got missing=%+v dirty=%+v", resDirty.MissingInputs, resDirty.DirtyInputs)
	}

	// Verify zero mutation of user repo HEAD, .git/index, and bare store.
	headAfter := runCmd(t, repo, "git", "rev-parse", "HEAD")
	idxRawAfter, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	idxHashAfter := sha256.Sum256(idxRawAfter)
	if headBefore != headAfter {
		t.Fatalf("HEAD mutated: before=%s after=%s", headBefore, headAfter)
	}
	if hex.EncodeToString(idxHashBefore[:]) != hex.EncodeToString(idxHashAfter[:]) {
		t.Fatalf(".git/index mutated by PreflightPlan")
	}
	if entries, err := os.ReadDir(filepath.Join(cfg.StateDir, "repos")); err == nil && len(entries) > 0 {
		t.Fatalf("expected PreflightPlan not to create or mutate bareDir, found %d entries", len(entries))
	}

	// Also verify zero bareDir ref/commit mutation when snapStore is already cached in Orchestrator.
	snapStore, err := orch.snapshotStoreFor(repo)
	if err != nil {
		t.Fatalf("snapshotStoreFor: %v", err)
	}
	bareRefsBefore := runCmd(t, "", "git", "--git-dir", snapStore.BareDir(), "for-each-ref")
	resCached, err := orch.PreflightPlan(ctx, repo, g, false)
	if err != nil {
		t.Fatalf("PreflightPlan with cached snapStore: %v", err)
	}
	if len(resCached.MissingInputs) != 0 || len(resCached.DirtyInputs) != 1 {
		t.Fatalf("unexpected cached PreflightPlan result: %+v", resCached)
	}
	bareRefsAfter := runCmd(t, "", "git", "--git-dir", snapStore.BareDir(), "for-each-ref")
	if bareRefsBefore != bareRefsAfter {
		t.Fatalf("bareDir refs mutated by PreflightPlan: before=%q after=%q", bareRefsBefore, bareRefsAfter)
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
