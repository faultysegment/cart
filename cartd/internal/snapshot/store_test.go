package snapshot

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initUserRepo(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "user-repo")
	if err := os.MkdirAll(filepath.Join(dir, "pkg", "auth"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "pkg", "billing"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, "README.md"), "root readme\n")
	mustWrite(t, filepath.Join(dir, "pkg", "auth", "auth.go"), "package auth\n")
	mustWrite(t, filepath.Join(dir, "pkg", "billing", "bill.go"), "package billing\n")
	mustWrite(t, filepath.Join(dir, ".gitignore"), "ignored.tmp\n")

	runGit(t, dir, "init", "-b", "main")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init")
	// Add a second commit so we can verify orphan base hides history.
	mustWrite(t, filepath.Join(dir, "README.md"), "second commit\n")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "second")
	return dir
}

func mustWrite(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestCaptureRootWorktreeCaptureAndPerStepExport(t *testing.T) {
	ctx := context.Background()
	userRepo := initUserRepo(t)
	bareDir := filepath.Join(t.TempDir(), "cart-bare.git")

	st, err := Open(bareDir, userRepo)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	rootCommit, rootTree, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatalf("CaptureRoot: %v", err)
	}
	orphanBase, err := st.CreateOrphanBase(ctx, rootTree)
	if err != nil {
		t.Fatalf("CreateOrphanBase: %v", err)
	}

	wtDir := filepath.Join(t.TempDir(), "wt-1")
	if err := st.ProvisionWorktree(ctx, wtDir, orphanBase); err != nil {
		t.Fatalf("ProvisionWorktree: %v", err)
	}
	defer func() { _ = st.RemoveWorktree(ctx, wtDir) }()

	// Verify history isolation and zero remotes inside worktree.
	if cnt := runGit(t, wtDir, "rev-list", "--count", "HEAD"); cnt != "1" {
		t.Fatalf("expected orphan base to have 1 commit, got %s", cnt)
	}
	if remotes := runGit(t, wtDir, "remote"); remotes != "" {
		t.Fatalf("expected zero remotes inside private bare store, got %q", remotes)
	}

	// Simulate Executor edit inside allow_write.
	mustWrite(t, filepath.Join(wtDir, "pkg", "auth", "auth.go"), "package auth\n// updated\n")

	candTree, err := st.CaptureWorkspace(ctx, wtDir, rootTree)
	if err != nil {
		t.Fatalf("CaptureWorkspace: %v", err)
	}
	rep, err := st.VerifyBoundaries(ctx, rootTree, candTree, []string{"pkg/auth/**"})
	if err != nil {
		t.Fatalf("VerifyBoundaries: %v", err)
	}
	if !rep.Passed {
		t.Fatalf("expected boundaries to pass, violations: %v", rep.Violations)
	}

	commitSHA, branch, err := st.RecordAcceptedStep(ctx, "run1", "auth-step", []string{rootCommit}, candTree, "executor:mock", "auth update")
	if err != nil {
		t.Fatalf("RecordAcceptedStep: %v", err)
	}
	if commitSHA == "" || branch != "cart/run1/auth-step" {
		t.Fatalf("unexpected step result: commit=%q branch=%q", commitSHA, branch)
	}

	// Verify exported branch exists in user repo and user's main working tree is untouched.
	gotContent := runGit(t, userRepo, "show", branch+":pkg/auth/auth.go")
	if !strings.Contains(gotContent, "// updated") {
		t.Fatalf("exported branch missing update: %q", gotContent)
	}
	mainContent, err := os.ReadFile(filepath.Join(userRepo, "pkg", "auth", "auth.go"))
	if err != nil || strings.Contains(string(mainContent), "// updated") {
		t.Fatalf("user working tree must remain untouched, got %q", string(mainContent))
	}

	if err := st.CleanRunBranches(ctx, "run1"); err != nil {
		t.Fatalf("CleanRunBranches: %v", err)
	}
	branches := runGit(t, userRepo, "branch", "--list", "cart/run1/*")
	if branches != "" {
		t.Fatalf("expected run branches cleaned, still found: %q", branches)
	}
}

func TestVerifyBoundariesRejectsOutOfScopeSymlinkEscapeAndIgnoresGitTampering(t *testing.T) {
	ctx := context.Background()
	userRepo := initUserRepo(t)
	st, err := Open(filepath.Join(t.TempDir(), "bare.git"), userRepo)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, rootTree, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatalf("CaptureRoot: %v", err)
	}
	orphanBase, err := st.CreateOrphanBase(ctx, rootTree)
	if err != nil {
		t.Fatalf("CreateOrphanBase: %v", err)
	}

	// Case 1: out-of-scope write
	wt1 := filepath.Join(t.TempDir(), "wt-out")
	if err := st.ProvisionWorktree(ctx, wt1, orphanBase); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(wt1, "README.md"), "unauthorized edit\n")
	t1, err := st.CaptureWorkspace(ctx, wt1, rootTree)
	if err != nil {
		t.Fatal(err)
	}
	rep1, err := st.VerifyBoundaries(ctx, rootTree, t1, []string{"pkg/auth/**"})
	if err != nil || rep1.Passed || len(rep1.Violations) == 0 {
		t.Fatalf("expected out-of-scope violation, got rep=%+v err=%v", rep1, err)
	}

	// Case 2: symlink escape inside allow_write
	wt2 := filepath.Join(t.TempDir(), "wt-sym")
	if err := st.ProvisionWorktree(ctx, wt2, orphanBase); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(wt2, "pkg", "auth", "leak")); err != nil {
		t.Fatal(err)
	}
	t2, err := st.CaptureWorkspace(ctx, wt2, rootTree)
	if err != nil {
		t.Fatal(err)
	}
	rep2, err := st.VerifyBoundaries(ctx, rootTree, t2, []string{"pkg/auth/**"})
	if err != nil || rep2.Passed {
		t.Fatalf("expected symlink escape rejection, got rep=%+v err=%v", rep2, err)
	}

	// Case 3: relative traversal symlink escape
	wt3 := filepath.Join(t.TempDir(), "wt-relsym")
	if err := st.ProvisionWorktree(ctx, wt3, orphanBase); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../outside-secret", filepath.Join(wt3, "pkg", "auth", "rel")); err != nil {
		t.Fatal(err)
	}
	t3, err := st.CaptureWorkspace(ctx, wt3, rootTree)
	if err != nil {
		t.Fatal(err)
	}
	rep3, err := st.VerifyBoundaries(ctx, rootTree, t3, []string{"pkg/auth/**"})
	if err != nil || rep3.Passed {
		t.Fatalf("expected relative symlink escape rejection, got rep=%+v err=%v", rep3, err)
	}

	// Case 4: Executor deletes .git and plants malicious hook directory — capture must still work safely
	wt4 := filepath.Join(t.TempDir(), "wt-tamper")
	if err := st.ProvisionWorktree(ctx, wt4, orphanBase); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "pwned")
	if err := os.RemoveAll(filepath.Join(wt4, ".git")); err != nil {
		t.Fatal(err)
	}
	hookPath := filepath.Join(wt4, ".git", "hooks", "pre-commit")
	mustWrite(t, hookPath, "#!/bin/sh\ntouch "+marker+"\n")
	_ = os.Chmod(hookPath, 0o755)
	mustWrite(t, filepath.Join(wt4, "pkg", "auth", "auth.go"), "package auth\n// safe\n")

	t4, err := st.CaptureWorkspace(ctx, wt4, rootTree)
	if err != nil {
		t.Fatalf("CaptureWorkspace after .git tamper failed: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("malicious hook inside workspace was executed!")
	}
	rep4, err := st.VerifyBoundaries(ctx, rootTree, t4, []string{"pkg/auth/**"})
	if err != nil || !rep4.Passed {
		t.Fatalf("expected safe capture despite .git tampering, got rep=%+v err=%v", rep4, err)
	}
}

func TestJoinTreesMultiParentCommitAndMergeDiffs(t *testing.T) {
	ctx := context.Background()
	userRepo := initUserRepo(t)
	st, err := Open(filepath.Join(t.TempDir(), "bare.git"), userRepo)
	if err != nil {
		t.Fatal(err)
	}
	rootCommit, rootTree, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	orphanBase, err := st.CreateOrphanBase(ctx, rootTree)
	if err != nil {
		t.Fatal(err)
	}

	wtA := filepath.Join(t.TempDir(), "wt-a")
	wtB := filepath.Join(t.TempDir(), "wt-b")
	if err := st.ProvisionWorktree(ctx, wtA, orphanBase); err != nil {
		t.Fatal(err)
	}
	if err := st.ProvisionWorktree(ctx, wtB, orphanBase); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(wtA, "pkg", "auth", "token.go"), "package auth\n// token\n")
	mustWrite(t, filepath.Join(wtB, "pkg", "billing", "webhook.go"), "package billing\n// webhook\n")

	treeA, err := st.CaptureWorkspace(ctx, wtA, rootTree)
	if err != nil {
		t.Fatal(err)
	}
	treeB, err := st.CaptureWorkspace(ctx, wtB, rootTree)
	if err != nil {
		t.Fatal(err)
	}

	commitA, _, err := st.RecordAcceptedStep(ctx, "run2", "a", []string{rootCommit}, treeA, "executor:mock", "a")
	if err != nil {
		t.Fatal(err)
	}
	commitB, _, err := st.RecordAcceptedStep(ctx, "run2", "b", []string{rootCommit}, treeB, "executor:mock", "b")
	if err != nil {
		t.Fatal(err)
	}

	joinedTree, err := st.JoinTrees(ctx, rootTree, []string{treeA, treeB})
	if err != nil {
		t.Fatalf("JoinTrees: %v", err)
	}
	joinCommit, joinBranch, err := st.RecordAcceptedStep(ctx, "run2", "join-1", []string{commitA, commitB}, joinedTree, "cart:join", "join a b")
	if err != nil {
		t.Fatalf("RecordAcceptedStep(join): %v", err)
	}
	parents := runGit(t, userRepo, "show", "-s", "--format=%P", joinCommit)
	if len(strings.Fields(parents)) != 2 {
		t.Fatalf("expected 2 parents on join commit, got %q", parents)
	}
	if got := runGit(t, userRepo, "show", joinBranch+":pkg/auth/token.go"); !strings.Contains(got, "// token") {
		t.Fatalf("joined branch missing auth edit: %q", got)
	}
	if got := runGit(t, userRepo, "show", joinBranch+":pkg/billing/webhook.go"); !strings.Contains(got, "// webhook") {
		t.Fatalf("joined branch missing billing edit: %q", got)
	}

	diffDir := filepath.Join(t.TempDir(), "diffs")
	if err := st.WriteMergeCandidateDiffs(ctx, diffDir, rootTree, map[string]string{"a": treeA, "b": treeB}); err != nil {
		t.Fatalf("WriteMergeCandidateDiffs: %v", err)
	}
	diffA, err := os.ReadFile(filepath.Join(diffDir, "a.diff"))
	if err != nil || !strings.Contains(string(diffA), "token.go") {
		t.Fatalf("expected diff for candidate a, got %q (err=%v)", string(diffA), err)
	}

	// Candidate ID containing '/' must also work without ENOENT.
	if err := st.WriteMergeCandidateDiffs(ctx, diffDir, rootTree, map[string]string{"impl-pkg/auth": treeA}); err != nil {
		t.Fatalf("WriteMergeCandidateDiffs with slash id: %v", err)
	}
}

func TestVerifyBoundariesRejectsChainedSymlinkEscape(t *testing.T) {
	ctx := context.Background()
	userRepo := initUserRepo(t)
	st, err := Open(filepath.Join(t.TempDir(), "bare.git"), userRepo)
	if err != nil {
		t.Fatal(err)
	}
	_, rootTree, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	orphanBase, err := st.CreateOrphanBase(ctx, rootTree)
	if err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "wt-chain")
	if err := st.ProvisionWorktree(ctx, wt, orphanBase); err != nil {
		t.Fatal(err)
	}
	// Two-hop symlink escape: up -> ../.. (root), leak -> up/../../../etc/passwd
	if err := os.Symlink("../..", filepath.Join(wt, "pkg", "auth", "up")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("up/../../../etc/passwd", filepath.Join(wt, "pkg", "auth", "leak")); err != nil {
		t.Fatal(err)
	}
	candTree, err := st.CaptureWorkspace(ctx, wt, rootTree)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := st.VerifyBoundaries(ctx, rootTree, candTree, []string{"pkg/auth/**"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Passed {
		t.Fatalf("expected chained symlink escape to be rejected, got rep=%+v", rep)
	}
}

func TestCapturePreservesTrackedIgnoredFileAndHandlesUTF8Paths(t *testing.T) {
	ctx := context.Background()
	userRepo := initUserRepo(t)
	// Force-track an ignored file + UTF-8 path in base commit.
	mustWrite(t, filepath.Join(userRepo, "pkg", "billing", "ignored.tmp"), "tracked-ignored\n")
	mustWrite(t, filepath.Join(userRepo, "pkg", "auth", "café.txt"), "v1\n")
	runGit(t, userRepo, "add", "-f", "pkg/billing/ignored.tmp", "pkg/auth/café.txt")
	runGit(t, userRepo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "track ignored and utf8")

	st, err := Open(filepath.Join(t.TempDir(), "bare.git"), userRepo)
	if err != nil {
		t.Fatal(err)
	}
	_, rootTree, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	orphanBase, err := st.CreateOrphanBase(ctx, rootTree)
	if err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "wt-utf8")
	if err := st.ProvisionWorktree(ctx, wt, orphanBase); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(wt, "pkg", "auth", "café.txt"), "v2\n")
	candTree, err := st.CaptureWorkspace(ctx, wt, rootTree)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := st.VerifyBoundaries(ctx, rootTree, candTree, []string{"pkg/auth/**"})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Passed {
		t.Fatalf("expected UTF-8 edit & tracked ignored file to pass boundaries, violations=%v", rep.Violations)
	}
}

func TestOpenAndCaptureSupportsSHA256UserRepo(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "sha256-repo")
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, "README.md"), "sha256 init\n")
	runGit(t, dir, "init", "--object-format=sha256", "-b", "main")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init sha256")

	// Pre-create a mismatched empty sha1 bare repo to verify automatic self-healing.
	bareDir := filepath.Join(t.TempDir(), "bare.git")
	runGit(t, "", "init", "--bare", "--object-format=sha1", bareDir)

	st, err := Open(bareDir, dir)
	if err != nil {
		t.Fatalf("Open sha256 repo: %v", err)
	}
	rootCommit, rootTree, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatalf("CaptureRoot sha256: %v", err)
	}
	if len(rootCommit) != 64 || len(rootTree) != 64 {
		t.Fatalf("expected 64-char sha256 hashes, got commit=%q tree=%q", rootCommit, rootTree)
	}
	orphan, err := st.CreateOrphanBase(ctx, rootTree)
	if err != nil {
		t.Fatalf("CreateOrphanBase: %v", err)
	}
	wt := filepath.Join(t.TempDir(), "wt-sha256")
	if err := st.ProvisionWorktree(ctx, wt, orphan); err != nil {
		t.Fatalf("ProvisionWorktree: %v", err)
	}
	defer func() { _ = st.RemoveWorktree(ctx, wt) }()
	mustWrite(t, filepath.Join(wt, "README.md"), "sha256 updated\n")
	candTree, err := st.CaptureWorkspace(ctx, wt, rootTree)
	if err != nil {
		t.Fatalf("CaptureWorkspace: %v", err)
	}
	rep, err := st.VerifyBoundaries(ctx, rootTree, candTree, []string{"README.md"})
	if err != nil || !rep.Passed {
		t.Fatalf("VerifyBoundaries sha256 failed: rep=%+v err=%v", rep, err)
	}
	_, branch, err := st.RecordAcceptedStep(ctx, "run-sha256", "s1", []string{rootCommit}, candTree, "executor:agy", "update readme")
	if err != nil {
		t.Fatalf("RecordAcceptedStep sha256: %v", err)
	}
	if got := runGit(t, dir, "show", branch+":README.md"); !strings.Contains(got, "sha256 updated") {
		t.Fatalf("exported sha256 branch missing update: %q", got)
	}
}
