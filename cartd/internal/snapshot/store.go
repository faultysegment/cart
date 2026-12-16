package snapshot

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// Store manages cartd's private bare Git repository and exports accepted per-step branches
// into the user's repository without touching the user's active branch or working tree.
type Store struct {
	bareDir     string
	userRepoDir string
	mu          sync.Mutex // serializes bare repo ref & worktree metadata updates
}

// Open opens or initializes cartd's private bare Git store associated with userRepoDir.
func Open(bareDir string, userRepoDir string) (*Store, error) {
	if bareDir == "" || userRepoDir == "" {
		return nil, fmt.Errorf("bareDir and userRepoDir are required")
	}
	absBare, err := filepath.Abs(bareDir)
	if err != nil {
		return nil, err
	}
	absUser, err := filepath.Abs(userRepoDir)
	if err != nil {
		return nil, err
	}
	s := &Store{
		bareDir:     absBare,
		userRepoDir: absUser,
	}
	userFmt, err := s.runGit(context.Background(), absUser, nil, "rev-parse", "--show-object-format")
	if err != nil {
		return nil, fmt.Errorf("detect user repo git object format: %w", err)
	}
	if userFmt == "" {
		userFmt = "sha1"
	}

	needInit := false
	if _, err := os.Stat(filepath.Join(absBare, "HEAD")); os.IsNotExist(err) {
		needInit = true
	} else if err == nil {
		bareFmt, fmtErr := s.runGit(context.Background(), "", nil, "--git-dir", absBare, "rev-parse", "--show-object-format")
		if fmtErr == nil && bareFmt != "" && bareFmt != userFmt {
			refs, refErr := s.runGit(context.Background(), "", nil, "--git-dir", absBare, "for-each-ref")
			if refErr == nil && strings.TrimSpace(refs) == "" {
				if rmErr := os.RemoveAll(absBare); rmErr != nil {
					return nil, fmt.Errorf("remove mismatched empty bare dir: %w", rmErr)
				}
				needInit = true
			} else {
				return nil, fmt.Errorf("bare store object format %q mismatches user repo %q", bareFmt, userFmt)
			}
		}
	}

	if needInit {
		if err := os.MkdirAll(absBare, 0o700); err != nil {
			return nil, fmt.Errorf("mkdir bare dir: %w", err)
		}
		if _, err := s.runGit(context.Background(), "", nil, "init", "--bare", "--object-format="+userFmt, absBare); err != nil {
			return nil, fmt.Errorf("git init --bare: %w", err)
		}
		// Disable hooks permanently inside the private bare store.
		if _, err := s.runGit(context.Background(), "", nil, "--git-dir", absBare, "config", "core.hooksPath", "/dev/null"); err != nil {
			return nil, fmt.Errorf("disable bare hooks: %w", err)
		}
	}
	return s, nil
}

// BareDir returns the path to cartd's private bare Git repository.
func (s *Store) BareDir() string { return s.bareDir }

// UserRepoDir returns the path to the user's repository.
func (s *Store) UserRepoDir() string { return s.userRepoDir }

func (s *Store) runGit(ctx context.Context, dir string, extraEnv []string, args ...string) (string, error) {
	out, err := s.runGitRaw(ctx, dir, extraEnv, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func (s *Store) runGitRaw(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
	fullArgs := append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	if dir != "" {
		cmd.Dir = dir
	}
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	env = append(env, extraEnv...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// CaptureRoot imports the user's HEAD (or dirty working tree if includeDirty) into the private bare store.
func (s *Store) CaptureRoot(ctx context.Context, includeDirty bool) (commitSHA, treeSHA string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.runGit(ctx, "", nil, "--git-dir", s.bareDir, "fetch", "--no-tags", s.userRepoDir, "HEAD"); err != nil {
		return "", "", fmt.Errorf("fetch user HEAD: %w", err)
	}
	headCommit, err := s.runGit(ctx, "", nil, "--git-dir", s.bareDir, "rev-parse", "FETCH_HEAD")
	if err != nil {
		return "", "", fmt.Errorf("resolve FETCH_HEAD: %w", err)
	}
	headTree, err := s.runGit(ctx, "", nil, "--git-dir", s.bareDir, "rev-parse", headCommit+"^{tree}")
	if err != nil {
		return "", "", fmt.Errorf("resolve HEAD tree: %w", err)
	}
	if !includeDirty {
		return headCommit, headTree, nil
	}
	tree, err := s.captureDirLocked(ctx, s.userRepoDir, headTree)
	if err != nil {
		return "", "", fmt.Errorf("capture dirty workspace: %w", err)
	}
	dirtyCommit, err := s.commitTreeLocked(ctx, tree, []string{headCommit}, "cart:root", "capture dirty root snapshot")
	if err != nil {
		return "", "", err
	}
	return dirtyCommit, tree, nil
}

// CreateOrphanBase creates a single history-free orphan commit for treeSHA in the private bare store.
func (s *Store) CreateOrphanBase(ctx context.Context, treeSHA string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commitTreeLocked(ctx, treeSHA, nil, "cart:base", "base snapshot")
}

// ProvisionWorktree checks out commitSHA into a detached worktree at attemptDir.
func (s *Store) ProvisionWorktree(ctx context.Context, attemptDir string, commitSHA string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(attemptDir), 0o700); err != nil {
		return fmt.Errorf("mkdir worktree parent: %w", err)
	}
	if _, err := s.runGit(ctx, "", nil, "--git-dir", s.bareDir, "worktree", "add", "--detach", attemptDir, commitSHA); err != nil {
		return fmt.Errorf("git worktree add: %w", err)
	}
	return nil
}

// RemoveWorktree forcefully removes a detached worktree and prunes stale metadata.
func (s *Store) RemoveWorktree(ctx context.Context, attemptDir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.runGit(ctx, "", nil, "--git-dir", s.bareDir, "worktree", "remove", "--force", attemptDir)
	_ = os.RemoveAll(attemptDir)
	_, _ = s.runGit(ctx, "", nil, "--git-dir", s.bareDir, "worktree", "prune")
	return nil
}

// CaptureWorkspace snapshots attemptDir directly into the private bare store as a Git tree,
// completely ignoring any .git directory or hooks planted inside attemptDir.
// When baseTreeSHA is non-empty, the temporary index is seeded from baseTreeSHA first so
// already-tracked files matching .gitignore are preserved without false deletions.
func (s *Store) CaptureWorkspace(ctx context.Context, attemptDir string, baseTreeSHA string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.captureDirLocked(ctx, attemptDir, baseTreeSHA)
}

func (s *Store) captureDirLocked(ctx context.Context, workDir string, baseTreeSHA string) (string, error) {
	tmpDir, err := os.MkdirTemp("", "cart-idx-*")
	if err != nil {
		return "", fmt.Errorf("create temp index dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	idxFile := filepath.Join(tmpDir, "index")
	env := []string{"GIT_INDEX_FILE=" + idxFile}

	if baseTreeSHA != "" {
		if _, err := s.runGit(ctx, workDir, env, "--git-dir", s.bareDir, "read-tree", baseTreeSHA); err != nil {
			return "", fmt.Errorf("capture workspace read-tree: %w", err)
		}
	}

	addArgs := []string{"--git-dir", s.bareDir, "--work-tree", workDir}
	if baseTreeSHA != "" {
		// Read .cartignore from the trusted base tree (never an untrusted Executor edit or symlink).
		if rawIgnore, err := s.runGitRaw(ctx, "", nil, "--git-dir", s.bareDir, "cat-file", "blob", baseTreeSHA+":.cartignore"); err == nil {
			ignoreFile := filepath.Join(tmpDir, ".cartignore")
			if wErr := os.WriteFile(ignoreFile, rawIgnore, 0o600); wErr == nil {
				addArgs = append([]string{"-c", "core.excludesFile=" + ignoreFile}, addArgs...)
			}
		}
	} else {
		cartIgnore := filepath.Join(workDir, ".cartignore")
		if info, err := os.Lstat(cartIgnore); err == nil && info.Mode().IsRegular() {
			addArgs = append([]string{"-c", "core.excludesFile=" + cartIgnore}, addArgs...)
		}
	}
	addArgs = append(addArgs, "add", "-A", "--", ".")
	if _, err := s.runGit(ctx, workDir, env, addArgs...); err != nil {
		return "", fmt.Errorf("capture workspace add: %w", err)
	}
	treeSHA, err := s.runGit(ctx, workDir, env, "--git-dir", s.bareDir, "write-tree")
	if err != nil {
		return "", fmt.Errorf("capture workspace write-tree: %w", err)
	}
	return treeSHA, nil
}

func (s *Store) commitTreeLocked(ctx context.Context, treeSHA string, parents []string, author, message string) (string, error) {
	args := []string{"--git-dir", s.bareDir, "commit-tree", treeSHA}
	for _, p := range parents {
		if p != "" {
			args = append(args, "-p", p)
		}
	}
	args = append(args, "-m", message)
	env := []string{
		"GIT_AUTHOR_NAME=" + author,
		"GIT_AUTHOR_EMAIL=cart@local",
		"GIT_COMMITTER_NAME=cartd",
		"GIT_COMMITTER_EMAIL=cart@local",
	}
	sha, err := s.runGit(ctx, "", env, args...)
	if err != nil {
		return "", fmt.Errorf("git commit-tree: %w", err)
	}
	return sha, nil
}

// RecordAcceptedStep commits treeSHA with parentCommitSHAs in the private bare store and exports
// it to refs/heads/cart/<runID>/<nodeID> in the user's repository without modifying HEAD or working tree.
func (s *Store) RecordAcceptedStep(ctx context.Context, runID, nodeID string, parentCommitSHAs []string, treeSHA, author, message string) (commitSHA, exportedBranch string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	commitSHA, err = s.commitTreeLocked(ctx, treeSHA, parentCommitSHAs, author, message)
	if err != nil {
		return "", "", err
	}
	internalRef := fmt.Sprintf("refs/cart/runs/%s/nodes/%s", runID, nodeID)
	if _, err := s.runGit(ctx, "", nil, "--git-dir", s.bareDir, "update-ref", internalRef, commitSHA); err != nil {
		return "", "", fmt.Errorf("update internal ref: %w", err)
	}
	exportedBranch = fmt.Sprintf("cart/%s/%s", runID, nodeID)
	targetRefSpec := fmt.Sprintf("+%s:refs/heads/%s", internalRef, exportedBranch)
	if _, err := s.runGit(ctx, s.userRepoDir, nil, "fetch", "--no-tags", s.bareDir, targetRefSpec); err != nil {
		return "", "", fmt.Errorf("export branch %q to user repo: %w", exportedBranch, err)
	}
	return commitSHA, exportedBranch, nil
}

// CleanRunBranches deletes all exported cart/<runID>/* branches in the user repo and matching internal refs.
func (s *Store) CleanRunBranches(ctx context.Context, runID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	out, err := s.runGit(ctx, s.userRepoDir, nil, "for-each-ref", "--format=%(refname)", fmt.Sprintf("refs/heads/cart/%s/", runID))
	if err != nil {
		return fmt.Errorf("list user run branches: %w", err)
	}
	for _, ref := range strings.Split(out, "\n") {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		if _, err := s.runGit(ctx, s.userRepoDir, nil, "update-ref", "-d", ref); err != nil {
			return fmt.Errorf("delete user ref %q: %w", ref, err)
		}
	}

	internalOut, err := s.runGit(ctx, "", nil, "--git-dir", s.bareDir, "for-each-ref", "--format=%(refname)", fmt.Sprintf("refs/cart/runs/%s/", runID))
	if err == nil {
		for _, ref := range strings.Split(internalOut, "\n") {
			ref = strings.TrimSpace(ref)
			if ref == "" {
				continue
			}
			_, _ = s.runGit(ctx, "", nil, "--git-dir", s.bareDir, "update-ref", "-d", ref)
		}
	}
	return nil
}

// DiffText returns a unified diff between two trees inside the private bare store.
func (s *Store) DiffText(ctx context.Context, baseTreeSHA, candTreeSHA string) (string, error) {
	return s.runGit(ctx, "", nil, "--git-dir", s.bareDir, "diff-tree", "--no-renames", "-p", baseTreeSHA, candTreeSHA)
}
