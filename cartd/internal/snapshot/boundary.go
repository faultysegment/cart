package snapshot

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/faultysegment/cart/cartd/internal/plan"
)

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

// VerifyBoundaries enforces formal write boundaries (allow_write) and rejects any symlink
// escaping the workspace root, purely on the host against Git trees.
func (s *Store) VerifyBoundaries(ctx context.Context, baseTreeSHA, candidateTreeSHA string, allowWrite []string) (*BoundaryReport, error) {
	changes, err := s.diffTreeRaw(ctx, baseTreeSHA, candidateTreeSHA)
	if err != nil {
		return nil, err
	}
	rep := &BoundaryReport{
		Passed:  true,
		Changed: changes,
	}
	for _, ch := range changes {
		if !plan.MatchAny(allowWrite, ch.Path) {
			rep.Passed = false
			rep.Violations = append(rep.Violations, fmt.Sprintf("path %q (%s) is outside allow_write %v", ch.Path, ch.Status, allowWrite))
		}
		if ch.NewMode == "120000" && ch.Status != "D" {
			target, err := s.runGit(ctx, "", nil, "--git-dir", s.bareDir, "cat-file", "blob", ch.NewSHA)
			if err != nil {
				return nil, fmt.Errorf("read symlink %q: %w", ch.Path, err)
			}
			if symlinkEscapesWorkspace(ch.Path, target) {
				rep.Passed = false
				rep.Violations = append(rep.Violations, fmt.Sprintf("symlink %q points outside workspace (%q)", ch.Path, target))
			}
		}
	}
	return rep, nil
}

func symlinkEscapesWorkspace(relPath, target string) bool {
	if target == "" || strings.HasPrefix(target, "/") || strings.ContainsRune(target, '\\') {
		return true
	}
	resolved := path.Clean(path.Join(path.Dir(relPath), target))
	return resolved == ".." || strings.HasPrefix(resolved, "../") || strings.HasPrefix(resolved, "/")
}

func (s *Store) diffTreeRaw(ctx context.Context, baseTreeSHA, candTreeSHA string) ([]Change, error) {
	out, err := s.runGit(ctx, "", nil, "--git-dir", s.bareDir, "diff-tree", "--no-renames", "-r", "--raw", baseTreeSHA, candTreeSHA)
	if err != nil {
		return nil, fmt.Errorf("git diff-tree: %w", err)
	}
	if out == "" {
		return nil, nil
	}
	lines := strings.Split(out, "\n")
	changes := make([]Change, 0, len(lines))
	for _, line := range lines {
		if line == "" {
			continue
		}
		tabIdx := strings.IndexByte(line, '\t')
		if tabIdx == -1 {
			return nil, fmt.Errorf("unexpected diff-tree line %q", line)
		}
		meta := strings.Fields(strings.TrimPrefix(line[:tabIdx], ":"))
		if len(meta) < 5 {
			return nil, fmt.Errorf("unexpected diff-tree metadata %q", line)
		}
		changes = append(changes, Change{
			OldMode: meta[0],
			NewMode: meta[1],
			OldSHA:  meta[2],
			NewSHA:  meta[3],
			Status:  meta[4],
			Path:    line[tabIdx+1:],
		})
	}
	return changes, nil
}
