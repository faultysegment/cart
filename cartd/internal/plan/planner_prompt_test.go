package plan

import (
	"strings"
	"testing"
)

func TestBuildPlannerPromptContainsDSLSpecHarnessesAndGoal(t *testing.T) {
	p := BuildPlannerPrompt("", "Add README.md", []string{"claude", "agy", "mock", "agy"})
	for _, want := range []string{
		"plan.star",
		"def plan(root):",
		"node(",
		"join(",
		"merge(",
		"gate(",
		"cmd(",
		"hermetic(",
		"all_of(",
		"allow_write",
		"agy, claude, mock",
		"Add README.md",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("planner prompt missing %q:\n%s", want, p)
		}
	}

	pCustom := BuildPlannerPrompt("plans/auth.star", "", []string{"agy"})
	if !strings.Contains(pCustom, "plans/auth.star") {
		t.Fatalf("expected custom plan path in prompt:\n%s", pCustom)
	}
}

func TestBuildAnalysisPromptDefaultsCustomPathGoalAndGrillRules(t *testing.T) {
	// Default / whitespace specPath falls back to spec.md and omits User goal when blank.
	pDefault := BuildAnalysisPrompt("   ", "   ")
	for _, want := range []string{
		"spec.md",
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
		"exit to review `spec.md` and proceed to planning",
	} {
		if !strings.Contains(pDefault, want) {
			t.Fatalf("default analysis prompt missing %q:\n%s", want, pDefault)
		}
	}
	if strings.Contains(pDefault, "User goal:") {
		t.Fatalf("expected blank userGoal to be omitted from analysis prompt:\n%s", pDefault)
	}

	// Custom specPath and non-empty userGoal are trimmed and embedded.
	pCustom := BuildAnalysisPrompt("  docs/auth-spec.md  ", "  Design OAuth device flow  ")
	for _, want := range []string{
		"`docs/auth-spec.md`",
		"User goal:\nDesign OAuth device flow",
		"exit to review `docs/auth-spec.md` and proceed to planning",
	} {
		if !strings.Contains(pCustom, want) {
			t.Fatalf("custom analysis prompt missing %q:\n%s", want, pCustom)
		}
	}
	if strings.Contains(pCustom, "`spec.md`") {
		t.Fatalf("expected custom spec path instead of default spec.md:\n%s", pCustom)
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
