package snapshot

import (
	"bytes"
	"context"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/faultysegment/cart/cartd/internal/adr"
	"github.com/faultysegment/cart/cartd/internal/plan"
)

const maxSymlinkHops = 40

// Change describes a single file entry difference between base and candidate trees.
type Change struct {
	OldMode string
	NewMode string
	OldSHA  string
	NewSHA  string
	Status  string
	Path    string
}

// BoundaryReport summarizes formal allow_write and symlink-escape checks on a candidate Snapshot.
type BoundaryReport struct {
	Passed     bool
	Changed    []Change
	Violations []string
}

// VerifyBoundaries enforces formal write boundaries (allow_write), rejects newly added
// or converted 160000 gitlink/submodule entries, and rejects any symlink (including
// multi-hop chained symlinks or symlink loops) escaping the workspace root, purely on
// the host against Git trees.
func (s *Store) VerifyBoundaries(ctx context.Context, baseTreeSHA, candidateTreeSHA string, allowWrite []string) (*BoundaryReport, error) {
	changes, err := s.diffTreeRaw(ctx, baseTreeSHA, candidateTreeSHA)
	if err != nil {
		return nil, err
	}
	rep := &BoundaryReport{
		Passed:  true,
		Changed: changes,
	}
	changedSymlinks := make(map[string]bool)
	for _, ch := range changes {
		if !plan.MatchAny(allowWrite, ch.Path) {
			rep.Passed = false
			rep.Violations = append(rep.Violations, fmt.Sprintf("path %q (%s) is outside allow_write %v", ch.Path, ch.Status, allowWrite))
		}
		if ch.NewMode == "160000" && ch.Status != "D" && ch.OldMode != "160000" {
			rep.Passed = false
			rep.Violations = append(rep.Violations, fmt.Sprintf("path %q (%s) introduces forbidden gitlink/submodule entry (mode 160000)", ch.Path, ch.Status))
		}
		if ch.NewMode == "120000" && ch.Status != "D" {
			changedSymlinks[ch.Path] = true
		}
	}

	if len(changedSymlinks) > 0 {
		symlinks, err := s.listTreeSymlinks(ctx, candidateTreeSHA)
		if err != nil {
			return nil, fmt.Errorf("list candidate symlinks: %w", err)
		}
		paths := make([]string, 0, len(symlinks))
		for p := range symlinks {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, symPath := range paths {
			escaped, reason, traversed := resolveSymlinkInTree(symPath, symlinks)
			if !escaped {
				continue
			}
			relevant := changedSymlinks[symPath]
			if !relevant {
				for _, hop := range traversed {
					if changedSymlinks[hop] {
						relevant = true
						break
					}
				}
			}
			if relevant {
				rep.Passed = false
				rep.Violations = append(rep.Violations, fmt.Sprintf("symlink %q escapes workspace (%s)", symPath, reason))
			}
		}
	}
	return rep, nil
}

// VerifyADRBoundaries enforces host-side ADR trust boundaries on changes under docs/adr/
// purely against immutable Git trees in the private bare store (Specification Section 5.3).
//
// Rules:
//   - Returns nil immediately if no change touches "docs/adr" or "docs/adr/...".
//   - Reports a violation for every validation error in candidateTreeSHA under docs/adr/
//     (malformed frontmatter, missing fields, unknown status, invalid filename, nested
//     directories, symlinks, non-regular entries).
//   - Permits changes to regular file docs/adr/README.md (subject to allow_write checked by VerifyBoundaries).
//   - Forbids modifying or deleting any existing approved or implemented ADR in baseTreeSHA.
//   - Forbids creating or promoting any ADR with status approved or implemented in candidateTreeSHA.
//   - Permits creating, editing, or deleting a valid proposed ADR (when allow_write matches).
func (s *Store) VerifyADRBoundaries(ctx context.Context, baseTreeSHA, candidateTreeSHA string, changes []Change) ([]string, error) {
	var adrChanges []Change
	for _, ch := range changes {
		if ch.Path == adr.DefaultDir || strings.HasPrefix(ch.Path, adr.DefaultDir+"/") {
			adrChanges = append(adrChanges, ch)
		}
	}
	if len(adrChanges) == 0 {
		return nil, nil
	}
	sort.Slice(adrChanges, func(i, j int) bool {
		return adrChanges[i].Path < adrChanges[j].Path
	})

	baseEntries, err := s.ReadSubtreeEntries(ctx, baseTreeSHA, adr.DefaultDir)
	if err != nil {
		return nil, fmt.Errorf("read base %s entries: %w", adr.DefaultDir, err)
	}
	baseIdx, _ := adr.LoadFromEntries(baseEntries)

	candEntries, err := s.ReadSubtreeEntries(ctx, candidateTreeSHA, adr.DefaultDir)
	if err != nil {
		return nil, fmt.Errorf("read candidate %s entries: %w", adr.DefaultDir, err)
	}
	candIdx, candValErrs := adr.LoadFromEntries(candEntries)

	var violations []string
	candValErrPaths := make(map[string]bool, len(candValErrs))
	for _, ve := range candValErrs {
		candValErrPaths[ve.Path] = true
		violations = append(violations, fmt.Sprintf("ADR validation error: %s", ve.Error()))
	}

	for _, ch := range adrChanges {
		if ch.Path == adr.ReadmePath {
			if ch.Status != "D" && ch.NewMode != "" && ch.NewMode != "100644" && ch.NewMode != "100755" && !candValErrPaths[ch.Path] {
				violations = append(violations, fmt.Sprintf("ADR boundary violation: %q must be a regular file (mode %s)", ch.Path, ch.NewMode))
			}
			continue
		}

		baseADR, inBase := baseIdx.ByPath(ch.Path)
		candADR, inCand := candIdx.ByPath(ch.Path)

		baseProtected := inBase && (baseADR.Status == adr.StatusApproved || baseADR.Status == adr.StatusImplemented)
		if baseProtected {
			if ch.Status == "D" {
				violations = append(violations, fmt.Sprintf("ADR boundary violation: cannot delete existing %s ADR %q", baseADR.Status, ch.Path))
			} else {
				violations = append(violations, fmt.Sprintf("ADR boundary violation: cannot modify existing %s ADR %q", baseADR.Status, ch.Path))
			}
		}

		candProtected := inCand && (candADR.Status == adr.StatusApproved || candADR.Status == adr.StatusImplemented)
		if candProtected {
			if !inBase {
				violations = append(violations, fmt.Sprintf("ADR boundary violation: cannot create ADR %q with status %q (only %q is allowed)", ch.Path, candADR.Status, adr.StatusProposed))
			} else if !baseProtected {
				violations = append(violations, fmt.Sprintf("ADR boundary violation: cannot promote ADR %q from %q to %q", ch.Path, baseADR.Status, candADR.Status))
			}
		}
	}

	return violations, nil
}

func (s *Store) listTreeSymlinks(ctx context.Context, treeSHA string) (map[string]string, error) {
	out, err := s.runGitRaw(ctx, "", nil, "--git-dir", s.bareDir, "ls-tree", "-r", "-z", treeSHA)
	if err != nil {
		return nil, fmt.Errorf("git ls-tree: %w", err)
	}
	symlinks := make(map[string]string)
	for _, entry := range bytes.Split(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		tab := bytes.IndexByte(entry, '\t')
		if tab == -1 {
			continue
		}
		fields := strings.Fields(string(entry[:tab]))
		if len(fields) < 3 || fields[0] != "120000" {
			continue
		}
		sha := fields[2]
		symPath := string(entry[tab+1:])
		targetRaw, err := s.runGitRaw(ctx, "", nil, "--git-dir", s.bareDir, "cat-file", "blob", sha)
		if err != nil {
			return nil, fmt.Errorf("read symlink %q: %w", symPath, err)
		}
		symlinks[symPath] = string(targetRaw)
	}
	return symlinks, nil
}

func resolveSymlinkInTree(symPath string, symlinks map[string]string) (escaped bool, reason string, traversed []string) {
	target := symlinks[symPath]
	if target == "" || strings.HasPrefix(target, "/") || strings.ContainsRune(target, '\\') {
		return true, fmt.Sprintf("absolute or invalid target %q", target), []string{symPath}
	}

	var stack []string
	if dir := path.Dir(symPath); dir != "." && dir != "" {
		stack = strings.Split(dir, "/")
	}
	remaining := strings.Split(target, "/")
	hops := 1
	traversed = []string{symPath}

	for len(remaining) > 0 {
		seg := remaining[0]
		remaining = remaining[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(stack) == 0 {
				return true, fmt.Sprintf("target %q traverses above workspace root", target), traversed
			}
			stack = stack[:len(stack)-1]
			continue
		}
		stack = append(stack, seg)
		curPath := strings.Join(stack, "/")
		if nextTarget, isSym := symlinks[curPath]; isSym {
			hops++
			traversed = append(traversed, curPath)
			if hops > maxSymlinkHops {
				return true, fmt.Sprintf("symlink loop or depth > %d via %q", maxSymlinkHops, curPath), traversed
			}
			if nextTarget == "" || strings.HasPrefix(nextTarget, "/") || strings.ContainsRune(nextTarget, '\\') {
				return true, fmt.Sprintf("chained symlink %q has absolute or invalid target %q", curPath, nextTarget), traversed
			}
			// Replace the symlink component with its target relative to its parent directory.
			stack = stack[:len(stack)-1]
			remaining = append(strings.Split(nextTarget, "/"), remaining...)
		}
	}
	return false, "", traversed
}

func (s *Store) diffTreeRaw(ctx context.Context, baseTreeSHA, candTreeSHA string) ([]Change, error) {
	out, err := s.runGitRaw(ctx, "", nil, "--git-dir", s.bareDir, "diff-tree", "-z", "--no-renames", "-r", "--raw", baseTreeSHA, candTreeSHA)
	if err != nil {
		return nil, fmt.Errorf("git diff-tree: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	parts := bytes.Split(out, []byte{0})
	changes := make([]Change, 0, len(parts)/2)
	for i := 0; i+1 < len(parts); i += 2 {
		metaRaw := string(parts[i])
		if metaRaw == "" {
			break
		}
		filePath := string(parts[i+1])
		meta := strings.Fields(strings.TrimPrefix(metaRaw, ":"))
		if len(meta) < 5 {
			return nil, fmt.Errorf("unexpected diff-tree metadata %q", metaRaw)
		}
		changes = append(changes, Change{
			OldMode: meta[0],
			NewMode: meta[1],
			OldSHA:  meta[2],
			NewSHA:  meta[3],
			Status:  meta[4],
			Path:    filePath,
		})
	}
	return changes, nil
}
