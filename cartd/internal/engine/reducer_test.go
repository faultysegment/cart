package engine

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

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

func sampleMixedModeTestGraph(t *testing.T) *plan.GraphIR {
	t.Helper()
	src := `
def plan(root):
    iso_default = node(
        id = "iso-default", base = root, goal = "Default isolated", inputs = ["a/**"],
        allow_write = ["a/**"], executor = "mock", oracle = cmd("true"), retries = 1,
    )
    iso_custom = node(
        id = "iso-custom", base = root, goal = "Custom isolated", inputs = ["b/**"],
        allow_write = ["b/**"], executor = "mock", oracle = cmd("true"),
        mode = "isolated", image = "my-go:1.27",
    )
    host_step = node(
        id = "host-step", base = root, goal = "Explicit host step", inputs = ["c/**"],
        allow_write = ["c/**"], executor = "mock", oracle = cmd("true"),
        mode = "unisolated",
    )
    joined = join(iso_default, iso_custom)
    merged = merge(
        id = "merge-iso", base = root, candidates = [joined, host_step],
        goal = "Merge isolated", inputs = ["a/**", "b/**", "c/**"],
        allow_write = ["a/**", "b/**", "c/**"], executor = "mock", oracle = cmd("true"),
        mode = "isolated", image = "my-merge:1.0",
    )
    return gate(id = "final-gate", base = merged, prompt = "Review merged result")
`
	g, err := plan.Eval("mixed.star", []byte(src), plan.DefaultEvalOptions())
	if err != nil {
		t.Fatalf("plan.Eval: %v", err)
	}
	return g
}

func TestReducePlanFrozenPureReplayAndSandboxMetadata(t *testing.T) {
	g := sampleMixedModeTestGraph(t)
	defaultDigest := "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	customDigest := "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	mergeDigest := "sha256:3333333333333333333333333333333333333333333333333333333333333333"

	frozenEv := Event{
		Type:           EventPlanFrozen,
		RunID:          "run-sandbox-1",
		RepoDir:        "/tmp/repo",
		Graph:          g,
		RootCommitSHA:  "root-commit",
		RootTreeSHA:    "root-tree",
		SandboxRuntime: "podman",
		DefaultImage:   "cart-sandbox:local",
		ResolvedImages: map[string]string{
			"cart-sandbox:local": defaultDigest,
			"my-go:1.27":         customDigest,
			"my-merge:1.0":       mergeDigest,
		},
		ResolvedPlatforms: map[string]string{
			defaultDigest: "linux/amd64",
			customDigest:  "linux/arm64",
			mergeDigest:   "linux/amd64",
		},
		Timestamp: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC),
	}

	// Verify durable JSON serialization round-trip before pure replay from empty RunState.
	rawFrozen, err := json.Marshal(frozenEv)
	if err != nil {
		t.Fatalf("marshal EventPlanFrozen: %v", err)
	}
	var decodedFrozen Event
	if err := json.Unmarshal(rawFrozen, &decodedFrozen); err != nil {
		t.Fatalf("unmarshal EventPlanFrozen: %v", err)
	}

	replayed, cmds := Reduce(RunState{}, decodedFrozen)
	if len(cmds) != 3 {
		t.Fatalf("expected 3 initial root commands, got %d: %+v", len(cmds), cmds)
	}
	if replayed.SandboxRuntime != "podman" {
		t.Fatalf("expected SandboxRuntime=podman, got %q", replayed.SandboxRuntime)
	}
	if replayed.DefaultImage != "cart-sandbox:local" {
		t.Fatalf("expected DefaultImage=cart-sandbox:local, got %q", replayed.DefaultImage)
	}
	if !reflect.DeepEqual(replayed.ResolvedImages, frozenEv.ResolvedImages) {
		t.Fatalf("ResolvedImages mismatch: got %+v want %+v", replayed.ResolvedImages, frozenEv.ResolvedImages)
	}
	if !reflect.DeepEqual(replayed.ResolvedPlatforms, frozenEv.ResolvedPlatforms) {
		t.Fatalf("ResolvedPlatforms mismatch: got %+v want %+v", replayed.ResolvedPlatforms, frozenEv.ResolvedPlatforms)
	}

	checkNode := func(rs RunState, id string, wantMode plan.ExecutionMode, wantImage, wantDigest string) {
		t.Helper()
		ns, ok := rs.Nodes[id]
		if !ok {
			t.Fatalf("missing node %q in RunState", id)
		}
		if ns.Mode != wantMode || ns.Image != wantImage || ns.ResolvedImageDigest != wantDigest {
			t.Fatalf("node %q = (mode=%q image=%q digest=%q), want (mode=%q image=%q digest=%q)",
				id, ns.Mode, ns.Image, ns.ResolvedImageDigest, wantMode, wantImage, wantDigest)
		}
	}

	checkNode(replayed, "iso-default", plan.ModeIsolated, "cart-sandbox:local", defaultDigest)
	checkNode(replayed, "iso-custom", plan.ModeIsolated, "my-go:1.27", customDigest)
	checkNode(replayed, "merge-iso", plan.ModeIsolated, "my-merge:1.0", mergeDigest)
	checkNode(replayed, "host-step", plan.ModeUnisolated, "", "")
	checkNode(replayed, "join-1", "", "", "")
	checkNode(replayed, "final-gate", "", "", "")

	// Replaying again from zero RunState must produce identical deterministic output.
	replayed2, cmds2 := Reduce(RunState{}, decodedFrozen)
	if !reflect.DeepEqual(replayed, replayed2) || !reflect.DeepEqual(cmds, cmds2) {
		t.Fatalf("pure replay was not deterministic")
	}

	// Pre-constructed NewRunState followed by EventPlanFrozen must also populate sandbox & node metadata.
	preInit := NewRunState("run-sandbox-1", "/tmp/repo", g, "root-commit", "root-tree")
	fromPreInit, _ := Reduce(preInit, Event{
		Type:              EventPlanFrozen,
		SandboxRuntime:    "podman",
		DefaultImage:      "cart-sandbox:local",
		ResolvedImages:    frozenEv.ResolvedImages,
		ResolvedPlatforms: frozenEv.ResolvedPlatforms,
	})
	checkNode(fromPreInit, "iso-default", plan.ModeIsolated, "cart-sandbox:local", defaultDigest)
	checkNode(fromPreInit, "iso-custom", plan.ModeIsolated, "my-go:1.27", customDigest)
	checkNode(fromPreInit, "merge-iso", plan.ModeIsolated, "my-merge:1.0", mergeDigest)
	checkNode(fromPreInit, "host-step", plan.ModeUnisolated, "", "")
	checkNode(fromPreInit, "join-1", "", "", "")
	checkNode(fromPreInit, "final-gate", "", "", "")

	// Verify EventAttemptStarted carries Mode and ImageDigest through JSON round-trip.
	attemptEv := Event{
		Type:        EventAttemptStarted,
		RunID:       "run-sandbox-1",
		NodeID:      "iso-custom",
		Attempt:     1,
		Executor:    "mock",
		Mode:        plan.ModeIsolated,
		ImageDigest: customDigest,
	}
	rawAttempt, err := json.Marshal(attemptEv)
	if err != nil {
		t.Fatalf("marshal EventAttemptStarted: %v", err)
	}
	var decodedAttempt Event
	if err := json.Unmarshal(rawAttempt, &decodedAttempt); err != nil {
		t.Fatalf("unmarshal EventAttemptStarted: %v", err)
	}
	if decodedAttempt.Mode != plan.ModeIsolated || decodedAttempt.ImageDigest != customDigest {
		t.Fatalf("decoded EventAttemptStarted = (mode=%q digest=%q), want (%q, %q)",
			decodedAttempt.Mode, decodedAttempt.ImageDigest, plan.ModeIsolated, customDigest)
	}
}

func TestRunStateResolvedImageForPrecedenceAndModes(t *testing.T) {
	defaultDigest := "sha256:aaaa"
	customDigest := "sha256:bbbb"
	rs := RunState{
		SandboxRuntime: "docker",
		DefaultImage:   "cart-sandbox:local",
		ResolvedImages: map[string]string{
			"cart-sandbox:local": defaultDigest,
			"custom:v2":          customDigest,
		},
		ResolvedPlatforms: map[string]string{
			defaultDigest: "linux/amd64",
			customDigest:  "linux/arm64",
		},
	}

	cases := []struct {
		name         string
		node         plan.NodeIR
		wantRef      string
		wantDigest   string
		wantPlatform string
	}{
		{
			name:         "isolated node overrides DefaultImage with nodeIR.Image",
			node:         plan.NodeIR{ID: "n1", Kind: plan.KindNode, Mode: plan.ModeIsolated, Image: "custom:v2"},
			wantRef:      "custom:v2",
			wantDigest:   customDigest,
			wantPlatform: "linux/arm64",
		},
		{
			name:         "isolated node falls back to DefaultImage when nodeIR.Image is empty",
			node:         plan.NodeIR{ID: "n2", Kind: plan.KindNode, Mode: plan.ModeIsolated},
			wantRef:      "cart-sandbox:local",
			wantDigest:   defaultDigest,
			wantPlatform: "linux/amd64",
		},
		{
			name:         "isolated merge falls back to DefaultImage",
			node:         plan.NodeIR{ID: "m1", Kind: plan.KindMerge, Mode: plan.ModeIsolated},
			wantRef:      "cart-sandbox:local",
			wantDigest:   defaultDigest,
			wantPlatform: "linux/amd64",
		},
		{
			name:         "isolated node with unresolved image returns ref with empty digest and platform",
			node:         plan.NodeIR{ID: "n3", Kind: plan.KindNode, Mode: plan.ModeIsolated, Image: "missing:latest"},
			wantRef:      "missing:latest",
			wantDigest:   "",
			wantPlatform: "",
		},
		{
			name:         "unisolated node returns empty image metadata",
			node:         plan.NodeIR{ID: "h1", Kind: plan.KindNode, Mode: plan.ModeUnisolated, Image: "custom:v2"},
			wantRef:      "",
			wantDigest:   "",
			wantPlatform: "",
		},
		{
			name:         "join node returns empty image metadata",
			node:         plan.NodeIR{ID: "j1", Kind: plan.KindJoin},
			wantRef:      "",
			wantDigest:   "",
			wantPlatform: "",
		},
		{
			name:         "gate node returns empty image metadata",
			node:         plan.NodeIR{ID: "g1", Kind: plan.KindGate},
			wantRef:      "",
			wantDigest:   "",
			wantPlatform: "",
		},
		{
			name:         "join node with defensive ModeIsolated still returns empty image metadata",
			node:         plan.NodeIR{ID: "j2", Kind: plan.KindJoin, Mode: plan.ModeIsolated, Image: "custom:v2"},
			wantRef:      "",
			wantDigest:   "",
			wantPlatform: "",
		},
		{
			name:         "gate node with defensive ModeIsolated still returns empty image metadata",
			node:         plan.NodeIR{ID: "g2", Kind: plan.KindGate, Mode: plan.ModeIsolated, Image: "custom:v2"},
			wantRef:      "",
			wantDigest:   "",
			wantPlatform: "",
		},
		{
			name:         "empty mode node returns empty image metadata",
			node:         plan.NodeIR{ID: "legacy", Kind: plan.KindNode},
			wantRef:      "",
			wantDigest:   "",
			wantPlatform: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref, digest, platform := rs.ResolvedImageFor(tc.node)
			if ref != tc.wantRef || digest != tc.wantDigest || platform != tc.wantPlatform {
				t.Fatalf("ResolvedImageFor(%+v) = (%q, %q, %q), want (%q, %q, %q)",
					tc.node, ref, digest, platform, tc.wantRef, tc.wantDigest, tc.wantPlatform)
			}
		})
	}

	// Empty DefaultImage and empty nodeIR.Image returns all empty even if maps exist.
	emptyDefaultRS := RunState{
		ResolvedImages:    map[string]string{"": "sha256:bad"},
		ResolvedPlatforms: map[string]string{"sha256:bad": "linux/amd64"},
	}
	if ref, digest, platform := emptyDefaultRS.ResolvedImageFor(plan.NodeIR{Kind: plan.KindNode, Mode: plan.ModeIsolated}); ref != "" || digest != "" || platform != "" {
		t.Fatalf("expected empty strings when effective ref is empty, got (%q, %q, %q)", ref, digest, platform)
	}
}

func TestCloneRunStateAndReduceDeepCopyIsolation(t *testing.T) {
	g := sampleMixedModeTestGraph(t)
	evImages := map[string]string{"cart-sandbox:local": "sha256:orig"}
	evPlatforms := map[string]string{"sha256:orig": "linux/amd64"}

	ev := Event{
		Type:              EventPlanFrozen,
		RunID:             "run-copy",
		RepoDir:           "/tmp/repo",
		Graph:             g,
		RootCommitSHA:     "c0",
		RootTreeSHA:       "t0",
		SandboxRuntime:    "podman",
		DefaultImage:      "cart-sandbox:local",
		ResolvedImages:    evImages,
		ResolvedPlatforms: evPlatforms,
	}

	s1, _ := Reduce(RunState{}, ev)

	// Mutating the event's maps after Reduce must not affect s1.
	evImages["cart-sandbox:local"] = "sha256:mutated-event"
	evImages["extra:1"] = "sha256:extra"
	evPlatforms["sha256:orig"] = "linux/arm64"
	if s1.ResolvedImages["cart-sandbox:local"] != "sha256:orig" || len(s1.ResolvedImages) != 1 {
		t.Fatalf("mutating Event.ResolvedImages leaked into RunState: %+v", s1.ResolvedImages)
	}
	if s1.ResolvedPlatforms["sha256:orig"] != "linux/amd64" || len(s1.ResolvedPlatforms) != 1 {
		t.Fatalf("mutating Event.ResolvedPlatforms leaked into RunState: %+v", s1.ResolvedPlatforms)
	}

	// Mutating a clone must not affect original state.
	cloned := cloneRunState(s1)
	cloned.ResolvedImages["cart-sandbox:local"] = "sha256:mutated-clone"
	cloned.ResolvedPlatforms["sha256:orig"] = "darwin/arm64"
	if s1.ResolvedImages["cart-sandbox:local"] != "sha256:orig" {
		t.Fatalf("mutating cloneRunState.ResolvedImages leaked into source: %+v", s1.ResolvedImages)
	}
	if s1.ResolvedPlatforms["sha256:orig"] != "linux/amd64" {
		t.Fatalf("mutating cloneRunState.ResolvedPlatforms leaked into source: %+v", s1.ResolvedPlatforms)
	}

	// Subsequent Reduce call must return an isolated RunState whose maps do not alias s1.
	s2, _ := Reduce(s1, Event{Type: EventAttemptStarted, NodeID: "iso-default", Attempt: 1})
	s2.ResolvedImages["cart-sandbox:local"] = "sha256:mutated-s2"
	s2.ResolvedPlatforms["sha256:orig"] = "windows/amd64"
	if s1.ResolvedImages["cart-sandbox:local"] != "sha256:orig" {
		t.Fatalf("mutating next RunState.ResolvedImages leaked into prior state: %+v", s1.ResolvedImages)
	}
	if s1.ResolvedPlatforms["sha256:orig"] != "linux/amd64" {
		t.Fatalf("mutating next RunState.ResolvedPlatforms leaked into prior state: %+v", s1.ResolvedPlatforms)
	}

	// Nil maps remain nil after cloneRunState.
	nilClone := cloneRunState(RunState{RunID: "nil-maps"})
	if nilClone.ResolvedImages != nil || nilClone.ResolvedPlatforms != nil {
		t.Fatalf("expected nil maps to stay nil after cloneRunState, got images=%v platforms=%v",
			nilClone.ResolvedImages, nilClone.ResolvedPlatforms)
	}
}
