package plan

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"go.starlark.net/resolve"
	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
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

func TestEvalADRsParseNormalizeDeduplicateSortAndDigest(t *testing.T) {
	// Plan 1 uses mixed canonical IDs and docs/adr/<id>.md paths in unsorted order with duplicates.
	plan1 := `
def plan(root):
    a = node(
        id = "step-a",
        base = root,
        goal = "Implement A",
        inputs = ["a/**"],
        allow_write = ["a/**"],
        adrs = [
            "docs/adr/2026-12-17-use-embedded-nats.md",
            "2026-12-16-alpha-decision",
            "2026-12-17-use-embedded-nats",
            "docs/adr/2026-12-16-alpha-decision.md",
        ],
        executor = "mock",
        oracle = cmd("true"),
        retries = 0,
    )
    b = node(
        id = "step-b",
        base = root,
        goal = "Implement B",
        inputs = ["b/**"],
        allow_write = ["b/**"],
        adrs = [],
        executor = "mock",
        oracle = cmd("true"),
        retries = 0,
    )
    return merge(
        id = "pick-ab",
        base = root,
        candidates = [a, b],
        goal = "Merge A and B",
        inputs = ["a/**", "b/**"],
        allow_write = ["a/**", "b/**"],
        adrs = ["2026-12-18-zeta", "docs/adr/2026-12-17-beta.md", "2026-12-17-beta"],
        executor = "mock",
        oracle = cmd("true"),
        retries = 1,
    )
`
	// Plan 2 expresses the exact same canonical ADR sets in reversed/canonical order,
	// and uses adrs = None on step-b instead of adrs = [].
	plan2 := `
def plan(root):
    a = node(
        id = "step-a",
        base = root,
        goal = "Implement A",
        inputs = ["a/**"],
        allow_write = ["a/**"],
        adrs = ["2026-12-16-alpha-decision", "2026-12-17-use-embedded-nats"],
        executor = "mock",
        oracle = cmd("true"),
        retries = 0,
    )
    b = node(
        id = "step-b",
        base = root,
        goal = "Implement B",
        inputs = ["b/**"],
        allow_write = ["b/**"],
        adrs = None,
        executor = "mock",
        oracle = cmd("true"),
        retries = 0,
    )
    return merge(
        id = "pick-ab",
        base = root,
        candidates = [a, b],
        goal = "Merge A and B",
        inputs = ["a/**", "b/**"],
        allow_write = ["a/**", "b/**"],
        adrs = ["docs/adr/2026-12-17-beta.md", "docs/adr/2026-12-18-zeta.md"],
        executor = "mock",
        oracle = cmd("true"),
        retries = 1,
    )
`
	// Plan 3 omits adrs on step-b entirely (must match adrs=[] and adrs=None),
	// while changing step-a's ADRs to confirm Digest sensitivity.
	planDifferentNodeADR := strings.Replace(plan2, `"2026-12-17-use-embedded-nats"`, `"2026-12-17-other-adr"`, 1)
	planDifferentMergeADR := strings.Replace(plan2, `"docs/adr/2026-12-18-zeta.md"`, `"docs/adr/2026-12-18-omega.md"`, 1)
	planOmittedEmpty := strings.Replace(plan2, "        adrs = None,\n", "", 1)

	opts := DefaultEvalOptions()
	g1, err := Eval("plan1.star", []byte(plan1), opts)
	if err != nil {
		t.Fatalf("Eval plan1 failed: %v", err)
	}
	g2, err := Eval("plan2.star", []byte(plan2), opts)
	if err != nil {
		t.Fatalf("Eval plan2 failed: %v", err)
	}
	gOmitted, err := Eval("plan_omitted.star", []byte(planOmittedEmpty), opts)
	if err != nil {
		t.Fatalf("Eval planOmittedEmpty failed: %v", err)
	}

	wantStepA := []string{"2026-12-16-alpha-decision", "2026-12-17-use-embedded-nats"}
	if !reflect.DeepEqual(g1.Nodes["step-a"].ADRs, wantStepA) {
		t.Fatalf("step-a ADRs = %v, want %v", g1.Nodes["step-a"].ADRs, wantStepA)
	}
	if len(g1.Nodes["step-b"].ADRs) != 0 {
		t.Fatalf("expected step-b ADRs to be empty, got %v", g1.Nodes["step-b"].ADRs)
	}
	wantMerge := []string{"2026-12-17-beta", "2026-12-18-zeta"}
	if !reflect.DeepEqual(g1.Nodes["pick-ab"].ADRs, wantMerge) {
		t.Fatalf("pick-ab ADRs = %v, want %v", g1.Nodes["pick-ab"].ADRs, wantMerge)
	}

	if g1.Digest != g2.Digest {
		t.Fatalf("expected identical digest for canonicalized ADRs, got %q vs %q", g1.Digest, g2.Digest)
	}
	if g1.Digest != gOmitted.Digest {
		t.Fatalf("expected identical digest for adrs=[], adrs=None, and omitted adrs, got %q vs %q", g1.Digest, gOmitted.Digest)
	}

	gDiffNode, err := Eval("diff_node.star", []byte(planDifferentNodeADR), opts)
	if err != nil {
		t.Fatalf("Eval planDifferentNodeADR failed: %v", err)
	}
	if gDiffNode.Digest == g1.Digest {
		t.Fatalf("expected changing node ADRs to change GraphIR.Digest")
	}

	gDiffMerge, err := Eval("diff_merge.star", []byte(planDifferentMergeADR), opts)
	if err != nil {
		t.Fatalf("Eval planDifferentMergeADR failed: %v", err)
	}
	if gDiffMerge.Digest == g1.Digest {
		t.Fatalf("expected changing merge ADRs to change GraphIR.Digest")
	}
}

func TestEvalADRsPreview(t *testing.T) {
	src := `
def plan(root):
    with_adrs = node(
        id = "n-with-adrs",
        base = root,
        goal = "With ADRs",
        inputs = ["a/**"],
        allow_write = ["a/**"],
        adrs = ["2026-12-18-zeta", "docs/adr/2026-12-17-alpha.md"],
        executor = "mock",
        oracle = cmd("true"),
        retries = 0,
    )
    without_adrs = node(
        id = "n-without-adrs",
        base = root,
        goal = "Without ADRs",
        inputs = ["b/**"],
        allow_write = ["b/**"],
        executor = "mock",
        oracle = cmd("true"),
        retries = 0,
    )
    m_with = merge(
        id = "m-with-adrs",
        base = root,
        candidates = [with_adrs, without_adrs],
        goal = "Merge with ADRs",
        inputs = ["a/**", "b/**"],
        allow_write = ["a/**", "b/**"],
        adrs = ["2026-12-17-merge-adr"],
        executor = "mock",
        oracle = cmd("true"),
        retries = 1,
    )
    return merge(
        id = "m-without-adrs",
        base = root,
        candidates = [m_with, without_adrs],
        goal = "Merge without ADRs",
        inputs = ["a/**", "b/**"],
        allow_write = ["a/**", "b/**"],
        executor = "mock",
        oracle = cmd("true"),
        retries = 0,
    )
`
	g, err := Eval("preview.star", []byte(src), DefaultEvalOptions())
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}
	preview := g.Preview()
	lines := strings.Split(preview, "\n")

	findLine := func(needle string) string {
		for _, line := range lines {
			if strings.Contains(line, needle) {
				return line
			}
		}
		t.Fatalf("preview missing line containing %q:\n%s", needle, preview)
		return ""
	}

	nodeWithLine := findLine("[node]  n-with-adrs")
	if !strings.Contains(nodeWithLine, "adrs=[2026-12-17-alpha 2026-12-18-zeta]") {
		t.Fatalf("expected sorted adrs=[...] on [node] line, got: %q", nodeWithLine)
	}

	nodeWithoutLine := findLine("[node]  n-without-adrs")
	if strings.Contains(nodeWithoutLine, "adrs=") {
		t.Fatalf("did not expect adrs= on [node] line without ADRs, got: %q", nodeWithoutLine)
	}

	mergeWithLine := findLine("[merge] m-with-adrs")
	if !strings.Contains(mergeWithLine, "adrs=[2026-12-17-merge-adr]") {
		t.Fatalf("expected adrs=[...] on [merge] line, got: %q", mergeWithLine)
	}

	mergeWithoutLine := findLine("[merge] m-without-adrs")
	if strings.Contains(mergeWithoutLine, "adrs=") {
		t.Fatalf("did not expect adrs= on [merge] line without ADRs, got: %q", mergeWithoutLine)
	}
}

func TestEvalRejectsInvalidADRs(t *testing.T) {
	invalidExprs := map[string]string{
		"string instead of list": `adrs = "2026-12-17-valid"`,
		"int instead of list":    `adrs = 42`,
		"non-string element":     `adrs = [123]`,
		"empty string":           `adrs = [""]`,
		"path traversal":         `adrs = ["../2026-12-17-valid.md"]`,
		"nested traversal":       `adrs = ["docs/adr/../2026-12-17-valid.md"]`,
		"absolute path":          `adrs = ["/docs/adr/2026-12-17-valid.md"]`,
		"backslash separator":    `adrs = ["docs\\adr\\2026-12-17-valid.md"]`,
		"nested subdir":          `adrs = ["docs/adr/sub/2026-12-17-valid.md"]`,
		"readme file":            `adrs = ["docs/adr/README.md"]`,
		"invalid calendar date":  `adrs = ["2026-02-30-bad-date"]`,
		"uppercase slug":         `adrs = ["2026-12-17-Bad-Slug"]`,
		"missing date prefix":    `adrs = ["use-embedded-nats"]`,
		"wrong directory":        `adrs = ["docs/cart/2026-12-17-valid.md"]`,
	}

	for name, expr := range invalidExprs {
		t.Run("node/"+name, func(t *testing.T) {
			src := `
def plan(root):
    return node(
        id = "n1", base = root, goal = "A", inputs = [],
        allow_write = ["a/**"], ` + expr + `,
        executor = "mock", oracle = cmd("true"), retries = 0,
    )
`
			if _, err := Eval("bad_node.star", []byte(src), DefaultEvalOptions()); err == nil {
				t.Fatalf("node case %q: expected error, got nil", name)
			}
		})

		t.Run("merge/"+name, func(t *testing.T) {
			src := `
def plan(root):
    a = node(id="a", base=root, goal="A", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
    b = node(id="b", base=root, goal="B", inputs=[], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0)
    return merge(
        id = "m1", base = root, candidates = [a, b], goal = "M", inputs = [],
        allow_write = ["a/**"], ` + expr + `,
        executor = "mock", oracle = cmd("true"), retries = 0,
    )
`
			if _, err := Eval("bad_merge.star", []byte(src), DefaultEvalOptions()); err == nil {
				t.Fatalf("merge case %q: expected error, got nil", name)
			}
		})
	}
}

func TestEvalJoinListAndTupleMatchVariadic(t *testing.T) {
	makePlan := func(joinExpr string) string {
		return `
def plan(root):
    a = node(
        id = "step-a",
        base = root,
        goal = "Build A",
        inputs = ["a/**"],
        allow_write = ["a/**"],
        executor = "mock",
        oracle = cmd("true"),
        retries = 0,
    )
    b = node(
        id = "step-b",
        base = root,
        goal = "Build B",
        inputs = ["b/**"],
        allow_write = ["b/**"],
        executor = "mock",
        oracle = cmd("true"),
        retries = 0,
    )
    branches = [a, b]
    return ` + joinExpr + `
`
	}

	opts := DefaultEvalOptions()

	t.Run("explicit id", func(t *testing.T) {
		gVariadic, err := Eval("plan.star", []byte(makePlan(`join(a, b, id="merge-ab")`)), opts)
		if err != nil {
			t.Fatalf("variadic Eval failed: %v", err)
		}
		gList, err := Eval("plan.star", []byte(makePlan(`join([a, b], id="merge-ab")`)), opts)
		if err != nil {
			t.Fatalf("list Eval failed: %v", err)
		}
		gVarList, err := Eval("plan.star", []byte(makePlan(`join(branches, id="merge-ab")`)), opts)
		if err != nil {
			t.Fatalf("list variable Eval failed: %v", err)
		}
		gTuple, err := Eval("plan.star", []byte(makePlan(`join((a, b), id="merge-ab")`)), opts)
		if err != nil {
			t.Fatalf("tuple Eval failed: %v", err)
		}

		for name, got := range map[string]*GraphIR{
			"list literal":  gList,
			"list variable": gVarList,
			"tuple literal": gTuple,
		} {
			if got.Digest != gVariadic.Digest {
				t.Errorf("%s digest = %q, want %q", name, got.Digest, gVariadic.Digest)
			}
			if !reflect.DeepEqual(got, gVariadic) {
				t.Errorf("%s GraphIR mismatch:\ngot:  %+v\nwant: %+v", name, got, gVariadic)
			}
		}
	})

	t.Run("default id", func(t *testing.T) {
		gVariadic, err := Eval("plan.star", []byte(makePlan(`join(a, b)`)), opts)
		if err != nil {
			t.Fatalf("variadic Eval failed: %v", err)
		}
		gList, err := Eval("plan.star", []byte(makePlan(`join([a, b])`)), opts)
		if err != nil {
			t.Fatalf("list Eval failed: %v", err)
		}
		gTuple, err := Eval("plan.star", []byte(makePlan(`join((a, b))`)), opts)
		if err != nil {
			t.Fatalf("tuple Eval failed: %v", err)
		}

		if gList.Digest != gVariadic.Digest || !reflect.DeepEqual(gList, gVariadic) {
			t.Fatalf("list default-id GraphIR/digest mismatch: got %+v, want %+v", gList, gVariadic)
		}
		if gTuple.Digest != gVariadic.Digest || !reflect.DeepEqual(gTuple, gVariadic) {
			t.Fatalf("tuple default-id GraphIR/digest mismatch: got %+v, want %+v", gTuple, gVariadic)
		}
	})
}

func TestEvalJoinRejectsInvalidShapes(t *testing.T) {
	cases := []struct {
		name         string
		joinExpr     string
		wantContains []string
	}{
		{
			name:         "empty list",
			joinExpr:     `join([])`,
			wantContains: []string{"join requires at least 2 snapshot arguments"},
		},
		{
			name:         "empty tuple",
			joinExpr:     `join(())`,
			wantContains: []string{"join requires at least 2 snapshot arguments"},
		},
		{
			name:         "single element list",
			joinExpr:     `join([a])`,
			wantContains: []string{"join requires at least 2 snapshot arguments"},
		},
		{
			name:         "single element tuple",
			joinExpr:     `join((a,))`,
			wantContains: []string{"join requires at least 2 snapshot arguments"},
		},
		{
			name:         "duplicate snapshot in list",
			joinExpr:     `join([a, a])`,
			wantContains: []string{`join received duplicate snapshot "a"`},
		},
		{
			name:         "duplicate snapshot in tuple",
			joinExpr:     `join((a, a))`,
			wantContains: []string{`join received duplicate snapshot "a"`},
		},
		{
			name:         "non-snapshot element in list",
			joinExpr:     `join([a, "x"])`,
			wantContains: []string{"join arguments must be snapshots", "got string"},
		},
		{
			name:         "non-snapshot element in tuple",
			joinExpr:     `join((a, "x"))`,
			wantContains: []string{"join arguments must be snapshots", "got string"},
		},
		{
			name:         "mixed list and snapshot",
			joinExpr:     `join([a, b], c)`,
			wantContains: []string{"join arguments must be snapshots", "got list"},
		},
		{
			name:         "mixed tuple and snapshot",
			joinExpr:     `join((a, b), c)`,
			wantContains: []string{"join arguments must be snapshots", "got tuple"},
		},
		{
			name:         "unknown keyword arg with list",
			joinExpr:     `join([a, b], name="x")`,
			wantContains: []string{"join only accepts optional keyword argument 'id'"},
		},
		{
			name:         "non-string id with list",
			joinExpr:     `join([a, b], id=123)`,
			wantContains: []string{"join id must be a string"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := `
def plan(root):
    a = node(id="a", base=root, goal="A", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
    b = node(id="b", base=root, goal="B", inputs=[], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0)
    c = node(id="c", base=root, goal="C", inputs=[], allow_write=["c/**"], executor="mock", oracle=cmd("true"), retries=0)
    return ` + tc.joinExpr + `
`
			_, err := Eval("bad_join.star", []byte(src), DefaultEvalOptions())
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.joinExpr)
			}
			for _, sub := range tc.wantContains {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error %q missing expected substring %q", err.Error(), sub)
				}
			}
		})
	}
}

func TestEvalStarlarkErrorFormattingAndBacktrace(t *testing.T) {
	t.Run("keyword after star args preserves filename line col", func(t *testing.T) {
		src := "def plan(root):\n" +
			"    a = node(id=\"a\", base=root, goal=\"A\", inputs=[], allow_write=[\"a/**\"], executor=\"mock\", oracle=cmd(\"true\"), retries=0)\n" +
			"    branches = [a]\n" +
			"    return join(*branches, id=\"x\")\n"

		_, err := Eval("plan.star", []byte(src), DefaultEvalOptions())
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !strings.HasPrefix(err.Error(), "starlark eval plan.star: ") {
			t.Errorf("expected prefix 'starlark eval plan.star: ', got %q", err.Error())
		}
		if !strings.Contains(err.Error(), "plan.star:4:28:") {
			t.Errorf("expected filename:line:col 'plan.star:4:28:' in %q", err.Error())
		}
		if !strings.Contains(err.Error(), "keyword argument may not follow *args") {
			t.Errorf("expected Starlark argument-order message in %q", err.Error())
		}
		var resolveErrs resolve.ErrorList
		if !errors.As(err, &resolveErrs) {
			t.Errorf("expected errors.As(err, &resolve.ErrorList) to be true, got %T", err)
		}
	})

	t.Run("syntax error preserves filename line col", func(t *testing.T) {
		src := "def plan(root):\n" +
			"    return = root\n"

		_, err := Eval("syntax.star", []byte(src), DefaultEvalOptions())
		if err == nil {
			t.Fatal("expected syntax error, got nil")
		}
		if !strings.HasPrefix(err.Error(), "starlark eval syntax.star: ") {
			t.Errorf("expected prefix 'starlark eval syntax.star: ', got %q", err.Error())
		}
		if !strings.Contains(err.Error(), "syntax.star:2:12:") {
			t.Errorf("expected filename:line:col 'syntax.star:2:12:' in %q", err.Error())
		}
		var syntaxErr syntax.Error
		if !errors.As(err, &syntaxErr) {
			t.Errorf("expected errors.As(err, &syntax.Error) to be true, got %T", err)
		}
	})

	t.Run("resolve error preserves filename line col", func(t *testing.T) {
		src := "def plan(root):\n" +
			"    return undefined_snap\n"

		_, err := Eval("resolve.star", []byte(src), DefaultEvalOptions())
		if err == nil {
			t.Fatal("expected resolve error, got nil")
		}
		if !strings.HasPrefix(err.Error(), "starlark eval resolve.star: ") {
			t.Errorf("expected prefix 'starlark eval resolve.star: ', got %q", err.Error())
		}
		if !strings.Contains(err.Error(), "resolve.star:2:") {
			t.Errorf("expected filename:line 'resolve.star:2:' in %q", err.Error())
		}
		var resolveErrs resolve.ErrorList
		if !errors.As(err, &resolveErrs) {
			t.Errorf("expected errors.As(err, &resolve.ErrorList) to be true, got %T", err)
		}
	})

	t.Run("runtime error in helper called from plan includes backtrace", func(t *testing.T) {
		src := "def inner_helper(snap):\n" +
			"    return join([snap])\n" +
			"\n" +
			"def outer_helper(snap):\n" +
			"    return inner_helper(snap)\n" +
			"\n" +
			"def plan(root):\n" +
			"    return outer_helper(root)\n"

		_, err := Eval("runtime.star", []byte(src), DefaultEvalOptions())
		if err == nil {
			t.Fatal("expected runtime error, got nil")
		}
		msg := err.Error()
		if !strings.HasPrefix(msg, "plan(root) failed: ") {
			t.Errorf("expected prefix 'plan(root) failed: ', got %q", msg)
		}
		for _, want := range []string{
			"Traceback (most recent call last):",
			"runtime.star:8:",
			"in plan",
			"runtime.star:5:",
			"in outer_helper",
			"runtime.star:2:",
			"in inner_helper",
			"join requires at least 2 snapshot arguments",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("expected error to contain %q, got:\n%s", want, msg)
			}
		}
		var evalErr *starlark.EvalError
		if !errors.As(err, &evalErr) {
			t.Errorf("expected errors.As(err, &evalErr) to be true, got %T", err)
		}
	})

	t.Run("top-level runtime error includes backtrace", func(t *testing.T) {
		src := "def boom():\n" +
			"    return 1 // 0\n" +
			"\n" +
			"X = boom()\n" +
			"\n" +
			"def plan(root):\n" +
			"    return root\n"

		_, err := Eval("toplevel.star", []byte(src), DefaultEvalOptions())
		if err == nil {
			t.Fatal("expected top-level runtime error, got nil")
		}
		msg := err.Error()
		if !strings.HasPrefix(msg, "starlark eval toplevel.star: ") {
			t.Errorf("expected prefix 'starlark eval toplevel.star: ', got %q", msg)
		}
		for _, want := range []string{
			"Traceback (most recent call last):",
			"toplevel.star:4:",
			"in <toplevel>",
			"toplevel.star:2:",
			"in boom",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("expected error to contain %q, got:\n%s", want, msg)
			}
		}
		var evalErr *starlark.EvalError
		if !errors.As(err, &evalErr) {
			t.Errorf("expected errors.As(err, &evalErr) to be true, got %T", err)
		}
	})
}
