package plan

import (
	"fmt"
	"path"
	"sort"
	"strings"
)

// BuildAnalysisPrompt constructs a deterministic initial prompt for interactive
// requirements-analysis ("grill-with-doc") sessions (`StartPTY(PTY_KIND_ANALYSIS)`).
func BuildAnalysisPrompt(specPath string, userGoal string) string {
	target := strings.TrimSpace(specPath)
	if target == "" {
		target = DefaultSpecFallback
	}
	base := path.Base(strings.ReplaceAll(target, "\\", "/"))

	var b strings.Builder
	fmt.Fprintf(&b, "You are facilitating an interactive requirements and design analysis session (\"grill-with-doc\") to produce a Markdown specification at `%s`.\n", target)
	b.WriteString("Do NOT implement repository code changes and do NOT write `plan.star` yet; your sole deliverable is the finalized English Markdown specification.\n\n")
	if goal := strings.TrimSpace(userGoal); goal != "" {
		fmt.Fprintf(&b, "User goal:\n%s\n\n", goal)
	}
	b.WriteString("Analysis rules:\n")
	b.WriteString("- Inspect the codebase first so you never ask questions that the repository already answers.\n")
	b.WriteString("- Relentlessly interview (grill) the user down every branch of the design and requirements tree—ask one question at a time, offering a concrete recommended answer and trade-offs for each open decision.\n")
	b.WriteString("- Continue until scope, non-goals, edge cases, affected files/interfaces, constraints, and objective verification/oracle criteria are unambiguous.\n")
	fmt.Fprintf(&b, "- Write and iteratively refine the finalized English Markdown specification at `%s`.\n", target)
	fmt.Fprintf(&b, "- Create parent directories (e.g., `%s/`) if they do not exist when writing `%s`.\n", DefaultSpecDir, target)
	fmt.Fprintf(&b, "- Once the user agrees the specification is complete, if the workspace is a Git repository, stage and commit only `%s` (e.g., `git add -- %s && git commit --only -m \"docs(cart): add spec %s\" -- %s` — never stage or commit unrelated working-tree files or already-staged files; if committing is not possible, report why clearly without modifying unrelated files), and then tell them they can exit to review `%s` and proceed to planning.\n", target, target, base, target, target)
	return b.String()
}

// BuildPlannerPrompt constructs a deterministic initial prompt for interactive LLM planning sessions
// (`StartPTY(PTY_KIND_PLANNING)`), teaching the vendor agent cart's exact Starlark Plan DSL.
func BuildPlannerPrompt(planPath string, userGoal string, availableHarnesses []string) string {
	return BuildPlannerPromptWithSpec(planPath, userGoal, "", availableHarnesses)
}

// BuildPlannerPromptWithSpec constructs a deterministic initial prompt for interactive LLM planning sessions
// (`StartPTY(PTY_KIND_PLANNING)`), optionally referencing an approved Markdown specification at specPath.
func BuildPlannerPromptWithSpec(planPath string, userGoal string, specPath string, availableHarnesses []string) string {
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
	if spec := strings.TrimSpace(specPath); spec != "" {
		fmt.Fprintf(&b, "Approved specification:\nRead `%s` first and treat it as the approved specification. Translate its scope, boundaries, and acceptance criteria into `allow_write` globs, narrow node goals, and objective oracles in `%s`.\n\n", spec, target)
	}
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
