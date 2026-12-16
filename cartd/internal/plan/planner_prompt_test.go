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
