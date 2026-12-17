package tui

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
)

// SpecGitStatus classifies a local specification file's Git state relative to RepoDir.
type SpecGitStatus int

const (
	SpecGitUnknown SpecGitStatus = iota
	SpecGitNotRepo
	SpecGitOutsideRepo
	SpecGitCommitted
	SpecGitStaged
	SpecGitUntracked
	SpecGitModified
	SpecGitIgnored
)

func (s SpecGitStatus) String() string {
	switch s {
	case SpecGitNotRepo:
		return "not_repo"
	case SpecGitOutsideRepo:
		return "outside_repo"
	case SpecGitCommitted:
		return "committed"
	case SpecGitStaged:
		return "staged"
	case SpecGitUntracked:
		return "untracked"
	case SpecGitModified:
		return "modified"
	case SpecGitIgnored:
		return "ignored"
	default:
		return "unknown"
	}
}

func (s SpecGitStatus) NeedsCommit() bool {
	return s == SpecGitStaged || s == SpecGitUntracked || s == SpecGitModified
}

const (
	fallbackSpecAuthorName  = "cart:spec"
	fallbackSpecAuthorEmail = "cart@local"
)

// DetectSpecGitStatus inspects specPath inside repoDir using read-only Git queries.
func DetectSpecGitStatus(ctx context.Context, repoDir, specPath string) SpecGitStatus {
	repoDir = strings.TrimSpace(repoDir)
	if repoDir == "" {
		return SpecGitNotRepo
	}
	if _, err := gitReadOnly(ctx, repoDir, "rev-parse", "--show-toplevel"); err != nil {
		return SpecGitNotRepo
	}
	relPath, err := specRelPath(repoDir, specPath)
	if err != nil {
		return SpecGitOutsideRepo
	}

	out, err := gitReadOnly(ctx, repoDir, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=matching", "--", relPath)
	if err != nil {
		return SpecGitUnknown
	}
	if st := parsePorcelainStatus(out); st != SpecGitUnknown {
		return st
	}

	if _, err := gitReadOnly(ctx, repoDir, "ls-files", "--error-unmatch", "--", relPath); err == nil {
		return SpecGitCommitted
	}
	if _, err := gitReadOnly(ctx, repoDir, "check-ignore", "-q", "--", relPath); err == nil {
		return SpecGitIgnored
	}
	return SpecGitUnknown
}

// CommitSpecFile stages and commits only specPath inside repoDir using `git commit --only`
// so unrelated staged files in `.git/index` are never swept into the commit.
func CommitSpecFile(ctx context.Context, repoDir, specPath string, status SpecGitStatus) (string, error) {
	repoDir = strings.TrimSpace(repoDir)
	if repoDir == "" {
		return "", fmt.Errorf("repository directory is empty")
	}
	if _, err := gitReadOnly(ctx, repoDir, "rev-parse", "--show-toplevel"); err != nil {
		return "", fmt.Errorf("not inside a git repository: %w", err)
	}
	relPath, err := specRelPath(repoDir, specPath)
	if err != nil {
		return "", err
	}

	// Stage the latest on-disk content of the spec file (captures AM/MM edits too).
	if out, err := runGit(ctx, repoDir, nil, "add", "--", relPath); err != nil {
		return "", formatGitErr("git add", err, out)
	}

	base := path.Base(relPath)
	msg := fmt.Sprintf("docs(cart): add spec %s", base)
	if status == SpecGitModified {
		msg = fmt.Sprintf("docs(cart): update spec %s", base)
	}

	var extraEnv map[string]string
	if !hasGitCommitIdentity(ctx, repoDir) {
		extraEnv = map[string]string{
			"GIT_AUTHOR_NAME":     fallbackSpecAuthorName,
			"GIT_AUTHOR_EMAIL":    fallbackSpecAuthorEmail,
			"GIT_COMMITTER_NAME":  fallbackSpecAuthorName,
			"GIT_COMMITTER_EMAIL": fallbackSpecAuthorEmail,
		}
	}

	if out, err := runGit(ctx, repoDir, extraEnv, "commit", "--only", "-m", msg, "--", relPath); err != nil {
		return "", formatGitErr("git commit --only", err, out)
	}
	return relPath, nil
}

// specRelPath computes the normalized slash-separated path of specPath relative to repoDir,
// rejecting any path (or symlink target) outside repoDir.
func specRelPath(repoDir, specPath string) (string, error) {
	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		return "", fmt.Errorf("resolve repo dir %q: %w", repoDir, err)
	}
	if realRepo, err := filepath.EvalSymlinks(absRepo); err == nil {
		absRepo = realRepo
	}

	fullSpec := resolveSpecPath(repoDir, specPath)
	absSpec, err := filepath.Abs(fullSpec)
	if err != nil {
		return "", fmt.Errorf("resolve spec path %q: %w", specPath, err)
	}
	if realSpec, err := filepath.EvalSymlinks(absSpec); err == nil {
		absSpec = realSpec
	} else if realDir, derr := filepath.EvalSymlinks(filepath.Dir(absSpec)); derr == nil {
		absSpec = filepath.Join(realDir, filepath.Base(absSpec))
	}

	rel, err := filepath.Rel(absRepo, absSpec)
	if err != nil {
		return "", fmt.Errorf("compute relative spec path %q: %w", specPath, err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("spec path %q is outside repository %q", specPath, repoDir)
	}
	return filepath.ToSlash(rel), nil
}

func hasGitCommitIdentity(ctx context.Context, repoDir string) bool {
	cfgName := gitConfigGet(ctx, repoDir, "user.name")
	cfgEmail := gitConfigGet(ctx, repoDir, "user.email")
	hasAuthorName := cfgName != "" || strings.TrimSpace(os.Getenv("GIT_AUTHOR_NAME")) != ""
	hasAuthorEmail := cfgEmail != "" || strings.TrimSpace(os.Getenv("GIT_AUTHOR_EMAIL")) != ""
	hasCommitterName := cfgName != "" || strings.TrimSpace(os.Getenv("GIT_COMMITTER_NAME")) != ""
	hasCommitterEmail := cfgEmail != "" || strings.TrimSpace(os.Getenv("GIT_COMMITTER_EMAIL")) != ""
	return hasAuthorName && hasAuthorEmail && hasCommitterName && hasCommitterEmail
}

func gitConfigGet(ctx context.Context, repoDir, key string) string {
	out, err := gitReadOnly(ctx, repoDir, "config", "--get", key)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func gitReadOnly(ctx context.Context, repoDir string, args ...string) ([]byte, error) {
	fullArgs := append([]string{"-C", repoDir, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Env = envWithOverrides(map[string]string{
		"GIT_TERMINAL_PROMPT": "0",
	})
	return cmd.Output()
}

func runGit(ctx context.Context, repoDir string, extraEnv map[string]string, args ...string) ([]byte, error) {
	fullArgs := append([]string{"-C", repoDir}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	overrides := map[string]string{
		"GIT_TERMINAL_PROMPT": "0",
	}
	for k, v := range extraEnv {
		overrides[k] = v
	}
	cmd.Env = envWithOverrides(overrides)
	return cmd.CombinedOutput()
}

func envWithOverrides(overrides map[string]string) []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		if k, _, ok := strings.Cut(kv, "="); ok {
			if _, replace := overrides[k]; replace {
				continue
			}
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

func formatGitErr(op string, err error, out []byte) error {
	detail := strings.TrimSpace(string(out))
	if detail != "" {
		return fmt.Errorf("%s failed: %s (%w)", op, detail, err)
	}
	return fmt.Errorf("%s failed: %w", op, err)
}

func parsePorcelainStatus(out []byte) SpecGitStatus {
	if len(out) == 0 {
		return SpecGitUnknown
	}
	records := bytes.Split(out, []byte{0})
	var sawUntracked, sawIgnored, sawStaged, sawModified bool
	for i := 0; i < len(records); i++ {
		rec := records[i]
		if len(rec) < 4 {
			continue
		}
		x, y := rec[0], rec[1]
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			i++
		}
		switch {
		case x == '?' && y == '?':
			sawUntracked = true
		case x == '!' && y == '!':
			sawIgnored = true
		case x == 'A' || y == 'A':
			sawStaged = true
		default:
			sawModified = true
		}
	}
	switch {
	case sawModified:
		return SpecGitModified
	case sawStaged:
		return SpecGitStaged
	case sawUntracked:
		return SpecGitUntracked
	case sawIgnored:
		return SpecGitIgnored
	default:
		return SpecGitUnknown
	}
}
