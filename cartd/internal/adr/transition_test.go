package adr

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runGitTestRaw(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return string(out)
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return strings.TrimSpace(runGitTestRaw(t, dir, args...))
}

func initGitRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	runGitTest(t, repo, "init")
	runGitTest(t, repo, "config", "user.name", "Test User")
	runGitTest(t, repo, "config", "user.email", "test@example.com")
	runGitTest(t, repo, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# Repo\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGitTest(t, repo, "add", "README.md")
	runGitTest(t, repo, "commit", "-m", "initial commit")
	return repo
}

func TestTransitionFileLifecyclePreservesCustomKeysAndNormalizesLF(t *testing.T) {
	repo := t.TempDir()
	adrDir := filepath.Join(repo, "docs", "adr")
	if err := os.MkdirAll(adrDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	id := "2026-12-17-use-nats"
	relPath := PathForID(id)
	fullPath := filepath.Join(repo, filepath.FromSlash(relPath))

	// Use CRLF line endings, mixed-case status, and custom keys in specific order.
	original := "---\r\n" +
		"title: \"Use Embedded NATS\"\r\n" +
		"author: alice\r\n" +
		"status: PROPOSED\r\n" +
		"date: 2026-12-17\r\n" +
		"team: core\r\n" +
		"---\r\n\r\n" +
		"# Use Embedded NATS\r\n\r\n" +
		"Body line 1.\r\nBody line 2.\r\n"
	if err := os.WriteFile(fullPath, []byte(original), 0o644); err != nil {
		t.Fatalf("write ADR: %v", err)
	}

	// Step 1: proposed -> approved (pass repo-relative path ref, non-UTC location to verify UTC conversion).
	approveTime := time.Date(2026, 12, 17, 14, 30, 0, 0, time.FixedZone("UTC+2", 2*3600))
	res1, err := TransitionFile(repo, relPath, StatusApproved, approveTime, false)
	if err != nil {
		t.Fatalf("TransitionFile approve failed: %v", err)
	}
	if res1.Committed || res1.CommitSHA != "" {
		t.Fatalf("unexpected commit state: %+v", res1)
	}
	if res1.ADR.Status != StatusApproved {
		t.Fatalf("status = %q, want approved", res1.ADR.Status)
	}
	if res1.ADR.ApprovedAt != "2026-12-17T12:30:00Z" {
		t.Fatalf("approved_at = %q, want 2026-12-17T12:30:00Z", res1.ADR.ApprovedAt)
	}

	disk1Bytes, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatalf("read updated file: %v", err)
	}
	disk1 := string(disk1Bytes)
	if strings.Contains(disk1, "\r\n") {
		t.Fatalf("rewritten ADR still contains CRLF:\n%q", disk1)
	}
	wantDisk1 := "---\n" +
		"title: \"Use Embedded NATS\"\n" +
		"author: alice\n" +
		"status: approved\n" +
		"date: 2026-12-17\n" +
		"team: core\n" +
		"approved_at: 2026-12-17T12:30:00Z\n" +
		"---\n\n" +
		"# Use Embedded NATS\n\n" +
		"Body line 1.\nBody line 2.\n"
	if disk1 != wantDisk1 {
		t.Fatalf("rewritten file mismatch:\ngot:\n%q\nwant:\n%q", disk1, wantDisk1)
	}

	// Step 2: approved -> implemented (pass canonical ID).
	implTime := time.Date(2026, 12, 18, 9, 15, 0, 0, time.UTC)
	res2, err := TransitionFile(repo, id, StatusImplemented, implTime, false)
	if err != nil {
		t.Fatalf("TransitionFile implement failed: %v", err)
	}
	if res2.ADR.Status != StatusImplemented {
		t.Fatalf("status = %q, want implemented", res2.ADR.Status)
	}
	if res2.ADR.ApprovedAt != "2026-12-17T12:30:00Z" {
		t.Fatalf("approved_at lost: %q", res2.ADR.ApprovedAt)
	}
	if res2.ADR.ImplementedAt != "2026-12-18T09:15:00Z" {
		t.Fatalf("implemented_at = %q, want 2026-12-18T09:15:00Z", res2.ADR.ImplementedAt)
	}

	disk2Bytes, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatalf("read implemented file: %v", err)
	}
	wantDisk2 := "---\n" +
		"title: \"Use Embedded NATS\"\n" +
		"author: alice\n" +
		"status: implemented\n" +
		"date: 2026-12-17\n" +
		"team: core\n" +
		"approved_at: 2026-12-17T12:30:00Z\n" +
		"implemented_at: 2026-12-18T09:15:00Z\n" +
		"---\n\n" +
		"# Use Embedded NATS\n\n" +
		"Body line 1.\nBody line 2.\n"
	if string(disk2Bytes) != wantDisk2 {
		t.Fatalf("implemented file mismatch:\ngot:\n%q\nwant:\n%q", string(disk2Bytes), wantDisk2)
	}
}

func TestTransitionFileRejectsIllegalTransitions(t *testing.T) {
	repo := t.TempDir()
	adrDir := filepath.Join(repo, "docs", "adr")
	if err := os.MkdirAll(adrDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	writeADR := func(id string, status Status) {
		p := filepath.Join(repo, filepath.FromSlash(PathForID(id)))
		if err := os.WriteFile(p, makeADRContent("Title", status, "2026-12-17"), 0o644); err != nil {
			t.Fatalf("write %s: %v", id, err)
		}
	}
	writeADR("2026-12-17-prop", StatusProposed)
	writeADR("2026-12-17-appr", StatusApproved)
	writeADR("2026-12-17-impl", StatusImplemented)

	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		id     string
		target Status
	}{
		{"proposed to implemented", "2026-12-17-prop", StatusImplemented},
		{"proposed to proposed", "2026-12-17-prop", StatusProposed},
		{"approved to approved", "2026-12-17-appr", StatusApproved},
		{"approved to proposed", "2026-12-17-appr", StatusProposed},
		{"implemented to approved", "2026-12-17-impl", StatusApproved},
		{"implemented to implemented", "2026-12-17-impl", StatusImplemented},
		{"implemented to proposed", "2026-12-17-impl", StatusProposed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := TransitionFile(repo, tc.id, tc.target, now, false)
			if err == nil {
				t.Fatalf("expected transition error for %s", tc.name)
			}
			if !errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("error = %v, want ErrInvalidTransition", err)
			}
		})
	}

	// Missing ADR returns ErrNotFound.
	if _, err := TransitionFile(repo, "2026-12-17-missing", StatusApproved, now, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing ADR error = %v, want ErrNotFound", err)
	}
}

func TestTransitionFileCommitPrecheckNonGitDoesNotEditFile(t *testing.T) {
	// Ensure nonGitDir is NOT inside any parent git repository.
	nonGitDir := t.TempDir()
	adrDir := filepath.Join(nonGitDir, "docs", "adr")
	if err := os.MkdirAll(adrDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	id := "2026-12-17-no-git"
	fullPath := filepath.Join(nonGitDir, filepath.FromSlash(PathForID(id)))
	orig := makeADRContent("No Git", StatusProposed, "2026-12-17")
	if err := os.WriteFile(fullPath, orig, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	_, err := TransitionFile(nonGitDir, id, StatusApproved, now, true)
	if err == nil {
		t.Fatalf("expected error committing in non-git directory")
	}
	if !errors.Is(err, ErrNotGitRepo) {
		t.Fatalf("error = %v, want ErrNotGitRepo", err)
	}

	// File MUST remain unmodified on disk!
	after, readErr := os.ReadFile(fullPath)
	if readErr != nil {
		t.Fatalf("read after failed precheck: %v", readErr)
	}
	if string(after) != string(orig) {
		t.Fatalf("file was modified despite failed git precheck:\ngot:\n%s\nwant:\n%s", string(after), string(orig))
	}
}

func TestTransitionFileCommitOnlyTouchesTargetADR(t *testing.T) {
	repo := initGitRepo(t)
	adrDir := filepath.Join(repo, "docs", "adr")
	if err := os.MkdirAll(adrDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	// Add a tracked file that we'll modify in working tree, and an unrelated staged file.
	if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatalf("write dirty.txt: %v", err)
	}
	id := "2026-12-17-single-file-commit"
	relPath := PathForID(id)
	fullPath := filepath.Join(repo, filepath.FromSlash(relPath))
	if err := os.WriteFile(fullPath, makeADRContent("Single File Commit", StatusProposed, "2026-12-17"), 0o644); err != nil {
		t.Fatalf("write ADR: %v", err)
	}
	runGitTest(t, repo, "add", "dirty.txt", relPath)
	runGitTest(t, repo, "commit", "-m", "add dirty.txt and proposed ADR")

	// Create unrelated staged file, unrelated unstaged modification, and unrelated untracked file.
	if err := os.WriteFile(filepath.Join(repo, "staged.txt"), []byte("staged content\n"), 0o644); err != nil {
		t.Fatalf("write staged.txt: %v", err)
	}
	runGitTest(t, repo, "add", "staged.txt")

	if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("v2 unstaged\n"), 0o644); err != nil {
		t.Fatalf("modify dirty.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatalf("write untracked.txt: %v", err)
	}

	// Approve with commit=true.
	t1 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	res1, err := TransitionFile(repo, id, StatusApproved, t1, true)
	if err != nil {
		t.Fatalf("TransitionFile approve commit failed: %v", err)
	}
	if !res1.Committed || res1.CommitSHA == "" {
		t.Fatalf("expected committed result, got %+v", res1)
	}

	// Verify commit message and files changed in the commit.
	if msg := runGitTest(t, repo, "log", "-1", "--format=%s"); msg != "adr: approve "+id {
		t.Fatalf("commit message = %q, want %q", msg, "adr: approve "+id)
	}
	if files := runGitTest(t, repo, "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD"); files != relPath {
		t.Fatalf("commit touched files %q, want ONLY %q", files, relPath)
	}

	// Verify unrelated staged, dirty, and untracked files remain completely untouched!
	status := runGitTestRaw(t, repo, "status", "--porcelain")
	if !strings.Contains(status, "A  staged.txt") {
		t.Fatalf("staged.txt should remain staged; git status:\n%s", status)
	}
	if !strings.Contains(status, " M dirty.txt") {
		t.Fatalf("dirty.txt should remain unstaged modified; git status:\n%s", status)
	}
	if !strings.Contains(status, "?? untracked.txt") {
		t.Fatalf("untracked.txt should remain untracked; git status:\n%s", status)
	}

	// Implement with commit=true and verify commit message "adr: implement <id>".
	t2 := time.Date(2026, 12, 18, 11, 0, 0, 0, time.UTC)
	res2, err := TransitionFile(repo, id, StatusImplemented, t2, true)
	if err != nil {
		t.Fatalf("TransitionFile implement commit failed: %v", err)
	}
	if !res2.Committed || res2.CommitSHA == "" || res2.CommitSHA == res1.CommitSHA {
		t.Fatalf("expected new commit SHA, got %+v", res2)
	}
	if msg := runGitTest(t, repo, "log", "-1", "--format=%s"); msg != "adr: implement "+id {
		t.Fatalf("commit message = %q, want %q", msg, "adr: implement "+id)
	}
	if files := runGitTest(t, repo, "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD"); files != relPath {
		t.Fatalf("implement commit touched files %q, want ONLY %q", files, relPath)
	}

	// Also test committing a previously-untracked ADR while staged.txt is still staged.
	untrackedID := "2026-12-18-untracked-adr"
	untrackedRel := PathForID(untrackedID)
	untrackedFull := filepath.Join(repo, filepath.FromSlash(untrackedRel))
	if err := os.WriteFile(untrackedFull, makeADRContent("Untracked ADR", StatusProposed, "2026-12-18"), 0o644); err != nil {
		t.Fatalf("write untracked ADR: %v", err)
	}
	res3, err := TransitionFile(repo, untrackedID, StatusApproved, t2, true)
	if err != nil {
		t.Fatalf("TransitionFile on untracked ADR failed: %v", err)
	}
	if !res3.Committed {
		t.Fatalf("expected untracked ADR to be committed")
	}
	if files := runGitTest(t, repo, "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD"); files != untrackedRel {
		t.Fatalf("untracked ADR commit touched files %q, want ONLY %q", files, untrackedRel)
	}
	statusAfter := runGitTestRaw(t, repo, "status", "--porcelain")
	if !strings.Contains(statusAfter, "A  staged.txt") {
		t.Fatalf("staged.txt should still remain staged after committing untracked ADR; git status:\n%s", statusAfter)
	}
}

func TestTransitionFileCommitFailureReportsDiskAlreadyUpdated(t *testing.T) {
	repo := initGitRepo(t)
	adrDir := filepath.Join(repo, "docs", "adr")
	if err := os.MkdirAll(adrDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	id := "2026-12-17-hook-reject"
	relPath := PathForID(id)
	fullPath := filepath.Join(repo, filepath.FromSlash(relPath))
	if err := os.WriteFile(fullPath, makeADRContent("Hook Reject", StatusProposed, "2026-12-17"), 0o644); err != nil {
		t.Fatalf("write ADR: %v", err)
	}
	runGitTest(t, repo, "add", relPath)
	runGitTest(t, repo, "commit", "-m", "add ADR")

	// Install a failing pre-commit hook to simulate commit rejection.
	hookPath := filepath.Join(repo, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\necho 'hook rejected' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("write pre-commit hook: %v", err)
	}

	now := time.Date(2026, 12, 17, 16, 0, 0, 0, time.UTC)
	res, err := TransitionFile(repo, id, StatusApproved, now, true)
	if err == nil {
		t.Fatalf("expected commit failure due to pre-commit hook")
	}
	if !errors.Is(err, ErrCommitFailed) {
		t.Fatalf("error = %v, want ErrCommitFailed", err)
	}
	if !strings.Contains(err.Error(), "already updated on disk") {
		t.Fatalf("error message = %q, want note that ADR file was already updated on disk", err.Error())
	}
	if res == nil || res.Committed || res.ADR.Status != StatusApproved {
		t.Fatalf("expected partial TransitionResult with updated ADR and Committed=false, got %+v", res)
	}

	// Verify file on disk was indeed updated to approved.
	diskBytes, readErr := os.ReadFile(fullPath)
	if readErr != nil {
		t.Fatalf("read disk ADR: %v", readErr)
	}
	parsed, parseErr := Parse(relPath, diskBytes)
	if parseErr != nil {
		t.Fatalf("re-parse disk ADR: %v", parseErr)
	}
	if parsed.Status != StatusApproved {
		t.Fatalf("disk status = %q, want approved", parsed.Status)
	}
}
