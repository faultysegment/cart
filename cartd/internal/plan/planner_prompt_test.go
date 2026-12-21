package plan

import (
	"strings"
	"testing"

	"github.com/faultysegment/cart/cartd/internal/adr"
)

func TestBuildPlannerPromptContainsDSLSpecHarnessesAndGoal(t *testing.T) {
	p := BuildPlannerPrompt("", "Add README.md", []string{"claude", "agy", "mock", "agy"})
	for _, want := range []string{
		"plan.star",
		"def plan(root):",
		"node(",
		"join(snapA, snapB, ..., id=...)",
		"join([snapA, snapB, ...], id=...)",
		"join(branches, id=...)",
		"forbids keyword arguments after `*args`",
		"never write `fn(*items, id=...)`",
		"merge(",
		"gate(",
		"cmd(",
		"hermetic(",
		"all_of(",
		"allow_write",
		"agy, claude, mock",
		"Add README.md",
		"`cart eval plan.star`",
		"syntax, evaluation, or graph",
		"exit code 0",
		"cart tui",
		"cart run",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("planner prompt missing %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "When done, tell the user they can exit") {
		t.Fatalf("planner prompt should replace old unvalidated final instruction:\n%s", p)
	}

	pCustom := BuildPlannerPrompt("plans/auth.star", "", []string{"agy"})
	for _, want := range []string{
		"`plans/auth.star`",
		"`cart eval plans/auth.star`",
		"Only after `cart eval plans/auth.star` passes",
	} {
		if !strings.Contains(pCustom, want) {
			t.Fatalf("expected custom plan path and validation instruction %q in prompt:\n%s", want, pCustom)
		}
	}
	if strings.Contains(pCustom, "`cart eval plan.star`") {
		t.Fatalf("custom plan prompt should not reference default `cart eval plan.star`:\n%s", pCustom)
	}

	pSpaces := BuildPlannerPrompt("plans/my plan.star", "", []string{"agy"})
	for _, want := range []string{
		"`plans/my plan.star`",
		"`cart eval 'plans/my plan.star'`",
		"Only after `cart eval 'plans/my plan.star'` passes",
	} {
		if !strings.Contains(pSpaces, want) {
			t.Fatalf("expected shell-quoted custom plan path %q in prompt:\n%s", want, pSpaces)
		}
	}
}

func TestBuildAnalysisPromptDefaultsCustomPathGoalAndGrillRules(t *testing.T) {
	// Empty and whitespace-only specPath both fall back deterministically to docs/cart/spec.md
	// and omit User goal when blank.
	pEmpty := BuildAnalysisPrompt("", "")
	pDefault := BuildAnalysisPrompt("   ", "   ")
	if pEmpty != pDefault {
		t.Fatalf("expected empty and whitespace-only BuildAnalysisPrompt calls to match\nempty:\n%s\nwhitespace:\n%s", pEmpty, pDefault)
	}
	for _, want := range []string{
		"`docs/cart/spec.md`",
		"grill-with-doc",
		"Do NOT implement repository code changes",
		"do NOT write `plan.star` yet",
		"Inspect the codebase first",
		"one question at a time",
		"recommended answer",
		"trade-offs",
		"non-goals",
		"edge cases",
		"affected files/interfaces",
		"constraints",
		"verification/oracle",
		"English Markdown specification",
		"Create parent directories (e.g., `docs/cart/`) if they do not exist when writing `docs/cart/spec.md`",
		"Once the user agrees the specification is complete",
		"if the workspace is a Git repository",
		"stage and commit only `docs/cart/spec.md`",
		"`git add -- docs/cart/spec.md && git commit --only -m \"docs(cart): add spec spec.md\" -- docs/cart/spec.md`",
		"never stage or commit unrelated working-tree files",
		"if committing is not possible, report why clearly without modifying unrelated files",
		"exit to review `docs/cart/spec.md` and proceed to planning",
	} {
		if !strings.Contains(pDefault, want) {
			t.Fatalf("default analysis prompt missing %q:\n%s", want, pDefault)
		}
	}
	if strings.Contains(pDefault, "`git commit`") {
		t.Fatalf("expected default analysis prompt not to contain generic `git commit` instruction:\n%s", pDefault)
	}
	if strings.Contains(pDefault, "User goal:") {
		t.Fatalf("expected blank userGoal to be omitted from analysis prompt:\n%s", pDefault)
	}

	// Custom specPath and non-empty userGoal are trimmed, deterministic, and embedded.
	pCustom := BuildAnalysisPrompt("  docs/cart/2026-12-17-auth-spec.md  ", "  Design OAuth device flow  ")
	if pCustom2 := BuildAnalysisPrompt("docs/cart/2026-12-17-auth-spec.md", "Design OAuth device flow"); pCustom != pCustom2 {
		t.Fatalf("expected BuildAnalysisPrompt to be deterministic across trimmed inputs")
	}
	for _, want := range []string{
		"`docs/cart/2026-12-17-auth-spec.md`",
		"User goal:\nDesign OAuth device flow",
		"Create parent directories (e.g., `docs/cart/`) if they do not exist when writing `docs/cart/2026-12-17-auth-spec.md`",
		"Once the user agrees the specification is complete",
		"if the workspace is a Git repository",
		"stage and commit only `docs/cart/2026-12-17-auth-spec.md`",
		"`git add -- docs/cart/2026-12-17-auth-spec.md && git commit --only -m \"docs(cart): add spec 2026-12-17-auth-spec.md\" -- docs/cart/2026-12-17-auth-spec.md`",
		"never stage or commit unrelated working-tree files",
		"if committing is not possible, report why clearly without modifying unrelated files",
		"exit to review `docs/cart/2026-12-17-auth-spec.md` and proceed to planning",
	} {
		if !strings.Contains(pCustom, want) {
			t.Fatalf("custom analysis prompt missing %q:\n%s", want, pCustom)
		}
	}
	if strings.Contains(pCustom, "`git commit`") {
		t.Fatalf("expected custom analysis prompt not to contain generic `git commit` instruction:\n%s", pCustom)
	}
	if strings.Contains(pCustom, "`docs/cart/spec.md`") {
		t.Fatalf("expected custom spec path instead of default docs/cart/spec.md:\n%s", pCustom)
	}
}

func TestBuildAnalysisPromptCommitOnlyBasenameAndDeterminism(t *testing.T) {
	tests := []struct {
		name         string
		specPath     string
		wantSpec     string
		wantBasename string
	}{
		{
			name:         "bare filename",
			specPath:     "spec.md",
			wantSpec:     "spec.md",
			wantBasename: "spec.md",
		},
		{
			name:         "nested POSIX path",
			specPath:     "docs/cart/sub/2026-12-17-feature-spec.md",
			wantSpec:     "docs/cart/sub/2026-12-17-feature-spec.md",
			wantBasename: "2026-12-17-feature-spec.md",
		},
		{
			name:         "backslash separators",
			specPath:     `docs\cart\2026-12-17-win-spec.md`,
			wantSpec:     `docs\cart\2026-12-17-win-spec.md`,
			wantBasename: "2026-12-17-win-spec.md",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p1 := BuildAnalysisPrompt(tc.specPath, "Add pre-flight checks")
			p2 := BuildAnalysisPrompt(tc.specPath, "Add pre-flight checks")
			if p1 != p2 {
				t.Fatalf("expected BuildAnalysisPrompt to be deterministic across repeated calls")
			}
			wantCmd := "`git add -- " + tc.wantSpec + ` && git commit --only -m "docs(cart): add spec ` + tc.wantBasename + `" -- ` + tc.wantSpec + "`"
			if !strings.Contains(p1, wantCmd) {
				t.Fatalf("analysis prompt missing single-file --only commit instruction %q:\n%s", wantCmd, p1)
			}
			if strings.Contains(p1, "`git commit`") {
				t.Fatalf("analysis prompt must not contain generic `git commit` instruction:\n%s", p1)
			}
		})
	}
}

func TestBuildPlannerPromptWithSpec(t *testing.T) {
	// Empty or whitespace specPath is fully backward-compatible with BuildPlannerPrompt.
	base := BuildPlannerPrompt("plans/app.star", "Add CLI flags", []string{"claude", "agy"})
	withoutSpec := BuildPlannerPromptWithSpec("plans/app.star", "Add CLI flags", "   ", []string{"claude", "agy"})
	if base != withoutSpec {
		t.Fatalf("expected BuildPlannerPromptWithSpec with blank specPath to match BuildPlannerPrompt\ngot:\n%s\nwant:\n%s", withoutSpec, base)
	}
	if strings.Contains(withoutSpec, "Approved specification:") {
		t.Fatalf("did not expect Approved specification section without specPath:\n%s", withoutSpec)
	}

	// Non-empty specPath injects explicit spec-to-plan translation instructions.
	withSpec := BuildPlannerPromptWithSpec("plans/app.star", "Add CLI flags", "  docs/spec.md  ", []string{"claude", "agy"})
	for _, want := range []string{
		"plans/app.star",
		"Approved specification:",
		"Read `docs/spec.md` first",
		"approved specification",
		"`allow_write` globs",
		"narrow node goals",
		"objective oracles in `plans/app.star`",
		"Add CLI flags",
		"def plan(root):",
		"agy, claude",
	} {
		if !strings.Contains(withSpec, want) {
			t.Fatalf("planner prompt with spec missing %q:\n%s", want, withSpec)
		}
	}

	// Blank planPath, blank userGoal, and empty harnesses fall back cleanly while preserving specPath.
	withSpecDefaults := BuildPlannerPromptWithSpec("   ", "   ", "spec.md", nil)
	for _, want := range []string{
		"`plan.star`",
		"Approved specification:",
		"Read `spec.md` first",
		"objective oracles in `plan.star`",
		"Configured executors: agy, claude",
	} {
		if !strings.Contains(withSpecDefaults, want) {
			t.Fatalf("planner prompt with spec defaults missing %q:\n%s", want, withSpecDefaults)
		}
	}
	if strings.Contains(withSpecDefaults, "User goal:") {
		t.Fatalf("expected blank userGoal to be omitted from planner prompt with spec:\n%s", withSpecDefaults)
	}
}

func TestBuildAnalysisPromptWithADRs(t *testing.T) {
	// Empty or whitespace-only adrSection is backwards-compatible with BuildAnalysisPrompt.
	base := BuildAnalysisPrompt("docs/cart/2026-12-17-feature-spec.md", "Add caching")
	if got := BuildAnalysisPromptWithADRs("docs/cart/2026-12-17-feature-spec.md", "Add caching", ""); got != base {
		t.Fatalf("expected empty adrSection to match BuildAnalysisPrompt\ngot:\n%s\nwant:\n%s", got, base)
	}
	if got := BuildAnalysisPromptWithADRs("docs/cart/2026-12-17-feature-spec.md", "Add caching", "  \n\t "); got != base {
		t.Fatalf("expected whitespace adrSection to match BuildAnalysisPrompt\ngot:\n%s\nwant:\n%s", got, base)
	}

	section := adr.FormatPromptSection(
		[]adr.ADR{{
			ID:     "2026-12-16-use-nats",
			Path:   "docs/adr/2026-12-16-use-nats.md",
			Title:  "Use Embedded NATS JetStream",
			Status: adr.StatusImplemented,
		}},
		[]adr.ADR{{
			ID:     "2026-12-17-adr-support",
			Path:   "docs/adr/2026-12-17-adr-support.md",
			Title:  "ADR Support & Enforcement",
			Status: adr.StatusApproved,
		}},
	)

	withADRs := BuildAnalysisPromptWithADRs("docs/cart/2026-12-17-feature-spec.md", "Add caching", "  "+section+"\n")
	if withADRs2 := BuildAnalysisPromptWithADRs("docs/cart/2026-12-17-feature-spec.md", "Add caching", section); withADRs != withADRs2 {
		t.Fatalf("expected BuildAnalysisPromptWithADRs to be deterministic across trimmed adrSection")
	}

	for _, want := range []string{
		"User goal:\nAdd caching",
		"Implemented ADRs (binding architecture — read before making changes):",
		"2026-12-16-use-nats [implemented] — Use Embedded NATS JetStream (docs/adr/2026-12-16-use-nats.md)",
		"Selected Approved ADRs (approved, not yet implemented — relevant to this task):",
		"2026-12-17-adr-support [approved] — ADR Support & Enforcement (docs/adr/2026-12-17-adr-support.md)",
		"Analysis rules:",
	} {
		if !strings.Contains(withADRs, want) {
			t.Fatalf("analysis prompt with ADRs missing %q:\n%s", want, withADRs)
		}
	}

	// Ensure adrSection appears after User goal and before Analysis rules.
	goalIdx := strings.Index(withADRs, "User goal:")
	adrIdx := strings.Index(withADRs, "Implemented ADRs")
	rulesIdx := strings.Index(withADRs, "Analysis rules:")
	if !(goalIdx < adrIdx && adrIdx < rulesIdx) {
		t.Fatalf("expected ADR section between User goal and Analysis rules:\n%s", withADRs)
	}
}

func TestBuildPlannerPromptWithSpecAndADRs(t *testing.T) {
	// Empty adrSection and nil/empty selectedApprovedIDs match BuildPlannerPromptWithSpec.
	baseSpec := BuildPlannerPromptWithSpec("plans/app.star", "Add ADR support", "docs/cart/spec.md", []string{"claude", "agy"})
	gotEmpty := BuildPlannerPromptWithSpecAndADRs("plans/app.star", "Add ADR support", "docs/cart/spec.md", "  ", []string{"  "}, []string{"claude", "agy"})
	if gotEmpty != baseSpec {
		t.Fatalf("expected empty ADR args to match BuildPlannerPromptWithSpec\ngot:\n%s\nwant:\n%s", gotEmpty, baseSpec)
	}
	if strings.Contains(gotEmpty, "Selected Approved ADR IDs") {
		t.Fatalf("did not expect Selected Approved ADR IDs line when selectedApprovedIDs is empty:\n%s", gotEmpty)
	}

	// DSL documentation always includes adrs=[...], mode, image on node and merge and auto-include guidance.
	for _, want := range []string{
		`node(id, base, goal, inputs=[...], allow_write=[...], adrs=[...], executor=..., oracle=..., retries=1, mode="isolated", image="")`,
		`merge(id, base, candidates=[snapA, snapB], goal, inputs=[...], allow_write=[...], adrs=[...], executor=..., oracle=..., retries=1, mode="isolated", image="")`,
		"all `Implemented` ADRs are automatically included",
		"related `Approved` ADRs",
	} {
		if !strings.Contains(baseSpec, want) {
			t.Fatalf("planner prompt missing ADR DSL documentation %q:\n%s", want, baseSpec)
		}
	}

	section := adr.FormatPromptSection(
		[]adr.ADR{{
			ID:     "2026-12-16-use-nats",
			Path:   "docs/adr/2026-12-16-use-nats.md",
			Title:  "Use Embedded NATS JetStream",
			Status: adr.StatusImplemented,
		}},
		[]adr.ADR{{
			ID:     "2026-12-17-adr-support",
			Path:   "docs/adr/2026-12-17-adr-support.md",
			Title:  "ADR Support & Enforcement",
			Status: adr.StatusApproved,
		}},
	)

	withADRs := BuildPlannerPromptWithSpecAndADRs(
		"plans/adr.star",
		"Implement ADR support",
		"docs/cart/2026-12-17-adr-spec.md",
		section,
		[]string{"docs/adr/2026-12-18-zeta.md", "2026-12-17-adr-support", "2026-12-18-zeta", "  "},
		[]string{"claude", "agy"},
	)
	for _, want := range []string{
		"Read `docs/cart/2026-12-17-adr-spec.md` first",
		"User goal:\nImplement ADR support",
		"Implemented ADRs (binding architecture — read before making changes):",
		"2026-12-16-use-nats [implemented]",
		"Selected Approved ADRs (approved, not yet implemented — relevant to this task):",
		"2026-12-17-adr-support [approved]",
		"Selected Approved ADR IDs to wire into relevant `node(...)` and `merge(...)` steps via `adrs=[...]`: 2026-12-17-adr-support, 2026-12-18-zeta",
		"Configured executors: agy, claude",
		"`cart eval plans/adr.star`",
	} {
		if !strings.Contains(withADRs, want) {
			t.Fatalf("planner prompt with ADRs missing %q:\n%s", want, withADRs)
		}
	}
}

func TestBuildPlannerPromptJoinStarlarkRulesAndEvalValidationGate(t *testing.T) {
	tests := []struct {
		name        string
		planPath    string
		wantTarget  string
		wantEvalCmd string
	}{
		{
			name:        "default empty path",
			planPath:    "",
			wantTarget:  "plan.star",
			wantEvalCmd: "cart eval plan.star",
		},
		{
			name:        "default whitespace path",
			planPath:    "   \t ",
			wantTarget:  "plan.star",
			wantEvalCmd: "cart eval plan.star",
		},
		{
			name:        "custom relative path",
			planPath:    "  plans/release/deploy.star  ",
			wantTarget:  "plans/release/deploy.star",
			wantEvalCmd: "cart eval plans/release/deploy.star",
		},
		{
			name:        "custom path with spaces",
			planPath:    "plans/my plan.star",
			wantTarget:  "plans/my plan.star",
			wantEvalCmd: "cart eval 'plans/my plan.star'",
		},
		{
			name:        "custom path with single quote",
			planPath:    "plans/team's.star",
			wantTarget:  "plans/team's.star",
			wantEvalCmd: `cart eval 'plans/team'"'"'s.star'`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p1 := BuildPlannerPromptWithSpecAndADRs(tc.planPath, "Parallelize checks", "docs/cart/spec.md", "", nil, []string{"agy"})
			p2 := BuildPlannerPromptWithSpecAndADRs(tc.planPath, "Parallelize checks", "docs/cart/spec.md", "", nil, []string{"agy"})
			if p1 != p2 {
				t.Fatalf("expected BuildPlannerPromptWithSpecAndADRs to be deterministic")
			}

			for _, want := range []string{
				"`join(snapA, snapB, ..., id=...)` or `join([snapA, snapB, ...], id=...)`",
				"prefer passing a list variable `join(branches, id=...)` when joining dynamically built branches",
				"Starlark forbids keyword arguments after `*args`",
				"never write `fn(*items, id=...)`",
				"pass a list to `join(branches, id=...)` or put keyword arguments before `*args`",
				"write the resulting plan to `" + tc.wantTarget + "`",
				"run `" + tc.wantEvalCmd + "` and inspect its output",
				"If `cart eval` reports any syntax, evaluation, or graph errors, fix `" + tc.wantTarget + "` and re-run `" + tc.wantEvalCmd + "` until it succeeds with exit code 0",
				"Only after `" + tc.wantEvalCmd + "` passes, tell the user they can exit to review and run it in `cart tui` (or `cart run`)",
			} {
				if !strings.Contains(p1, want) {
					t.Fatalf("planner prompt missing %q:\n%s", want, p1)
				}
			}

			if tc.wantTarget != "plan.star" && strings.Contains(p1, "`cart eval plan.star`") {
				t.Fatalf("custom target prompt must not reference default `cart eval plan.star`:\n%s", p1)
			}
		})
	}
}

func TestBuildADRProposePrompt(t *testing.T) {
	// Empty/whitespace adrPath falls back deterministically and omits blank goal & adrSection.
	pEmpty := BuildADRProposePrompt("", "", "")
	pWhitespace := BuildADRProposePrompt("   ", "   ", "   ")
	if pEmpty != pWhitespace {
		t.Fatalf("expected empty and whitespace-only BuildADRProposePrompt calls to match")
	}
	if strings.Contains(pEmpty, "Proposed ADR topic / goal:") {
		t.Fatalf("expected blank userGoal to be omitted:\n%s", pEmpty)
	}
	if !strings.Contains(pEmpty, "`docs/adr/YYYY-MM-DD-adr.md`") {
		t.Fatalf("expected deterministic fallback path in default prompt:\n%s", pEmpty)
	}

	section := adr.FormatPromptSection(
		[]adr.ADR{{
			ID:     "2026-12-16-use-nats",
			Path:   "docs/adr/2026-12-16-use-nats.md",
			Title:  "Use Embedded NATS JetStream",
			Status: adr.StatusImplemented,
		}},
		[]adr.ADR{{
			ID:     "2026-12-17-adr-support",
			Path:   "docs/adr/2026-12-17-adr-support.md",
			Title:  "ADR Support & Enforcement",
			Status: adr.StatusApproved,
		}},
	)

	adrPath := "docs/adr/2026-12-18-sandbox-runner.md"
	p := BuildADRProposePrompt("  "+adrPath+"  ", "  Design OS sandbox runner  ", "  "+section+"\n")
	p2 := BuildADRProposePrompt(adrPath, "Design OS sandbox runner", section)
	if p != p2 {
		t.Fatalf("expected BuildADRProposePrompt to be deterministic across trimmed inputs")
	}

	for _, want := range []string{
		"`" + adrPath + "`",
		"English Markdown ADR",
		"Do NOT implement repository code changes",
		"Proposed ADR topic / goal:\nDesign OS sandbox runner",
		"Implemented ADRs (binding architecture — read before making changes):",
		"2026-12-16-use-nats [implemented]",
		"Selected Approved ADRs (approved, not yet implemented — relevant to this task):",
		"2026-12-17-adr-support [approved]",
		"create `docs/adr/` if it does not exist",
		"---",
		"title:",
		"status: proposed",
		"date: YYYY-MM-DD",
		"NEVER set `status: approved` or `status: implemented`",
		"## Context",
		"## Decision",
		"## Consequences",
		"## Alternatives Considered",
		"if the workspace is a Git repository",
		"stage and commit only `" + adrPath + "`",
		"`git add -- " + adrPath + ` && git commit --only -m "adr: propose 2026-12-18-sandbox-runner" -- ` + adrPath + "`",
		"never stage or commit unrelated working-tree files",
		"if committing is not possible, report why clearly without modifying unrelated files",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("ADR propose prompt missing %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "`git commit`") {
		t.Fatalf("ADR propose prompt must not contain generic `git commit` instruction:\n%s", p)
	}
}

func TestBuildPlannerPromptDocumentsModeImageAndOracleNetwork(t *testing.T) {
	p := BuildPlannerPromptWithSpecAndADRs("plan.star", "Add isolated execution", "docs/cart/spec.md", "", nil, []string{"claude", "agy"})
	for _, want := range []string{
		`mode="isolated"`,
		`mode="unisolated"`,
		`image="..."`,
		`cmd("...", network=True)`,
		`cannot be wrapped in ` + "`hermetic(...)`",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("planner prompt missing %q:\n%s", want, p)
		}
	}
}
