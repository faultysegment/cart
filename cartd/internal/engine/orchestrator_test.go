package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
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
    return node(id="n1", base=root, goal="x", inputs=[], allow_write=["a/**"], executor="agy", oracle=cmd("true"), retries=0, mode="unisolated")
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
    n1 = node(id="n1", base=root, goal="a/file.txt", inputs=[], allow_write=["a/**"], executor="h1", oracle=cmd("true"), retries=0, mode="unisolated")
    n2 = node(id="n2", base=root, goal="b/file.txt", inputs=[], allow_write=["b/**"], executor="h1", oracle=cmd("true"), retries=0, mode="unisolated")
    n3 = node(id="n3", base=root, goal="c/file.txt", inputs=[], allow_write=["c/**"], executor="h2", oracle=cmd("true"), retries=0, mode="unisolated")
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
    s1 = node(id="s1", base=root, goal="step1", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
    return node(id="s2", base=s1, goal="step2-v1", inputs=[], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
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
    s1 = node(id="s1", base=root, goal="step1", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
    return node(id="s2", base=s1, goal="step2-v2", inputs=[], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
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
    s1 = node(id="s1", base=root, goal="do-s1", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("test -f a/ok.txt"), retries=0, mode="unisolated")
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
    return node(id="s1", base=root, goal="do-s1", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=1, mode="unisolated")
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
    return node(id="s1", base=root, goal="make ok", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("test -f a/ok.txt"), retries=0, mode="unisolated")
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
    ca = node(id="ca", base=root, goal="`+aGoal+`", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
    cb = node(id="cb", base=root, goal="candB", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
    return merge(id="m1", base=root, candidates=[ca, cb], goal="pick best", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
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
    return node(id="s1", base=root, goal="x", inputs=["`+tc.input+`"], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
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
    return node(id="s1", base=root, goal="x", inputs=["docs/cart/staged-spec.md", "docs/cart/untracked-spec.md"], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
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
    s1 = node(id="s1", base=root, goal="s1-skip-creating-output", inputs=[], allow_write=["gen/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
    return node(id="s2", base=s1, goal="s2-needs-output", inputs=["gen/output.txt"], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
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
    return node(id="n1", base=g, goal="after-gate-needs-file", inputs=["human/spec.md"], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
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
    s1 = node(id="s1", base=root, goal="make-subdir", inputs=[], allow_write=["gen/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
    return node(id="s2", base=s1, goal="dir-consumer", inputs=["gen/sub"], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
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
    ca = node(id="ca", base=root, goal="ca", inputs=[], allow_write=["cand/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
    cb = node(id="cb", base=root, goal="cb", inputs=[], allow_write=["cand/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
    return merge(id="m1", base=root, candidates=[ca, cb], goal="m1", inputs=["cand/only.txt"], allow_write=["merged/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orch.StartRun(ctx, repo, gMergeBad, StartOptions{}); err == nil {
		t.Fatal("expected StartRun to reject merge node requiring input only written by candidate (not BaseID)")
	}

	gMergeOK, err := plan.Eval("merge_ok.star", []byte(`
def plan(root):
    ca = node(id="ca", base=root, goal="s1-skip-creating-output", inputs=[], allow_write=["cand/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
    cb = node(id="cb", base=root, goal="s1-skip-creating-output", inputs=[], allow_write=["cand/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
    m1 = merge(id="m1", base=root, candidates=[ca, cb], goal="s1-skip-creating-output", inputs=[], allow_write=["merged/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
    return node(id="after-m1", base=m1, goal="s2-needs-output", inputs=["merged/out.txt"], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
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
    return node(id="s1", base=root, goal="read a", inputs=["a/file.txt"], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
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
        mode="unisolated",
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
    return node(id="s1", base=root, goal="`+tc.hiddenPath+`", inputs=[], allow_write=["docs/adr/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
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
        mode="unisolated",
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
    return node(id="s1", base=root, goal="x", inputs=[], allow_write=["a/**"], adrs=["2026-12-17-proposed-draft"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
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
    return node(id="s1", base=root, goal="x", inputs=[], allow_write=["a/**"], adrs=["2026-12-17-does-not-exist"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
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
    ca = node(id="ca", base=root, goal="ca", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
    cb = node(id="cb", base=root, goal="cb", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
    return merge(id="m1", base=root, candidates=[ca, cb], goal="m", inputs=[], allow_write=["a/**"], adrs=["2026-12-17-proposed-draft"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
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
    return node(id="s1", base=root, goal="x", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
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
    n1 = node(id="n1", base=root, goal="propose-adr", inputs=[], allow_write=["docs/adr/**"], executor="mock", oracle=cmd("test -f docs/adr/2026-12-18-midrun-prop.md"), retries=0, mode="unisolated")
    return node(id="n2", base=n1, goal="downstream-work", inputs=[], allow_write=["b/**"], executor="mock", oracle=cmd("test -f docs/adr/2026-12-18-midrun-prop.md && grep -q downstream-ok b/file.txt"), retries=0, mode="unisolated")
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
    return node(id="s1", base=root, goal="do-work", inputs=[], allow_write=["a/**"], adrs=["`+adrID+`"], executor="mock", oracle=cmd("true"), retries=0, mode="unisolated")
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
        mode="unisolated",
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
        mode="unisolated",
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
				Mode:       plan.ModeUnisolated,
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
				Mode:       plan.ModeUnisolated,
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

type fakeOCIClient struct {
	mu             sync.Mutex
	rt             runner.OCIRuntimeInfo
	images         map[string]*runner.ImageInfo
	imageErrs      map[string]error
	probeResults   map[string]map[string]runner.ReadinessStatus // imageRef -> harness -> status
	detectCalls    int
	inspectCalls   []string
	probeCalls     []string
	probeSpecsSeen map[string][]runner.HarnessProbeSpec
	cleanupFilters []map[string]string
}

func newHealthyFakeOCI(defaultDigest string) *fakeOCIClient {
	return &fakeOCIClient{
		rt: runner.OCIRuntimeInfo{
			Kind:      "podman",
			Binary:    "/usr/bin/podman",
			Version:   "5.1.0",
			Available: true,
			Rootless:  true,
			Detail:    "podman 5.1.0 (rootless)",
		},
		images: map[string]*runner.ImageInfo{
			config.DefaultSandboxImage: {
				Ref:      config.DefaultSandboxImage,
				Digest:   defaultDigest,
				Platform: "linux/amd64",
				User:     "1000:1000",
			},
		},
		imageErrs:      make(map[string]error),
		probeResults:   make(map[string]map[string]runner.ReadinessStatus),
		probeSpecsSeen: make(map[string][]runner.HarnessProbeSpec),
	}
}

func (f *fakeOCIClient) DetectRuntime(_ context.Context, _ string) runner.OCIRuntimeInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.detectCalls++
	return f.rt
}

func (f *fakeOCIClient) InspectImage(_ context.Context, _ runner.OCIRuntimeInfo, ref string, _ string) (*runner.ImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inspectCalls = append(f.inspectCalls, ref)
	if err, ok := f.imageErrs[ref]; ok {
		return nil, err
	}
	if img, ok := f.images[ref]; ok {
		cp := *img
		return &cp, nil
	}
	return nil, fmt.Errorf("sandbox image %q not found locally (pull_policy=never)", ref)
}

func (f *fakeOCIClient) ProbeHarnessesInImage(_ context.Context, _ runner.OCIRuntimeInfo, img *runner.ImageInfo, specs []runner.HarnessProbeSpec) map[string]runner.ReadinessStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	ref := ""
	if img != nil {
		ref = img.Ref
	}
	f.probeCalls = append(f.probeCalls, ref)
	f.probeSpecsSeen[ref] = append([]runner.HarnessProbeSpec(nil), specs...)

	out := make(map[string]runner.ReadinessStatus, len(specs))
	custom := f.probeResults[ref]
	for _, s := range specs {
		if st, ok := custom[s.Name]; ok {
			out[s.Name] = st
			continue
		}
		out[s.Name] = runner.ReadinessStatus{
			Name:      s.Name,
			Binary:    s.ContainerBinary,
			Installed: true,
			Ready:     true,
			Detail:    "ok",
		}
	}
	return out
}

func (f *fakeOCIClient) BuildRunArgs(_ runner.OCIRuntimeInfo, _ runner.ProcessRequest) ([]string, error) {
	return []string{"run"}, nil
}

func (f *fakeOCIClient) ForceRemove(_ context.Context, _ runner.OCIRuntimeInfo, _ string) error {
	return nil
}

func (f *fakeOCIClient) CleanupStaleContainers(_ context.Context, _ runner.OCIRuntimeInfo, labelFilters map[string]string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make(map[string]string, len(labelFilters))
	for k, v := range labelFilters {
		cp[k] = v
	}
	f.cleanupFilters = append(f.cleanupFilters, cp)
	return []string{"cart-stale-1"}, nil
}

type modeAwareMockAdapter struct {
	name      string
	mu        sync.Mutex
	workDirs  []string
	modesSeen []plan.ExecutionMode
}

func (m *modeAwareMockAdapter) Name() string { return m.name }
func (m *modeAwareMockAdapter) CheckReady(_ context.Context, bin string) runner.ReadinessStatus {
	return runner.ReadinessStatus{Name: m.name, Binary: bin, Installed: true, Ready: true}
}
func (m *modeAwareMockAdapter) LoginCommand(_ string) []string   { return []string{"true"} }
func (m *modeAwareMockAdapter) PlanCommand(_, _ string) []string { return []string{"true"} }
func (m *modeAwareMockAdapter) BuildExecCommand(bin, prompt, workDir string) []string {
	return m.BuildExecCommandForMode(bin, prompt, workDir, plan.ModeUnisolated)
}
func (m *modeAwareMockAdapter) BuildExecCommandForMode(_, prompt, workDir string, mode plan.ExecutionMode) []string {
	m.mu.Lock()
	m.workDirs = append(m.workDirs, workDir)
	m.modesSeen = append(m.modesSeen, mode)
	m.mu.Unlock()
	goal := prompt
	for _, line := range strings.Split(prompt, "\n") {
		if strings.HasPrefix(line, "Goal: ") {
			goal = strings.TrimPrefix(line, "Goal: ")
			break
		}
	}
	return []string{"mock-iso", m.name, goal, prompt}
}

func findMount(mounts []runner.SandboxMount, ctrPath string) (runner.SandboxMount, bool) {
	for _, m := range mounts {
		if m.ContainerPath == ctrPath {
			return m, true
		}
	}
	return runner.SandboxMount{}, false
}

func TestOrchestratorSandboxPreflightAndStartRunFailClosed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	repo := initRepoForEngine(t)

	evalIsolated := func(t *testing.T, src string) *plan.GraphIR {
		t.Helper()
		g, err := plan.Eval("iso.star", []byte(src), plan.DefaultEvalOptions())
		if err != nil {
			t.Fatal(err)
		}
		return g
	}

	gSingle := evalIsolated(t, `
def plan(root):
    return node(id="s1", base=root, goal="x", inputs=["a/file.txt"], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
`)

	assertNoEventsOrSnapshots := func(t *testing.T, cfg *config.Config, st *store.Store) {
		t.Helper()
		metas, err := st.ListRunMeta(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(metas) != 0 {
			t.Fatalf("expected 0 persisted runs on fail-closed StartRun, got %d", len(metas))
		}
		if entries, err := os.ReadDir(filepath.Join(cfg.StateDir, "repos")); err == nil && len(entries) > 0 {
			t.Fatalf("expected 0 bare repos / snapshots captured on fail-closed StartRun, found %d", len(entries))
		}
	}

	t.Run("missing_runtime_nil_backend", func(t *testing.T) {
		cfg := config.Default()
		cfg.StateDir = t.TempDir()
		st, err := store.Open(cfg.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		orch := NewOrchestrator(cfg, st, runner.NewLocalSubprocessRunner(), runner.DefaultRegistry())

		pf, err := orch.PreflightPlan(ctx, repo, gSingle, false)
		if err != nil {
			t.Fatalf("PreflightPlan: %v", err)
		}
		if len(pf.SandboxErrors) != 1 || pf.SandboxErrors[0].Kind != SandboxIssueRuntimeUnavailable {
			t.Fatalf("expected SandboxIssueRuntimeUnavailable, got %+v", pf.SandboxErrors)
		}
		_, err = orch.StartRun(ctx, repo, gSingle, StartOptions{})
		if !errors.Is(err, ErrSandboxUnavailable) {
			t.Fatalf("expected ErrSandboxUnavailable from StartRun, got %v", err)
		}
		var sbErr *SandboxPreflightError
		if !errors.As(err, &sbErr) || len(sbErr.Issues) != 1 || sbErr.Issues[0].Kind != SandboxIssueRuntimeUnavailable {
			t.Fatalf("expected typed SandboxPreflightError, got %v", err)
		}
		assertNoEventsOrSnapshots(t, cfg, st)
	})

	t.Run("missing_runtime_unavailable_client", func(t *testing.T) {
		cfg := config.Default()
		cfg.StateDir = t.TempDir()
		st, err := store.Open(cfg.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		orch := NewOrchestrator(cfg, st, runner.NewLocalSubprocessRunner(), runner.DefaultRegistry())
		fakeOCI := newHealthyFakeOCI("sha256:" + strings.Repeat("1", 64))
		fakeOCI.rt = runner.OCIRuntimeInfo{Available: false, Detail: "podman: not found; docker: daemon stopped"}
		orch.SetContainerBackend(fakeOCI, &funcRunner{fn: func(context.Context, runner.ProcessRequest) (*runner.ProcessResult, error) {
			t.Fatal("container runner must not run")
			return nil, nil
		}})

		pf, err := orch.PreflightPlan(ctx, repo, gSingle, false)
		if err != nil {
			t.Fatalf("PreflightPlan: %v", err)
		}
		if len(pf.SandboxErrors) != 1 || pf.SandboxErrors[0].Kind != SandboxIssueRuntimeUnavailable {
			t.Fatalf("expected SandboxIssueRuntimeUnavailable, got %+v", pf.SandboxErrors)
		}
		if _, err := orch.StartRun(ctx, repo, gSingle, StartOptions{}); !errors.Is(err, ErrSandboxUnavailable) {
			t.Fatalf("expected ErrSandboxUnavailable, got %v", err)
		}
		assertNoEventsOrSnapshots(t, cfg, st)
	})

	t.Run("missing_image", func(t *testing.T) {
		cfg := config.Default()
		cfg.StateDir = t.TempDir()
		st, err := store.Open(cfg.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		orch := NewOrchestrator(cfg, st, runner.NewLocalSubprocessRunner(), runner.DefaultRegistry())
		fakeOCI := newHealthyFakeOCI("sha256:" + strings.Repeat("1", 64))
		delete(fakeOCI.images, config.DefaultSandboxImage)
		orch.SetContainerBackend(fakeOCI, &funcRunner{})

		pf, err := orch.PreflightPlan(ctx, repo, gSingle, false)
		if err != nil {
			t.Fatalf("PreflightPlan: %v", err)
		}
		if len(pf.SandboxErrors) != 1 || pf.SandboxErrors[0].Kind != SandboxIssueImageMissing || pf.SandboxErrors[0].NodeID != "s1" {
			t.Fatalf("expected SandboxIssueImageMissing for s1, got %+v", pf.SandboxErrors)
		}
		if _, err := orch.StartRun(ctx, repo, gSingle, StartOptions{}); !errors.Is(err, ErrSandboxUnavailable) {
			t.Fatalf("expected ErrSandboxUnavailable, got %v", err)
		}
		assertNoEventsOrSnapshots(t, cfg, st)
	})

	t.Run("root_image_user_rejected", func(t *testing.T) {
		for _, badUser := range []string{"", "0", "root", "0:0", "root:root"} {
			cfg := config.Default()
			cfg.StateDir = t.TempDir()
			st, err := store.Open(cfg.StateDir)
			if err != nil {
				t.Fatal(err)
			}
			orch := NewOrchestrator(cfg, st, runner.NewLocalSubprocessRunner(), runner.DefaultRegistry())
			fakeOCI := newHealthyFakeOCI("sha256:" + strings.Repeat("a", 64))
			fakeOCI.images[config.DefaultSandboxImage].User = badUser
			orch.SetContainerBackend(fakeOCI, &funcRunner{})

			pf, err := orch.PreflightPlan(ctx, repo, gSingle, false)
			if err != nil {
				st.Close()
				t.Fatalf("PreflightPlan(user=%q): %v", badUser, err)
			}
			if len(pf.SandboxErrors) != 1 || pf.SandboxErrors[0].Kind != SandboxIssueImageInvalid {
				st.Close()
				t.Fatalf("expected SandboxIssueImageInvalid for root user %q, got %+v", badUser, pf.SandboxErrors)
			}
			if _, err := orch.StartRun(ctx, repo, gSingle, StartOptions{}); !errors.Is(err, ErrSandboxUnavailable) {
				st.Close()
				t.Fatalf("expected ErrSandboxUnavailable for root user %q, got %v", badUser, err)
			}
			assertNoEventsOrSnapshots(t, cfg, st)
			st.Close()
		}
	})

	t.Run("batched_probe_missing_harness_unacked_and_warnings", func(t *testing.T) {
		cfg := config.Default()
		cfg.StateDir = t.TempDir()
		cfg.Harnesses["claude"].RiskAcked = true
		// Leave agy unacked to verify SandboxIssueHarnessUnacked in PreflightPlan.
		st, err := store.Open(cfg.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		orch := NewOrchestrator(cfg, st, runner.NewLocalSubprocessRunner(), runner.DefaultRegistry())
		fakeOCI := newHealthyFakeOCI("sha256:" + strings.Repeat("b", 64))
		fakeOCI.rt = runner.OCIRuntimeInfo{
			Kind:      "docker",
			Binary:    "/usr/bin/docker",
			Version:   "27.0.0",
			Available: true,
			Rootless:  true,
		}
		fakeOCI.probeResults[config.DefaultSandboxImage] = map[string]runner.ReadinessStatus{
			"mock":   {Name: "mock", Binary: "/bin/sh", Installed: true, Ready: true},
			"claude": {Name: "claude", Binary: "claude", Installed: false, Ready: false, Detail: "binary not found in image PATH"},
			"agy":    {Name: "agy", Binary: "/usr/local/bin/agy", Installed: true, Ready: true},
		}
		orch.SetContainerBackend(fakeOCI, &funcRunner{})

		gMulti := evalIsolated(t, `
def plan(root):
    n1 = node(id="n1", base=root, goal="g1", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
    n2 = node(id="n2", base=root, goal="g2", inputs=[], allow_write=["b/**"], executor="claude", oracle=cmd("true"), retries=0)
    n3 = node(id="n3", base=root, goal="g3", inputs=[], allow_write=["c/**"], executor="agy", oracle=cmd("true"), retries=0)
    return join(n1, n2, n3)
`)
		pf, err := orch.PreflightPlan(ctx, repo, gMulti, false)
		if err != nil {
			t.Fatalf("PreflightPlan: %v", err)
		}

		// InspectImage and ProbeHarnessesInImage must each be called ONCE (batched!) for the single shared image.
		if len(fakeOCI.inspectCalls) != 1 {
			t.Fatalf("expected 1 InspectImage call for shared default image, got %d (%v)", len(fakeOCI.inspectCalls), fakeOCI.inspectCalls)
		}
		if len(fakeOCI.probeCalls) != 1 {
			t.Fatalf("expected 1 batched ProbeHarnessesInImage call, got %d", len(fakeOCI.probeCalls))
		}
		if len(fakeOCI.probeSpecsSeen[config.DefaultSandboxImage]) != 3 {
			t.Fatalf("expected 3 harness specs in single batched probe, got %+v", fakeOCI.probeSpecsSeen[config.DefaultSandboxImage])
		}

		// Blocking errors: n2 missing claude in image + n3 agy unacked.
		var sawMissingClaude, sawUnackedAgy bool
		for _, iss := range pf.SandboxErrors {
			if iss.NodeID == "n2" && iss.Kind == SandboxIssueHarnessMissingInImage && iss.Harness == "claude" {
				sawMissingClaude = true
			}
			if iss.NodeID == "n3" && iss.Kind == SandboxIssueHarnessUnacked && iss.Harness == "agy" {
				sawUnackedAgy = true
			}
		}
		if !sawMissingClaude || !sawUnackedAgy {
			t.Fatalf("expected missing claude + unacked agy errors, got %+v", pf.SandboxErrors)
		}

		// Non-blocking warnings: uninitialized profile for claude & agy (NOT mock), plus rootless Docker on Linux.
		var sawClaudeProfile, sawAgyProfile, sawMockProfile, sawRootlessDocker bool
		for _, w := range pf.SandboxWarnings {
			switch w.Kind {
			case SandboxIssueProfileUninitialized:
				switch w.Harness {
				case "claude":
					sawClaudeProfile = true
				case "agy":
					sawAgyProfile = true
				case "mock":
					sawMockProfile = true
				}
			case SandboxIssueRootlessDockerUIDWarning:
				sawRootlessDocker = true
			}
		}
		if !sawClaudeProfile || !sawAgyProfile || sawMockProfile {
			t.Fatalf("unexpected profile warnings (claude=%v agy=%v mock=%v): %+v", sawClaudeProfile, sawAgyProfile, sawMockProfile, pf.SandboxWarnings)
		}
		if runtime.GOOS == "linux" && !sawRootlessDocker {
			t.Fatalf("expected SandboxIssueRootlessDockerUIDWarning on Linux rootless Docker, got %+v", pf.SandboxWarnings)
		}

		// Initializing claude profile clears claude's profile warning.
		claudeProf := filepath.Join(cfg.StateDir, "profiles", "claude")
		if err := os.MkdirAll(claudeProf, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(claudeProf, ".initialized"), []byte("1"), 0o600); err != nil {
			t.Fatal(err)
		}
		pf2, err := orch.PreflightPlan(ctx, repo, gMulti, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range pf2.SandboxWarnings {
			if w.Kind == SandboxIssueProfileUninitialized && w.Harness == "claude" {
				t.Fatalf("expected claude profile warning to clear after profile init, got %+v", pf2.SandboxWarnings)
			}
		}
	})
}

func TestOrchestratorUnisolatedPassesWithoutOCIRuntime(t *testing.T) {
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
	realRunner := runner.NewLocalSubprocessRunner()
	r := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		if req.Sandbox != nil {
			t.Fatalf("unisolated run must never pass SandboxSpec")
		}
		if len(req.Command) > 0 && req.Command[0] == "mock-exec" {
			_ = os.WriteFile(filepath.Join(req.Dir, "a", "file.txt"), []byte("host-ok\n"), 0o644)
			return &runner.ProcessResult{ExitCode: 0, Output: []byte("ok")}, nil
		}
		return realRunner.Run(ctx, req)
	}}
	orch := NewOrchestrator(cfg, st, r, reg)
	fakeOCI := newHealthyFakeOCI("sha256:" + strings.Repeat("9", 64))
	fakeOCI.rt = runner.OCIRuntimeInfo{Available: false, Detail: "no oci runtime"}
	orch.SetContainerBackend(fakeOCI, &funcRunner{fn: func(context.Context, runner.ProcessRequest) (*runner.ProcessResult, error) {
		t.Fatal("container runner must never be invoked for unisolated plan")
		return nil, nil
	}})
	if err := orch.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()

	g, err := plan.Eval("uniso.star", []byte(`
def plan(root):
    return node(id="s1", base=root, goal="host edit", inputs=["a/file.txt"], allow_write=["a/**"], executor="mock", oracle=cmd("grep -q host-ok a/file.txt"), retries=0, mode="unisolated")
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}

	pf, err := orch.PreflightPlan(ctx, repo, g, false)
	if err != nil {
		t.Fatalf("PreflightPlan: %v", err)
	}
	if len(pf.SandboxErrors) != 0 || len(pf.SandboxWarnings) != 0 {
		t.Fatalf("expected zero sandbox issues for unisolated plan, got err=%+v warn=%+v", pf.SandboxErrors, pf.SandboxWarnings)
	}
	if fakeOCI.detectCalls != 0 {
		t.Fatalf("expected 0 OCI DetectRuntime calls for unisolated plan, got %d", fakeOCI.detectCalls)
	}

	runID, err := orch.StartRun(ctx, repo, g, StartOptions{})
	if err != nil {
		t.Fatalf("StartRun unisolated without runtime: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, runID)
		return err == nil && rs.Status == RunCompleted
	}, "unisolated run completes without OCI runtime")
	if fakeOCI.detectCalls != 0 {
		t.Fatalf("expected 0 OCI DetectRuntime calls throughout unisolated run, got %d", fakeOCI.detectCalls)
	}
}

func TestOrchestratorIsolatedNodeMergeMaterializeGitTamperingAndContainerOracle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	repo, _ := initADRRepoForEngine(t)
	absRepo, err := filepath.Abs(repo)
	if err != nil {
		t.Fatal(err)
	}

	repoImg := "repo-default:v1"
	repoDigest := "sha256:" + strings.Repeat("a", 64)
	mergeImg := "custom-merge:v1"
	mergeDigest := "sha256:" + strings.Repeat("b", 64)

	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	cfg.Sandbox.RepoImages = map[string]string{absRepo: repoImg}

	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := runner.DefaultRegistry()
	adapter := &modeAwareMockAdapter{name: "mock"}
	reg.Register(adapter)

	fakeOCI := newHealthyFakeOCI("sha256:" + strings.Repeat("0", 64))
	fakeOCI.images[repoImg] = &runner.ImageInfo{Ref: repoImg, Digest: repoDigest, Platform: "linux/amd64", User: "1000:1000"}
	fakeOCI.images[mergeImg] = &runner.ImageInfo{Ref: mergeImg, Digest: mergeDigest, Platform: "linux/arm64", User: "1000:1000"}

	var (
		mu              sync.Mutex
		execChecksErr   string
		oracleChecksErr string
		execCount       int
		oracleCount     int
		mergePromptSeen string
	)
	recordExecErr := func(msg string) {
		mu.Lock()
		if execChecksErr == "" {
			execChecksErr = msg
		}
		mu.Unlock()
	}
	recordOracleErr := func(msg string) {
		mu.Lock()
		if oracleChecksErr == "" {
			oracleChecksErr = msg
		}
		mu.Unlock()
	}

	hostRunner := &funcRunner{fn: func(context.Context, runner.ProcessRequest) (*runner.ProcessResult, error) {
		return nil, errors.New("host runner must NEVER be invoked for isolated nodes or oracles")
	}}

	containerRunner := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		if req.Sandbox == nil {
			return nil, errors.New("expected non-nil SandboxSpec on container runner")
		}
		role := req.Sandbox.Labels["cart.role"]
		nodeID := req.Sandbox.Labels["cart.node_id"]
		wsMount, hasWS := findMount(req.Sandbox.Mounts, "/workspace")
		if !hasWS {
			return nil, errors.New("missing /workspace mount")
		}

		if role == "exec" {
			mu.Lock()
			execCount++
			mu.Unlock()

			// Verify zero .git in materialized workspace.
			if _, statErr := os.Lstat(filepath.Join(wsMount.HostPath, ".git")); !os.IsNotExist(statErr) {
				recordExecErr("materialized isolated workspace unexpectedly contains .git")
			}
			// Verify hidden ADRs are stripped from materialized workspace.
			if _, statErr := os.Lstat(filepath.Join(wsMount.HostPath, "docs/adr/2026-12-17-proposed-draft.md")); !os.IsNotExist(statErr) {
				recordExecErr("hidden proposed ADR leaked into isolated workspace")
			}
			// Verify harness profile mount exists at /home/cart with 0700 perms.
			profMount, hasProf := findMount(req.Sandbox.Mounts, "/home/cart")
			if !hasProf || profMount.ReadOnly {
				recordExecErr("missing rw /home/cart profile mount on Executor container")
			} else if info, statErr := os.Stat(profMount.HostPath); statErr != nil || info.Mode().Perm() != 0o700 {
				recordExecErr(fmt.Sprintf("unexpected profile dir mode: err=%v info=%v", statErr, info))
			}
			if req.Sandbox.EphemeralHome || req.Sandbox.NetworkMode != "default" {
				recordExecErr(fmt.Sprintf("unexpected executor sandbox settings: ephemeral=%v net=%q", req.Sandbox.EphemeralHome, req.Sandbox.NetworkMode))
			}

			// Verify pinned digest per node.
			wantDigest := repoDigest
			if nodeID == "m1" {
				wantDigest = mergeDigest
			}
			if req.Sandbox.Image != wantDigest {
				recordExecErr(fmt.Sprintf("node %s expected pinned digest %s, got %s", nodeID, wantDigest, req.Sandbox.Image))
			}

			// Plant hostile .git tampering (root .git dir + nested a/.git file) to verify NeutralizeGitEntries.
			_ = os.MkdirAll(filepath.Join(wsMount.HostPath, ".git"), 0o755)
			_ = os.WriteFile(filepath.Join(wsMount.HostPath, ".git", "HEAD"), []byte("ref: refs/heads/evil\n"), 0o644)
			_ = os.WriteFile(filepath.Join(wsMount.HostPath, "a", ".git"), []byte("gitdir: /etc/passwd\n"), 0o644)

			switch nodeID {
			case "ca":
				_ = os.WriteFile(filepath.Join(wsMount.HostPath, "a", "out.txt"), []byte("cand-a\n"), 0o644)
			case "cb":
				_ = os.WriteFile(filepath.Join(wsMount.HostPath, "b", "out.txt"), []byte("cand-b\n"), 0o644)
			case "m1":
				candMount, hasCand := findMount(req.Sandbox.Mounts, "/candidates")
				if !hasCand || !candMount.ReadOnly {
					recordExecErr("merge container missing read-only /candidates mount")
				} else {
					if _, err := os.Stat(filepath.Join(candMount.HostPath, "ca.diff")); err != nil {
						recordExecErr("missing ca.diff in /candidates mount")
					}
					if _, err := os.Stat(filepath.Join(candMount.HostPath, "cb.diff")); err != nil {
						recordExecErr("missing cb.diff in /candidates mount")
					}
				}
				mu.Lock()
				mergePromptSeen = req.Command[3]
				mu.Unlock()
				_ = os.WriteFile(filepath.Join(wsMount.HostPath, "a", "merged.txt"), []byte("merged-ok\n"), 0o644)
			}
			return &runner.ProcessResult{ExitCode: 0, Output: []byte("exec ok")}, nil
		}

		if role == "oracle" {
			mu.Lock()
			oracleCount++
			mu.Unlock()

			// Oracle MUST use ephemeral home, NEVER mount /home/cart, and have zero .git in workspace.
			if !req.Sandbox.EphemeralHome {
				recordOracleErr("oracle container must set EphemeralHome=true")
			}
			if _, hasProf := findMount(req.Sandbox.Mounts, "/home/cart"); hasProf {
				recordOracleErr("oracle container MUST NOT mount /home/cart profile")
			}
			if _, statErr := os.Lstat(filepath.Join(wsMount.HostPath, ".git")); !os.IsNotExist(statErr) {
				recordOracleErr("oracle workspace must not contain .git")
			}
			if _, statErr := os.Lstat(filepath.Join(wsMount.HostPath, "a", ".git")); !os.IsNotExist(statErr) {
				recordOracleErr("neutralized a/.git leaked into oracle workspace")
			}
			// Verify network mode: none by default, default only when cmd(..., network=True).
			wantNet := "none"
			if nodeID == "cb" {
				wantNet = "default"
			}
			if req.Sandbox.NetworkMode != wantNet {
				recordOracleErr(fmt.Sprintf("oracle %s expected network=%q, got %q", nodeID, wantNet, req.Sandbox.NetworkMode))
			}
			wantDigest := repoDigest
			if nodeID == "m1" {
				wantDigest = mergeDigest
			}
			if req.Sandbox.Image != wantDigest {
				recordOracleErr(fmt.Sprintf("oracle %s expected pinned digest %s, got %s", nodeID, wantDigest, req.Sandbox.Image))
			}

			// Execute the real sh -c oracle command against the materialized workspace.
			c := exec.CommandContext(ctx, req.Command[0], req.Command[1:]...)
			c.Dir = wsMount.HostPath
			out, runErr := c.CombinedOutput()
			exitCode := 0
			if runErr != nil {
				var ee *exec.ExitError
				if errors.As(runErr, &ee) {
					exitCode = ee.ExitCode()
				} else {
					return nil, runErr
				}
			}
			return &runner.ProcessResult{ExitCode: exitCode, Output: out}, nil
		}
		return nil, fmt.Errorf("unexpected container role %q", role)
	}}

	orch := NewOrchestrator(cfg, st, hostRunner, reg)
	orch.SetContainerBackend(fakeOCI, containerRunner)
	if err := orch.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()

	g, err := plan.Eval("iso_merge.star", []byte(`
def plan(root):
    ca = node(
        id="ca",
        base=root,
        goal="write ca",
        inputs=["a/file.txt"],
        allow_write=["a/**"],
        adrs=["2026-12-17-approved-selected"],
        executor="mock",
        oracle=cmd("test -f a/out.txt && test -f docs/adr/2026-12-17-proposed-draft.md"),
        retries=0,
    )
    cb = node(
        id="cb",
        base=root,
        goal="write cb",
        inputs=["b/file.txt"],
        allow_write=["b/**"],
        executor="mock",
        oracle=cmd("test -f b/out.txt", network=True),
        retries=0,
    )
    return merge(
        id="m1",
        base=root,
        candidates=[ca, cb],
        goal="merge candidates",
        inputs=[],
        allow_write=["a/**"],
        executor="mock",
        oracle=cmd("test -f a/merged.txt && grep -q merged-ok a/merged.txt"),
        retries=0,
        image="custom-merge:v1",
    )
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}

	runID, err := orch.StartRun(ctx, repo, g, StartOptions{})
	if err != nil {
		t.Fatalf("StartRun isolated: %v", err)
	}

	waitUntil(t, 15*time.Second, func() bool {
		rs, err := orch.GetRunState(ctx, runID)
		return err == nil && (rs.Status == RunCompleted || rs.Status == RunPaused)
	}, "isolated node+merge run completion")

	mu.Lock()
	gotExecErr := execChecksErr
	gotOracleErr := oracleChecksErr
	gotMergePrompt := mergePromptSeen
	gotExecCount := execCount
	gotOracleCount := oracleCount
	mu.Unlock()
	if gotExecErr != "" {
		t.Fatalf("executor container assertion failed: %s", gotExecErr)
	}
	if gotOracleErr != "" {
		t.Fatalf("oracle container assertion failed: %s", gotOracleErr)
	}

	rs, err := orch.GetRunState(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if rs.Status != RunCompleted {
		t.Fatalf("expected RunCompleted, got %s (ca=%+v cb=%+v m1=%+v)", rs.Status, rs.Nodes["ca"], rs.Nodes["cb"], rs.Nodes["m1"])
	}
	if gotExecCount != 3 || gotOracleCount != 3 {
		t.Fatalf("expected 3 executor + 3 oracle container runs, got exec=%d oracle=%d", gotExecCount, gotOracleCount)
	}

	// Verify container path hygiene on merge prompt and BuildExecCommandForMode.
	if !strings.Contains(gotMergePrompt, "Read-only candidate diffs directory: /candidates\n") {
		t.Fatalf("merge prompt must reference container path /candidates, got:\n%s", gotMergePrompt)
	}
	if strings.Contains(gotMergePrompt, cfg.StateDir) {
		t.Fatalf("host StateDir leaked into isolated merge prompt:\n%s", gotMergePrompt)
	}
	adapter.mu.Lock()
	for i, wd := range adapter.workDirs {
		if wd != "/workspace" || adapter.modesSeen[i] != plan.ModeIsolated {
			t.Fatalf("BuildExecCommandForMode[%d] expected (/workspace, isolated), got (%q, %q)", i, wd, adapter.modesSeen[i])
		}
	}
	adapter.mu.Unlock()

	// Verify EventPlanFrozen pins runtime, default image, resolved images, and platforms;
	// and EventAttemptStarted records Mode and pinned ImageDigest.
	evs := readRunEventsForTest(t, ctx, st, runID)
	var sawFrozen bool
	startedDigests := make(map[string]string)
	for _, ev := range evs {
		if ev.Type == EventPlanFrozen {
			sawFrozen = true
			if ev.SandboxRuntime != "podman" || ev.DefaultImage != repoImg {
				t.Fatalf("unexpected PlanFrozen sandbox metadata: runtime=%q defaultImg=%q", ev.SandboxRuntime, ev.DefaultImage)
			}
			if ev.ResolvedImages[repoImg] != repoDigest || ev.ResolvedImages[mergeImg] != mergeDigest {
				t.Fatalf("unexpected PlanFrozen ResolvedImages: %+v", ev.ResolvedImages)
			}
			if ev.ResolvedPlatforms[repoDigest] != "linux/amd64" || ev.ResolvedPlatforms[mergeDigest] != "linux/arm64" {
				t.Fatalf("unexpected PlanFrozen ResolvedPlatforms: %+v", ev.ResolvedPlatforms)
			}
		}
		if ev.Type == EventAttemptStarted {
			if ev.Mode != plan.ModeIsolated {
				t.Fatalf("EventAttemptStarted for %s expected ModeIsolated, got %q", ev.NodeID, ev.Mode)
			}
			startedDigests[ev.NodeID] = ev.ImageDigest
		}
	}
	if !sawFrozen {
		t.Fatal("missing EventPlanFrozen")
	}
	if startedDigests["ca"] != repoDigest || startedDigests["cb"] != repoDigest || startedDigests["m1"] != mergeDigest {
		t.Fatalf("unexpected EventAttemptStarted ImageDigests: %+v", startedDigests)
	}
}

func TestOrchestratorIsolatedOOMExit137SurfacesInFailureSummary(t *testing.T) {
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
	reg.Register(&modeAwareMockAdapter{name: "mock"})
	fakeOCI := newHealthyFakeOCI("sha256:" + strings.Repeat("c", 64))

	var oracleCalled atomic.Bool
	containerRunner := &funcRunner{fn: func(_ context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		if req.Sandbox.Labels["cart.role"] == "oracle" {
			oracleCalled.Store(true)
			return &runner.ProcessResult{ExitCode: 0}, nil
		}
		return &runner.ProcessResult{ExitCode: runner.ContainerOOMExitCode, Output: []byte("Killed")}, nil
	}}

	orch := NewOrchestrator(cfg, st, runner.NewLocalSubprocessRunner(), reg)
	orch.SetContainerBackend(fakeOCI, containerRunner)
	if err := orch.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()

	g, err := plan.Eval("oom.star", []byte(`
def plan(root):
    return node(id="s1", base=root, goal="heavy task", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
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
	}, "s1 pauses on exit-137 OOM")

	if oracleCalled.Load() {
		t.Fatal("Oracle must not run after exit-137 OOM kill")
	}
	rs, err := orch.GetRunState(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rs.Nodes["s1"].LastError, runner.ContainerOOMMessage) {
		t.Fatalf("expected OOM diagnostic %q in LastError, got %q", runner.ContainerOOMMessage, rs.Nodes["s1"].LastError)
	}
}

func TestOrchestratorIsolatedCompletePausedNodeByHandRunsContainerizedOracle(t *testing.T) {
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
	reg.Register(&modeAwareMockAdapter{name: "mock"})
	pinnedDigest := "sha256:" + strings.Repeat("d", 64)
	fakeOCI := newHealthyFakeOCI(pinnedDigest)

	var (
		mu              sync.Mutex
		oracleRuns      int
		lastOracleSpec  *runner.SandboxSpec
		sawHiddenADR    bool
		sawGitInOracle  bool
	)

	hostRunner := &funcRunner{fn: func(context.Context, runner.ProcessRequest) (*runner.ProcessResult, error) {
		return nil, errors.New("host runner must not be used for isolated node or hand-completion oracle")
	}}
	containerRunner := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		wsMount, _ := findMount(req.Sandbox.Mounts, "/workspace")
		if req.Sandbox.Labels["cart.role"] == "exec" {
			// Do not create a/ok.txt so attempt 1 fails oracle and pauses.
			return &runner.ProcessResult{ExitCode: 0, Output: []byte("incomplete")}, nil
		}
		// Oracle container
		specCopy := *req.Sandbox
		_, gitErr := os.Lstat(filepath.Join(wsMount.HostPath, ".git"))
		_, adrErr := os.Stat(filepath.Join(wsMount.HostPath, "docs/adr/2026-12-17-proposed-draft.md"))
		mu.Lock()
		oracleRuns++
		lastOracleSpec = &specCopy
		sawGitInOracle = !os.IsNotExist(gitErr)
		sawHiddenADR = (adrErr == nil)
		mu.Unlock()

		c := exec.CommandContext(ctx, req.Command[0], req.Command[1:]...)
		c.Dir = wsMount.HostPath
		out, runErr := c.CombinedOutput()
		exitCode := 0
		if runErr != nil {
			var ee *exec.ExitError
			if errors.As(runErr, &ee) {
				exitCode = ee.ExitCode()
			} else {
				return nil, runErr
			}
		}
		return &runner.ProcessResult{ExitCode: exitCode, Output: out}, nil
	}}

	orch := NewOrchestrator(cfg, st, hostRunner, reg)
	orch.SetContainerBackend(fakeOCI, containerRunner)
	if err := orch.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()

	g, err := plan.Eval("iso_hand.star", []byte(`
def plan(root):
    return node(id="s1", base=root, goal="fix me", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("test -f a/ok.txt && test -f docs/adr/2026-12-17-proposed-draft.md"), retries=0)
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
	}, "isolated node pauses after oracle fail")

	wtDir, err := orch.PreparePausedNodeWorktree(ctx, runID, "s1")
	if err != nil {
		t.Fatalf("PreparePausedNodeWorktree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "a", "ok.txt"), []byte("hand-fixed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := orch.CompletePausedNodeByHand(ctx, runID, "s1", wtDir); err != nil {
		t.Fatalf("CompletePausedNodeByHand(isolated): %v", err)
	}

	rs, err := orch.GetRunState(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if rs.Status != RunCompleted {
		t.Fatalf("expected RunCompleted after hand fix, got %s", rs.Status)
	}

	mu.Lock()
	defer mu.Unlock()
	if oracleRuns != 2 {
		t.Fatalf("expected 2 containerized oracle runs (attempt 1 + hand completion), got %d", oracleRuns)
	}
	if lastOracleSpec == nil || lastOracleSpec.Image != pinnedDigest || lastOracleSpec.NetworkMode != "none" || !lastOracleSpec.EphemeralHome {
		t.Fatalf("unexpected hand-completion oracle SandboxSpec: %+v", lastOracleSpec)
	}
	if _, hasProf := findMount(lastOracleSpec.Mounts, "/home/cart"); hasProf {
		t.Fatal("hand-completion oracle container must not mount /home/cart profile")
	}
	if sawGitInOracle {
		t.Fatal("hand-completion oracle workspace must not contain .git")
	}
	if !sawHiddenADR {
		t.Fatal("hand-completion oracle workspace must contain restored hidden ADR")
	}
}

func TestOrchestratorReplayKeyInvalidatesOnModeAndImageDigest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Direct unit check on replayKey.
	d1 := "sha256:" + strings.Repeat("1", 64)
	d2 := "sha256:" + strings.Repeat("2", 64)
	rs1 := &RunState{
		DefaultImage:   config.DefaultSandboxImage,
		ResolvedImages: map[string]string{config.DefaultSandboxImage: d1},
	}
	rs2 := &RunState{
		DefaultImage:   config.DefaultSandboxImage,
		ResolvedImages: map[string]string{config.DefaultSandboxImage: d2},
	}
	nIso := plan.NodeIR{ID: "s1", Kind: plan.KindNode, Mode: plan.ModeIsolated, Goal: "g", AllowWrite: []string{"a/**"}, Executor: "mock"}
	nUniso := plan.NodeIR{ID: "s1", Kind: plan.KindNode, Mode: plan.ModeUnisolated, Goal: "g", AllowWrite: []string{"a/**"}, Executor: "mock"}

	if replayKey(rs1, "tree1", nIso) == replayKey(rs1, "tree1", nUniso) {
		t.Fatal("replayKey must differ between isolated and unisolated modes")
	}
	if replayKey(rs1, "tree1", nIso) == replayKey(rs2, "tree1", nIso) {
		t.Fatal("replayKey must differ when resolved ImageDigest changes")
	}

	// End-to-end replay invalidation when sandbox image digest changes.
	repo := initRepoForEngine(t)
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := runner.DefaultRegistry()
	reg.Register(&modeAwareMockAdapter{name: "mock"})
	fakeOCI := newHealthyFakeOCI(d1)

	var execs atomic.Int32
	containerRunner := &funcRunner{fn: func(_ context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		wsMount, _ := findMount(req.Sandbox.Mounts, "/workspace")
		if req.Sandbox.Labels["cart.role"] == "exec" {
			execs.Add(1)
			_ = os.WriteFile(filepath.Join(wsMount.HostPath, "a", "file.txt"), []byte("done\n"), 0o644)
			return &runner.ProcessResult{ExitCode: 0, Output: []byte("ok")}, nil
		}
		return &runner.ProcessResult{ExitCode: 0, Output: []byte("ok")}, nil
	}}

	orch := NewOrchestrator(cfg, st, runner.NewLocalSubprocessRunner(), reg)
	orch.SetContainerBackend(fakeOCI, containerRunner)
	if err := orch.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()

	g, err := plan.Eval("iso_replay.star", []byte(`
def plan(root):
    return node(id="s1", base=root, goal="iso-work", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}

	runAndWait := func(label string) {
		id, err := orch.StartRun(ctx, repo, g, StartOptions{})
		if err != nil {
			t.Fatalf("%s StartRun: %v", label, err)
		}
		waitUntil(t, 10*time.Second, func() bool {
			rs, err := orch.GetRunState(ctx, id)
			return err == nil && rs.Status == RunCompleted
		}, label)
	}

	// Run 1 with d1 -> executes once.
	runAndWait("run1-d1")
	if execs.Load() != 1 {
		t.Fatalf("after run1 expected 1 exec, got %d", execs.Load())
	}
	// Run 2 with same d1 -> replays (still 1 exec).
	runAndWait("run2-d1-replay")
	if execs.Load() != 1 {
		t.Fatalf("after run2 expected replay (1 exec), got %d", execs.Load())
	}
	// Rebuild image -> digest changes to d2 -> Run 3 MUST invalidate replay cache!
	fakeOCI.mu.Lock()
	fakeOCI.images[config.DefaultSandboxImage].Digest = d2
	fakeOCI.mu.Unlock()
	runAndWait("run3-d2-invalidated")
	if execs.Load() != 2 {
		t.Fatalf("after image digest change expected re-execution (2 execs), got %d", execs.Load())
	}
}

func TestOrchestratorRecoverRunsCleansStaleContainersAndUsesPinnedDigest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	stateDir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = stateDir
	repo := initRepoForEngine(t)

	g, err := plan.Eval("rec_iso.star", []byte(`
def plan(root):
    return node(id="s1", base=root, goal="recover-iso", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("test -f a/recovered.txt"), retries=0)
`), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatal(err)
	}

	pinnedDigest := "sha256:" + strings.Repeat("e", 64)
	newerTagDigest := "sha256:" + strings.Repeat("f", 64)

	// Seed an interrupted isolated run directly in JetStream with pinnedDigest.
	st1, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	orch1 := NewOrchestrator(cfg, st1, runner.NewLocalSubprocessRunner(), runner.DefaultRegistry())
	snapStore, err := orch1.snapshotStoreFor(repo)
	if err != nil {
		t.Fatal(err)
	}
	rootCommit, rootTree, err := snapStore.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	runID := newRunID()
	now := time.Now().UTC()
	ev1 := Event{
		Type:              EventPlanFrozen,
		RunID:             runID,
		RepoDir:           snapStore.UserRepoDir(),
		Graph:             g,
		RootCommitSHA:     rootCommit,
		RootTreeSHA:       rootTree,
		SandboxRuntime:    "podman",
		DefaultImage:      config.DefaultSandboxImage,
		ResolvedImages:    map[string]string{config.DefaultSandboxImage: pinnedDigest},
		ResolvedPlatforms: map[string]string{pinnedDigest: "linux/amd64"},
		Timestamp:         now,
	}
	raw1, _ := json.Marshal(ev1)
	if _, _, err := st1.AppendEvent(ctx, runID, runID+":plan-frozen", raw1); err != nil {
		t.Fatal(err)
	}
	ev2 := Event{
		Type:        EventAttemptStarted,
		RunID:       runID,
		NodeID:      "s1",
		Attempt:     1,
		Executor:    "mock",
		Mode:        plan.ModeIsolated,
		ImageDigest: pinnedDigest,
		Timestamp:   now,
	}
	raw2, _ := json.Marshal(ev2)
	if _, _, err := st1.AppendEvent(ctx, runID, runID+":s1:1:started", raw2); err != nil {
		t.Fatal(err)
	}
	sumRaw, _ := json.Marshal(RunSummary{
		RunID:       runID,
		RepoDir:     snapStore.UserRepoDir(),
		GraphDigest: g.Digest,
		Status:      RunRunning,
		CreatedAt:   now.Format(time.RFC3339),
	})
	if err := st1.PutRunMeta(ctx, runID, sumRaw); err != nil {
		t.Fatal(err)
	}
	st1.Close()

	// Restart daemon with tag now pointing to a DIFFERENT digest (newerTagDigest).
	st2, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	reg := runner.DefaultRegistry()
	reg.Register(&modeAwareMockAdapter{name: "mock"})
	fakeOCI := newHealthyFakeOCI(newerTagDigest)

	var (
		mu             sync.Mutex
		seenExecDigest string
		seenOracDigest string
	)
	containerRunner := &funcRunner{fn: func(ctx context.Context, req runner.ProcessRequest) (*runner.ProcessResult, error) {
		wsMount, _ := findMount(req.Sandbox.Mounts, "/workspace")
		role := req.Sandbox.Labels["cart.role"]
		if role == "exec" {
			mu.Lock()
			seenExecDigest = req.Sandbox.Image
			mu.Unlock()
			_ = os.WriteFile(filepath.Join(wsMount.HostPath, "a", "recovered.txt"), []byte("ok\n"), 0o644)
			return &runner.ProcessResult{ExitCode: 0, Output: []byte("ok")}, nil
		}
		mu.Lock()
		seenOracDigest = req.Sandbox.Image
		mu.Unlock()
		c := exec.CommandContext(ctx, req.Command[0], req.Command[1:]...)
		c.Dir = wsMount.HostPath
		out, runErr := c.CombinedOutput()
		if runErr != nil {
			return &runner.ProcessResult{ExitCode: 1, Output: out}, nil
		}
		return &runner.ProcessResult{ExitCode: 0, Output: out}, nil
	}}

	orch2 := NewOrchestrator(cfg, st2, runner.NewLocalSubprocessRunner(), reg)
	orch2.SetContainerBackend(fakeOCI, containerRunner)
	if err := orch2.RecoverRuns(ctx); err != nil {
		t.Fatalf("RecoverRuns: %v", err)
	}
	if err := orch2.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch2.Stop()

	waitUntil(t, 10*time.Second, func() bool {
		rs, err := orch2.GetRunState(ctx, runID)
		return err == nil && rs.Status == RunCompleted
	}, "recovered isolated run completes")

	// Verify stale container cleanup ran for the interrupted (run_id, node_id, attempt).
	fakeOCI.mu.Lock()
	cleanups := append([]map[string]string(nil), fakeOCI.cleanupFilters...)
	fakeOCI.mu.Unlock()
	if len(cleanups) != 1 || cleanups[0]["cart.run_id"] != runID || cleanups[0]["cart.node_id"] != "s1" || cleanups[0]["cart.attempt"] != "1" {
		t.Fatalf("expected stale container cleanup for (run=%s, node=s1, attempt=1), got %+v", runID, cleanups)
	}

	mu.Lock()
	defer mu.Unlock()
	if seenExecDigest != pinnedDigest {
		t.Fatalf("recovered executor expected pinned digest %s, got %s", pinnedDigest, seenExecDigest)
	}
	if seenOracDigest != pinnedDigest {
		t.Fatalf("recovered oracle expected pinned digest %s, got %s", pinnedDigest, seenOracDigest)
	}
}

func TestOrchestratorPreflightAndStartRunRejectInvalidExecutionMode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	repo := initRepoForEngine(t)

	cases := []struct {
		name  string
		graph *plan.GraphIR
		badID string
	}{
		{
			name: "node_empty_mode",
			graph: &plan.GraphIR{
				Digest:   "d-node-empty",
				RootID:   "root",
				TargetID: "s1",
				Order:    []string{"s1"},
				Nodes: map[string]plan.NodeIR{
					"s1": {
						ID:         "s1",
						Kind:       plan.KindNode,
						BaseID:     "root",
						Goal:       "edit a",
						AllowWrite: []string{"a/**"},
						Executor:   "agy", // deliberately unacked to verify ValidateExecutionModes runs BEFORE harness checks
						Oracle:     &plan.OracleSpec{Kind: plan.OracleCmd, Command: "true"},
						Mode:       "",
					},
				},
			},
			badID: "s1",
		},
		{
			name: "node_bogus_mode",
			graph: &plan.GraphIR{
				Digest:   "d-node-bogus",
				RootID:   "root",
				TargetID: "s1",
				Order:    []string{"s1"},
				Nodes: map[string]plan.NodeIR{
					"s1": {
						ID:         "s1",
						Kind:       plan.KindNode,
						BaseID:     "root",
						Goal:       "edit a",
						AllowWrite: []string{"a/**"},
						Executor:   "mock",
						Oracle:     &plan.OracleSpec{Kind: plan.OracleCmd, Command: "true"},
						Mode:       plan.ExecutionMode("bogus"),
					},
				},
			},
			badID: "s1",
		},
		{
			name: "merge_empty_mode",
			graph: &plan.GraphIR{
				Digest:   "d-merge-empty",
				RootID:   "root",
				TargetID: "m1",
				Order:    []string{"ca", "cb", "m1"},
				Nodes: map[string]plan.NodeIR{
					"ca": {
						ID:         "ca",
						Kind:       plan.KindNode,
						BaseID:     "root",
						Goal:       "ca",
						AllowWrite: []string{"a/**"},
						Executor:   "mock",
						Oracle:     &plan.OracleSpec{Kind: plan.OracleCmd, Command: "true"},
						Mode:       plan.ModeUnisolated,
					},
					"cb": {
						ID:         "cb",
						Kind:       plan.KindNode,
						BaseID:     "root",
						Goal:       "cb",
						AllowWrite: []string{"b/**"},
						Executor:   "mock",
						Oracle:     &plan.OracleSpec{Kind: plan.OracleCmd, Command: "true"},
						Mode:       plan.ModeUnisolated,
					},
					"m1": {
						ID:           "m1",
						Kind:         plan.KindMerge,
						BaseID:       "root",
						CandidateIDs: []string{"ca", "cb"},
						Goal:         "merge",
						AllowWrite:   []string{"a/**"},
						Executor:     "mock",
						Oracle:       &plan.OracleSpec{Kind: plan.OracleCmd, Command: "true"},
						Mode:         "",
					},
				},
			},
			badID: "m1",
		},
		{
			name: "merge_bogus_mode",
			graph: &plan.GraphIR{
				Digest:   "d-merge-bogus",
				RootID:   "root",
				TargetID: "m1",
				Order:    []string{"ca", "cb", "m1"},
				Nodes: map[string]plan.NodeIR{
					"ca": {
						ID:         "ca",
						Kind:       plan.KindNode,
						BaseID:     "root",
						Goal:       "ca",
						AllowWrite: []string{"a/**"},
						Executor:   "mock",
						Oracle:     &plan.OracleSpec{Kind: plan.OracleCmd, Command: "true"},
						Mode:       plan.ModeUnisolated,
					},
					"cb": {
						ID:         "cb",
						Kind:       plan.KindNode,
						BaseID:     "root",
						Goal:       "cb",
						AllowWrite: []string{"b/**"},
						Executor:   "mock",
						Oracle:     &plan.OracleSpec{Kind: plan.OracleCmd, Command: "true"},
						Mode:       plan.ModeUnisolated,
					},
					"m1": {
						ID:           "m1",
						Kind:         plan.KindMerge,
						BaseID:       "root",
						CandidateIDs: []string{"ca", "cb"},
						Goal:         "merge",
						AllowWrite:   []string{"a/**"},
						Executor:     "mock",
						Oracle:       &plan.OracleSpec{Kind: plan.OracleCmd, Command: "true"},
						Mode:         plan.ExecutionMode("invalid"),
					},
				},
			},
			badID: "m1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.StateDir = t.TempDir()
			st, err := store.Open(cfg.StateDir)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			var hostCalls, containerCalls atomic.Int32
			hostRunner := &funcRunner{fn: func(context.Context, runner.ProcessRequest) (*runner.ProcessResult, error) {
				hostCalls.Add(1)
				return nil, errors.New("host runner must not be invoked")
			}}
			containerRunner := &funcRunner{fn: func(context.Context, runner.ProcessRequest) (*runner.ProcessResult, error) {
				containerCalls.Add(1)
				return nil, errors.New("container runner must not be invoked")
			}}
			fakeOCI := newHealthyFakeOCI("sha256:" + strings.Repeat("1", 64))

			orch := NewOrchestrator(cfg, st, hostRunner, runner.DefaultRegistry())
			orch.SetContainerBackend(fakeOCI, containerRunner)

			pf, err := orch.PreflightPlan(ctx, repo, tc.graph, false)
			if err == nil {
				t.Fatalf("expected PreflightPlan to reject invalid execution mode, got result=%+v", pf)
			}
			if !strings.Contains(err.Error(), "execution mode validation failed") || !strings.Contains(err.Error(), tc.badID) {
				t.Fatalf("unexpected PreflightPlan error: %v", err)
			}

			runID, err := orch.StartRun(ctx, repo, tc.graph, StartOptions{})
			if err == nil {
				t.Fatalf("expected StartRun to reject invalid execution mode, got runID=%q", runID)
			}
			if !strings.Contains(err.Error(), "execution mode validation failed") || !strings.Contains(err.Error(), tc.badID) {
				t.Fatalf("unexpected StartRun error: %v", err)
			}

			runs, err := orch.ListRuns(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(runs) != 0 {
				t.Fatalf("expected 0 runs created after rejected StartRun, got %d (%+v)", len(runs), runs)
			}
			if hostCalls.Load() != 0 || containerCalls.Load() != 0 {
				t.Fatalf("expected 0 runner calls, got host=%d container=%d", hostCalls.Load(), containerCalls.Load())
			}
			fakeOCI.mu.Lock()
			detectCalls := fakeOCI.detectCalls
			fakeOCI.mu.Unlock()
			if detectCalls != 0 {
				t.Fatalf("expected 0 OCI DetectRuntime calls before ValidateExecutionModes rejection, got %d", detectCalls)
			}
		})
	}
}

func TestOrchestratorRecoverRunsBlocksUnspecifiedExecutionModeWithoutHostExec(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	stateDir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = stateDir
	repo := initRepoForEngine(t)

	// Construct a pre-Milestone-3 GraphIR where executable node has empty Mode == "".
	graph := &plan.GraphIR{
		Digest:   "legacy-empty-mode",
		RootID:   "root",
		TargetID: "s1",
		Order:    []string{"s1"},
		Nodes: map[string]plan.NodeIR{
			"s1": {
				ID:         "s1",
				Kind:       plan.KindNode,
				BaseID:     "root",
				Goal:       "do-s1",
				AllowWrite: []string{"a/**"},
				Executor:   "mock",
				Oracle:     &plan.OracleSpec{Kind: plan.OracleCmd, Command: "true"},
				Retries:    1,
				Mode:       "",
			},
		},
	}

	// Also seed a second interrupted run in StatusVerifying with a bogus mode on a KindMerge.
	mergeGraph := &plan.GraphIR{
		Digest:   "bogus-merge-mode",
		RootID:   "root",
		TargetID: "m1",
		Order:    []string{"m1"},
		Nodes: map[string]plan.NodeIR{
			"m1": {
				ID:         "m1",
				Kind:       plan.KindMerge,
				BaseID:     "root",
				Goal:       "merge-m1",
				AllowWrite: []string{"a/**"},
				Executor:   "mock",
				Oracle:     &plan.OracleSpec{Kind: plan.OracleCmd, Command: "true"},
				Mode:       plan.ExecutionMode("bogus"),
			},
		},
	}

	st1, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	orch1 := NewOrchestrator(cfg, st1, runner.NewLocalSubprocessRunner(), runner.DefaultRegistry())
	runID1, err := orch1.SeedInterruptedRunForTest(ctx, repo, graph, "s1")
	if err != nil {
		t.Fatal(err)
	}
	runID2, err := orch1.SeedInterruptedRunForTest(ctx, repo, mergeGraph, "m1")
	if err != nil {
		t.Fatal(err)
	}
	// Advance runID2/m1 to StatusVerifying to test recovery across StatusVerifying as well.
	rs2Seed, err := orch1.GetRunState(ctx, runID2)
	if err != nil {
		t.Fatal(err)
	}
	if err := orch1.applyAndDispatch(ctx, runID2, runID2+":m1:1:captured", Event{
		Type:        EventCandidateCaptured,
		RunID:       runID2,
		NodeID:      "m1",
		Attempt:     1,
		SnapshotSHA: rs2Seed.RootTreeSHA,
		Timestamp:   time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	st1.Close()

	// Reopen store with new orchestrator and fail-on-call runners.
	st2, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	var hostCalls, containerCalls atomic.Int32
	hostRunner := &funcRunner{fn: func(context.Context, runner.ProcessRequest) (*runner.ProcessResult, error) {
		hostCalls.Add(1)
		return nil, errors.New("host runner must NEVER be invoked for unspecified mode during recovery")
	}}
	containerRunner := &funcRunner{fn: func(context.Context, runner.ProcessRequest) (*runner.ProcessResult, error) {
		containerCalls.Add(1)
		return nil, errors.New("container runner must NEVER be invoked for unspecified mode during recovery")
	}}
	fakeOCI := newHealthyFakeOCI("sha256:" + strings.Repeat("2", 64))

	orch2 := NewOrchestrator(cfg, st2, hostRunner, runner.DefaultRegistry())
	orch2.SetContainerBackend(fakeOCI, containerRunner)
	if err := orch2.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	defer orch2.Stop()

	if err := orch2.RecoverRuns(ctx); err != nil {
		t.Fatalf("RecoverRuns: %v", err)
	}

	// Give workers a brief moment to verify nothing was queued or executed on host.
	time.Sleep(150 * time.Millisecond)

	for _, tc := range []struct {
		runID  string
		nodeID string
	}{
		{runID1, "s1"},
		{runID2, "m1"},
	} {
		rs, err := orch2.GetRunState(ctx, tc.runID)
		if err != nil {
			t.Fatalf("GetRunState(%s): %v", tc.runID, err)
		}
		if rs.Nodes[tc.nodeID].Status != StatusPausedBlocked {
			t.Fatalf("run %s node %s expected StatusPausedBlocked, got %s", tc.runID, tc.nodeID, rs.Nodes[tc.nodeID].Status)
		}
		if rs.Status != RunPaused {
			t.Fatalf("run %s expected RunPaused, got %s", tc.runID, rs.Status)
		}
		if !strings.Contains(rs.Nodes[tc.nodeID].LastError, "refusing to execute on host") {
			t.Fatalf("run %s node %s unexpected LastError: %q", tc.runID, tc.nodeID, rs.Nodes[tc.nodeID].LastError)
		}

		// Verify a stale redelivered CART_WORK command for the blocked node acks cleanly as a no-op.
		if err := orch2.executeNodeCommand(ctx, Command{
			Kind:     CmdRunExecutor,
			RunID:    tc.runID,
			NodeID:   tc.nodeID,
			Attempt:  1,
			Executor: "mock",
		}); err != nil {
			t.Fatalf("stale redelivered executeNodeCommand for blocked node returned error: %v", err)
		}
	}

	if hostCalls.Load() != 0 || containerCalls.Load() != 0 {
		t.Fatalf("expected 0 runner invocations during RecoverRuns, got host=%d container=%d", hostCalls.Load(), containerCalls.Load())
	}
}

func TestOrchestratorExecuteNodeCommandBlocksInvalidModeBeforeReplayAndStart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	for _, mode := range []plan.ExecutionMode{"", plan.ExecutionMode("bogus")} {
		name := string(mode)
		if name == "" {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			cfg := config.Default()
			cfg.StateDir = t.TempDir()
			st, err := store.Open(cfg.StateDir)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			repo := initRepoForEngine(t)

			var hostCalls, containerCalls atomic.Int32
			hostRunner := &funcRunner{fn: func(context.Context, runner.ProcessRequest) (*runner.ProcessResult, error) {
				hostCalls.Add(1)
				return nil, errors.New("host runner must NEVER be invoked")
			}}
			containerRunner := &funcRunner{fn: func(context.Context, runner.ProcessRequest) (*runner.ProcessResult, error) {
				containerCalls.Add(1)
				return nil, errors.New("container runner must NEVER be invoked")
			}}

			orch := NewOrchestrator(cfg, st, hostRunner, runner.DefaultRegistry())
			orch.SetContainerBackend(newHealthyFakeOCI("sha256:"+strings.Repeat("3", 64)), containerRunner)

			snapStore, err := orch.snapshotStoreFor(repo)
			if err != nil {
				t.Fatal(err)
			}
			rootCommit, rootTree, err := snapStore.CaptureRoot(ctx, false)
			if err != nil {
				t.Fatal(err)
			}

			nodeIR := plan.NodeIR{
				ID:         "s1",
				Kind:       plan.KindNode,
				BaseID:     "root",
				Goal:       "do-s1",
				AllowWrite: []string{"a/**"},
				Executor:   "mock",
				Oracle:     &plan.OracleSpec{Kind: plan.OracleCmd, Command: "true"},
				Mode:       mode,
			}
			graph := &plan.GraphIR{
				Digest:   "exec-invalid-" + name,
				RootID:   "root",
				TargetID: "s1",
				Order:    []string{"s1"},
				Nodes:    map[string]plan.NodeIR{"s1": nodeIR},
			}

			// Seed ONLY EventPlanFrozen (no EventAttemptStarted yet), so s1 is StatusRunning.
			runID := newRunID()
			now := time.Now().UTC()
			ev1 := Event{
				Type:          EventPlanFrozen,
				RunID:         runID,
				RepoDir:       snapStore.UserRepoDir(),
				Graph:         graph,
				RootCommitSHA: rootCommit,
				RootTreeSHA:   rootTree,
				Timestamp:     now,
			}
			raw1, _ := json.Marshal(ev1)
			if _, _, err := st.AppendEvent(ctx, runID, runID+":plan-frozen", raw1); err != nil {
				t.Fatal(err)
			}
			rsSeed, err := orch.GetRunState(ctx, runID)
			if err != nil {
				t.Fatal(err)
			}

			// Pre-populate replay index for this exact node so we prove invalid mode blocks BEFORE lookupReplay.
			orch.recordReplay(ctx, rsSeed, rootTree, nodeIR, rootTree)

			err = orch.executeNodeCommand(ctx, Command{
				Kind:     CmdRunExecutor,
				RunID:    runID,
				NodeID:   "s1",
				Attempt:  1,
				Executor: "mock",
			})
			if err != nil {
				t.Fatalf("expected executeNodeCommand to return nil (clean ack without NAK loop), got %v", err)
			}

			if hostCalls.Load() != 0 || containerCalls.Load() != 0 {
				t.Fatalf("expected 0 runner calls, got host=%d container=%d", hostCalls.Load(), containerCalls.Load())
			}

			rs, err := orch.GetRunState(ctx, runID)
			if err != nil {
				t.Fatal(err)
			}
			if rs.Nodes["s1"].Status != StatusPausedBlocked {
				t.Fatalf("expected s1 StatusPausedBlocked, got %s", rs.Nodes["s1"].Status)
			}
			if rs.Status != RunPaused {
				t.Fatalf("expected RunPaused, got %s", rs.Status)
			}
			if !strings.Contains(rs.Nodes["s1"].LastError, "refusing to execute on host") {
				t.Fatalf("unexpected LastError: %q", rs.Nodes["s1"].LastError)
			}

			evs := readRunEventsForTest(t, ctx, st, runID)
			var sawBlocked, sawStarted, sawAccepted bool
			for _, ev := range evs {
				switch ev.Type {
				case EventAttemptBlocked:
					sawBlocked = true
					if ev.NodeID != "s1" || ev.Attempt != 1 {
						t.Fatalf("unexpected EventAttemptBlocked payload: %+v", ev)
					}
				case EventAttemptStarted:
					sawStarted = true
				case EventNodeAccepted:
					sawAccepted = true
				}
			}
			if !sawBlocked {
				t.Fatal("expected EventAttemptBlocked to be emitted")
			}
			if sawStarted {
				t.Fatal("EventAttemptStarted must NOT be emitted for invalid execution mode")
			}
			if sawAccepted {
				t.Fatal("prefix replay must NOT accept a node with invalid execution mode")
			}
		})
	}
}

func TestOrchestratorOracleAndHandCompletionRejectInvalidExecutionMode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	st, err := store.Open(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	repo := initRepoForEngine(t)

	var hostCalls, containerCalls atomic.Int32
	hostRunner := &funcRunner{fn: func(context.Context, runner.ProcessRequest) (*runner.ProcessResult, error) {
		hostCalls.Add(1)
		return nil, errors.New("host runner must NEVER be invoked for unspecified-mode oracle")
	}}
	containerRunner := &funcRunner{fn: func(context.Context, runner.ProcessRequest) (*runner.ProcessResult, error) {
		containerCalls.Add(1)
		return nil, errors.New("container runner must NEVER be invoked for unspecified-mode oracle")
	}}

	orch := NewOrchestrator(cfg, st, hostRunner, runner.DefaultRegistry())
	orch.SetContainerBackend(newHealthyFakeOCI("sha256:"+strings.Repeat("4", 64)), containerRunner)

	graph := &plan.GraphIR{
		Digest:   "hand-empty-mode",
		RootID:   "root",
		TargetID: "s1",
		Order:    []string{"s1"},
		Nodes: map[string]plan.NodeIR{
			"s1": {
				ID:         "s1",
				Kind:       plan.KindNode,
				BaseID:     "root",
				Goal:       "fix a",
				AllowWrite: []string{"a/**"},
				Executor:   "mock",
				Oracle:     &plan.OracleSpec{Kind: plan.OracleCmd, Command: "test -f a/ok.txt"},
				Mode:       "",
			},
		},
	}

	runID, err := orch.SeedInterruptedRunForTest(ctx, repo, graph, "s1")
	if err != nil {
		t.Fatal(err)
	}
	// Transition s1 to StatusPausedBlocked via RecoverRuns.
	if err := orch.RecoverRuns(ctx); err != nil {
		t.Fatalf("RecoverRuns: %v", err)
	}

	rs, err := orch.GetRunState(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	snapStore, err := orch.snapshotStoreFor(repo)
	if err != nil {
		t.Fatal(err)
	}

	// Direct runOracleForNode checks for empty and bogus modes.
	for _, badMode := range []plan.ExecutionMode{"", plan.ExecutionMode("bogus")} {
		n := rs.Graph.Nodes["s1"]
		n.Mode = badMode
		outcome, err := orch.runOracleForNode(ctx, snapStore, rs, n, "1", rs.RootTreeSHA)
		if err == nil {
			t.Fatalf("runOracleForNode(mode=%q) expected error, got outcome=%+v", badMode, outcome)
		}
		if !strings.Contains(err.Error(), "refusing to execute oracle on host") {
			t.Fatalf("runOracleForNode(mode=%q) unexpected error: %v", badMode, err)
		}
	}

	// End-to-end CompletePausedNodeByHand on the blocked unspecified-mode node.
	wtDir, err := orch.PreparePausedNodeWorktree(ctx, runID, "s1")
	if err != nil {
		t.Fatalf("PreparePausedNodeWorktree: %v", err)
	}
	defer func() { _ = snapStore.RemoveWorktree(ctx, wtDir) }()

	if err := os.WriteFile(filepath.Join(wtDir, "a", "ok.txt"), []byte("hand-edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = orch.CompletePausedNodeByHand(ctx, runID, "s1", wtDir)
	if err == nil {
		t.Fatal("expected CompletePausedNodeByHand on unspecified-mode node to fail closed")
	}
	if !strings.Contains(err.Error(), "refusing to execute oracle on host") {
		t.Fatalf("unexpected CompletePausedNodeByHand error: %v", err)
	}
	if _, statErr := os.Stat(wtDir); statErr != nil {
		t.Fatalf("expected intervention worktree to remain preserved on oracle error, stat err=%v", statErr)
	}

	rsAfter, err := orch.GetRunState(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if rsAfter.Nodes["s1"].Status != StatusPausedBlocked || rsAfter.Status != RunPaused {
		t.Fatalf("expected run/node to remain paused after rejected hand completion, got run=%s node=%s", rsAfter.Status, rsAfter.Nodes["s1"].Status)
	}
	if hostCalls.Load() != 0 || containerCalls.Load() != 0 {
		t.Fatalf("expected 0 oracle runner calls, got host=%d container=%d", hostCalls.Load(), containerCalls.Load())
	}
}
