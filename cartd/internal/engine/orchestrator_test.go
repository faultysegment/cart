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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/faultysegment/cart/cartd/internal/adr"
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

type fullPromptMockAdapter struct {
	name string
}

func (c *fullPromptMockAdapter) Name() string { return c.name }
func (c *fullPromptMockAdapter) CheckReady(_ context.Context, bin string) runner.ReadinessStatus {
	return runner.ReadinessStatus{Name: c.name, Binary: bin, Installed: true, Ready: true}
}
func (c *fullPromptMockAdapter) LoginCommand(bin string) []string   { return []string{"true"} }
func (c *fullPromptMockAdapter) PlanCommand(bin, _ string) []string { return []string{"true"} }
func (c *fullPromptMockAdapter) BuildExecCommand(_, prompt, _ string) []string {
	goal := prompt
	for _, line := range strings.Split(prompt, "\n") {
		if strings.HasPrefix(line, "Goal: ") {
			goal = strings.TrimPrefix(line, "Goal: ")
			break
		}
	}
	return []string{"mock-exec", c.name, goal, prompt}
}

func makeTestADR(title, status, date, body string) string {
	return "---\ntitle: " + title + "\nstatus: " + status + "\ndate: " + date + "\n---\n\n# " + title + "\n\n" + body + "\n"
}

func writeTestRepoFile(t *testing.T, repoDir, relPath, content string) {
	t.Helper()
	full := filepath.Join(repoDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commitTestRepoAll(t *testing.T, repoDir, msg string) {
	t.Helper()
	runCmd(t, repoDir, "git", "add", "-A")
	runCmd(t, repoDir, "git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", msg)
}

func readRunEventsForTest(t *testing.T, ctx context.Context, st *store.Store, runID string) []Event {
	t.Helper()
	stored, err := st.ReadEvents(ctx, runID, 1)
	if err != nil {
		t.Fatalf("ReadEvents(%s): %v", runID, err)
	}
	out := make([]Event, 0, len(stored))
	for _, se := range stored {
		var ev Event
		if err := json.Unmarshal(se.Payload, &ev); err != nil {
			t.Fatalf("unmarshal event seq %d: %v", se.Seq, err)
		}
		out = append(out, ev)
	}
	return out
}

func initADRRepoForEngine(t *testing.T) (repoDir string, contents map[string]string) {
	t.Helper()
	repoDir = initRepoForEngine(t)
	contents = map[string]string{
		"docs/adr/README.md":                           "# Architecture Decision Records\n",
		"docs/adr/2026-12-17-impl-nats.md":             makeTestADR("Use Embedded NATS", "implemented", "2026-12-17", "Embedded JetStream is mandatory."),
		"docs/adr/2026-12-17-approved-selected.md":     makeTestADR("Selected Approved ADR", "approved", "2026-12-17", "Selected for this task."),
		"docs/adr/2026-12-17-approved-unselected.md":   makeTestADR("Unselected Approved ADR", "approved", "2026-12-17", "Secret unselected decision."),
		"docs/adr/2026-12-17-proposed-draft.md":        makeTestADR("Proposed Draft ADR", "proposed", "2026-12-17", "Unapproved proposal content."),
	}
	for p, c := range contents {
		writeTestRepoFile(t, repoDir, p, c)
	}
	commitTestRepoAll(t, repoDir, "add adrs")
	return repoDir, contents
}

func TestOrchestratorADRHardWorktreeHidingPromptAndPreservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repo, adrContents := initADRRepoForEngine(t)

	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := runner.DefaultRegistry()
	reg.Register(&fullPromptMockAdapter{name: "mock"})

	var (
		mu             sync.Mutex
		capturedPrompt string
		execErr        string
	)
	realRunner := runner.NewLocalSubprocessRunner()
	r := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		if len(req.Command) > 0 && req.Command[0] == "mock-exec" {
			mu.Lock()
			capturedPrompt = req.Command[3]
			mu.Unlock()

			// Visible files MUST exist on disk.
			for _, vis := range []string{
				"docs/adr/README.md",
				"docs/adr/2026-12-17-impl-nats.md",
				"docs/adr/2026-12-17-approved-selected.md",
			} {
				if _, statErr := os.Stat(filepath.Join(req.Dir, filepath.FromSlash(vis))); statErr != nil {
					mu.Lock()
					execErr = "expected visible ADR missing on disk: " + vis
					mu.Unlock()
					return &runner.ProcessResult{ExitCode: 0, Output: []byte("err")}, nil
				}
			}
			// Hidden files MUST NOT exist on disk.
			for _, hid := range []string{
				"docs/adr/2026-12-17-approved-unselected.md",
				"docs/adr/2026-12-17-proposed-draft.md",
			} {
				if _, statErr := os.Lstat(filepath.Join(req.Dir, filepath.FromSlash(hid))); !os.IsNotExist(statErr) {
					mu.Lock()
					execErr = "hidden ADR leaked to worktree disk: " + hid
					mu.Unlock()
					return &runner.ProcessResult{ExitCode: 0, Output: []byte("err")}, nil
				}
			}
			// Neither git status nor git ls-files may reveal hidden ADRs.
			gitStatus := runCmd(t, req.Dir, "git", "status", "--porcelain")
			if gitStatus != "" {
				mu.Lock()
				execErr = "expected clean git status in filtered worktree, got: " + gitStatus
				mu.Unlock()
				return &runner.ProcessResult{ExitCode: 0, Output: []byte("err")}, nil
			}
			gitFiles := runCmd(t, req.Dir, "git", "ls-files", "docs/adr")
			if strings.Contains(gitFiles, "approved-unselected") || strings.Contains(gitFiles, "proposed-draft") {
				mu.Lock()
				execErr = "hidden ADR leaked into git ls-files: " + gitFiles
				mu.Unlock()
				return &runner.ProcessResult{ExitCode: 0, Output: []byte("err")}, nil
			}

			if wErr := os.WriteFile(filepath.Join(req.Dir, "a", "file.txt"), []byte("updated-by-node\n"), 0o644); wErr != nil {
				return nil, wErr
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

	// Oracle verifies complete unfiltered candidate tree (including hidden ADRs) in its clean worktree.
	oracleCmd := `test -f docs/adr/README.md && ` +
		`test -f docs/adr/2026-12-17-impl-nats.md && ` +
		`test -f docs/adr/2026-12-17-approved-selected.md && ` +
		`test -f docs/adr/2026-12-17-approved-unselected.md && ` +
		`test -f docs/adr/2026-12-17-proposed-draft.md && ` +
		`grep -q "Unapproved proposal content." docs/adr/2026-12-17-proposed-draft.md && ` +
		`grep -q "Secret unselected decision." docs/adr/2026-12-17-approved-unselected.md && ` +
		`grep -q "updated-by-node" a/file.txt`

	// Select approved-selected AND idempotently select already-implemented impl-nats.
	g, err := plan.Eval("adr_hide.star", []byte(`
def plan(root):
    return node(
        id="s1",
        base=root,
        goal="implement feature",
        inputs=["a/file.txt"],
        allow_write=["a/**"],
        adrs=["2026-12-17-approved-selected", "docs/adr/2026-12-17-impl-nats.md"],
        executor="mock",
        oracle=cmd('`+oracleCmd+`'),
        retries=0,
    )
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}

	runID, err := orch.StartRun(ctx, repo, g, StartOptions{})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, runID)
		return err == nil && (rs.Status == RunCompleted || rs.Status == RunPaused)
	}, "adr hiding run completion")

	mu.Lock()
	gotExecErr := execErr
	gotPrompt := capturedPrompt
	mu.Unlock()
	if gotExecErr != "" {
		t.Fatalf("executor worktree assertion failed: %s", gotExecErr)
	}

	rs, err := orch.GetRunState(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if rs.Status != RunCompleted {
		t.Fatalf("expected RunCompleted, got %s (s1=%+v)", rs.Status, rs.Nodes["s1"])
	}

	// Verify managed prompt includes ADR section right after Goal: and before Focus inputs: / Allowed write boundaries:.
	goalIdx := strings.Index(gotPrompt, "Goal: implement feature\n")
	implIdx := strings.Index(gotPrompt, "Implemented ADRs (binding architecture — read before making changes):")
	selIdx := strings.Index(gotPrompt, "Selected Approved ADRs (approved, not yet implemented — relevant to this task):")
	inputsIdx := strings.Index(gotPrompt, "Focus inputs: a/file.txt")
	allowIdx := strings.Index(gotPrompt, "Allowed write boundaries (strictly enforced): a/**")
	if goalIdx < 0 || implIdx < 0 || selIdx < 0 || inputsIdx < 0 || allowIdx < 0 {
		t.Fatalf("missing expected prompt sections in:\n%s", gotPrompt)
	}
	if !(goalIdx < implIdx && implIdx < selIdx && selIdx < inputsIdx && inputsIdx < allowIdx) {
		t.Fatalf("prompt section ordering wrong (goal=%d impl=%d sel=%d inputs=%d allow=%d):\n%s",
			goalIdx, implIdx, selIdx, inputsIdx, allowIdx, gotPrompt)
	}
	if strings.Contains(gotPrompt, "approved-unselected") || strings.Contains(gotPrompt, "proposed-draft") {
		t.Fatalf("hidden ADR leaked into managed prompt:\n%s", gotPrompt)
	}
	// Already-implemented ADR must appear once (under Implemented), never duplicated under Selected Approved.
	if strings.Count(gotPrompt, "2026-12-17-impl-nats") != 2 { // ID + path once on its bullet line
		t.Fatalf("expected 2026-12-17-impl-nats rendered once (ID+path), got prompt:\n%s", gotPrompt)
	}

	// Verify accepted Snapshot preserves ALL hidden and visible ADRs byte-for-byte.
	snapStore, err := orch.snapshotStoreFor(repo)
	if err != nil {
		t.Fatal(err)
	}
	acceptedTree := rs.Nodes["s1"].AcceptedSnapshotSHA
	entries, err := snapStore.ReadSubtreeEntries(ctx, acceptedTree, adr.DefaultDir)
	if err != nil {
		t.Fatalf("ReadSubtreeEntries: %v", err)
	}
	gotByPath := make(map[string]string, len(entries))
	for _, e := range entries {
		gotByPath[e.Path] = string(e.Content)
	}
	if !reflect.DeepEqual(gotByPath, adrContents) {
		t.Fatalf("accepted snapshot docs/adr mismatch:\ngot:  %#v\nwant: %#v", gotByPath, adrContents)
	}
}

func TestOrchestratorADRHiddenPathCollisionRejection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repo, _ := initADRRepoForEngine(t)

	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := runner.DefaultRegistry()
	reg.Register(&customMockAdapter{name: "mock"})

	var oracleRan atomic.Bool
	realRunner := runner.NewLocalSubprocessRunner()
	r := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		if len(req.Command) > 0 && req.Command[0] == "mock-exec" {
			targetPath := req.Command[2]
			full := filepath.Join(req.Dir, filepath.FromSlash(targetPath))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				return nil, err
			}
			// Executor attempts to write a valid proposed ADR colliding with a hidden ADR path.
			if err := os.WriteFile(full, []byte(makeTestADR("Collision", "proposed", "2026-12-17", "Colliding body.")), 0o644); err != nil {
				return nil, err
			}
			return &runner.ProcessResult{ExitCode: 0, Output: []byte("wrote colliding file")}, nil
		}
		oracleRan.Store(true)
		return realRunner.Run(ctx, req)
	}}

	orch := NewOrchestrator(cfg, st, r, reg)
	if err := orch.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()

	for _, tc := range []struct {
		name       string
		hiddenPath string
	}{
		{"collide_proposed", "docs/adr/2026-12-17-proposed-draft.md"},
		{"collide_unselected_approved", "docs/adr/2026-12-17-approved-unselected.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oracleRan.Store(false)
			g, err := plan.Eval(tc.name+".star", []byte(`
def plan(root):
    return node(id="s1", base=root, goal="`+tc.hiddenPath+`", inputs=[], allow_write=["docs/adr/**"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
			if err != nil {
				t.Fatal(err)
			}
			runID, err := orch.StartRun(ctx, repo, g, StartOptions{})
			if err != nil {
				t.Fatalf("StartRun: %v", err)
			}
			waitUntil(t, 10*time.Second, func() bool {
				rs, err := orch.GetRunState(ctx, runID)
				return err == nil && rs.Nodes["s1"].Status == StatusPausedFailed
			}, "node pauses on hidden path collision")

			if oracleRan.Load() {
				t.Fatalf("Oracle MUST NOT run when hidden ADR path collision occurs")
			}
			rs, err := orch.GetRunState(ctx, runID)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(rs.Nodes["s1"].LastError, "executor wrote to hidden ADR path(s):") ||
				!strings.Contains(rs.Nodes["s1"].LastError, tc.hiddenPath) {
				t.Fatalf("unexpected collision boundary error: %q", rs.Nodes["s1"].LastError)
			}
			evs := readRunEventsForTest(t, ctx, st, runID)
			sawBoundaryFail := false
			for _, ev := range evs {
				if ev.Type == EventBoundaryChecked && !ev.Passed {
					sawBoundaryFail = true
				}
				if ev.Type == EventOracleChecked {
					t.Fatalf("expected no EventOracleChecked on collision failure")
				}
			}
			if !sawBoundaryFail {
				t.Fatalf("expected failed EventBoundaryChecked in event stream")
			}
		})
	}
}

func TestOrchestratorADRHostTrustBoundaries(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	repo, _ := initADRRepoForEngine(t)

	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := runner.DefaultRegistry()
	reg.Register(&customMockAdapter{name: "mock"})

	var oracleRan atomic.Bool
	realRunner := runner.NewLocalSubprocessRunner()
	r := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		if len(req.Command) > 0 && req.Command[0] == "mock-exec" {
			action := req.Command[2]
			switch action {
			case "allow_valid_proposed":
				p := filepath.Join(req.Dir, "docs", "adr", "2026-12-18-agent-draft.md")
				_ = os.WriteFile(p, []byte(makeTestADR("Agent Draft", "proposed", "2026-12-18", "Proposed by executor.")), 0o644)
			case "reject_create_approved":
				p := filepath.Join(req.Dir, "docs", "adr", "2026-12-18-forged-approved.md")
				_ = os.WriteFile(p, []byte(makeTestADR("Forged Approved", "approved", "2026-12-18", "Should be rejected.")), 0o644)
			case "reject_create_implemented":
				p := filepath.Join(req.Dir, "docs", "adr", "2026-12-18-forged-impl.md")
				_ = os.WriteFile(p, []byte(makeTestADR("Forged Impl", "implemented", "2026-12-18", "Should be rejected.")), 0o644)
			case "reject_edit_approved":
				p := filepath.Join(req.Dir, "docs", "adr", "2026-12-17-approved-selected.md")
				_ = os.WriteFile(p, []byte(makeTestADR("Tampered Approved", "approved", "2026-12-17", "Tampered.")), 0o644)
			case "reject_delete_approved":
				p := filepath.Join(req.Dir, "docs", "adr", "2026-12-17-approved-selected.md")
				_ = os.Remove(p)
			case "reject_edit_implemented":
				p := filepath.Join(req.Dir, "docs", "adr", "2026-12-17-impl-nats.md")
				_ = os.WriteFile(p, []byte(makeTestADR("Tampered Impl", "implemented", "2026-12-17", "Tampered.")), 0o644)
			case "reject_delete_implemented":
				p := filepath.Join(req.Dir, "docs", "adr", "2026-12-17-impl-nats.md")
				_ = os.Remove(p)
			case "reject_malformed_frontmatter":
				p := filepath.Join(req.Dir, "docs", "adr", "2026-12-18-broken.md")
				_ = os.WriteFile(p, []byte("# Missing frontmatter\n"), 0o644)
			case "reject_nested_path":
				p := filepath.Join(req.Dir, "docs", "adr", "sub", "2026-12-18-nested.md")
				_ = os.MkdirAll(filepath.Dir(p), 0o755)
				_ = os.WriteFile(p, []byte(makeTestADR("Nested", "proposed", "2026-12-18", "Nested not allowed.")), 0o644)
			}
			return &runner.ProcessResult{ExitCode: 0, Output: []byte("done")}, nil
		}
		oracleRan.Store(true)
		return realRunner.Run(ctx, req)
	}}

	orch := NewOrchestrator(cfg, st, r, reg)
	if err := orch.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()

	cases := []struct {
		name        string
		wantPass    bool
		wantErrSubs []string
	}{
		{name: "allow_valid_proposed", wantPass: true},
		{name: "reject_create_approved", wantPass: false, wantErrSubs: []string{"cannot create ADR", "approved"}},
		{name: "reject_create_implemented", wantPass: false, wantErrSubs: []string{"cannot create ADR", "implemented"}},
		{name: "reject_edit_approved", wantPass: false, wantErrSubs: []string{"cannot modify existing approved ADR"}},
		{name: "reject_delete_approved", wantPass: false, wantErrSubs: []string{"cannot delete existing approved ADR"}},
		{name: "reject_edit_implemented", wantPass: false, wantErrSubs: []string{"cannot modify existing implemented ADR"}},
		{name: "reject_delete_implemented", wantPass: false, wantErrSubs: []string{"cannot delete existing implemented ADR"}},
		{name: "reject_malformed_frontmatter", wantPass: false, wantErrSubs: []string{"ADR validation error", "2026-12-18-broken.md"}},
		{name: "reject_nested_path", wantPass: false, wantErrSubs: []string{"ADR validation error", "sub/2026-12-18-nested.md"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oracleRan.Store(false)
			g, err := plan.Eval(tc.name+".star", []byte(`
def plan(root):
    return node(
        id="s1",
        base=root,
        goal="`+tc.name+`",
        inputs=[],
        allow_write=["docs/adr/**"],
        adrs=["2026-12-17-approved-selected"],
        executor="mock",
        oracle=cmd("true"),
        retries=0,
    )
`), plan.DefaultEvalOptions())
			if err != nil {
				t.Fatal(err)
			}
			runID, err := orch.StartRun(ctx, repo, g, StartOptions{})
			if err != nil {
				t.Fatalf("StartRun: %v", err)
			}
			waitUntil(t, 10*time.Second, func() bool {
				rs, err := orch.GetRunState(ctx, runID)
				if err != nil {
					return false
				}
				if tc.wantPass {
					return rs.Status == RunCompleted
				}
				return rs.Nodes["s1"].Status == StatusPausedFailed
			}, "case "+tc.name)

			rs, err := orch.GetRunState(ctx, runID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantPass {
				if !oracleRan.Load() {
					t.Fatalf("expected Oracle to run for valid proposed ADR")
				}
				snapStore, err := orch.snapshotStoreFor(repo)
				if err != nil {
					t.Fatal(err)
				}
				entries, err := snapStore.ReadSubtreeEntries(ctx, rs.Nodes["s1"].AcceptedSnapshotSHA, adr.DefaultDir)
				if err != nil {
					t.Fatal(err)
				}
				idx, valErrs := adr.LoadFromEntries(entries)
				if len(valErrs) > 0 {
					t.Fatalf("unexpected validation errors: %+v", valErrs)
				}
				got, ok := idx.ByID("2026-12-18-agent-draft")
				if !ok || got.Status != adr.StatusProposed {
					t.Fatalf("expected new proposed ADR in accepted snapshot, got ok=%v adr=%+v", ok, got)
				}
			} else {
				if oracleRan.Load() {
					t.Fatalf("Oracle MUST NOT run when ADR boundary fails")
				}
				for _, sub := range tc.wantErrSubs {
					if !strings.Contains(rs.Nodes["s1"].LastError, sub) {
						t.Errorf("error %q missing expected substring %q", rs.Nodes["s1"].LastError, sub)
					}
				}
				evs := readRunEventsForTest(t, ctx, st, runID)
				sawBoundaryFail := false
				for _, ev := range evs {
					if ev.Type == EventBoundaryChecked && !ev.Passed {
						sawBoundaryFail = true
					}
					if ev.Type == EventOracleChecked {
						t.Fatalf("expected no EventOracleChecked on ADR boundary failure")
					}
				}
				if !sawBoundaryFail {
					t.Fatalf("expected failed EventBoundaryChecked in event stream")
				}
			}
		})
	}
}

func TestOrchestratorADRStartRunFailFast(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	repo, _ := initADRRepoForEngine(t)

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
	r := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		execCalls.Add(1)
		return &runner.ProcessResult{ExitCode: 0, Output: []byte("ok")}, nil
	}}
	orch := NewOrchestrator(cfg, st, r, reg)

	// 1. Node referencing a proposed ADR must fail fast.
	gProposed, err := plan.Eval("proposed.star", []byte(`
def plan(root):
    return node(id="s1", base=root, goal="x", inputs=[], allow_write=["a/**"], adrs=["2026-12-17-proposed-draft"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orch.StartRun(ctx, repo, gProposed, StartOptions{}); err == nil || !strings.Contains(err.Error(), "2026-12-17-proposed-draft") || !strings.Contains(err.Error(), "proposed") {
		t.Fatalf("expected fail-fast error for proposed ADR, got: %v", err)
	}

	// 2. Node referencing an unknown ADR must fail fast.
	gUnknown, err := plan.Eval("unknown.star", []byte(`
def plan(root):
    return node(id="s1", base=root, goal="x", inputs=[], allow_write=["a/**"], adrs=["2026-12-17-does-not-exist"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orch.StartRun(ctx, repo, gUnknown, StartOptions{}); err == nil || !strings.Contains(err.Error(), "2026-12-17-does-not-exist") {
		t.Fatalf("expected fail-fast error for unknown ADR, got: %v", err)
	}

	// 3. Merge node referencing a proposed ADR must also fail fast.
	gMergeProposed, err := plan.Eval("merge_prop.star", []byte(`
def plan(root):
    ca = node(id="ca", base=root, goal="ca", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
    cb = node(id="cb", base=root, goal="cb", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
    return merge(id="m1", base=root, candidates=[ca, cb], goal="m", inputs=[], allow_write=["a/**"], adrs=["2026-12-17-proposed-draft"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orch.StartRun(ctx, repo, gMergeProposed, StartOptions{}); err == nil || !strings.Contains(err.Error(), "m1") || !strings.Contains(err.Error(), "2026-12-17-proposed-draft") {
		t.Fatalf("expected fail-fast error for merge referencing proposed ADR, got: %v", err)
	}

	// 4. Malformed files under docs/adr/ must fail fast listing ALL violations.
	badRepo := initRepoForEngine(t)
	writeTestRepoFile(t, badRepo, "docs/adr/not-a-date.md", "bad name\n")
	writeTestRepoFile(t, badRepo, "docs/adr/2026-12-17-bad-frontmatter.md", "# No frontmatter\n")
	commitTestRepoAll(t, badRepo, "add malformed adrs")

	gSimple, err := plan.Eval("simple.star", []byte(`
def plan(root):
    return node(id="s1", base=root, goal="x", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orch.StartRun(ctx, badRepo, gSimple, StartOptions{}); err == nil {
		t.Fatal("expected StartRun to fail on malformed docs/adr/ files")
	} else {
		if !strings.Contains(err.Error(), "docs/adr/not-a-date.md") || !strings.Contains(err.Error(), "docs/adr/2026-12-17-bad-frontmatter.md") {
			t.Fatalf("expected StartRun error to list all ADR validation errors, got: %v", err)
		}
	}

	// Zero runs persisted and zero executor calls across all failed StartRun calls.
	runs, err := orch.ListRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 {
		t.Fatalf("expected 0 persisted runs after failed StartRun calls, got %d", len(runs))
	}
	if execCalls.Load() != 0 {
		t.Fatalf("expected 0 executor calls, got %d", execCalls.Load())
	}
}

func TestOrchestratorADRMidRunProposedPropagation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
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

	midrunPath := "docs/adr/2026-12-18-midrun-prop.md"
	midrunContent := makeTestADR("Midrun Proposal", "proposed", "2026-12-18", "Created in node 1, hidden in node 2.")

	var (
		mu       sync.Mutex
		n2Check  string
	)
	realRunner := runner.NewLocalSubprocessRunner()
	r := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		if len(req.Command) > 0 && req.Command[0] == "mock-exec" {
			goal := req.Command[2]
			switch goal {
			case "propose-adr":
				full := filepath.Join(req.Dir, filepath.FromSlash(midrunPath))
				_ = os.MkdirAll(filepath.Dir(full), 0o755)
				_ = os.WriteFile(full, []byte(midrunContent), 0o644)
			case "downstream-work":
				// Node 2 MUST NOT see Node 1's proposed ADR on disk or in git ls-files.
				if _, statErr := os.Lstat(filepath.Join(req.Dir, filepath.FromSlash(midrunPath))); !os.IsNotExist(statErr) {
					mu.Lock()
					n2Check = "mid-run proposed ADR leaked to downstream node worktree"
					mu.Unlock()
				}
				if files := runCmd(t, req.Dir, "git", "ls-files", "docs/adr"); strings.Contains(files, "midrun-prop") {
					mu.Lock()
					n2Check = "mid-run proposed ADR leaked to downstream git ls-files: " + files
					mu.Unlock()
				}
				_ = os.WriteFile(filepath.Join(req.Dir, "b", "file.txt"), []byte("downstream-ok\n"), 0o644)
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

	g, err := plan.Eval("midrun.star", []byte(`
def plan(root):
    n1 = node(id="n1", base=root, goal="propose-adr", inputs=[], allow_write=["docs/adr/**"], executor="mock", oracle=cmd("test -f docs/adr/2026-12-18-midrun-prop.md"), retries=0)
    return node(id="n2", base=n1, goal="downstream-work", inputs=[], allow_write=["b/**"], executor="mock", oracle=cmd("test -f docs/adr/2026-12-18-midrun-prop.md && grep -q downstream-ok b/file.txt"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}

	runID, err := orch.StartRun(ctx, repo, g, StartOptions{})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, runID)
		return err == nil && (rs.Status == RunCompleted || rs.Status == RunPaused)
	}, "midrun propagation run")

	mu.Lock()
	gotErr := n2Check
	mu.Unlock()
	if gotErr != "" {
		t.Fatal(gotErr)
	}

	rs, err := orch.GetRunState(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if rs.Status != RunCompleted {
		t.Fatalf("expected RunCompleted, got %s (n1=%+v n2=%+v)", rs.Status, rs.Nodes["n1"], rs.Nodes["n2"])
	}

	// Verify Node 2's accepted snapshot preserves Node 1's proposed ADR byte-for-byte.
	snapStore, err := orch.snapshotStoreFor(repo)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := snapStore.ReadSubtreeEntries(ctx, rs.Nodes["n2"].AcceptedSnapshotSHA, adr.DefaultDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Path != midrunPath || string(entries[0].Content) != midrunContent {
		t.Fatalf("expected mid-run proposed ADR preserved byte-for-byte in n2 snapshot, got: %+v", entries)
	}
}

func TestOrchestratorADRReplayKeySensitivity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Unit check on replayKey directly.
	nA := plan.NodeIR{ID: "s1", Kind: plan.KindNode, Goal: "g", AllowWrite: []string{"a/**"}, ADRs: []string{"2026-12-17-a"}, Executor: "mock"}
	nB := plan.NodeIR{ID: "s1", Kind: plan.KindNode, Goal: "g", AllowWrite: []string{"a/**"}, ADRs: []string{"2026-12-17-b"}, Executor: "mock"}
	nEmpty := plan.NodeIR{ID: "s1", Kind: plan.KindNode, Goal: "g", AllowWrite: []string{"a/**"}, Executor: "mock"}
	if replayKey(nil, "tree1", nA) == replayKey(nil, "tree1", nB) {
		t.Fatal("replayKey must differ when node.ADRs changes")
	}
	if replayKey(nil, "tree1", nA) == replayKey(nil, "tree1", nEmpty) {
		t.Fatal("replayKey must differ between empty and non-empty node.ADRs")
	}
	if replayKey(nil, "tree1", nA) == replayKey(nil, "tree2", nA) {
		t.Fatal("replayKey must differ when baseTree changes")
	}

	// End-to-end replay sensitivity check.
	repo := initRepoForEngine(t)
	writeTestRepoFile(t, repo, "docs/adr/2026-12-17-approved-a.md", makeTestADR("Approved A", "approved", "2026-12-17", "Body A v1."))
	writeTestRepoFile(t, repo, "docs/adr/2026-12-17-approved-b.md", makeTestADR("Approved B", "approved", "2026-12-17", "Body B v1."))
	commitTestRepoAll(t, repo, "add two approved adrs")

	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := runner.DefaultRegistry()
	reg.Register(&customMockAdapter{name: "mock"})

	var execs atomic.Int32
	realRunner := runner.NewLocalSubprocessRunner()
	r := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		if len(req.Command) > 0 && req.Command[0] == "mock-exec" {
			execs.Add(1)
			_ = os.WriteFile(filepath.Join(req.Dir, "a", "file.txt"), []byte("done\n"), 0o644)
			return &runner.ProcessResult{ExitCode: 0, Output: []byte("ok")}, nil
		}
		return realRunner.Run(ctx, req)
	}}

	orch := NewOrchestrator(cfg, st, r, reg)
	if err := orch.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()

	evalWithADR := func(adrID string) *plan.GraphIR {
		g, err := plan.Eval("replay.star", []byte(`
def plan(root):
    return node(id="s1", base=root, goal="do-work", inputs=[], allow_write=["a/**"], adrs=["`+adrID+`"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	runAndWait := func(g *plan.GraphIR, label string) {
		id, err := orch.StartRun(ctx, repo, g, StartOptions{})
		if err != nil {
			t.Fatalf("%s StartRun: %v", label, err)
		}
		waitUntil(t, 10*time.Second, func() bool {
			rs, err := orch.GetRunState(ctx, id)
			return err == nil && rs.Status == RunCompleted
		}, label)
	}

	// Run 1: executes once.
	runAndWait(evalWithADR("2026-12-17-approved-a"), "run1")
	if execs.Load() != 1 {
		t.Fatalf("after run1 expected 1 exec, got %d", execs.Load())
	}

	// Run 2: identical plan & baseTree -> replays (still 1 exec).
	runAndWait(evalWithADR("2026-12-17-approved-a"), "run2-replay")
	if execs.Load() != 1 {
		t.Fatalf("after run2 expected replay (1 exec), got %d", execs.Load())
	}

	// Run 3: changed node.adrs -> MUST re-execute (2 execs).
	runAndWait(evalWithADR("2026-12-17-approved-b"), "run3-changed-adr-selection")
	if execs.Load() != 2 {
		t.Fatalf("after run3 expected re-execution on adrs change (2 execs), got %d", execs.Load())
	}

	// Run 4: updated ADR content in baseTree -> MUST re-execute (3 execs).
	writeTestRepoFile(t, repo, "docs/adr/2026-12-17-approved-b.md", makeTestADR("Approved B", "approved", "2026-12-17", "Body B v2 updated."))
	commitTestRepoAll(t, repo, "update approved-b")
	runAndWait(evalWithADR("2026-12-17-approved-b"), "run4-updated-adr-in-base")
	if execs.Load() != 3 {
		t.Fatalf("after run4 expected re-execution on baseTree ADR edit (3 execs), got %d", execs.Load())
	}
}

func TestOrchestratorADRPausedGateAndNodeIntervention(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	repo, adrContents := initADRRepoForEngine(t)

	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := runner.DefaultRegistry()
	reg.Register(&customMockAdapter{name: "mock"})

	var (
		mu              sync.Mutex
		downstreamSawOK bool
	)
	realRunner := runner.NewLocalSubprocessRunner()
	r := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		if len(req.Command) > 0 && req.Command[0] == "mock-exec" {
			goal := req.Command[2]
			switch goal {
			case "fail-once-for-hand":
				// Fail oracle intentionally (do not create a/ok.txt) so s1 pauses for human intervention.
				return &runner.ProcessResult{ExitCode: 0, Output: []byte("needs human")}, nil
			case "after-gate-check":
				// After human edited ADR at gate (promoting proposed-draft -> implemented), verify it's now visible!
				raw, rErr := os.ReadFile(filepath.Join(req.Dir, "docs", "adr", "2026-12-17-proposed-draft.md"))
				if rErr == nil && strings.Contains(string(raw), "status: implemented") {
					mu.Lock()
					downstreamSawOK = true
					mu.Unlock()
				}
				_ = os.WriteFile(filepath.Join(req.Dir, "b", "file.txt"), []byte("after-gate-done\n"), 0o644)
				return &runner.ProcessResult{ExitCode: 0, Output: []byte("ok")}, nil
			}
		}
		return realRunner.Run(ctx, req)
	}}

	orch := NewOrchestrator(cfg, st, r, reg)
	if err := orch.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()

	// Graph: s1 (pauses on oracle) -> g1 (human gate) -> s2 (downstream after gate).
	g, err := plan.Eval("intervene_adr.star", []byte(`
def plan(root):
    s1 = node(
        id="s1",
        base=root,
        goal="fail-once-for-hand",
        inputs=[],
        allow_write=["a/**", "docs/adr/**"],
        adrs=["2026-12-17-approved-selected"],
        executor="mock",
        oracle=cmd("test -f a/ok.txt && test -f docs/adr/2026-12-17-proposed-draft.md && test -f docs/adr/2026-12-17-approved-unselected.md"),
        retries=0,
    )
    g1 = gate(id="g1", base=s1, prompt="review and update ADRs")
    return node(
        id="s2",
        base=g1,
        goal="after-gate-check",
        inputs=[],
        allow_write=["b/**"],
        executor="mock",
        oracle=cmd("grep -q after-gate-done b/file.txt"),
        retries=0,
    )
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}

	runID, err := orch.StartRun(ctx, repo, g, StartOptions{})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, runID)
		return err == nil && rs.Nodes["s1"].Status == StatusPausedFailed
	}, "s1 pauses for intervention")

	// --- Part A: Paused KindNode intervention ---
	nodeWT, err := orch.PreparePausedNodeWorktree(ctx, runID, "s1")
	if err != nil {
		t.Fatalf("PreparePausedNodeWorktree(s1): %v", err)
	}
	// Hidden ADRs MUST NOT exist in paused node worktree; visible ADRs MUST exist.
	if _, err := os.Stat(filepath.Join(nodeWT, "docs/adr/2026-12-17-impl-nats.md")); err != nil {
		t.Fatalf("expected implemented ADR in paused node worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(nodeWT, "docs/adr/2026-12-17-approved-selected.md")); err != nil {
		t.Fatalf("expected selected approved ADR in paused node worktree: %v", err)
	}
	for _, hid := range []string{"docs/adr/2026-12-17-proposed-draft.md", "docs/adr/2026-12-17-approved-unselected.md"} {
		if _, err := os.Lstat(filepath.Join(nodeWT, filepath.FromSlash(hid))); !os.IsNotExist(err) {
			t.Fatalf("hidden ADR %s leaked into paused node worktree", hid)
		}
	}

	// 1. Collision with hidden ADR path must be rejected and preserve nodeWT.
	collPath := filepath.Join(nodeWT, "docs/adr/2026-12-17-proposed-draft.md")
	if err := os.WriteFile(collPath, []byte(makeTestADR("Collide", "proposed", "2026-12-17", "Collision.")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := orch.CompletePausedNodeByHand(ctx, runID, "s1", nodeWT); err == nil || !strings.Contains(err.Error(), "hidden ADR path") {
		t.Fatalf("expected hidden ADR collision error in CompletePausedNodeByHand, got: %v", err)
	}
	if _, err := os.Stat(nodeWT); err != nil {
		t.Fatalf("expected nodeWT preserved on collision failure: %v", err)
	}
	_ = os.Remove(collPath)

	// 2. Editing existing implemented ADR must be rejected by VerifyADRBoundaries and preserve nodeWT.
	implPath := filepath.Join(nodeWT, "docs/adr/2026-12-17-impl-nats.md")
	if err := os.WriteFile(implPath, []byte(makeTestADR("Tampered", "implemented", "2026-12-17", "Tampered.")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := orch.CompletePausedNodeByHand(ctx, runID, "s1", nodeWT); err == nil || !strings.Contains(err.Error(), "cannot modify existing implemented ADR") {
		t.Fatalf("expected ADR trust boundary error in CompletePausedNodeByHand, got: %v", err)
	}
	if _, err := os.Stat(nodeWT); err != nil {
		t.Fatalf("expected nodeWT preserved on ADR boundary failure: %v", err)
	}
	// Restore implemented ADR to original content.
	if err := os.WriteFile(implPath, []byte(adrContents["docs/adr/2026-12-17-impl-nats.md"]), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Valid human fix (create a/ok.txt + a valid new proposed ADR) succeeds, preserves hidden ADRs, and advances to gate g1.
	if err := os.WriteFile(filepath.Join(nodeWT, "a", "ok.txt"), []byte("human-fixed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	newPropPath := "docs/adr/2026-12-18-hand-prop.md"
	if err := os.WriteFile(filepath.Join(nodeWT, filepath.FromSlash(newPropPath)), []byte(makeTestADR("Hand Proposed", "proposed", "2026-12-18", "Drafted by hand.")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := orch.CompletePausedNodeByHand(ctx, runID, "s1", nodeWT); err != nil {
		t.Fatalf("CompletePausedNodeByHand(s1) valid fix failed: %v", err)
	}
	if _, err := os.Stat(nodeWT); !os.IsNotExist(err) {
		t.Fatalf("expected nodeWT removed after accepted CompletePausedNodeByHand(s1)")
	}

	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, runID)
		return err == nil && rs.Nodes["g1"].Status == StatusAwaitingHuman
	}, "g1 awaiting human")

	// --- Part B: Paused KindGate intervention ---
	gateWT, err := orch.PreparePausedNodeWorktree(ctx, runID, "g1")
	if err != nil {
		t.Fatalf("PreparePausedNodeWorktree(g1): %v", err)
	}
	// Gate worktree MUST be full unfiltered baseTree: ALL ADRs (including proposed & unselected approved) MUST exist!
	for _, p := range []string{
		"docs/adr/2026-12-17-impl-nats.md",
		"docs/adr/2026-12-17-approved-selected.md",
		"docs/adr/2026-12-17-approved-unselected.md",
		"docs/adr/2026-12-17-proposed-draft.md",
		newPropPath,
	} {
		if _, err := os.Stat(filepath.Join(gateWT, filepath.FromSlash(p))); err != nil {
			t.Fatalf("expected full unfiltered ADR %s in gate worktree: %v", p, err)
		}
	}

	// 1. Writing a malformed ADR at a gate must be rejected by LoadFromEntries and preserve gateWT.
	badGateFile := filepath.Join(gateWT, "docs/adr/bad-gate-file.md")
	if err := os.WriteFile(badGateFile, []byte("invalid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := orch.CompletePausedNodeByHand(ctx, runID, "g1", gateWT); err == nil || !strings.Contains(err.Error(), "bad-gate-file.md") {
		t.Fatalf("expected gate validation error on malformed ADR, got: %v", err)
	}
	if _, err := os.Stat(gateWT); err != nil {
		t.Fatalf("expected gateWT preserved after malformed ADR rejection: %v", err)
	}
	_ = os.Remove(badGateFile)

	// 2. Human freely updates docs/adr/ at gate (promoting proposed-draft -> implemented) -> accepted!
	promoted := makeTestADR("Proposed Draft ADR", "implemented", "2026-12-17", "Promoted by human at gate.")
	if err := os.WriteFile(filepath.Join(gateWT, "docs/adr/2026-12-17-proposed-draft.md"), []byte(promoted), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := orch.CompletePausedNodeByHand(ctx, runID, "g1", gateWT); err != nil {
		t.Fatalf("CompletePausedNodeByHand(g1) with valid human ADR edits failed: %v", err)
	}
	if _, err := os.Stat(gateWT); !os.IsNotExist(err) {
		t.Fatalf("expected gateWT removed after accepted gate completion")
	}

	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, runID)
		return err == nil && rs.Status == RunCompleted
	}, "run completes after gate intervention")

	mu.Lock()
	saw := downstreamSawOK
	mu.Unlock()
	if !saw {
		t.Fatalf("expected downstream node s2 after gate to see human-promoted implemented ADR")
	}
}

func TestOrchestratorJoinFailurePausesRunWithError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	repo := initRepoForEngine(t)
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	cfg.Harnesses["agy"].RiskAcked = true

	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Construct a graph where two parallel branches write to the same file and then join,
	// triggering a deterministic runtime JoinTrees conflict error.
	graph := &plan.GraphIR{
		Digest:   "join-conflict-digest",
		RootID:   "root",
		TargetID: "j1",
		Order:    []string{"n1", "n2", "j1"},
		Nodes: map[string]plan.NodeIR{
			"n1": {
				ID:         "n1",
				Kind:       plan.KindNode,
				BaseID:     "root",
				Goal:       "edit a/file.txt (branch 1)",
				Inputs:     []string{"a/file.txt"},
				AllowWrite: []string{"a/file.txt"},
				Executor:   "agy",
				Oracle:     &plan.OracleSpec{Kind: plan.OracleCmd, Command: "true"},
				Retries:    0,
			},
			"n2": {
				ID:         "n2",
				Kind:       plan.KindNode,
				BaseID:     "root",
				Goal:       "edit a/file.txt (branch 2)",
				Inputs:     []string{"a/file.txt"},
				AllowWrite: []string{"a/file.txt"},
				Executor:   "agy",
				Oracle:     &plan.OracleSpec{Kind: plan.OracleCmd, Command: "true"},
				Retries:    0,
			},
			"j1": {
				ID:        "j1",
				Kind:      plan.KindJoin,
				ParentIDs: []string{"n1", "n2"},
				LCAID:     "root",
			},
		},
	}

	var calls atomic.Int32
	fake := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		if len(req.Command) > 0 && req.Command[0] == "sh" {
			return &runner.ProcessResult{ExitCode: 0}, nil
		}
		n := calls.Add(1)
		if err := os.WriteFile(filepath.Join(req.Dir, "a", "file.txt"), []byte("edit-"+string(rune('0'+n))+"\n"), 0o644); err != nil {
			return nil, err
		}
		return &runner.ProcessResult{ExitCode: 0}, nil
	}}

	orch := NewOrchestrator(cfg, st, fake, runner.DefaultRegistry())
	if err := orch.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()

	runID, err := orch.StartRun(ctx, repo, graph, StartOptions{})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	waitUntil(t, 5*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, runID)
		return err == nil && rs.Status == RunPaused && rs.Nodes["j1"].Status == StatusPausedFailed
	}, "join failure transitions j1 to paused_failed and run to paused")

	rs, err := orch.GetRunState(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rs.Nodes["j1"].LastError, "join conflict") {
		t.Fatalf("expected j1.LastError to contain 'join conflict', got %q", rs.Nodes["j1"].LastError)
	}
}
