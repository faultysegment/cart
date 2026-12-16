package snapshot

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// ApplyOptions configures how ApplyBranch integrates an exported run branch into a local branch.
type ApplyOptions struct {
	// FFOnly allows fast-forwarding an already-existing target branch.
	// When false (the default), targetBranch must not exist yet and is created cleanly.
	FFOnly bool
}

// ApplyResult summarizes the outcome of applying an exported run branch into a real local branch.
type ApplyResult struct {
	Action             string // "created", "fast-forwarded", or "up-to-date"
	SourceBranch       string
	TargetBranch       string
	CommitSHA          string
	WorkingTreeUpdated bool
}

// ApplyBranch creates a new targetBranch pointing at sourceBranch (default), or fast-forwards
// an existing targetBranch when opts.FFOnly is true. Non-fast-forward merges are never performed.
func ApplyBranch(ctx context.Context, repoDir, sourceBranch, targetBranch string, opts ApplyOptions) (*ApplyResult, error) {
	if repoDir == "" || sourceBranch == "" || targetBranch == "" {
		return nil, fmt.Errorf("repoDir, sourceBranch, and targetBranch are required")
	}
	if _, err := runApplyGit(ctx, repoDir, nil, "check-ref-format", "--branch", targetBranch); err != nil {
		return nil, fmt.Errorf("invalid target branch name %q: %w", targetBranch, err)
	}
	srcRef := "refs/heads/" + sourceBranch
	srcCommit, err := runApplyGit(ctx, repoDir, nil, "rev-parse", "--verify", srcRef)
	if err != nil {
		return nil, fmt.Errorf("source branch %q not found in %q: %w", sourceBranch, repoDir, err)
	}

	dstRef := "refs/heads/" + targetBranch
	dstCommit, err := runApplyGit(ctx, repoDir, nil, "rev-parse", "--verify", dstRef)
	if err != nil {
		// Target branch does not exist yet: create it pointing to sourceBranch.
		if _, bErr := runApplyGit(ctx, repoDir, nil, "branch", "--", targetBranch, srcRef); bErr != nil {
			return nil, fmt.Errorf("create branch %q from %q: %w", targetBranch, sourceBranch, bErr)
		}
		return &ApplyResult{
			Action:       "created",
			SourceBranch: sourceBranch,
			TargetBranch: targetBranch,
			CommitSHA:    srcCommit,
		}, nil
	}

	// Target branch already exists: require explicit --ff-only opt-in.
	if !opts.FFOnly {
		return nil, fmt.Errorf("branch %q already exists; choose a new branch name or pass --ff-only to fast-forward it", targetBranch)
	}

	// Check whether targetBranch is currently checked out.
	currentBranch, _ := runApplyGit(ctx, repoDir, nil, "symbolic-ref", "--short", "-q", "HEAD")
	if currentBranch == targetBranch {
		if _, mErr := runApplyGit(ctx, repoDir, nil, "merge", "--ff-only", sourceBranch); mErr != nil {
			return nil, fmt.Errorf("fast-forward merge %q into checked-out branch %q failed: %w", sourceBranch, targetBranch, mErr)
		}
		headSHA, err := runApplyGit(ctx, repoDir, nil, "rev-parse", "HEAD")
		if err != nil {
			return nil, err
		}
		action := "fast-forwarded"
		if headSHA == dstCommit {
			action = "up-to-date"
		}
		return &ApplyResult{
			Action:             action,
			SourceBranch:       sourceBranch,
			TargetBranch:       targetBranch,
			CommitSHA:          headSHA,
			WorkingTreeUpdated: true,
		}, nil
	}

	// Non-checked-out existing branch: allow up-to-date or strict fast-forward only.
	if _, err := runApplyGit(ctx, repoDir, nil, "merge-base", "--is-ancestor", srcCommit, dstCommit); err == nil {
		return &ApplyResult{
			Action:       "up-to-date",
			SourceBranch: sourceBranch,
			TargetBranch: targetBranch,
			CommitSHA:    dstCommit,
		}, nil
	}
	if _, err := runApplyGit(ctx, repoDir, nil, "merge-base", "--is-ancestor", dstCommit, srcCommit); err != nil {
		return nil, fmt.Errorf("branch %q has diverged from %q; --ff-only fast-forward is not possible", targetBranch, sourceBranch)
	}
	if _, uErr := runApplyGit(ctx, repoDir, nil, "update-ref", dstRef, srcCommit, dstCommit); uErr != nil {
		return nil, fmt.Errorf("fast-forward %q to %q: %w", targetBranch, sourceBranch, uErr)
	}
	return &ApplyResult{
		Action:       "fast-forwarded",
		SourceBranch: sourceBranch,
		TargetBranch: targetBranch,
		CommitSHA:    srcCommit,
	}, nil
}

func runApplyGit(ctx context.Context, dir string, extraEnv []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	env = append(env, extraEnv...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}
