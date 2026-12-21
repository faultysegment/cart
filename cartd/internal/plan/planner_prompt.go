package plan

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/faultysegment/cart/cartd/internal/adr"
)

// BuildAnalysisPrompt constructs a deterministic initial prompt for interactive
// requirements-analysis ("grill-with-doc") sessions (`StartPTY(PTY_KIND_ANALYSIS)`).
func BuildAnalysisPrompt(specPath string, userGoal string) string {
	return BuildAnalysisPromptWithADRs(specPath, userGoal, "")
}

// BuildAnalysisPromptWithADRs constructs a deterministic initial prompt for interactive
// requirements-analysis ("grill-with-doc") sessions (`StartPTY(PTY_KIND_ANALYSIS)`),
// optionally injecting a structured ADR index block (Implemented + selected Approved ADRs).
func BuildAnalysisPromptWithADRs(specPath string, userGoal string, adrSection string) string {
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
	if adrs := strings.TrimSpace(adrSection); adrs != "" {
		fmt.Fprintf(&b, "%s\n\n", adrs)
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
	return BuildPlannerPromptWithSpecAndADRs(planPath, userGoal, specPath, "", nil, availableHarnesses)
}

// BuildPlannerPromptWithSpecAndADRs constructs a deterministic initial prompt for interactive LLM planning sessions
// (`StartPTY(PTY_KIND_PLANNING)`), optionally referencing an approved Markdown specification at specPath,
// injecting a structured ADR index block, and listing selected Approved ADR IDs to wire into relevant nodes.
func BuildPlannerPromptWithSpecAndADRs(planPath string, userGoal string, specPath string, adrSection string, selectedApprovedIDs []string, availableHarnesses []string) string {
	target := strings.TrimSpace(planPath)
	if target == "" {
		target = "plan.star"
	}

	seenHarnesses := make(map[string]bool, len(availableHarnesses))
	harnesses := make([]string, 0, len(availableHarnesses))
	for _, h := range availableHarnesses {
		h = strings.TrimSpace(h)
		if h != "" && !seenHarnesses[h] {
			seenHarnesses[h] = true
			harnesses = append(harnesses, h)
		}
	}
	sort.Strings(harnesses)
	harnessList := "agy, claude"
	if len(harnesses) > 0 {
		harnessList = strings.Join(harnesses, ", ")
	}

	seenApproved := make(map[string]bool, len(selectedApprovedIDs))
	approvedIDs := make([]string, 0, len(selectedApprovedIDs))
	for _, raw := range selectedApprovedIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if norm, err := adr.NormalizeRef(id); err == nil {
			id = norm
		}
		if !seenApproved[id] {
			seenApproved[id] = true
			approvedIDs = append(approvedIDs, id)
		}
	}
	sort.Strings(approvedIDs)

	var b strings.Builder
	fmt.Fprintf(&b, "You are helping the user draft a `cart` execution plan file at `%s`.\n", target)
	b.WriteString("Do NOT implement the task directly in the repository; only inspect the codebase as needed and write the Starlark plan file.\n\n")
	if spec := strings.TrimSpace(specPath); spec != "" {
		fmt.Fprintf(&b, "Approved specification:\nRead `%s` first and treat it as the approved specification. Translate its scope, boundaries, and acceptance criteria into `allow_write` globs, narrow node goals, and objective oracles in `%s`.\n\n", spec, target)
	}
	if goal := strings.TrimSpace(userGoal); goal != "" {
		fmt.Fprintf(&b, "User goal:\n%s\n\n", goal)
	}
	if adrs := strings.TrimSpace(adrSection); adrs != "" {
		fmt.Fprintf(&b, "%s\n\n", adrs)
	}
	if len(approvedIDs) > 0 {
		fmt.Fprintf(&b, "Selected Approved ADR IDs to wire into relevant `node(...)` and `merge(...)` steps via `adrs=[...]`: %s\n\n", strings.Join(approvedIDs, ", "))
	}
	b.WriteString("Plan DSL rules (pure Starlark — no `while`, no recursion, no side effects, use `+` instead of adjacent multiline strings):\n")
	b.WriteString("- File MUST define `def plan(root):` and return the final snapshot.\n")
	b.WriteString("- Available builtins:\n")
	b.WriteString("  - `node(id, base, goal, inputs=[...], allow_write=[...], adrs=[...], executor=..., oracle=..., retries=1, mode=\"isolated\", image=\"\")`\n")
	b.WriteString("  - `join(snapA, snapB, ..., id=...)` or `join([snapA, snapB, ...], id=...)` (prefer passing a list variable `join(branches, id=...)` when joining dynamically built branches; branches since LCA MUST have disjoint `allow_write` globs)\n")
	b.WriteString("  - `merge(id, base, candidates=[snapA, snapB], goal, inputs=[...], allow_write=[...], adrs=[...], executor=..., oracle=..., retries=1, mode=\"isolated\", image=\"\")`\n")
	b.WriteString("  - `gate(id, base, prompt, inspect=[...])` (pauses for explicit human review/approval)\n")
	b.WriteString("  - Oracles: `cmd(\"...\")` (non-hermetic by default; pass `cmd(\"...\", network=True)` to opt into container networking for isolated Oracles, which cannot be wrapped in `hermetic(...)`), `hermetic(oracle, env_vars=[...], toolchain=[...])`, `all_of(o1, o2, ...)`\n")
	b.WriteString("- Execution mode & image (optional on `node(...)` and `merge(...)`; not accepted on `join(...)` or `gate(...)`): `mode=\"isolated\"` (default, runs inside a hardened OCI container) or `mode=\"unisolated\"` (explicit host opt-in); optional `image=\"...\"` overrides the sandbox OCI image reference and is valid only when `mode=\"isolated\"`.\n")
	b.WriteString("- Starlark call syntax: Starlark forbids keyword arguments after `*args` (never write `fn(*items, id=...)`; pass a list to `join(branches, id=...)` or put keyword arguments before `*args`).\n")
	b.WriteString("- ADRs (`adrs=[...]` on `node(...)` and `merge(...)`): all `Implemented` ADRs are automatically included for every node; use `adrs=[...]` only to attach related `Approved` ADRs (canonical IDs or `docs/adr/<id>.md` paths) to relevant nodes (`Proposed` ADRs cannot be referenced until human-approved).\n")
	fmt.Fprintf(&b, "- Configured executors: %s\n", harnessList)
	evalCmd := "cart eval " + shellQuotePath(target)
	fmt.Fprintf(&b, "- Mandatory self-validation before finishing: write the resulting plan to `%s`, run `%s` and inspect its output. If `cart eval` reports any syntax, evaluation, or graph errors, fix `%s` and re-run `%s` until it succeeds with exit code 0. Only after `%s` passes, tell the user they can exit to review and run it in `cart tui` (or `cart run`).\n", target, evalCmd, target, evalCmd, evalCmd)
	return b.String()
}

func shellQuotePath(p string) string {
	if p == "" {
		return "''"
	}
	for _, r := range p {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case strings.ContainsRune("_./:-+@", r):
		default:
			return "'" + strings.ReplaceAll(p, "'", "'\"'\"'") + "'"
		}
	}
	return p
}

// BuildADRProposePrompt constructs a deterministic initial prompt for interactive
// ADR proposal sessions (`StartPTY(PTY_KIND_ADR_PROPOSE)`).
func BuildADRProposePrompt(adrPath string, userGoal string, adrSection string) string {
	target := strings.TrimSpace(adrPath)
	if target == "" {
		target = adr.DefaultDir + "/YYYY-MM-DD-adr.md"
	}
	base := path.Base(strings.ReplaceAll(target, "\\", "/"))
	stem := strings.TrimSuffix(base, ".md")

	var b strings.Builder
	fmt.Fprintf(&b, "You are facilitating an interactive Architecture Decision Record (ADR) drafting session to produce a single English Markdown ADR proposal at `%s`.\n", target)
	b.WriteString("Do NOT implement repository code changes and do NOT write `plan.star`; your sole deliverable is the proposed ADR file.\n\n")
	if goal := strings.TrimSpace(userGoal); goal != "" {
		fmt.Fprintf(&b, "Proposed ADR topic / goal:\n%s\n\n", goal)
	}
	if adrs := strings.TrimSpace(adrSection); adrs != "" {
		fmt.Fprintf(&b, "%s\n\n", adrs)
	}
	b.WriteString("ADR proposal rules:\n")
	b.WriteString("- Inspect the codebase and any listed Implemented or Selected Approved ADRs first so the new proposal stays consistent with existing architecture.\n")
	b.WriteString("- Collaborate with and interview the user one question at a time—offering concrete recommendations and trade-offs—until the architectural decision is clear and unambiguous.\n")
	fmt.Fprintf(&b, "- Write and iteratively refine a single English Markdown ADR at `%s` (create `%s/` if it does not exist).\n", target, adr.DefaultDir)
	b.WriteString("- The file MUST begin at byte 0 with a `---` frontmatter block containing these required single-line keys:\n")
	b.WriteString("  ```markdown\n")
	b.WriteString("  ---\n")
	b.WriteString("  title: <concise ADR title>\n")
	b.WriteString("  status: proposed\n")
	b.WriteString("  date: YYYY-MM-DD\n")
	b.WriteString("  ---\n")
	b.WriteString("  ```\n")
	b.WriteString("- You MUST set `status: proposed`. NEVER set `status: approved` or `status: implemented` (humans exclusively own ADR approval and implementation confirmation).\n")
	b.WriteString("- Include clear standard ADR sections in the Markdown body: `## Context`, `## Decision`, `## Consequences`, and `## Alternatives Considered`.\n")
	fmt.Fprintf(&b, "- Once the user agrees the proposal is ready, if the workspace is a Git repository, stage and commit only `%s` (e.g., `git add -- %s && git commit --only -m \"adr: propose %s\" -- %s` — never stage or commit unrelated working-tree files or already-staged files; if committing is not possible, report why clearly without modifying unrelated files), and then tell them they can exit to review and approve `%s`.\n", target, target, stem, target, target)
	return b.String()
}
