package engine

import (
	"testing"

	"github.com/faultysegment/cart/cartd/internal/plan"
)

func sampleTestGraph(t *testing.T) *plan.GraphIR {
	t.Helper()
	src := `
def plan(root):
    a = node(
        id = "a", base = root, goal = "Do A", inputs = ["a/**"],
        allow_write = ["a/**"], executor = "mock", oracle = cmd("true"), retries = 1,
    )
    b = node(
        id = "b", base = root, goal = "Do B", inputs = ["b/**"],
        allow_write = ["b/**"], executor = "mock", oracle = cmd("true"), retries = 2,
    )
    j = join(a, b)
    return gate(id = "final-gate", base = j, prompt = "Review joined result")
`
	g, err := plan.Eval("test.star", []byte(src), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatalf("plan.Eval: %v", err)
	}
	return g
}

func TestReducePlanFrozenSchedulesRootsAndHandlesRetriesPauseAndGate(t *testing.T) {
	g := sampleTestGraph(t)
	state := NewRunState("run-1", "/tmp/repo", g, "root-commit", "root-tree")

	state, cmds := Reduce(state, Event{Type: EventPlanFrozen})
	if len(cmds) != 2 {
		t.Fatalf("expected 2 initial schedule commands (a and b), got %d: %+v", len(cmds), cmds)
	}
	if state.Nodes["a"].Status != StatusRunning || state.Nodes["b"].Status != StatusRunning {
		t.Fatalf("expected a and b running, got a=%s b=%s", state.Nodes["a"].Status, state.Nodes["b"].Status)
	}

	// Attempt 1 on `a` fails boundary check -> retriesLeft 1 -> 0 -> schedules retry 2.
	state, cmds = Reduce(state, Event{Type: EventBoundaryChecked, NodeID: "a", Attempt: 1, Passed: false, Summary: "outside allow_write"})
	if len(cmds) != 1 || cmds[0].Kind != CmdRunExecutor || cmds[0].Attempt != 2 {
		t.Fatalf("expected retry attempt 2 on a, got %+v", cmds)
	}
	if state.Nodes["a"].Status != StatusRetrying || state.Nodes["a"].RetriesLeft != 0 {
		t.Fatalf("expected a retrying with 0 retries left, got %+v", state.Nodes["a"])
	}

	// Attempt 2 on `a` fails oracle -> retries exhausted -> PausedFailed, while `b` remains Running!
	state, cmds = Reduce(state, Event{Type: EventOracleChecked, NodeID: "a", Attempt: 2, Passed: false, Summary: "test failed"})
	if len(cmds) != 0 {
		t.Fatalf("expected no commands when paused, got %+v", cmds)
	}
	if state.Nodes["a"].Status != StatusPausedFailed {
		t.Fatalf("expected a PausedFailed, got %s", state.Nodes["a"].Status)
	}
	if state.Nodes["b"].Status != StatusRunning {
		t.Fatalf("independent sibling b must keep running, got %s", state.Nodes["b"].Status)
	}

	// `b` emits early blocked signal -> immediately PausedBlocked without burning its 2 retries.
	state, cmds = Reduce(state, Event{Type: EventAttemptBlocked, NodeID: "b", Attempt: 1, Summary: "missing dependency outside scope"})
	if len(cmds) != 0 || state.Nodes["b"].Status != StatusPausedBlocked || state.Nodes["b"].RetriesLeft != 2 {
		t.Fatalf("expected b PausedBlocked with retries intact, got state=%+v cmds=%+v", state.Nodes["b"], cmds)
	}

	// Human retries `b` with hint and finishes `a` -> accept both -> triggers join -> triggers gate.
	state, cmds = Reduce(state, Event{Type: EventHumanActed, NodeID: "b", Action: ActionRetryWithHint, Hint: "use existing helper"})
	if len(cmds) != 1 || cmds[0].Kind != CmdRunExecutor || cmds[0].Attempt != 2 || cmds[0].HumanHint != "use existing helper" {
		t.Fatalf("expected retry with hint command for b, got %+v", cmds)
	}

	state, _ = Reduce(state, Event{Type: EventNodeAccepted, NodeID: "a", SnapshotSHA: "tree-a", CommitSHA: "c-a", Branch: "cart/run-1/a"})
	state, cmds = Reduce(state, Event{Type: EventNodeAccepted, NodeID: "b", SnapshotSHA: "tree-b", CommitSHA: "c-b", Branch: "cart/run-1/b"})
	if len(cmds) != 1 || cmds[0].Kind != CmdRunJoin || cmds[0].NodeID != "join-1" {
		t.Fatalf("expected join command after both parents accepted, got %+v", cmds)
	}

	state, cmds = Reduce(state, Event{Type: EventNodeAccepted, NodeID: "join-1", SnapshotSHA: "tree-j", CommitSHA: "c-j", Branch: "cart/run-1/join-1"})
	if len(cmds) != 0 || state.Nodes["final-gate"].Status != StatusAwaitingHuman {
		t.Fatalf("expected final-gate AwaitingHuman with no executor cmds, got status=%s cmds=%+v", state.Nodes["final-gate"].Status, cmds)
	}

	// Human approves gate -> emits accept command / completes run.
	state, cmds = Reduce(state, Event{Type: EventHumanActed, NodeID: "final-gate", Action: ActionApproveGate})
	if len(cmds) != 1 || cmds[0].Kind != CmdAcceptGate || cmds[0].NodeID != "final-gate" {
		t.Fatalf("expected CmdAcceptGate, got %+v", cmds)
	}
	state, cmds = Reduce(state, Event{Type: EventNodeAccepted, NodeID: "final-gate", SnapshotSHA: "tree-j", CommitSHA: "c-g", Branch: "cart/run-1/final-gate"})
	if state.Status != RunCompleted || state.FinalBranch != "cart/run-1/final-gate" {
		t.Fatalf("expected RunCompleted with final branch, got status=%s branch=%q cmds=%+v", state.Status, state.FinalBranch, cmds)
	}
}

func TestReduceDoesNotResurrectStoppedRun(t *testing.T) {
	g := sampleTestGraph(t)
	state := NewRunState("run-stop", "/tmp/repo", g, "root-commit", "root-tree")
	state, _ = Reduce(state, Event{Type: EventPlanFrozen})
	state, _ = Reduce(state, Event{Type: EventHumanActed, Action: ActionRejectToReplan})
	if state.Status != RunStopped {
		t.Fatalf("expected RunStopped, got %s", state.Status)
	}
	// An in-flight sibling finishing after RejectToReplan must NOT resurrect the run or schedule join.
	state, cmds := Reduce(state, Event{Type: EventNodeAccepted, NodeID: "a", SnapshotSHA: "ta", CommitSHA: "ca", Branch: "cart/run-stop/a"})
	if state.Status != RunStopped || len(cmds) != 0 {
		t.Fatalf("stopped run must stay stopped and emit 0 commands, got status=%s cmds=%+v", state.Status, cmds)
	}
	state, cmds = Reduce(state, Event{Type: EventBoundaryChecked, NodeID: "b", Attempt: 1, Passed: false, Summary: "fail"})
	if state.Status != RunStopped || len(cmds) != 0 {
		t.Fatalf("failure on stopped run must not schedule retries, got status=%s cmds=%+v", state.Status, cmds)
	}
}
