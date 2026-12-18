package adr

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// TransitionFile enforces a legal human-initiated ADR status transition
// (proposed -> approved or approved -> implemented), updates frontmatter metadata
// deterministically using LF line endings while preserving custom keys and body,
// writes the file atomically via temp file + rename in docs/adr/, and optionally
// commits only the single ADR file in Git.
//
// When commit is true, TransitionFile verifies `git -C <repoDir> rev-parse --is-inside-work-tree`
// before modifying any file on disk. If the subsequent `git add` or `git commit --only`
// fails, TransitionFile returns a TransitionResult containing the updated ADR together
// with an error wrapping ErrCommitFailed clearly noting that the ADR file was already
// updated on disk.
func TransitionFile(repoDir, ref string, target Status, now time.Time, commit bool) (*TransitionResult, error) {
	if strings.TrimSpace(repoDir) == "" {
		return nil, fmt.Errorf("repoDir is required")
	}

	id, err := NormalizeRef(ref)
	if err != nil {
		return nil, err
	}
	if target != StatusApproved && target != StatusImplemented {
		return nil, fmt.Errorf("%w: target status %q is invalid (must be %q or %q)", ErrInvalidTransition, target, StatusApproved, StatusImplemented)
	}

	relPath := PathForID(id)
	adrDir := filepath.Join(repoDir, filepath.FromSlash(DefaultDir))
	if dirInfo, err := os.Lstat(adrDir); err == nil {
		if dirInfo.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: %s must not be a symlink", ErrInvalidADR, DefaultDir)
		}
	}

	fullPath := filepath.Join(repoDir, filepath.FromSlash(relPath))
	info, err := os.Lstat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return nil, fmt.Errorf("lstat %s: %w", relPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s must not be a symlink", ErrInvalidADR, relPath)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s must be a regular file", ErrInvalidADR, relPath)
	}

	content, err := os.ReadFile(fullPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", relPath, err)
	}

	doc, err := parseDocument(relPath, content)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrInvalidADR, relPath, err)
	}

	if !CanTransition(doc.adr.Status, target) {
		return nil, fmt.Errorf("%w: cannot transition ADR %s from %q to %q", ErrInvalidTransition, id, doc.adr.Status, target)
	}

	if commit {
		out, gitErr := runGit(repoDir, "rev-parse", "--is-inside-work-tree")
		if gitErr != nil || strings.TrimSpace(out) != "true" {
			if gitErr != nil {
				return nil, fmt.Errorf("%w: cannot commit %s: %v", ErrNotGitRepo, relPath, gitErr)
			}
			return nil, fmt.Errorf("%w: cannot commit %s: git rev-parse --is-inside-work-tree returned %q", ErrNotGitRepo, relPath, strings.TrimSpace(out))
		}
	}

	if now.IsZero() {
		now = time.Now()
	}
	ts := now.UTC().Format(time.RFC3339)

	updates := []frontmatterField{
		{key: "status", rawValue: string(target), value: string(target)},
	}
	var commitMsg string
	switch target {
	case StatusApproved:
		updates = append(updates, frontmatterField{key: "approved_at", rawValue: ts, value: ts})
		commitMsg = fmt.Sprintf("adr: approve %s", id)
	case StatusImplemented:
		updates = append(updates, frontmatterField{key: "implemented_at", rawValue: ts, value: ts})
		commitMsg = fmt.Sprintf("adr: implement %s", id)
	}

	rewritten := doc.renderWithUpdates(updates)
	updatedADR, err := Parse(relPath, rewritten)
	if err != nil {
		return nil, fmt.Errorf("internal error validating rewritten ADR %s: %w", relPath, err)
	}

	if err := atomicWriteFile(fullPath, rewritten, info.Mode().Perm()); err != nil {
		return nil, fmt.Errorf("write %s: %w", relPath, err)
	}

	res := &TransitionResult{
		ADR:       *updatedADR,
		Committed: false,
		Detail:    fmt.Sprintf("updated %s to %s in working tree", relPath, target),
	}

	if !commit {
		return res, nil
	}

	if _, err := runGit(repoDir, "add", "--", relPath); err != nil {
		return res, fmt.Errorf("%w: ADR file %s was already updated on disk to %s, but git add failed: %v", ErrCommitFailed, relPath, target, err)
	}
	if _, err := runGit(repoDir, "commit", "--only", "-m", commitMsg, "--", relPath); err != nil {
		return res, fmt.Errorf("%w: ADR file %s was already updated on disk to %s, but git commit failed: %v", ErrCommitFailed, relPath, target, err)
	}
	sha, err := runGit(repoDir, "rev-parse", "HEAD")
	if err != nil {
		return res, fmt.Errorf("%w: ADR file %s was committed, but reading HEAD SHA failed: %v", ErrCommitFailed, relPath, err)
	}

	res.Committed = true
	res.CommitSHA = strings.TrimSpace(sha)
	res.Detail = fmt.Sprintf("updated %s to %s and committed %s", relPath, target, res.CommitSHA)
	return res, nil
}

func atomicWriteFile(targetPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	tmp, err := os.CreateTemp(dir, ".adr-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if perm != 0 {
		if err := tmp.Chmod(perm); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("chmod temp file: %w", err)
		}
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}
	cleanup = false
	return nil
}

func runGit(repoDir string, args ...string) (string, error) {
	fullArgs := append([]string{"-C", repoDir}, args...)
	cmd := exec.Command("git", fullArgs...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errOut := strings.TrimSpace(stderr.String())
		if errOut == "" {
			errOut = strings.TrimSpace(stdout.String())
		}
		if errOut != "" {
			return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, errOut)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}
