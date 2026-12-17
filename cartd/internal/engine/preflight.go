package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/faultysegment/cart/cartd/internal/plan"
	"github.com/faultysegment/cart/cartd/internal/snapshot"
)

// InputIssueKind classifies pre-flight input validation findings.
type InputIssueKind string

const (
	InputIssueAbsent    InputIssueKind = "absent"
	InputIssueStaged    InputIssueKind = "staged"
	InputIssueUntracked InputIssueKind = "untracked"
	InputIssueIgnored   InputIssueKind = "ignored"
	InputIssueDirectory InputIssueKind = "directory"
	InputIssueModified  InputIssueKind = "modified"
)

// InputIssue describes a single blocking missing-input or non-blocking dirty-input finding.
type InputIssue struct {
	NodeID       string         `json:"node_id"`
	Pattern      string         `json:"pattern"`
	Kind         InputIssueKind `json:"kind"`
	Detail       string         `json:"detail"`
	MatchedPaths []string       `json:"matched_paths,omitempty"`
}

// PreflightResult contains deterministic DAG-aware input validation findings for a GraphIR.
type PreflightResult struct {
	GraphDigest   string       `json:"graph_digest"`
	MissingInputs []InputIssue `json:"missing_inputs,omitempty"`
	DirtyInputs   []InputIssue `json:"dirty_inputs,omitempty"`
}

// PreflightPlan performs read-only DAG-aware input validation against repoDir without mutating
// the user's repository or cartd's private bare Git store.
func (o *Orchestrator) PreflightPlan(ctx context.Context, repoDir string, graph *plan.GraphIR, includeDirty bool) (*PreflightResult, error) {
	if graph == nil {
		return nil, fmt.Errorf("graph is nil")
	}
	if strings.TrimSpace(repoDir) == "" {
		return nil, fmt.Errorf("repo_dir is required")
	}
	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		return nil, err
	}

	o.mu.Lock()
	snapStore := o.snapStores[absRepo]
	o.mu.Unlock()

	var (
		snapshotFiles []string
		status        *snapshot.WorktreeStatus
	)
	if snapStore != nil {
		snapshotFiles, _, status, err = snapStore.ListPreflightFiles(ctx, includeDirty)
	} else {
		snapshotFiles, _, status, err = snapshot.ListRepoPreflightFiles(ctx, absRepo, includeDirty)
	}
	if err != nil {
		return nil, err
	}
	return ValidateGraphInputs(graph, snapshotFiles, status, includeDirty), nil
}

// ValidateGraphInputs performs pure, deterministic DAG-aware validation of all node and merge
// inputs against snapshotFiles and optional working-tree status.
func ValidateGraphInputs(graph *plan.GraphIR, snapshotFiles []string, status *snapshot.WorktreeStatus, includeDirty bool) *PreflightResult {
	if graph == nil {
		return &PreflightResult{}
	}
	res := &PreflightResult{
		GraphDigest: graph.Digest,
	}

	orderIdx := make(map[string]int, len(graph.Order))
	for i, id := range graph.Order {
		orderIdx[id] = i
	}

	closures := newAncestorClosureCache(graph)

	for _, id := range graph.Order {
		n, ok := graph.Nodes[id]
		if !ok {
			continue
		}
		if n.Kind != plan.KindNode && n.Kind != plan.KindMerge {
			continue
		}
		if len(n.Inputs) == 0 {
			continue
		}

		anc := closures.forSnapshot(n.BaseID)
		seenPat := make(map[string]struct{}, len(n.Inputs))
		for _, pat := range n.Inputs {
			if _, dup := seenPat[pat]; dup {
				continue
			}
			seenPat[pat] = struct{}{}

			if matchesAnyFile(pat, snapshotFiles) {
				if !includeDirty && status != nil {
					if dirtyPaths := matchDirtyPaths(pat, status); len(dirtyPaths) > 0 {
						res.DirtyInputs = append(res.DirtyInputs, InputIssue{
							NodeID:       n.ID,
							Pattern:      pat,
							Kind:         InputIssueModified,
							Detail:       fmt.Sprintf("input %q has uncommitted local changes (%s); HEAD version will be used unless committed or --include-dirty is enabled", pat, formatSamplePaths(dirtyPaths, 3)),
							MatchedPaths: dirtyPaths,
						})
					}
				}
				continue
			}

			// Zero paths in snapshotFiles match pat.
			if anc.hasGateAncestor || overlapsAny(pat, anc.allowWrite) {
				continue
			}

			res.MissingInputs = append(res.MissingInputs, classifyMissingInput(n.ID, pat, snapshotFiles, status, includeDirty))
		}
	}

	res.MissingInputs = sortAndDedupeIssues(res.MissingInputs, orderIdx)
	res.DirtyInputs = sortAndDedupeIssues(res.DirtyInputs, orderIdx)
	return res
}

// FormatMissingInputsError renders a clear multi-line error summarizing every blocking missing input.
func FormatMissingInputsError(missing []InputIssue) string {
	var b strings.Builder
	fmt.Fprintf(&b, "pre-flight input validation failed (%d missing input(s)):", len(missing))
	for _, iss := range missing {
		fmt.Fprintf(&b, "\n  - [%s] %s: %s", iss.NodeID, iss.Pattern, iss.Detail)
	}
	return b.String()
}

// checkBaseTreeInputs verifies that every pattern in inputs matches at least one path in baseFiles.
// When any pattern fails, it returns the deterministic EventAttemptBlocked summary and ok=false.
func checkBaseTreeInputs(baseTree string, baseFiles []string, inputs []string) (summary string, ok bool) {
	if len(inputs) == 0 {
		return "", true
	}
	seen := make(map[string]struct{}, len(inputs))
	var missing []string
	for _, pat := range inputs {
		if _, dup := seen[pat]; dup {
			continue
		}
		seen[pat] = struct{}{}
		if !matchesAnyFile(pat, baseFiles) {
			missing = append(missing, pat)
		}
	}
	if len(missing) == 0 {
		return "", true
	}
	sort.Strings(missing)

	parts := make([]string, 0, len(missing))
	for _, pat := range missing {
		if snapshot.IsLiteralDirectory(baseFiles, pat) {
			parts = append(parts, fmt.Sprintf("%q (directory in snapshot; use %q)", pat, dirGlobHint(pat)))
		} else {
			parts = append(parts, fmt.Sprintf("%q", pat))
		}
	}

	shortTree := baseTree
	if len(shortTree) > 12 {
		shortTree = shortTree[:12]
	}
	return fmt.Sprintf(
		"Pre-dispatch input check failed: required focus input(s) missing from base snapshot (%s): %s. Intervene to add the missing file(s) or reject to replan.",
		shortTree,
		strings.Join(parts, ", "),
	), false
}

type ancestorClosure struct {
	allowWrite      []string
	hasGateAncestor bool
}

type ancestorClosureCache struct {
	graph    *plan.GraphIR
	memo     map[string]ancestorClosure
	visiting map[string]bool
}

func newAncestorClosureCache(graph *plan.GraphIR) *ancestorClosureCache {
	return &ancestorClosureCache{
		graph:    graph,
		memo:     make(map[string]ancestorClosure, len(graph.Nodes)),
		visiting: make(map[string]bool),
	}
}

func (c *ancestorClosureCache) forSnapshot(snapID string) ancestorClosure {
	if snapID == "" || snapID == c.graph.RootID {
		return ancestorClosure{}
	}
	if cached, ok := c.memo[snapID]; ok {
		return cached
	}
	if c.visiting[snapID] {
		return ancestorClosure{}
	}
	n, ok := c.graph.Nodes[snapID]
	if !ok {
		return ancestorClosure{}
	}

	c.visiting[snapID] = true
	defer delete(c.visiting, snapID)

	allowSet := make(map[string]struct{})
	var allowList []string
	addAllow := func(pats []string) {
		for _, p := range pats {
			if _, exists := allowSet[p]; !exists {
				allowSet[p] = struct{}{}
				allowList = append(allowList, p)
			}
		}
	}

	var out ancestorClosure
	switch n.Kind {
	case plan.KindNode, plan.KindMerge:
		// For KindMerge, workspace is checked out from BaseID (CandidateIDs are only read-only diffs).
		addAllow(n.AllowWrite)
		parent := c.forSnapshot(n.BaseID)
		addAllow(parent.allowWrite)
		out.hasGateAncestor = parent.hasGateAncestor
	case plan.KindJoin:
		for _, pid := range n.ParentIDs {
			parent := c.forSnapshot(pid)
			addAllow(parent.allowWrite)
			if parent.hasGateAncestor {
				out.hasGateAncestor = true
			}
		}
	case plan.KindGate:
		out.hasGateAncestor = true
		parent := c.forSnapshot(n.BaseID)
		addAllow(parent.allowWrite)
	}
	out.allowWrite = allowList
	c.memo[snapID] = out
	return out
}

func classifyMissingInput(nodeID, pat string, snapshotFiles []string, status *snapshot.WorktreeStatus, includeDirty bool) InputIssue {
	// 1. DIRECTORY: literal path with no glob wildcards matching a non-empty directory in snapshotFiles.
	if snapshot.IsLiteralDirectory(snapshotFiles, pat) {
		return InputIssue{
			NodeID:  nodeID,
			Pattern: pat,
			Kind:    InputIssueDirectory,
			Detail:  fmt.Sprintf("input %q is a directory in the snapshot; use %q to match files inside it", pat, dirGlobHint(pat)),
		}
	}

	if status != nil {
		// 2. STAGED: includeDirty == false and any path in status.StagedAdded matches pat.
		if !includeDirty {
			if staged := matchFiles(pat, status.StagedAdded); len(staged) > 0 {
				target := pat
				if len(staged) == 1 {
					target = staged[0]
				}
				return InputIssue{
					NodeID:       nodeID,
					Pattern:      pat,
					Kind:         InputIssueStaged,
					Detail:       fmt.Sprintf("input %q is missing from HEAD snapshot, but exists staged in your Git index (not committed); commit it (e.g. git commit --only -- %s) or run with --include-dirty", pat, target),
					MatchedPaths: staged,
				}
			}

			// 3. UNTRACKED: includeDirty == false and any path in status.Untracked matches pat.
			if untracked := matchFiles(pat, status.Untracked); len(untracked) > 0 {
				return InputIssue{
					NodeID:       nodeID,
					Pattern:      pat,
					Kind:         InputIssueUntracked,
					Detail:       fmt.Sprintf("input %q is missing from HEAD snapshot, but exists as an untracked file in your working tree; git add & commit it or run with --include-dirty", pat),
					MatchedPaths: untracked,
				}
			}
		}

		// 4. IGNORED: any path in status.Ignored matches pat (regardless of includeDirty).
		if ignored := status.MatchIgnored(pat); len(ignored) > 0 {
			return InputIssue{
				NodeID:       nodeID,
				Pattern:      pat,
				Kind:         InputIssueIgnored,
				Detail:       fmt.Sprintf("input %q is missing from the snapshot because matching file(s) are ignored by .gitignore/.cartignore (even --include-dirty excludes ignored untracked files); force-track & commit them or remove the pattern from inputs", pat),
				MatchedPaths: ignored,
			}
		}
	}

	// 5. ABSENT: no matching file exists in snapshot or working tree.
	detail := fmt.Sprintf("input %q matches no files in the snapshot and no upstream node can create it", pat)
	if status != nil && (snapshot.IsLiteralDirectory(status.StagedAdded, pat) || snapshot.IsLiteralDirectory(status.Untracked, pat)) {
		detail += fmt.Sprintf("; %q is a directory with uncommitted files, so use %q to match files inside it", pat, dirGlobHint(pat))
	}
	return InputIssue{
		NodeID:  nodeID,
		Pattern: pat,
		Kind:    InputIssueAbsent,
		Detail:  detail,
	}
}

func matchesAnyFile(pat string, files []string) bool {
	pats := []string{pat}
	for _, p := range files {
		if plan.MatchAny(pats, p) {
			return true
		}
	}
	return false
}

func matchFiles(pat string, files []string) []string {
	if len(files) == 0 {
		return nil
	}
	pats := []string{pat}
	var matched []string
	for _, p := range files {
		if plan.MatchAny(pats, p) {
			matched = append(matched, p)
		}
	}
	sort.Strings(matched)
	return matched
}

func matchDirtyPaths(pat string, status *snapshot.WorktreeStatus) []string {
	if status == nil {
		return nil
	}
	seen := make(map[string]struct{})
	pats := []string{pat}
	addMatches := func(files []string) {
		for _, p := range files {
			if plan.MatchAny(pats, p) {
				seen[p] = struct{}{}
			}
		}
	}
	addMatches(status.Modified)
	if isGlobPattern(pat) {
		addMatches(status.StagedAdded)
		addMatches(status.Untracked)
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func overlapsAny(pat string, allowWrite []string) bool {
	for _, aw := range allowWrite {
		if plan.PatternsMayOverlap(pat, aw) {
			return true
		}
	}
	return false
}

func isGlobPattern(pat string) bool {
	return strings.ContainsAny(pat, "*?[")
}

func dirGlobHint(pat string) string {
	if norm, err := plan.NormalizePattern(pat); err == nil {
		return strings.TrimRight(norm, "/") + "/**"
	}
	return strings.TrimRight(pat, "/") + "/**"
}

func formatSamplePaths(paths []string, maxSamples int) string {
	if len(paths) <= maxSamples {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(paths[:maxSamples], ", "), len(paths)-maxSamples)
}

func sortAndDedupeIssues(issues []InputIssue, orderIdx map[string]int) []InputIssue {
	if len(issues) <= 1 {
		return issues
	}
	sort.Slice(issues, func(i, j int) bool {
		oi, okI := orderIdx[issues[i].NodeID]
		oj, okJ := orderIdx[issues[j].NodeID]
		if okI != okJ {
			return okI
		}
		if oi != oj {
			return oi < oj
		}
		if issues[i].NodeID != issues[j].NodeID {
			return issues[i].NodeID < issues[j].NodeID
		}
		return issues[i].Pattern < issues[j].Pattern
	})
	deduped := issues[:0]
	for _, iss := range issues {
		if n := len(deduped); n > 0 && deduped[n-1].NodeID == iss.NodeID && deduped[n-1].Pattern == iss.Pattern {
			continue
		}
		deduped = append(deduped, iss)
	}
	return deduped
}
