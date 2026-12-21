package snapshot

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/faultysegment/cart/cartd/internal/adr"
	"github.com/faultysegment/cart/cartd/internal/plan"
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
	return runGitRaw(ctx, dir, extraEnv, args...)
}

func runGitRaw(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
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

func runGitReadOnlyRaw(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
	roArgs := append([]string{"--no-optional-locks"}, args...)
	roEnv := append([]string{"GIT_OPTIONAL_LOCKS=0"}, extraEnv...)
	return runGitRaw(ctx, dir, roEnv, roArgs...)
}

func (s *Store) runGitWithStdin(ctx context.Context, dir string, extraEnv []string, stdin []byte, args ...string) ([]byte, error) {
	fullArgs := append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	if dir != "" {
		cmd.Dir = dir
	}
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	env = append(env, extraEnv...)
	cmd.Env = env
	cmd.Stdin = bytes.NewReader(stdin)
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

// MaterializeTree exports treeSHA from cartd's private bare store into a fresh,
// self-contained, history-free directory at targetDir with zero .git metadata,
// zero bare-store references, and zero remotes.
func (s *Store) MaterializeTree(ctx context.Context, targetDir string, treeSHA string) error {
	if strings.TrimSpace(targetDir) == "" {
		return fmt.Errorf("targetDir is required")
	}
	if strings.TrimSpace(treeSHA) == "" {
		return fmt.Errorf("treeSHA is required")
	}
	if strings.HasPrefix(treeSHA, "-") {
		return fmt.Errorf("invalid treeSHA %q", treeSHA)
	}

	absTarget, err := filepath.Abs(targetDir)
	if err != nil {
		return fmt.Errorf("resolve targetDir %q: %w", targetDir, err)
	}

	createdDir := false
	if info, err := os.Lstat(absTarget); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("targetDir %q exists and is not a directory", targetDir)
		}
		entries, readErr := os.ReadDir(absTarget)
		if readErr != nil {
			return fmt.Errorf("read targetDir %q: %w", targetDir, readErr)
		}
		if len(entries) > 0 {
			return fmt.Errorf("targetDir %q must be empty", targetDir)
		}
		if err := os.Chmod(absTarget, 0o700); err != nil {
			return fmt.Errorf("chmod targetDir %q: %w", targetDir, err)
		}
	} else if os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(absTarget), 0o700); err != nil {
			return fmt.Errorf("mkdir targetDir parent: %w", err)
		}
		if err := os.Mkdir(absTarget, 0o700); err != nil {
			return fmt.Errorf("mkdir targetDir: %w", err)
		}
		if err := os.Chmod(absTarget, 0o700); err != nil {
			_ = removeTreeWritable(absTarget)
			return fmt.Errorf("chmod targetDir: %w", err)
		}
		createdDir = true
	} else {
		return fmt.Errorf("lstat targetDir %q: %w", targetDir, err)
	}

	cleanupOnErr := func() {
		if createdDir {
			_ = removeTreeWritable(absTarget)
		}
	}

	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(
		cmdCtx,
		"git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"--git-dir", s.bareDir,
		"archive", "--format=tar", treeSHA,
	)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cleanupOnErr()
		return fmt.Errorf("git archive stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		cleanupOnErr()
		return fmt.Errorf("start git archive %s: %w", treeSHA, err)
	}

	extractErr := extractTarStream(stdout, absTarget)
	if extractErr != nil {
		cancel()
		waitErr := cmd.Wait()
		cleanupOnErr()
		if waitErr != nil && stderr.Len() > 0 {
			return fmt.Errorf("materialize tree %s: %w (git archive stderr: %s)", treeSHA, extractErr, strings.TrimSpace(stderr.String()))
		}
		return fmt.Errorf("materialize tree %s: %w", treeSHA, extractErr)
	}
	if err := cmd.Wait(); err != nil {
		cleanupOnErr()
		return fmt.Errorf("git archive %s: %w: %s", treeSHA, err, strings.TrimSpace(stderr.String()))
	}

	if _, err := os.Lstat(filepath.Join(absTarget, ".git")); err == nil {
		cleanupOnErr()
		return fmt.Errorf("materialized workspace %q unexpectedly contains .git", targetDir)
	} else if !os.IsNotExist(err) {
		cleanupOnErr()
		return fmt.Errorf("verify materialized workspace .git absence: %w", err)
	}
	return nil
}

// RemoveMaterializedWorkspace removes a materialized workspace directory cleanly.
func (s *Store) RemoveMaterializedWorkspace(targetDir string) error {
	if strings.TrimSpace(targetDir) == "" {
		return nil
	}
	return removeTreeWritable(targetDir)
}

// NeutralizeGitEntries walks dir using os.Lstat (never following symlinks) and deletes
// any .git file, symlink, or directory planted at root or any nested subdirectory before capture.
func NeutralizeGitEntries(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return fmt.Errorf("dir is required")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("lstat %q: %w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%q is not a directory", dir)
	}
	return neutralizeGitDir(dir)
}

func neutralizeGitDir(current string) error {
	entries, err := os.ReadDir(current)
	if err != nil {
		return fmt.Errorf("read dir %q: %w", current, err)
	}
	for _, entry := range entries {
		full := filepath.Join(current, entry.Name())
		info, err := os.Lstat(full)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("lstat %q: %w", full, err)
		}
		if entry.Name() == ".git" {
			isDir := info.Mode()&os.ModeSymlink == 0 && info.IsDir()
			if err := removeWithWritableParent(current, full, isDir); err != nil {
				return fmt.Errorf("remove %q: %w", full, err)
			}
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if info.IsDir() {
			if err := neutralizeGitDir(full); err != nil {
				return err
			}
		}
	}
	return nil
}

func removeWithWritableParent(parentDir, target string, isDir bool) error {
	removeOnce := func() error {
		if isDir {
			return removeTreeWritable(target)
		}
		return os.Remove(target)
	}
	err := removeOnce()
	if err == nil || os.IsNotExist(err) {
		return nil
	}
	if parentInfo, statErr := os.Lstat(parentDir); statErr == nil && parentInfo.IsDir() {
		origPerm := parentInfo.Mode().Perm()
		if origPerm&0o200 == 0 {
			if chErr := os.Chmod(parentDir, origPerm|0o700); chErr == nil {
				defer func() { _ = os.Chmod(parentDir, origPerm) }()
				if retryErr := removeOnce(); retryErr == nil || os.IsNotExist(retryErr) {
					return nil
				} else {
					return retryErr
				}
			}
		}
	}
	return err
}

func removeTreeWritable(target string) error {
	err := os.RemoveAll(target)
	if err == nil || os.IsNotExist(err) {
		return nil
	}
	_ = filepath.WalkDir(target, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if info, lErr := os.Lstat(p); lErr == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink == 0 && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(target)
}

func extractTarStream(r io.Reader, targetDir string) error {
	absTarget, err := filepath.Abs(targetDir)
	if err != nil {
		return fmt.Errorf("resolve targetDir: %w", err)
	}
	tr := tar.NewReader(r)
	symlinks := make(map[string]string)

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar header: %w", err)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader || hdr.Name == "pax_global_header" {
			continue
		}

		cleaned, skip, err := cleanTarPath(hdr.Name)
		if err != nil {
			return err
		}
		if skip {
			continue
		}
		if cleaned == "." {
			if hdr.Typeflag == tar.TypeDir {
				continue
			}
			return fmt.Errorf("invalid tar root entry %q (type %q)", hdr.Name, hdr.Typeflag)
		}

		dst := filepath.Join(absTarget, filepath.FromSlash(cleaned))
		rel, err := filepath.Rel(absTarget, dst)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return fmt.Errorf("tar entry %q escapes target directory", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := ensureNoSymlinkParent(absTarget, cleaned); err != nil {
				return err
			}
			if info, lErr := os.Lstat(dst); lErr == nil {
				if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
					return fmt.Errorf("tar directory %q conflicts with existing non-directory", cleaned)
				}
			} else if !os.IsNotExist(lErr) {
				return fmt.Errorf("lstat %q: %w", cleaned, lErr)
			}
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return fmt.Errorf("mkdir %q: %w", cleaned, err)
			}

		case tar.TypeReg, tar.TypeRegA:
			if err := ensureNoSymlinkParent(absTarget, cleaned); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return fmt.Errorf("mkdir parent for %q: %w", cleaned, err)
			}
			if info, lErr := os.Lstat(dst); lErr == nil && info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("tar file %q conflicts with existing symlink", cleaned)
			}
			mode := os.FileMode(0o644)
			if hdr.Mode&0o111 != 0 {
				mode = 0o755
			}
			f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return fmt.Errorf("create %q: %w", cleaned, err)
			}
			if _, err := io.Copy(f, tr); err != nil {
				_ = f.Close()
				return fmt.Errorf("write %q: %w", cleaned, err)
			}
			if err := f.Chmod(mode); err != nil {
				_ = f.Close()
				return fmt.Errorf("chmod %q: %w", cleaned, err)
			}
			if err := f.Close(); err != nil {
				return fmt.Errorf("close %q: %w", cleaned, err)
			}

		case tar.TypeSymlink:
			if err := validateRelativeSymlinkTarget(cleaned, hdr.Linkname); err != nil {
				return err
			}
			if err := ensureNoSymlinkParent(absTarget, cleaned); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return fmt.Errorf("mkdir parent for symlink %q: %w", cleaned, err)
			}
			if err := os.Symlink(hdr.Linkname, dst); err != nil {
				return fmt.Errorf("create symlink %q -> %q: %w", cleaned, hdr.Linkname, err)
			}
			symlinks[cleaned] = hdr.Linkname

		case tar.TypeLink:
			linkClean, linkSkip, err := cleanTarPath(hdr.Linkname)
			if err != nil || linkSkip || linkClean == "." {
				return fmt.Errorf("hardlink %q target %q is outside target directory or invalid", cleaned, hdr.Linkname)
			}
			linkSrc := filepath.Join(absTarget, filepath.FromSlash(linkClean))
			linkRel, relErr := filepath.Rel(absTarget, linkSrc)
			if relErr != nil || linkRel == ".." || strings.HasPrefix(linkRel, ".."+string(filepath.Separator)) || filepath.IsAbs(linkRel) {
				return fmt.Errorf("hardlink %q target %q escapes target directory", cleaned, hdr.Linkname)
			}
			if err := ensureNoSymlinkParent(absTarget, linkClean); err != nil {
				return err
			}
			linkInfo, lErr := os.Lstat(linkSrc)
			if lErr != nil || !linkInfo.Mode().IsRegular() {
				return fmt.Errorf("hardlink %q target %q must reference an existing regular file inside target directory", cleaned, hdr.Linkname)
			}
			if err := ensureNoSymlinkParent(absTarget, cleaned); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return fmt.Errorf("mkdir parent for hardlink %q: %w", cleaned, err)
			}
			if err := os.Link(linkSrc, dst); err != nil {
				return fmt.Errorf("create hardlink %q -> %q: %w", cleaned, linkClean, err)
			}

		case tar.TypeChar, tar.TypeBlock:
			return fmt.Errorf("forbidden device node tar entry %q", hdr.Name)
		case tar.TypeFifo:
			return fmt.Errorf("forbidden FIFO tar entry %q", hdr.Name)
		default:
			return fmt.Errorf("unsupported tar entry %q (type %q)", hdr.Name, hdr.Typeflag)
		}
	}

	if len(symlinks) > 0 {
		symPaths := make([]string, 0, len(symlinks))
		for p := range symlinks {
			symPaths = append(symPaths, p)
		}
		sort.Strings(symPaths)
		for _, symPath := range symPaths {
			if escaped, reason, _ := resolveSymlinkInTree(symPath, symlinks); escaped {
				return fmt.Errorf("symlink %q escapes target directory (%s)", symPath, reason)
			}
		}
	}

	if _, err := os.Lstat(filepath.Join(absTarget, ".git")); err == nil {
		return fmt.Errorf("materialized workspace %q unexpectedly contains .git", targetDir)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("verify .git absence: %w", err)
	}
	return nil
}

func cleanTarPath(raw string) (cleaned string, skip bool, err error) {
	if raw == "" {
		return "", false, fmt.Errorf("empty tar entry path")
	}
	if strings.ContainsRune(raw, '\x00') {
		return "", false, fmt.Errorf("tar entry path %q contains NUL byte", raw)
	}
	if strings.HasPrefix(raw, "/") || filepath.IsAbs(raw) {
		return "", false, fmt.Errorf("tar entry path %q must be relative", raw)
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", false, fmt.Errorf("tar entry path %q contains parent traversal", raw)
		}
	}
	cleaned = path.Clean(raw)
	if cleaned == "" || strings.HasPrefix(cleaned, "/") || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false, fmt.Errorf("tar entry path %q is invalid", raw)
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".." {
			return "", false, fmt.Errorf("tar entry path %q contains parent traversal", raw)
		}
		if seg == ".git" {
			return "", true, nil
		}
	}
	return cleaned, false, nil
}

func validateRelativeSymlinkTarget(symPath, target string) error {
	if target == "" || strings.ContainsRune(target, '\x00') || strings.HasPrefix(target, "/") || strings.ContainsRune(target, '\\') || filepath.IsAbs(target) {
		return fmt.Errorf("symlink %q has absolute or invalid target %q", symPath, target)
	}
	var stack []string
	if dir := path.Dir(symPath); dir != "." && dir != "" {
		stack = strings.Split(dir, "/")
	}
	for _, seg := range strings.Split(target, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(stack) == 0 {
				return fmt.Errorf("symlink %q target %q escapes workspace root", symPath, target)
			}
			stack = stack[:len(stack)-1]
			continue
		}
		stack = append(stack, seg)
	}
	return nil
}

func ensureNoSymlinkParent(absTarget, relSlash string) error {
	parts := strings.Split(relSlash, "/")
	cur := absTarget
	for i := 0; i < len(parts)-1; i++ {
		cur = filepath.Join(cur, parts[i])
		info, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return fmt.Errorf("lstat parent %q: %w", strings.Join(parts[:i+1], "/"), err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("cannot extract %q through symlink parent %q", relSlash, strings.Join(parts[:i+1], "/"))
		}
		if !info.IsDir() {
			return fmt.Errorf("parent %q for %q is not a directory", strings.Join(parts[:i+1], "/"), relSlash)
		}
	}
	return nil
}

const indexPathBatchSize = 500

// ReadSubtreeEntries reads all entries under prefix directly from treeSHA in the private
// bare store using git ls-tree -r -z and cat-file blob.
// If prefix is absent from treeSHA, it returns an empty slice and nil error.
func (s *Store) ReadSubtreeEntries(ctx context.Context, treeSHA, prefix string) ([]adr.TreeEntry, error) {
	if strings.TrimSpace(treeSHA) == "" {
		return nil, fmt.Errorf("treeSHA is required")
	}
	cleanPrefix := strings.TrimRight(strings.TrimSpace(prefix), "/")
	args := []string{"--git-dir", s.bareDir, "ls-tree", "-r", "-z", treeSHA}
	if cleanPrefix != "" {
		args = append(args, "--", cleanPrefix)
	}
	out, err := runGitReadOnlyRaw(ctx, "", nil, args...)
	if err != nil {
		return nil, fmt.Errorf("read subtree entries %q in %q: %w", prefix, treeSHA, err)
	}
	if len(out) == 0 {
		return nil, nil
	}

	rawEntries := bytes.Split(out, []byte{0})
	entries := make([]adr.TreeEntry, 0, len(rawEntries))
	for _, rec := range rawEntries {
		if len(rec) == 0 {
			continue
		}
		tab := bytes.IndexByte(rec, '\t')
		if tab == -1 {
			return nil, fmt.Errorf("unexpected ls-tree record %q", string(rec))
		}
		fields := strings.Fields(string(rec[:tab]))
		if len(fields) < 3 {
			return nil, fmt.Errorf("unexpected ls-tree metadata %q", string(rec[:tab]))
		}
		mode, objType, sha := fields[0], fields[1], fields[2]
		entryPath := string(rec[tab+1:])

		var content []byte
		if objType == "blob" {
			content, err = runGitReadOnlyRaw(ctx, "", nil, "--git-dir", s.bareDir, "cat-file", "blob", sha)
			if err != nil {
				return nil, fmt.Errorf("read blob %q (%s): %w", entryPath, sha, err)
			}
		}
		entries = append(entries, adr.TreeEntry{
			Path:    entryPath,
			Mode:    mode,
			Content: content,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Path < entries[j].Path
	})
	return entries, nil
}

// CreateFilteredTree returns a Git tree SHA identical to baseTreeSHA with all hiddenPaths removed.
// When hiddenPaths is empty, baseTreeSHA is returned directly without modifying the bare store.
func (s *Store) CreateFilteredTree(ctx context.Context, baseTreeSHA string, hiddenPaths []string) (string, error) {
	if strings.TrimSpace(baseTreeSHA) == "" {
		return "", fmt.Errorf("baseTreeSHA is required")
	}
	paths := normalizeUniquePaths(hiddenPaths)
	if len(paths) == 0 {
		return baseTreeSHA, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tmpDir, err := os.MkdirTemp("", "cart-filter-*")
	if err != nil {
		return "", fmt.Errorf("create temp filter index dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	idxFile := filepath.Join(tmpDir, "index")
	env := []string{"GIT_INDEX_FILE=" + idxFile}

	if _, err := s.runGit(ctx, "", env, "--git-dir", s.bareDir, "read-tree", baseTreeSHA); err != nil {
		return "", fmt.Errorf("filter tree read-tree: %w", err)
	}
	if err := s.removePathsFromIndexLocked(ctx, tmpDir, env, paths); err != nil {
		return "", fmt.Errorf("filter tree remove hidden paths: %w", err)
	}
	treeSHA, err := s.runGit(ctx, "", env, "--git-dir", s.bareDir, "write-tree")
	if err != nil {
		return "", fmt.Errorf("filter tree write-tree: %w", err)
	}
	return treeSHA, nil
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

// CaptureFilteredWorkspace snapshots attemptDir into the private bare store while preserving
// non-colliding hiddenPaths byte-for-byte from baseTreeSHA.
//
// Before indexing, every path in hiddenPaths is probed with os.Lstat in attemptDir and any
// existing file, symlink, directory, or non-directory parent component is recorded in
// collidedHidden (sorted). The temporary index is seeded from baseTreeSHA with hiddenPaths
// removed (preserving tracked .gitignore'd files outside hiddenPaths without staging false
// deletions), workspace changes are added using trusted .cartignore from baseTreeSHA, and
// exact (mode, blobSHA) entries for all non-colliding hiddenPaths are restored from
// baseTreeSHA via git update-index --index-info before git write-tree.
func (s *Store) CaptureFilteredWorkspace(ctx context.Context, attemptDir, baseTreeSHA string, hiddenPaths []string) (candTreeSHA string, collidedHidden []string, err error) {
	paths := normalizeUniquePaths(hiddenPaths)
	if len(paths) == 0 {
		s.mu.Lock()
		defer s.mu.Unlock()
		treeSHA, capErr := s.captureDirLocked(ctx, attemptDir, baseTreeSHA)
		return treeSHA, nil, capErr
	}

	collidedSet := make(map[string]bool)
	for _, p := range paths {
		collided, probeErr := probeHiddenPathCollision(attemptDir, p)
		if probeErr != nil {
			return "", nil, probeErr
		}
		if collided {
			collidedHidden = append(collidedHidden, p)
			collidedSet[p] = true
		}
	}
	sort.Strings(collidedHidden)

	var nonColliding []string
	for _, p := range paths {
		if !collidedSet[p] {
			nonColliding = append(nonColliding, p)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	treeSHA, capErr := s.captureFilteredDirLocked(ctx, attemptDir, baseTreeSHA, paths, nonColliding)
	if capErr != nil {
		return "", collidedHidden, capErr
	}
	return treeSHA, collidedHidden, nil
}

func (s *Store) captureDirLocked(ctx context.Context, workDir string, baseTreeSHA string) (string, error) {
	return s.captureFilteredDirLocked(ctx, workDir, baseTreeSHA, nil, nil)
}

func (s *Store) captureFilteredDirLocked(ctx context.Context, workDir string, baseTreeSHA string, hiddenPaths []string, restorePaths []string) (string, error) {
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
		if len(hiddenPaths) > 0 {
			if err := s.removePathsFromIndexLocked(ctx, tmpDir, env, hiddenPaths); err != nil {
				return "", fmt.Errorf("capture workspace remove hidden paths: %w", err)
			}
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

	if baseTreeSHA != "" && len(restorePaths) > 0 {
		if err := s.restoreIndexEntriesFromTreeLocked(ctx, env, baseTreeSHA, restorePaths); err != nil {
			return "", fmt.Errorf("capture workspace restore hidden paths: %w", err)
		}
	}

	treeSHA, err := s.runGit(ctx, workDir, env, "--git-dir", s.bareDir, "write-tree")
	if err != nil {
		return "", fmt.Errorf("capture workspace write-tree: %w", err)
	}
	return treeSHA, nil
}

func (s *Store) removePathsFromIndexLocked(ctx context.Context, tmpDir string, env []string, paths []string) error {
	emptyWT := filepath.Join(tmpDir, "empty-wt")
	if err := os.MkdirAll(emptyWT, 0o700); err != nil {
		return fmt.Errorf("mkdir empty worktree: %w", err)
	}
	for start := 0; start < len(paths); start += indexPathBatchSize {
		end := start + indexPathBatchSize
		if end > len(paths) {
			end = len(paths)
		}
		args := append([]string{"--git-dir", s.bareDir, "--work-tree", emptyWT, "update-index", "--force-remove", "--"}, paths[start:end]...)
		if _, err := s.runGit(ctx, emptyWT, env, args...); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) restoreIndexEntriesFromTreeLocked(ctx context.Context, env []string, baseTreeSHA string, restorePaths []string) error {
	want := make(map[string]bool, len(restorePaths))
	for _, p := range restorePaths {
		want[p] = true
	}

	var indexInfo bytes.Buffer
	for start := 0; start < len(restorePaths); start += indexPathBatchSize {
		end := start + indexPathBatchSize
		if end > len(restorePaths) {
			end = len(restorePaths)
		}
		args := append([]string{"--git-dir", s.bareDir, "ls-tree", "-r", "-z", baseTreeSHA, "--"}, restorePaths[start:end]...)
		out, err := runGitReadOnlyRaw(ctx, "", nil, args...)
		if err != nil {
			return fmt.Errorf("ls-tree hidden paths: %w", err)
		}
		for _, rec := range bytes.Split(out, []byte{0}) {
			if len(rec) == 0 {
				continue
			}
			tab := bytes.IndexByte(rec, '\t')
			if tab == -1 {
				return fmt.Errorf("unexpected ls-tree record %q", string(rec))
			}
			fields := strings.Fields(string(rec[:tab]))
			if len(fields) < 3 {
				return fmt.Errorf("unexpected ls-tree metadata %q", string(rec[:tab]))
			}
			mode, sha := fields[0], fields[2]
			entryPath := string(rec[tab+1:])
			if !want[entryPath] {
				continue
			}
			indexInfo.WriteString(mode)
			indexInfo.WriteByte(' ')
			indexInfo.WriteString(sha)
			indexInfo.WriteByte('\t')
			indexInfo.WriteString(entryPath)
			indexInfo.WriteByte(0)
		}
	}

	if indexInfo.Len() == 0 {
		return nil
	}
	if _, err := s.runGitWithStdin(ctx, "", env, indexInfo.Bytes(), "--git-dir", s.bareDir, "update-index", "-z", "--index-info"); err != nil {
		return fmt.Errorf("update-index --index-info: %w", err)
	}
	return nil
}

func probeHiddenPathCollision(attemptDir, relPath string) (bool, error) {
	parts := strings.Split(relPath, "/")
	cur := attemptDir
	for i := 0; i < len(parts)-1; i++ {
		cur = filepath.Join(cur, parts[i])
		info, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, fmt.Errorf("lstat parent %q for hidden path %q: %w", strings.Join(parts[:i+1], "/"), relPath, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return true, nil
		}
	}

	full := filepath.Join(attemptDir, filepath.FromSlash(relPath))
	_, err := os.Lstat(full)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, fmt.Errorf("lstat hidden path %q: %w", relPath, err)
}

func normalizeUniquePaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	sort.Strings(out)
	return out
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

// WorktreeStatus classifies uncommitted working-tree and index paths reported by Git
// into deterministic, lexicographically sorted buckets for pre-flight diagnostics.
type WorktreeStatus struct {
	StagedAdded []string // new paths staged in index (A, or R/C destination not in HEAD)
	Untracked   []string // untracked paths (??) not excluded by .gitignore or trusted .cartignore
	Ignored     []string // paths ignored by .gitignore / excludes (!!) or trusted .cartignore
	Modified    []string // HEAD-tracked paths with staged/unstaged edits (M, R, C, T, or deletion D)
}

// HasStagedAdded reports whether relPath is present in StagedAdded.
func (w *WorktreeStatus) HasStagedAdded(relPath string) bool {
	return w != nil && sortedContains(w.StagedAdded, relPath)
}

// HasUntracked reports whether relPath is present in Untracked.
func (w *WorktreeStatus) HasUntracked(relPath string) bool {
	return w != nil && sortedContains(w.Untracked, relPath)
}

// HasIgnored reports whether relPath is present in Ignored or resides under an ignored directory entry.
func (w *WorktreeStatus) HasIgnored(relPath string) bool {
	if w == nil || relPath == "" {
		return false
	}
	if sortedContains(w.Ignored, relPath) {
		return true
	}
	for _, entry := range w.Ignored {
		if strings.HasSuffix(entry, "/") && strings.HasPrefix(relPath, entry) {
			return true
		}
	}
	return false
}

// HasModified reports whether relPath is present in Modified.
func (w *WorktreeStatus) HasModified(relPath string) bool {
	return w != nil && sortedContains(w.Modified, relPath)
}

// MatchIgnored returns all sorted entries in Ignored that match pat, including ignored
// directory entries (ending with "/") returned by `git status --ignored=matching`.
func (w *WorktreeStatus) MatchIgnored(pat string) []string {
	if w == nil || len(w.Ignored) == 0 || pat == "" {
		return nil
	}
	var matched []string
	for _, entry := range w.Ignored {
		if strings.HasSuffix(entry, "/") {
			dir := strings.TrimSuffix(entry, "/")
			if dir != "" && (plan.MatchAny([]string{pat}, dir) || plan.PatternsMayOverlap(pat, dir+"/**")) {
				matched = append(matched, entry)
			}
			continue
		}
		if plan.MatchAny([]string{pat}, entry) {
			matched = append(matched, entry)
		}
	}
	return matched
}

// ListTreeFiles lists all repository-relative forward-slash paths in treeSHA inside the
// private bare store, sorted lexicographically.
func (s *Store) ListTreeFiles(ctx context.Context, treeSHA string) ([]string, error) {
	if strings.TrimSpace(treeSHA) == "" {
		return nil, fmt.Errorf("treeSHA is required")
	}
	out, err := runGitReadOnlyRaw(ctx, "", nil, "--git-dir", s.bareDir, "ls-tree", "-r", "--name-only", "-z", treeSHA)
	if err != nil {
		return nil, fmt.Errorf("list tree files %q: %w", treeSHA, err)
	}
	return parseNulPaths(out), nil
}

// ListPreflightFiles inspects the user's repository in strictly read-only mode (writing zero
// objects, commits, index edits, or refs to either userRepoDir/.git or bareDir) and returns:
//   - snapshotFiles: the sorted paths that CaptureRoot(ctx, includeDirty) would capture,
//   - headFiles: the sorted paths tracked in HEAD,
//   - status: classified working-tree/index status honoring .gitignore and trusted .cartignore.
func (s *Store) ListPreflightFiles(ctx context.Context, includeDirty bool) (snapshotFiles []string, headFiles []string, status *WorktreeStatus, err error) {
	return ListRepoPreflightFiles(ctx, s.userRepoDir, includeDirty)
}

// InspectWorktreeStatus returns read-only working-tree/index classification for s.userRepoDir,
// suitable for best-effort diagnostics in StartRun without mutating repository state.
func (s *Store) InspectWorktreeStatus(ctx context.Context) (*WorktreeStatus, error) {
	return InspectWorktreeStatus(ctx, s.userRepoDir)
}

// ListRepoPreflightFiles inspects userRepoDir in strictly read-only mode without requiring or
// mutating a private bare store.
func ListRepoPreflightFiles(ctx context.Context, userRepoDir string, includeDirty bool) (snapshotFiles []string, headFiles []string, status *WorktreeStatus, err error) {
	if strings.TrimSpace(userRepoDir) == "" {
		return nil, nil, nil, fmt.Errorf("userRepoDir is required")
	}
	headFiles, err = listHeadFiles(ctx, userRepoDir)
	if err != nil {
		return nil, nil, nil, err
	}
	headSet := make(map[string]bool, len(headFiles))
	for _, p := range headFiles {
		headSet[p] = true
	}

	insp, err := inspectWorktree(ctx, userRepoDir, headSet)
	if err != nil {
		return nil, nil, nil, err
	}

	if !includeDirty {
		snapshotFiles = append([]string(nil), headFiles...)
		return snapshotFiles, headFiles, insp.status, nil
	}

	snapSet := make(map[string]bool, len(headFiles)+len(insp.status.StagedAdded)+len(insp.status.Untracked))
	for _, p := range headFiles {
		if insp.deletedOnDisk[p] {
			continue
		}
		if insp.deleteCheck[p] {
			if _, statErr := os.Lstat(filepath.Join(userRepoDir, filepath.FromSlash(p))); os.IsNotExist(statErr) {
				continue
			}
		}
		snapSet[p] = true
	}
	for _, p := range insp.status.StagedAdded {
		if insp.deletedOnDisk[p] || insp.stagedIgnored[p] {
			continue
		}
		if _, statErr := os.Lstat(filepath.Join(userRepoDir, filepath.FromSlash(p))); os.IsNotExist(statErr) {
			continue
		}
		snapSet[p] = true
	}
	for _, p := range insp.status.Untracked {
		snapSet[p] = true
	}

	return mapKeysSorted(snapSet), headFiles, insp.status, nil
}

// InspectWorktreeStatus returns read-only working-tree/index status for userRepoDir, honoring
// .gitignore and trusted .cartignore without mutating .git/index or creating refs/objects.
func InspectWorktreeStatus(ctx context.Context, userRepoDir string) (*WorktreeStatus, error) {
	if strings.TrimSpace(userRepoDir) == "" {
		return nil, fmt.Errorf("userRepoDir is required")
	}
	var headSet map[string]bool
	if headFiles, err := listHeadFiles(ctx, userRepoDir); err == nil {
		headSet = make(map[string]bool, len(headFiles))
		for _, p := range headFiles {
			headSet[p] = true
		}
	}
	insp, err := inspectWorktree(ctx, userRepoDir, headSet)
	if err != nil {
		return nil, err
	}
	return insp.status, nil
}

// IsLiteralDirectory reports whether pat is a literal path (containing no glob metacharacters
// '*', '?', '[') that matches a non-empty directory in files (i.e. at least one path in files
// has prefix pat + "/").
func IsLiteralDirectory(files []string, pat string) bool {
	if pat == "" || strings.ContainsAny(pat, "*?[") {
		return false
	}
	norm, err := plan.NormalizePattern(pat)
	if err != nil {
		return false
	}
	prefix := norm + "/"
	for _, f := range files {
		if strings.HasPrefix(f, prefix) {
			return true
		}
	}
	return false
}

type porcelainEntry struct {
	x        byte
	y        byte
	path     string
	origPath string
}

type worktreeInspection struct {
	status        *WorktreeStatus
	deletedOnDisk map[string]bool
	deleteCheck   map[string]bool
	stagedIgnored map[string]bool
}

func listHeadFiles(ctx context.Context, userRepoDir string) ([]string, error) {
	out, err := runGitReadOnlyRaw(ctx, "", nil, "-C", userRepoDir, "ls-tree", "-r", "--name-only", "-z", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("list HEAD files: %w", err)
	}
	return parseNulPaths(out), nil
}

func inspectWorktree(ctx context.Context, userRepoDir string, headSet map[string]bool) (*worktreeInspection, error) {
	out, err := runGitReadOnlyRaw(ctx, "", nil,
		"-C", userRepoDir,
		"status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=matching",
	)
	if err != nil {
		return nil, fmt.Errorf("git status: %w", err)
	}

	entries := parsePorcelainV1Z(out)

	inHead := make(map[string]bool, len(headSet))
	for p := range headSet {
		inHead[p] = true
	}
	for _, e := range entries {
		switch e.x {
		case 'D', 'M', 'T':
			inHead[e.path] = true
		case 'R', 'C':
			if e.origPath != "" {
				inHead[e.origPath] = true
			}
		}
	}

	stagedAddedSet := make(map[string]bool)
	untrackedSet := make(map[string]bool)
	ignoredSet := make(map[string]bool)
	modifiedSet := make(map[string]bool)
	deletedOnDisk := make(map[string]bool)
	deleteCheck := make(map[string]bool)

	for _, e := range entries {
		switch {
		case e.x == '?' && e.y == '?':
			if !inHead[e.path] {
				untrackedSet[e.path] = true
			}
		case e.x == '!' && e.y == '!':
			if !inHead[e.path] {
				ignoredSet[e.path] = true
			}
		case e.x == 'R' || e.x == 'C':
			if e.x == 'R' && e.origPath != "" {
				modifiedSet[e.origPath] = true
				deleteCheck[e.origPath] = true
			}
			if inHead[e.path] {
				modifiedSet[e.path] = true
			} else {
				stagedAddedSet[e.path] = true
			}
			if e.y == 'D' {
				deletedOnDisk[e.path] = true
			}
		case e.x == 'A':
			if inHead[e.path] {
				modifiedSet[e.path] = true
			} else {
				stagedAddedSet[e.path] = true
			}
			if e.y == 'D' {
				deletedOnDisk[e.path] = true
			}
		case e.x == 'D':
			modifiedSet[e.path] = true
			deleteCheck[e.path] = true
			if e.y == 'D' {
				deletedOnDisk[e.path] = true
			}
		default:
			if e.y == 'A' && !inHead[e.path] {
				stagedAddedSet[e.path] = true
			} else {
				modifiedSet[e.path] = true
			}
			if e.y == 'D' {
				deletedOnDisk[e.path] = true
			}
		}
	}

	// Honor trusted .cartignore from HEAD (falling back to regular file .cartignore only if absent from HEAD).
	var tmpCartIgnore string
	if rawCartIgnore, ok := loadTrustedCartIgnore(ctx, userRepoDir); ok && len(bytes.TrimSpace(rawCartIgnore)) > 0 {
		tmpDir, mkErr := os.MkdirTemp("", "cart-preflight-*")
		if mkErr != nil {
			return nil, fmt.Errorf("create temp cartignore dir: %w", mkErr)
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()
		tmpCartIgnore = filepath.Join(tmpDir, ".cartignore")
		if wErr := os.WriteFile(tmpCartIgnore, rawCartIgnore, 0o600); wErr != nil {
			return nil, fmt.Errorf("write temp cartignore: %w", wErr)
		}
	}

	if tmpCartIgnore != "" && len(untrackedSet) > 0 {
		cartIgnored, ciErr := runGitCheckIgnore(ctx, userRepoDir, tmpCartIgnore, false, mapKeysSorted(untrackedSet))
		if ciErr != nil {
			return nil, ciErr
		}
		for p := range cartIgnored {
			delete(untrackedSet, p)
			ignoredSet[p] = true
		}
	}

	stagedIgnored := make(map[string]bool)
	if len(stagedAddedSet) > 0 {
		si, ciErr := runGitCheckIgnore(ctx, userRepoDir, tmpCartIgnore, true, mapKeysSorted(stagedAddedSet))
		if ciErr != nil {
			return nil, ciErr
		}
		for p := range si {
			stagedIgnored[p] = true
			ignoredSet[p] = true
		}
	}

	return &worktreeInspection{
		status: &WorktreeStatus{
			StagedAdded: mapKeysSorted(stagedAddedSet),
			Untracked:   mapKeysSorted(untrackedSet),
			Ignored:     mapKeysSorted(ignoredSet),
			Modified:    mapKeysSorted(modifiedSet),
		},
		deletedOnDisk: deletedOnDisk,
		deleteCheck:   deleteCheck,
		stagedIgnored: stagedIgnored,
	}, nil
}

func loadTrustedCartIgnore(ctx context.Context, userRepoDir string) ([]byte, bool) {
	if raw, err := runGitReadOnlyRaw(ctx, "", nil, "-C", userRepoDir, "show", "HEAD:.cartignore"); err == nil {
		return raw, true
	}
	diskPath := filepath.Join(userRepoDir, ".cartignore")
	info, err := os.Lstat(diskPath)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	raw, err := os.ReadFile(diskPath)
	if err != nil {
		return nil, false
	}
	return raw, true
}

func runGitCheckIgnore(ctx context.Context, userRepoDir string, excludesFile string, noIndex bool, paths []string) (map[string]bool, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	args := []string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"--no-optional-locks",
		"-C", userRepoDir,
	}
	if excludesFile != "" {
		args = append(args, "-c", "core.excludesFile="+excludesFile)
	}
	args = append(args, "check-ignore")
	if noIndex {
		args = append(args, "--no-index")
	}
	args = append(args, "-z", "--stdin")

	var stdin bytes.Buffer
	for _, p := range paths {
		stdin.WriteString(p)
		stdin.WriteByte(0)
	}

	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	cmd.Stdin = &stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return nil, nil
		}
		return nil, fmt.Errorf("git check-ignore: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	ignored := make(map[string]bool)
	for _, p := range parseNulPaths(stdout.Bytes()) {
		ignored[p] = true
	}
	return ignored, nil
}

func parsePorcelainV1Z(out []byte) []porcelainEntry {
	if len(out) == 0 {
		return nil
	}
	tokens := bytes.Split(out, []byte{0})
	entries := make([]porcelainEntry, 0, len(tokens))
	for i := 0; i < len(tokens); i++ {
		rec := tokens[i]
		if len(rec) < 4 || rec[2] != ' ' {
			continue
		}
		e := porcelainEntry{
			x:    rec[0],
			y:    rec[1],
			path: string(rec[3:]),
		}
		if e.x == 'R' || e.x == 'C' {
			if i+1 < len(tokens) {
				i++
				e.origPath = string(tokens[i])
			}
		}
		entries = append(entries, e)
	}
	return entries
}

func parseNulPaths(out []byte) []string {
	if len(out) == 0 {
		return nil
	}
	parts := bytes.Split(out, []byte{0})
	paths := make([]string, 0, len(parts))
	for _, part := range parts {
		if len(part) == 0 {
			continue
		}
		paths = append(paths, string(part))
	}
	sort.Strings(paths)
	return paths
}

func mapKeysSorted(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedContains(slice []string, target string) bool {
	if len(slice) == 0 {
		return false
	}
	i := sort.SearchStrings(slice, target)
	return i < len(slice) && slice[i] == target
}
