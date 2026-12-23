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

func TestEvalModeImageAndNetworkDefaultsAndParsing(t *testing.T) {
	validDigest := strings.Repeat("a", 64)
	src := `
def plan(root):
    n_default = node(
        id = "n-default",
        base = root,
        goal = "Default isolated node",
        inputs = ["a/**"],
        allow_write = ["a/**"],
        executor = "claude",
        oracle = cmd("go test ./a/..."),
        retries = 1,
    )
    n_empty_mode = node(
        id = "n-empty-mode",
        base = root,
        goal = "Explicit empty mode normalizes to isolated",
        inputs = ["b/**"],
        allow_write = ["b/**"],
        executor = "claude",
        oracle = cmd("go test ./b/...", network = False),
        retries = 0,
        mode = "",
    )
    n_custom_img = node(
        id = "n-custom-img",
        base = root,
        goal = "Custom isolated image",
        inputs = ["c/**"],
        allow_write = ["c/**"],
        executor = "claude",
        oracle = cmd("curl -fsS https://example.com", network = True),
        retries = 0,
        mode = "isolated",
        image = "ghcr.io/org/cart-sandbox:v1.2.3@sha256:` + validDigest + `",
    )
    n_host = node(
        id = "n-host",
        base = root,
        goal = "Unisolated host node",
        inputs = ["d/**"],
        allow_write = ["d/**"],
        executor = "agy",
        oracle = all_of(cmd("go vet ./..."), cmd("go test ./...", network = True)),
        retries = 0,
        mode = "unisolated",
    )
    joined = join(n_default, n_empty_mode, id = "join-ab")
    gated = gate(id = "gate-ab", base = joined, prompt = "Review")
    m_default = merge(
        id = "m-default",
        base = gated,
        candidates = [n_custom_img, n_host],
        goal = "Default isolated merge",
        inputs = ["c/**", "d/**"],
        allow_write = ["c/**", "d/**"],
        executor = "claude",
        oracle = cmd("go test ./..."),
        retries = 1,
        image = "localhost:5000/team/my-go:1.27",
    )
    return merge(
        id = "m-host",
        base = gated,
        candidates = [m_default, n_host],
        goal = "Unisolated host merge",
        inputs = ["c/**", "d/**"],
        allow_write = ["c/**", "d/**"],
        executor = "claude",
        oracle = cmd("go test ./..."),
        retries = 0,
        mode = "unisolated",
    )
`
	g, err := Eval("modes.star", []byte(src), DefaultEvalOptions())
	if err != nil {
		t.Fatalf("Eval failed: %v", err)
	}

	if got := g.Nodes["n-default"].Mode; got != ModeIsolated {
		t.Errorf("n-default.Mode = %q, want %q", got, ModeIsolated)
	}
	if got := g.Nodes["n-default"].Image; got != "" {
		t.Errorf("n-default.Image = %q, want empty", got)
	}
	if g.Nodes["n-default"].Oracle.Network {
		t.Errorf("n-default.Oracle.Network = true, want false")
	}

	if got := g.Nodes["n-empty-mode"].Mode; got != ModeIsolated {
		t.Errorf("n-empty-mode.Mode = %q, want %q", got, ModeIsolated)
	}
	if g.Nodes["n-empty-mode"].Oracle.Network {
		t.Errorf("n-empty-mode.Oracle.Network = true, want false")
	}

	if got := g.Nodes["n-custom-img"].Mode; got != ModeIsolated {
		t.Errorf("n-custom-img.Mode = %q, want %q", got, ModeIsolated)
	}
	wantImg := "ghcr.io/org/cart-sandbox:v1.2.3@sha256:" + validDigest
	if got := g.Nodes["n-custom-img"].Image; got != wantImg {
		t.Errorf("n-custom-img.Image = %q, want %q", got, wantImg)
	}
	if !g.Nodes["n-custom-img"].Oracle.Network {
		t.Errorf("n-custom-img.Oracle.Network = false, want true")
	}

	if got := g.Nodes["n-host"].Mode; got != ModeUnisolated {
		t.Errorf("n-host.Mode = %q, want %q", got, ModeUnisolated)
	}
	hostOracle := g.Nodes["n-host"].Oracle
	if hostOracle.Kind != OracleAllOf || len(hostOracle.Children) != 2 {
		t.Fatalf("n-host.Oracle = %+v, want all_of with 2 children", hostOracle)
	}
	if hostOracle.Children[0].Network {
		t.Errorf("n-host.Oracle.Children[0].Network = true, want false")
	}
	if !hostOracle.Children[1].Network {
		t.Errorf("n-host.Oracle.Children[1].Network = false, want true")
	}

	if got := g.Nodes["join-ab"].Mode; got != "" {
		t.Errorf("join-ab.Mode = %q, want empty", got)
	}
	if got := g.Nodes["join-ab"].Image; got != "" {
		t.Errorf("join-ab.Image = %q, want empty", got)
	}
	if got := g.Nodes["gate-ab"].Mode; got != "" {
		t.Errorf("gate-ab.Mode = %q, want empty", got)
	}
	if got := g.Nodes["gate-ab"].Image; got != "" {
		t.Errorf("gate-ab.Image = %q, want empty", got)
	}

	if got := g.Nodes["m-default"].Mode; got != ModeIsolated {
		t.Errorf("m-default.Mode = %q, want %q", got, ModeIsolated)
	}
	if got := g.Nodes["m-default"].Image; got != "localhost:5000/team/my-go:1.27" {
		t.Errorf("m-default.Image = %q, want %q", got, "localhost:5000/team/my-go:1.27")
	}
	if got := g.Nodes["m-host"].Mode; got != ModeUnisolated {
		t.Errorf("m-host.Mode = %q, want %q", got, ModeUnisolated)
	}
}

func TestEvalValidImageRefs(t *testing.T) {
	hex64 := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	validRefs := []string{
		"cart-sandbox:local",
		"my-go:1.27",
		"debian:bookworm-slim",
		"ubuntu",
		"library/ubuntu:24.04",
		"localhost/cart-sandbox",
		"localhost:5000/cart-sandbox:local",
		"127.0.0.1:5000/org/app:v1_2-rc.3",
		"ghcr.io/my-org/sub_ns/cart-sandbox:v1.0.0",
		"gcr.io/my-project/image@sha256:" + hex64,
		"registry.example.com:8443/team/app:1.0@sha256:" + hex64,
		"org/a.b_c--d__e:_tag",
	}
	for _, ref := range validRefs {
		t.Run(ref, func(t *testing.T) {
			if err := validateImageRef(ref); err != nil {
				t.Fatalf("validateImageRef(%q) unexpected error: %v", ref, err)
			}
		})
	}
}

func TestEvalRejectsInvalidModeAndImage(t *testing.T) {
	hex64 := strings.Repeat("a", 64)
	upperHex64 := strings.Repeat("A", 64)

	t.Run("validateImageRef rejects empty", func(t *testing.T) {
		if err := validateImageRef(""); err == nil {
			t.Fatal("expected validateImageRef(\"\") to fail")
		}
	})

	nodeAndMergeCases := []struct {
		name         string
		extraArgs    string
		wantNodeErr  string
		wantMergeErr string
	}{
		{
			name:         "invalid mode value",
			extraArgs:    `mode = "sandbox"`,
			wantNodeErr:  `node "n1": invalid mode "sandbox" (expected "isolated" or "unisolated")`,
			wantMergeErr: `merge "m1": invalid mode "sandbox" (expected "isolated" or "unisolated")`,
		},
		{
			name:         "invalid mode uppercase",
			extraArgs:    `mode = "ISOLATED"`,
			wantNodeErr:  `node "n1": invalid mode "ISOLATED" (expected "isolated" or "unisolated")`,
			wantMergeErr: `merge "m1": invalid mode "ISOLATED" (expected "isolated" or "unisolated")`,
		},
		{
			name:         "non-string mode",
			extraArgs:    `mode = 123`,
			wantNodeErr:  `for parameter "mode"`,
			wantMergeErr: `for parameter "mode"`,
		},
		{
			name:         "image forbidden when unisolated",
			extraArgs:    `mode = "unisolated", image = "cart-sandbox:local"`,
			wantNodeErr:  `node "n1": image "cart-sandbox:local" cannot be set when mode="unisolated"`,
			wantMergeErr: `merge "m1": image "cart-sandbox:local" cannot be set when mode="unisolated"`,
		},
		{
			name:         "image leading dash",
			extraArgs:    `image = "--privileged"`,
			wantNodeErr:  `must not start with '-'`,
			wantMergeErr: `must not start with '-'`,
		},
		{
			name:         "image leading whitespace",
			extraArgs:    `image = " cart-sandbox:local"`,
			wantNodeErr:  `contains whitespace`,
			wantMergeErr: `contains whitespace`,
		},
		{
			name:         "image trailing whitespace",
			extraArgs:    `image = "cart-sandbox:local "`,
			wantNodeErr:  `contains whitespace`,
			wantMergeErr: `contains whitespace`,
		},
		{
			name:         "image inner space",
			extraArgs:    `image = "cart sandbox:local"`,
			wantNodeErr:  `contains whitespace`,
			wantMergeErr: `contains whitespace`,
		},
		{
			name:         "image tab control char",
			extraArgs:    `image = "cart\tsandbox:local"`,
			wantNodeErr:  `contains control character`,
			wantMergeErr: `contains control character`,
		},
		{
			name:         "image newline control char",
			extraArgs:    `image = "cart\nsandbox:local"`,
			wantNodeErr:  `contains control character`,
			wantMergeErr: `contains control character`,
		},
		{
			name:         "image NUL byte",
			extraArgs:    `image = "cart\x00sandbox:local"`,
			wantNodeErr:  `contains control character`,
			wantMergeErr: `contains control character`,
		},
		{
			name:         "image ESC control char",
			extraArgs:    `image = "cart\x1bsandbox:local"`,
			wantNodeErr:  `contains control character`,
			wantMergeErr: `contains control character`,
		},
		{
			name:         "image shell semicolon",
			extraArgs:    `image = "img:1;rm"`,
			wantNodeErr:  `forbidden shell character`,
			wantMergeErr: `forbidden shell character`,
		},
		{
			name:         "image shell pipe",
			extraArgs:    `image = "img:1|cat"`,
			wantNodeErr:  `forbidden shell character`,
			wantMergeErr: `forbidden shell character`,
		},
		{
			name:         "image shell ampersand",
			extraArgs:    `image = "img:1&id"`,
			wantNodeErr:  `forbidden shell character`,
			wantMergeErr: `forbidden shell character`,
		},
		{
			name:         "image shell dollar",
			extraArgs:    `image = "img:$(id)"`,
			wantNodeErr:  `forbidden shell character`,
			wantMergeErr: `forbidden shell character`,
		},
		{
			name:         "image shell backtick",
			extraArgs:    "image = \"img:`id`\"",
			wantNodeErr:  `forbidden shell character`,
			wantMergeErr: `forbidden shell character`,
		},
		{
			name:         "image shell single quote",
			extraArgs:    `image = "img:'a'"`,
			wantNodeErr:  `forbidden shell character`,
			wantMergeErr: `forbidden shell character`,
		},
		{
			name:         "image shell double quote",
			extraArgs:    `image = 'img:"a"'`,
			wantNodeErr:  `forbidden shell character`,
			wantMergeErr: `forbidden shell character`,
		},
		{
			name:         "image empty tag",
			extraArgs:    `image = "cart-sandbox:"`,
			wantNodeErr:  `invalid tag`,
			wantMergeErr: `invalid tag`,
		},
		{
			name:         "image tag leading dot",
			extraArgs:    `image = "cart-sandbox:.hidden"`,
			wantNodeErr:  `invalid tag`,
			wantMergeErr: `invalid tag`,
		},
		{
			name:         "image tag leading dash",
			extraArgs:    `image = "cart-sandbox:-bad"`,
			wantNodeErr:  `invalid tag`,
			wantMergeErr: `invalid tag`,
		},
		{
			name:         "image tag too long",
			extraArgs:    `image = "cart-sandbox:` + strings.Repeat("a", 129) + `"`,
			wantNodeErr:  `invalid tag`,
			wantMergeErr: `invalid tag`,
		},
		{
			name:         "image extra colon",
			extraArgs:    `image = "cart-sandbox:tag:extra"`,
			wantNodeErr:  `invalid repository segment`,
			wantMergeErr: `invalid repository segment`,
		},
		{
			name:         "image short sha256 digest",
			extraArgs:    `image = "cart-sandbox@sha256:deadbeef"`,
			wantNodeErr:  `invalid digest`,
			wantMergeErr: `invalid digest`,
		},
		{
			name:         "image non-sha256 digest",
			extraArgs:    `image = "cart-sandbox@sha512:` + hex64 + hex64 + `"`,
			wantNodeErr:  `invalid digest`,
			wantMergeErr: `invalid digest`,
		},
		{
			name:         "image uppercase sha256 digest",
			extraArgs:    `image = "cart-sandbox@sha256:` + upperHex64 + `"`,
			wantNodeErr:  `invalid digest`,
			wantMergeErr: `invalid digest`,
		},
		{
			name:         "image digest only",
			extraArgs:    `image = "@sha256:` + hex64 + `"`,
			wantNodeErr:  `missing image name`,
			wantMergeErr: `missing image name`,
		},
		{
			name:         "image leading slash",
			extraArgs:    `image = "/cart-sandbox:local"`,
			wantNodeErr:  `invalid repository name`,
			wantMergeErr: `invalid repository name`,
		},
		{
			name:         "image double slash",
			extraArgs:    `image = "org//cart-sandbox:local"`,
			wantNodeErr:  `invalid repository name`,
			wantMergeErr: `invalid repository name`,
		},
		{
			name:         "image uppercase repository path",
			extraArgs:    `image = "MyOrg/cart-sandbox:local"`,
			wantNodeErr:  `invalid repository segment`,
			wantMergeErr: `invalid repository segment`,
		},
		{
			name:         "image double dot in path",
			extraArgs:    `image = "cart..sandbox:local"`,
			wantNodeErr:  `invalid repository segment`,
			wantMergeErr: `invalid repository segment`,
		},
		{
			name:         "image invalid registry port",
			extraArgs:    `image = "localhost:99999/cart-sandbox:local"`,
			wantNodeErr:  `invalid registry port`,
			wantMergeErr: `invalid registry port`,
		},
		{
			name:         "image non-numeric registry port",
			extraArgs:    `image = "localhost:abc/cart-sandbox:local"`,
			wantNodeErr:  `invalid registry port`,
			wantMergeErr: `invalid registry port`,
		},
	}

	for _, tc := range nodeAndMergeCases {
		t.Run("node/"+tc.name, func(t *testing.T) {
			src := `
def plan(root):
    return node(
        id = "n1", base = root, goal = "A", inputs = [],
        allow_write = ["a/**"], executor = "mock", oracle = cmd("true"),
        retries = 0, ` + tc.extraArgs + `,
    )
`
			_, err := Eval("bad_node.star", []byte(src), DefaultEvalOptions())
			if err == nil {
				t.Fatalf("expected error for node %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantNodeErr) {
				t.Errorf("error %q missing expected substring %q", err.Error(), tc.wantNodeErr)
			}
		})

		t.Run("merge/"+tc.name, func(t *testing.T) {
			src := `
def plan(root):
    a = node(id="a", base=root, goal="A", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
    b = node(id="b", base=root, goal="B", inputs=[], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0)
    return merge(
        id = "m1", base = root, candidates = [a, b], goal = "M", inputs = [],
        allow_write = ["a/**"], executor = "mock", oracle = cmd("true"),
        retries = 0, ` + tc.extraArgs + `,
    )
`
			_, err := Eval("bad_merge.star", []byte(src), DefaultEvalOptions())
			if err == nil {
				t.Fatalf("expected error for merge %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantMergeErr) {
				t.Errorf("error %q missing expected substring %q", err.Error(), tc.wantMergeErr)
			}
		})
	}
}

func TestEvalJoinAndGateRejectModeAndImage(t *testing.T) {
	cases := map[string]string{
		"join with mode": `
def plan(root):
    a = node(id="a", base=root, goal="A", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
    b = node(id="b", base=root, goal="B", inputs=[], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0)
    return join(a, b, mode="unisolated")
`,
		"join with image": `
def plan(root):
    a = node(id="a", base=root, goal="A", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
    b = node(id="b", base=root, goal="B", inputs=[], allow_write=["b/**"], executor="mock", oracle=cmd("true"), retries=0)
    return join(a, b, image="cart-sandbox:local")
`,
		"gate with mode": `
def plan(root):
    return gate(id="g1", base=root, prompt="Review", mode="unisolated")
`,
		"gate with image": `
def plan(root):
    return gate(id="g1", base=root, prompt="Review", image="cart-sandbox:local")
`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Eval(name+".star", []byte(src), DefaultEvalOptions()); err == nil {
				t.Fatalf("case %q: expected error, got nil", name)
			}
		})
	}
}

func TestEvalRejectsHermeticWithNetworkEnabledCmd(t *testing.T) {
	cases := map[string]string{
		"direct hermetic(cmd(..., network=True))": `
def plan(root):
    return node(
        id = "n1", base = root, goal = "A", inputs = [], allow_write = ["a/**"],
        executor = "mock", oracle = hermetic(cmd("curl https://example.com", network = True)), retries = 0,
    )
`,
		"nested in all_of": `
def plan(root):
    return node(
        id = "n1", base = root, goal = "A", inputs = [], allow_write = ["a/**"],
        executor = "mock", oracle = hermetic(all_of(cmd("a"), cmd("b", network = True))), retries = 0,
    )
`,
		"deeply nested in all_of": `
def plan(root):
    return node(
        id = "n1", base = root, goal = "A", inputs = [], allow_write = ["a/**"],
        executor = "mock", oracle = hermetic(all_of(cmd("a"), all_of(cmd("b"), cmd("c", network = True)))), retries = 0,
    )
`,
	}
	const wantErr = "hermetic() cannot wrap a network-enabled cmd(..., network=True) oracle"
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Eval("hermetic_net.star", []byte(src), DefaultEvalOptions())
			if err == nil {
				t.Fatalf("case %q: expected error, got nil", name)
			}
			if !strings.Contains(err.Error(), wantErr) {
				t.Errorf("case %q: error %q missing %q", name, err.Error(), wantErr)
			}
		})
	}
}

func TestEvalDigestChangesOnModeImageAndNetwork(t *testing.T) {
	evalOne := func(t *testing.T, extraNodeArgs, oracleExpr, extraMergeArgs string) string {
		t.Helper()
		src := `
def plan(root):
    a = node(
        id = "a", base = root, goal = "A", inputs = ["a/**"], allow_write = ["a/**"],
        executor = "mock", oracle = ` + oracleExpr + `, retries = 0` + extraNodeArgs + `,
    )
    b = node(
        id = "b", base = root, goal = "B", inputs = ["b/**"], allow_write = ["b/**"],
        executor = "mock", oracle = cmd("true"), retries = 0,
    )
    return merge(
        id = "m", base = root, candidates = [a, b], goal = "M", inputs = ["a/**", "b/**"],
        allow_write = ["a/**", "b/**"], executor = "mock", oracle = cmd("true"), retries = 0` + extraMergeArgs + `,
    )
`
		g, err := Eval("digest.star", []byte(src), DefaultEvalOptions())
		if err != nil {
			t.Fatalf("Eval failed: %v", err)
		}
		return g.Digest
	}

	base := evalOne(t, "", `cmd("go test ./...")`, "")
	explicitIsolated := evalOne(t, `, mode = "isolated"`, `cmd("go test ./...")`, `, mode = "isolated"`)
	emptyMode := evalOne(t, `, mode = ""`, `cmd("go test ./...", network = False)`, `, mode = ""`)
	if base != explicitIsolated || base != emptyMode {
		t.Fatalf("omitted/empty/explicit isolated mode should produce identical digests: base=%q explicit=%q empty=%q", base, explicitIsolated, emptyMode)
	}

	nodeUnisolated := evalOne(t, `, mode = "unisolated"`, `cmd("go test ./...")`, "")
	if nodeUnisolated == base {
		t.Fatalf("changing node mode to unisolated did not change GraphIR.Digest")
	}

	mergeUnisolated := evalOne(t, "", `cmd("go test ./...")`, `, mode = "unisolated"`)
	if mergeUnisolated == base {
		t.Fatalf("changing merge mode to unisolated did not change GraphIR.Digest")
	}

	nodeImage1 := evalOne(t, `, image = "my-go:1.27"`, `cmd("go test ./...")`, "")
	nodeImage2 := evalOne(t, `, image = "my-go:1.28"`, `cmd("go test ./...")`, "")
	if nodeImage1 == base || nodeImage2 == base || nodeImage1 == nodeImage2 {
		t.Fatalf("changing node image did not produce distinct digests: base=%q img1=%q img2=%q", base, nodeImage1, nodeImage2)
	}

	mergeImage := evalOne(t, "", `cmd("go test ./...")`, `, image = "my-go:1.27"`)
	if mergeImage == base {
		t.Fatalf("changing merge image did not change GraphIR.Digest")
	}

	networkTrue := evalOne(t, "", `cmd("go test ./...", network = True)`, "")
	if networkTrue == base {
		t.Fatalf("changing cmd network=True did not change GraphIR.Digest")
	}

	allOfNoNet := evalOne(t, "", `all_of(cmd("go vet ./..."), cmd("go test ./..."))`, "")
	allOfNet := evalOne(t, "", `all_of(cmd("go vet ./..."), cmd("go test ./...", network = True))`, "")
	if allOfNoNet == allOfNet {
		t.Fatalf("changing nested all_of cmd network=True did not change GraphIR.Digest")
	}
}

func TestEvalPreviewModeImageAndHostTag(t *testing.T) {
	src := `
def plan(root):
    build = node(
        id = "build",
        base = root,
        goal = "Build default isolated",
        inputs = ["cartd/**"],
        allow_write = ["cartd/**"],
        executor = "claude",
        oracle = cmd("go test ./..."),
        retries = 1,
    )
    custom = node(
        id = "custom",
        base = root,
        goal = "Build custom image",
        inputs = ["pkg/**"],
        allow_write = ["pkg/**"],
        executor = "claude",
        oracle = cmd("go test ./..."),
        retries = 1,
        image = "my-go:1.27",
    )
    quick = node(
        id = "quick",
        base = root,
        goal = "Quick host edit",
        inputs = ["README.md"],
        allow_write = ["README.md"],
        executor = "claude",
        oracle = cmd("true"),
        retries = 0,
        mode = "unisolated",
    )
    joined = join(build, custom, id = "join-bc")
    gated = gate(id = "review", base = joined, prompt = "Approve")
    m_iso = merge(
        id = "merge-iso",
        base = gated,
        candidates = [build, custom],
        goal = "Merge isolated",
        inputs = ["cartd/**"],
        allow_write = ["cartd/**"],
        executor = "claude",
        oracle = cmd("go test ./..."),
        retries = 1,
        image = "my-go:1.27",
    )
    return merge(
        id = "merge-host",
        base = gated,
        candidates = [m_iso, quick],
        goal = "Merge on host",
        inputs = ["README.md"],
        allow_write = ["README.md"],
        executor = "claude",
        oracle = cmd("true"),
        retries = 0,
        mode = "unisolated",
    )
`
	g, err := Eval("preview_modes.star", []byte(src), DefaultEvalOptions())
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

	wantBuild := "  [node]  build (after: root) mode=isolated executor=claude retries=1 allow_write=[cartd/**]"
	if got := findLine("[node]  build "); got != wantBuild {
		t.Errorf("build preview line:\ngot:  %q\nwant: %q", got, wantBuild)
	}

	wantCustom := "  [node]  custom (after: root) mode=isolated image=my-go:1.27 executor=claude retries=1 allow_write=[pkg/**]"
	if got := findLine("[node]  custom "); got != wantCustom {
		t.Errorf("custom preview line:\ngot:  %q\nwant: %q", got, wantCustom)
	}

	wantQuick := "  [node]  quick (after: root) mode=unisolated [HOST] executor=claude retries=0 allow_write=[README.md]"
	if got := findLine("[node]  quick "); got != wantQuick {
		t.Errorf("quick preview line:\ngot:  %q\nwant: %q", got, wantQuick)
	}

	wantMergeIso := "  [merge] merge-iso (base: review, candidates: build,custom) mode=isolated image=my-go:1.27 executor=claude retries=1 allow_write=[cartd/**]"
	if got := findLine("[merge] merge-iso "); got != wantMergeIso {
		t.Errorf("merge-iso preview line:\ngot:  %q\nwant: %q", got, wantMergeIso)
	}

	wantMergeHost := "  [merge] merge-host (base: review, candidates: merge-iso,quick) mode=unisolated [HOST] executor=claude retries=0 allow_write=[README.md]"
	if got := findLine("[merge] merge-host "); got != wantMergeHost {
		t.Errorf("merge-host preview line:\ngot:  %q\nwant: %q", got, wantMergeHost)
	}

	joinLine := findLine("[join]  join-bc ")
	if strings.Contains(joinLine, "mode=") || strings.Contains(joinLine, "image=") || strings.Contains(joinLine, "[HOST]") {
		t.Errorf("join line should not include mode/image/[HOST]: %q", joinLine)
	}

	gateLine := findLine("[gate]  review ")
	if strings.Contains(gateLine, "mode=") || strings.Contains(gateLine, "image=") || strings.Contains(gateLine, "[HOST]") {
		t.Errorf("gate line should not include mode/image/[HOST]: %q", gateLine)
	}
}

func TestEvalPositionalBackwardsCompatAndInvalidCmdNetworkType(t *testing.T) {
	posSrc := `
def plan(root):
    a = node("a", root, "A", ["a/**"], ["a/**"], "mock", cmd("true"), 1, [])
    b = node("b", root, "B", ["b/**"], ["b/**"], "mock", cmd("true"), 0)
    return merge("m", root, [a, b], "M", ["a/**", "b/**"], ["a/**", "b/**"], "mock", cmd("true"), 0, [])
`
	g, err := Eval("positional.star", []byte(posSrc), DefaultEvalOptions())
	if err != nil {
		t.Fatalf("positional Eval failed: %v", err)
	}
	for _, id := range []string{"a", "b", "m"} {
		if g.Nodes[id].Mode != ModeIsolated {
			t.Errorf("%s.Mode = %q, want %q", id, g.Nodes[id].Mode, ModeIsolated)
		}
		if g.Nodes[id].Image != "" {
			t.Errorf("%s.Image = %q, want empty", id, g.Nodes[id].Image)
		}
	}

	badNetSrc := `
def plan(root):
    return node(id="n1", base=root, goal="A", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true", network="yes"))
`
	if _, err := Eval("bad_net.star", []byte(badNetSrc), DefaultEvalOptions()); err == nil {
		t.Fatal("expected non-bool network arg on cmd() to fail")
	}
}

func TestExecutionModeIsValid(t *testing.T) {
	cases := []struct {
		mode ExecutionMode
		want bool
	}{
		{mode: ModeIsolated, want: true},
		{mode: ModeUnisolated, want: true},
		{mode: "", want: false},
		{mode: ExecutionMode("bogus"), want: false},
	}
	for _, tc := range cases {
		if got := tc.mode.IsValid(); got != tc.want {
			t.Errorf("ExecutionMode(%q).IsValid() = %v, want %v", tc.mode, got, tc.want)
		}
	}
}

func TestGraphIRValidateExecutionModes(t *testing.T) {
	t.Run("accepts explicit isolated/unisolated nodes and empty-mode join/gate", func(t *testing.T) {
		g := &GraphIR{
			RootID:   RootSnapshotID,
			TargetID: "m1",
			Order:    []string{"n-iso", "n-host", "j1", "g1", "m1"},
			Nodes: map[string]NodeIR{
				"n-iso":  {ID: "n-iso", Kind: KindNode, BaseID: RootSnapshotID, Mode: ModeIsolated},
				"n-host": {ID: "n-host", Kind: KindNode, BaseID: RootSnapshotID, Mode: ModeUnisolated},
				"j1":     {ID: "j1", Kind: KindJoin, ParentIDs: []string{"n-iso", "n-host"}, Mode: ""},
				"g1":     {ID: "g1", Kind: KindGate, BaseID: "j1", Prompt: "Review", Mode: ""},
				"m1":     {ID: "m1", Kind: KindMerge, BaseID: "g1", CandidateIDs: []string{"n-iso", "n-host"}, Mode: ModeIsolated},
			},
		}
		if err := g.ValidateExecutionModes(); err != nil {
			t.Fatalf("ValidateExecutionModes() unexpected error: %v", err)
		}
	})

	t.Run("rejects empty and bogus modes on node and merge in deterministic Order", func(t *testing.T) {
		g := &GraphIR{
			RootID:   RootSnapshotID,
			TargetID: "m-bogus",
			Order:    []string{"z-empty", "j1", "a-bogus", "g1", "m-empty", "m-bogus"},
			Nodes: map[string]NodeIR{
				"z-empty": {ID: "z-empty", Kind: KindNode, BaseID: RootSnapshotID, Mode: ""},
				"j1":      {ID: "j1", Kind: KindJoin, ParentIDs: []string{"z-empty", "a-bogus"}, Mode: ""},
				"a-bogus": {ID: "a-bogus", Kind: KindNode, BaseID: RootSnapshotID, Mode: ExecutionMode("bogus")},
				"g1":      {ID: "g1", Kind: KindGate, BaseID: "j1", Prompt: "Review", Mode: ""},
				"m-empty": {ID: "m-empty", Kind: KindMerge, BaseID: "g1", CandidateIDs: []string{"z-empty", "a-bogus"}, Mode: ""},
				"m-bogus": {ID: "m-bogus", Kind: KindMerge, BaseID: "g1", CandidateIDs: []string{"m-empty", "a-bogus"}, Mode: ExecutionMode("bogus")},
			},
		}
		err := g.ValidateExecutionModes()
		if err == nil {
			t.Fatal("ValidateExecutionModes() expected error, got nil")
		}
		want := `execution mode validation failed: node(s) [z-empty (mode=""), a-bogus (mode="bogus"), m-empty (mode=""), m-bogus (mode="bogus")] have unspecified or invalid execution mode (expected "isolated" or "unisolated")`
		if err.Error() != want {
			t.Fatalf("ValidateExecutionModes() error:\ngot:  %q\nwant: %q", err.Error(), want)
		}
	})

	t.Run("rejects single invalid merge node", func(t *testing.T) {
		g := &GraphIR{
			RootID:   RootSnapshotID,
			TargetID: "m1",
			Order:    []string{"n1", "m1"},
			Nodes: map[string]NodeIR{
				"n1": {ID: "n1", Kind: KindNode, BaseID: RootSnapshotID, Mode: ModeIsolated},
				"m1": {ID: "m1", Kind: KindMerge, BaseID: "n1", CandidateIDs: []string{"n1"}, Mode: ""},
			},
		}
		err := g.ValidateExecutionModes()
		if err == nil {
			t.Fatal("ValidateExecutionModes() expected error, got nil")
		}
		want := `execution mode validation failed: node(s) [m1 (mode="")] have unspecified or invalid execution mode (expected "isolated" or "unisolated")`
		if err.Error() != want {
			t.Fatalf("ValidateExecutionModes() error:\ngot:  %q\nwant: %q", err.Error(), want)
		}
	})
}

func TestGraphIRPreviewUnspecifiedAndUnrecognizedModes(t *testing.T) {
	g := &GraphIR{
		Digest:   "deadbeef",
		RootID:   RootSnapshotID,
		TargetID: "m-bogus",
		Order:    []string{"n-unspec", "n-unspec-img", "n-bogus", "n-bogus-img", "m-unspec", "m-bogus"},
		Nodes: map[string]NodeIR{
			"n-unspec": {
				ID:         "n-unspec",
				Kind:       KindNode,
				BaseID:     RootSnapshotID,
				Executor:   "claude",
				AllowWrite: []string{"a/**"},
				Mode:       "",
			},
			"n-unspec-img": {
				ID:         "n-unspec-img",
				Kind:       KindNode,
				BaseID:     RootSnapshotID,
				Executor:   "claude",
				AllowWrite: []string{"b/**"},
				Mode:       "",
				Image:      "my-go:1.27",
			},
			"n-bogus": {
				ID:         "n-bogus",
				Kind:       KindNode,
				BaseID:     RootSnapshotID,
				Executor:   "claude",
				AllowWrite: []string{"c/**"},
				Mode:       ExecutionMode("bogus"),
			},
			"n-bogus-img": {
				ID:         "n-bogus-img",
				Kind:       KindNode,
				BaseID:     RootSnapshotID,
				Executor:   "claude",
				AllowWrite: []string{"d/**"},
				Mode:       ExecutionMode("bogus"),
				Image:      "custom:latest",
			},
			"m-unspec": {
				ID:           "m-unspec",
				Kind:         KindMerge,
				BaseID:       RootSnapshotID,
				CandidateIDs: []string{"n-unspec", "n-bogus"},
				Executor:     "claude",
				AllowWrite:   []string{"a/**"},
				Mode:         "",
			},
			"m-bogus": {
				ID:           "m-bogus",
				Kind:         KindMerge,
				BaseID:       RootSnapshotID,
				CandidateIDs: []string{"m-unspec", "n-bogus-img"},
				Executor:     "claude",
				AllowWrite:   []string{"d/**"},
				Mode:         ExecutionMode("weird"),
				Image:        "img:1",
			},
		},
	}

	preview := g.Preview()
	if strings.Contains(preview, "mode=isolated") {
		t.Fatalf("Preview() must NOT contain mode=isolated for unspecified/unrecognized modes:\n%s", preview)
	}

	lines := strings.Split(preview, "\n")
	findLine := func(needle string) string {
		t.Helper()
		for _, line := range lines {
			if strings.Contains(line, needle) {
				return line
			}
		}
		t.Fatalf("preview missing line containing %q:\n%s", needle, preview)
		return ""
	}

	checks := []struct {
		needle string
		want   string
	}{
		{
			needle: "[node]  n-unspec ",
			want:   "  [node]  n-unspec (after: root) mode=unspecified executor=claude retries=0 allow_write=[a/**]",
		},
		{
			needle: "[node]  n-unspec-img ",
			want:   "  [node]  n-unspec-img (after: root) mode=unspecified image=my-go:1.27 executor=claude retries=0 allow_write=[b/**]",
		},
		{
			needle: "[node]  n-bogus ",
			want:   "  [node]  n-bogus (after: root) mode=bogus executor=claude retries=0 allow_write=[c/**]",
		},
		{
			needle: "[node]  n-bogus-img ",
			want:   "  [node]  n-bogus-img (after: root) mode=bogus image=custom:latest executor=claude retries=0 allow_write=[d/**]",
		},
		{
			needle: "[merge] m-unspec ",
			want:   "  [merge] m-unspec (base: root, candidates: n-unspec,n-bogus) mode=unspecified executor=claude retries=0 allow_write=[a/**]",
		},
		{
			needle: "[merge] m-bogus ",
			want:   "  [merge] m-bogus (base: root, candidates: m-unspec,n-bogus-img) mode=weird image=img:1 executor=claude retries=0 allow_write=[d/**]",
		},
	}
	for _, tc := range checks {
		if got := findLine(tc.needle); got != tc.want {
			t.Errorf("preview line for %q:\ngot:  %q\nwant: %q", tc.needle, got, tc.want)
		}
	}
}
