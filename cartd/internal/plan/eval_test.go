package plan

import (
	"strings"
	"testing"
)

const validFullPlan = `
def plan(root):
    def impl_pkg(snap, pkg, goal):
        return node(
            id = "impl-" + pkg,
            base = snap,
            goal = goal,
            inputs = [pkg + "/**", "shared/**"],
            allow_write = [pkg + "/**"],
            executor = "claude",
            oracle = hermetic(
                cmd("go test ./" + pkg + "/..."),
                env_vars = ["CGO_ENABLED"],
                toolchain = ["go version"],
            ),
            retries = 2,
        )

    auth = impl_pkg(root, "pkg/auth", "Add token validation")
    billing = impl_pkg(root, "pkg/billing", "Add invoice webhook")
    combined = join(auth, billing)

    reviewed = gate(
        id = "review-combined",
        base = combined,
        prompt = "Check auth and billing changes before wiring",
        inspect = ["pkg/auth/**", "pkg/billing/**"],
    )

    wire_a = node(
        id = "wire-a",
        base = reviewed,
        goal = "Wire via claude",
        inputs = ["cmd/server/**"],
        allow_write = ["cmd/server/**"],
        executor = "claude",
        oracle = cmd("go test ./..."),
        retries = 1,
    )
    wire_b = node(
        id = "wire-b",
        base = reviewed,
        goal = "Wire via agy",
        inputs = ["cmd/server/**"],
        allow_write = ["cmd/server/**"],
        executor = "agy",
        oracle = cmd("go test ./..."),
        retries = 1,
    )

    return merge(
        id = "select-wire",
        base = reviewed,
        candidates = [wire_a, wire_b],
        goal = "Pick cleaner wiring",
        inputs = ["cmd/server/**"],
        allow_write = ["cmd/server/**"],
        executor = "claude",
        oracle = all_of(cmd("go test ./..."), hermetic(cmd("go vet ./..."))),
        retries = 1,
    )
`

func TestEvalParallelJoinMergeGateAndHermetic(t *testing.T) {
	opts := DefaultEvalOptions()
	g1, err := Eval("plan.star", []byte(validFullPlan), opts)
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	g2, err := Eval("plan.star", []byte(validFullPlan), opts)
	if err != nil {
		t.Fatalf("second Eval failed: %v", err)
	}
	if g1.Digest == "" || g1.Digest != g2.Digest {
		t.Fatalf("expected deterministic non-empty digest, got %q vs %q", g1.Digest, g2.Digest)
	}
	if g1.TargetID != "select-wire" {
		t.Fatalf("expected target select-wire, got %q", g1.TargetID)
	}
	authNode := g1.Nodes["impl-pkg/auth"]
	if authNode.Oracle == nil || !authNode.Oracle.Hermetic {
		t.Fatalf("expected impl-pkg/auth oracle to be hermetic, got %+v", authNode.Oracle)
	}
	wireA := g1.Nodes["wire-a"]
	if wireA.Oracle == nil || wireA.Oracle.Hermetic {
		t.Fatalf("expected bare cmd() oracle to be non-hermetic by default, got %+v", wireA.Oracle)
	}
	revGate := g1.Nodes["review-combined"]
	if revGate.Kind != KindGate || revGate.Prompt == "" {
		t.Fatalf("expected gate node, got %+v", revGate)
	}
	selMerge := g1.Nodes["select-wire"]
	if selMerge.Kind != KindMerge || len(selMerge.CandidateIDs) != 2 {
		t.Fatalf("expected merge node with 2 candidates, got %+v", selMerge)
	}
	if selMerge.Oracle == nil || selMerge.Oracle.Kind != OracleAllOf || len(selMerge.Oracle.Children) != 2 {
		t.Fatalf("expected all_of oracle with 2 children, got %+v", selMerge.Oracle)
	}
}

func TestEvalRejectsOverlappingJoin(t *testing.T) {
	src := `
def plan(root):
    a = node(
        id = "a", base = root, goal = "A", inputs = ["pkg/**"],
        allow_write = ["pkg/**/*.go"], executor = "mock", oracle = cmd("true"), retries = 0,
    )
    b = node(
        id = "b", base = root, goal = "B", inputs = ["pkg/**"],
        allow_write = ["pkg/auth/**"], executor = "mock", oracle = cmd("true"), retries = 0,
    )
    return join(a, b)
`
	_, err := Eval("overlap.star", []byte(src), DefaultEvalOptions())
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "overlap") {
		t.Fatalf("expected overlap error, got %v", err)
	}
}

func TestEvalRejectsDeadUnreachableNode(t *testing.T) {
	src := `
def plan(root):
    _unused = node(
        id = "orphan", base = root, goal = "unused", inputs = [],
        allow_write = ["a/**"], executor = "mock", oracle = cmd("true"), retries = 0,
    )
    return node(
        id = "used", base = root, goal = "used", inputs = [],
        allow_write = ["b/**"], executor = "mock", oracle = cmd("true"), retries = 0,
    )
`
	_, err := Eval("dead.star", []byte(src), DefaultEvalOptions())
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "unreachable") {
		t.Fatalf("expected unreachable node error, got %v", err)
	}
}

func TestEvalRejectsDuplicateIDsAndMissingContracts(t *testing.T) {
	cases := map[string]string{
		"duplicate id": `
def plan(root):
    a = node(id="dup", base=root, goal="A", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
    return node(id="dup", base=a, goal="B", inputs=[], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0)
`,
		"negative retries": `
def plan(root):
    return node(id="n1", base=root, goal="A", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=-1)
`,
		"empty goal": `
def plan(root):
    return node(id="n1", base=root, goal="", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
`,
		"empty gate prompt": `
def plan(root):
    return gate(id="g1", base=root, prompt="")
`,
		"escape allow_write": `
def plan(root):
    return node(id="n1", base=root, goal="A", inputs=[], allow_write=["../outside/**"], executor="mock", oracle=cmd("true"), retries=0)
`,
		"traversal node id": `
def plan(root):
    return node(id="../escape", base=root, goal="A", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
`,
		"lock suffix node id": `
def plan(root):
    return node(id="bad.lock", base=root, goal="A", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
`,
		"ref prefix collision": `
def plan(root):
    a = node(id="pkg", base=root, goal="A", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
    return node(id="pkg/sub", base=a, goal="B", inputs=[], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0)
`,
	}
	for name, src := range cases {
		if _, err := Eval(name+".star", []byte(src), DefaultEvalOptions()); err == nil {
			t.Fatalf("case %q: expected error, got nil", name)
		}
	}
}

func TestEvalDisablesWhileRecursionAndEnforcesFuel(t *testing.T) {
	whileSrc := `
def plan(root):
    while True:
        pass
    return root
`
	if _, err := Eval("while.star", []byte(whileSrc), DefaultEvalOptions()); err == nil {
		t.Fatal("expected while loop to be rejected")
	}

	recSrc := `
def f(n):
    if n == 0:
        return 0
    return f(n - 1)
def plan(root):
    _ = f(3)
    return root
`
	if _, err := Eval("rec.star", []byte(recSrc), DefaultEvalOptions()); err == nil {
		t.Fatal("expected recursion to be rejected")
	}

	fuelSrc := `
def plan(root):
    x = 0
    for i in range(100000):
        x += i
    return node(id="n1", base=root, goal=str(x), inputs=[], allow_write=[], executor="mock", oracle=cmd("true"), retries=0)
`
	opts := DefaultEvalOptions()
	opts.MaxSteps = 500
	if _, err := Eval("fuel.star", []byte(fuelSrc), opts); err == nil {
		t.Fatal("expected step budget exhaustion error")
	}

	maxNodeSrc := `
def plan(root):
    s = root
    for i in range(20):
        s = node(id="n-"+str(i), base=s, goal="step", inputs=[], allow_write=[], executor="mock", oracle=cmd("true"), retries=0)
    return s
`
	opts2 := DefaultEvalOptions()
	opts2.MaxNodes = 5
	if _, err := Eval("maxnodes.star", []byte(maxNodeSrc), opts2); err == nil {
		t.Fatal("expected MaxNodes ceiling error")
	}
}
