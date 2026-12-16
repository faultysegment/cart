package snapshot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// JoinTrees deterministically combines non-overlapping branch tree deltas over lcaTreeSHA
// purely via Git index plumbing without touching any working tree.
func (s *Store) JoinTrees(ctx context.Context, lcaTreeSHA string, branchTreeSHAs []string) (string, error) {
	if len(branchTreeSHAs) < 2 {
		return "", fmt.Errorf("JoinTrees requires at least 2 branch trees")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tmpDir, err := os.MkdirTemp("", "cart-join-*")
	if err != nil {
		return "", fmt.Errorf("create join index dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	idxFile := filepath.Join(tmpDir, "index")
	env := []string{"GIT_INDEX_FILE=" + idxFile}

	if _, err := s.runGit(ctx, "", env, "--git-dir", s.bareDir, "read-tree", lcaTreeSHA); err != nil {
		return "", fmt.Errorf("read-tree lca: %w", err)
	}

	touched := make(map[string]int)
	for i, branchTree := range branchTreeSHAs {
		changes, err := s.diffTreeRaw(ctx, lcaTreeSHA, branchTree)
		if err != nil {
			return "", fmt.Errorf("diff branch %d against lca: %w", i, err)
		}
		for _, ch := range changes {
			if prev, conflict := touched[ch.Path]; conflict {
				return "", fmt.Errorf("join conflict on path %q between branch %d and branch %d", ch.Path, prev, i)
			}
			touched[ch.Path] = i
			if ch.Status == "D" {
				if _, err := s.runGit(ctx, "", env, "--git-dir", s.bareDir, "update-index", "--force-remove", "--", ch.Path); err != nil {
					return "", fmt.Errorf("join remove %q: %w", ch.Path, err)
				}
			} else {
				spec := fmt.Sprintf("%s,%s,%s", ch.NewMode, ch.NewSHA, ch.Path)
				if _, err := s.runGit(ctx, "", env, "--git-dir", s.bareDir, "update-index", "--add", "--cacheinfo", spec); err != nil {
					return "", fmt.Errorf("join apply %q: %w", ch.Path, err)
				}
			}
		}
	}

	joinedTree, err := s.runGit(ctx, "", env, "--git-dir", s.bareDir, "write-tree")
	if err != nil {
		return "", fmt.Errorf("join write-tree: %w", err)
	}
	return joinedTree, nil
}

// WriteMergeCandidateDiffs writes read-only unified diffs for each candidate snapshot
// against baseTreeSHA into outDir (<candidate-id>.diff).
func (s *Store) WriteMergeCandidateDiffs(ctx context.Context, outDir string, baseTreeSHA string, candidates map[string]string) error {
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return fmt.Errorf("mkdir merge diff dir: %w", err)
	}
	ids := make([]string, 0, len(candidates))
	for id := range candidates {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		diff, err := s.DiffText(ctx, baseTreeSHA, candidates[id])
		if err != nil {
			return fmt.Errorf("diff candidate %q: %w", id, err)
		}
		p := filepath.Join(outDir, id+".diff")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return fmt.Errorf("mkdir diff parent %q: %w", filepath.Dir(p), err)
		}
		if err := os.WriteFile(p, []byte(diff), 0o444); err != nil {
			return fmt.Errorf("write diff %q: %w", p, err)
		}
	}
	return nil
}
