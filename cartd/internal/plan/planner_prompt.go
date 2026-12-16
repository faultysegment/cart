package plan

import (
	"fmt"
	"sort"
	"strings"
)

// BuildPlannerPrompt constructs a deterministic initial prompt for interactive LLM planning sessions
// (`StartPTY(PTY_KIND_PLANNING)`), teaching the vendor agent cart's exact Starlark Plan DSL.
func BuildPlannerPrompt(planPath string, userGoal string, availableHarnesses []string) string {
	target := strings.TrimSpace(planPath)
	if target == "" {
		target = "plan.star"
	}

	seen := make(map[string]bool, len(availableHarnesses))
	harnesses := make([]string, 0, len(availableHarnesses))
	for _, h := range availableHarnesses {
		h = strings.TrimSpace(h)
		if h != "" && !seen[h] {
			seen[h] = true
			harnesses = append(harnesses, h)
		}
	}
	sort.Strings(harnesses)
	harnessList := "agy, claude"
	if len(harnesses) > 0 {
		harnessList = strings.Join(harnesses, ", ")
	}

	var b strings.Builder
	fmt.Fprintf(&b, "You are helping the user draft a `cart` execution plan file at `%s`.\n", target)
	b.WriteString("Do NOT implement the task directly in the repository; only inspect the codebase as needed and write the Starlark plan file.\n\n")
	if goal := strings.TrimSpace(userGoal); goal != "" {
		fmt.Fprintf(&b, "User goal:\n%s\n\n", goal)
	}
	b.WriteString("Plan DSL rules (pure Starlark — no `while`, no recursion, no side effects, use `+` instead of adjacent multiline strings):\n")
	b.WriteString("- File MUST define `def plan(root):` and return the final snapshot.\n")
	b.WriteString("- Available builtins:\n")
	b.WriteString("  - `node(id, base, goal, inputs=[...], allow_write=[...], executor=..., oracle=..., retries=1)`\n")
	b.WriteString("  - `join(snapA, snapB, ..., id=...)` (branches since LCA MUST have disjoint `allow_write` globs)\n")
	b.WriteString("  - `merge(id, base, candidates=[snapA, snapB], goal, inputs=[...], allow_write=[...], executor=..., oracle=..., retries=1)`\n")
	b.WriteString("  - `gate(id, base, prompt, inspect=[...])` (pauses for explicit human review/approval)\n")
	b.WriteString("  - Oracles: `cmd(\"...\")` (non-hermetic by default), `hermetic(oracle, env_vars=[...], toolchain=[...])`, `all_of(o1, o2, ...)`\n")
	fmt.Fprintf(&b, "- Configured executors: %s\n", harnessList)
	fmt.Fprintf(&b, "- Write the resulting plan to `%s`. When done, tell the user they can exit to review and run it in `cart tui`.\n", target)
	return b.String()
}
