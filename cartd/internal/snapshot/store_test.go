package snapshot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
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

func sha256File(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func listFilesRecursive(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return relErr
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	sort.Strings(out)
	return out
}

func TestListTreeFiles(t *testing.T) {
	ctx := context.Background()
	userRepo := initUserRepo(t)
	mustWrite(t, filepath.Join(userRepo, "docs", "my spaced spec.md"), "spec\n")
	mustWrite(t, filepath.Join(userRepo, "docs", "café résumé.md"), "utf8\n")
	runGit(t, userRepo, "add", "-A")
	runGit(t, userRepo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "add utf8 and spaced")

	st, err := Open(filepath.Join(t.TempDir(), "bare.git"), userRepo)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, rootTree, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatalf("CaptureRoot: %v", err)
	}

	got, err := st.ListTreeFiles(ctx, rootTree)
	if err != nil {
		t.Fatalf("ListTreeFiles: %v", err)
	}
	want := []string{
		".gitignore",
		"README.md",
		"docs/café résumé.md",
		"docs/my spaced spec.md",
		"pkg/auth/auth.go",
		"pkg/billing/bill.go",
	}
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ListTreeFiles mismatch:\ngot:  %q\nwant: %q", got, want)
	}

	if _, err := st.ListTreeFiles(ctx, ""); err == nil {
		t.Fatalf("expected error for empty treeSHA")
	}
	if _, err := st.ListTreeFiles(ctx, "deadbeef"); err == nil {
		t.Fatalf("expected error for invalid treeSHA")
	}
}

func TestListPreflightFilesParityWithCaptureRoot(t *testing.T) {
	ctx := context.Background()
	userRepo := initUserRepo(t)

	// Commit rich baseline with .gitignore, .cartignore, tracked-ignored, spaced, and UTF-8 files.
	mustWrite(t, filepath.Join(userRepo, ".gitignore"), "ignored.tmp\nignored_dir/\n")
	mustWrite(t, filepath.Join(userRepo, ".cartignore"), "*.cartignored\ncart_scratch/\n")
	mustWrite(t, filepath.Join(userRepo, "docs", "staged_mod.md"), "v1\n")
	mustWrite(t, filepath.Join(userRepo, "docs", "deleted_disk.md"), "del disk\n")
	mustWrite(t, filepath.Join(userRepo, "docs", "deleted_staged.md"), "del staged\n")
	mustWrite(t, filepath.Join(userRepo, "docs", "rm_cached.md"), "keep on disk\n")
	mustWrite(t, filepath.Join(userRepo, "docs", "old name.md"), "rename me content\n")
	mustWrite(t, filepath.Join(userRepo, "docs", "rename_del_src.md"), "rename then delete\n")
	mustWrite(t, filepath.Join(userRepo, "docs", "café résumé.md"), "tracked utf8\n")
	mustWrite(t, filepath.Join(userRepo, "pkg", "billing", "ignored.tmp"), "force tracked ignored\n")
	runGit(t, userRepo, "add", "-A")
	runGit(t, userRepo, "add", "-f", "pkg/billing/ignored.tmp")
	runGit(t, userRepo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "baseline")

	// 1. Modified unstaged (tracked)
	mustWrite(t, filepath.Join(userRepo, "pkg", "billing", "bill.go"), "package billing\n// dirty\n")
	// 2. Modified staged (tracked)
	mustWrite(t, filepath.Join(userRepo, "docs", "staged_mod.md"), "v2\n")
	runGit(t, userRepo, "add", "docs/staged_mod.md")
	// 3. Deleted on disk only (working-tree D)
	if err := os.Remove(filepath.Join(userRepo, "docs", "deleted_disk.md")); err != nil {
		t.Fatal(err)
	}
	// 4. Staged deletion (git rm -> deleted in index and on disk)
	runGit(t, userRepo, "rm", "docs/deleted_staged.md")
	// 5. Staged removal from index only (git rm --cached -> file remains on disk)
	runGit(t, userRepo, "rm", "--cached", "docs/rm_cached.md")
	// 6. Renamed with spaces and UTF-8 destination
	runGit(t, userRepo, "mv", "docs/old name.md", "docs/new name café.md")
	// 7. Renamed then deleted on disk (RD)
	runGit(t, userRepo, "mv", "docs/rename_del_src.md", "docs/rename_del_dst.md")
	if err := os.Remove(filepath.Join(userRepo, "docs", "rename_del_dst.md")); err != nil {
		t.Fatal(err)
	}
	// 8. Staged-added files (normal, spaced+UTF-8, then-deleted, cartignored, force-gitignored)
	mustWrite(t, filepath.Join(userRepo, "docs", "cart", "2026-12-17-spec.md"), "# spec\n")
	runGit(t, userRepo, "add", "docs/cart/2026-12-17-spec.md")
	mustWrite(t, filepath.Join(userRepo, "docs", "staged 日本語 file.md"), "jp\n")
	runGit(t, userRepo, "add", "docs/staged 日本語 file.md")
	mustWrite(t, filepath.Join(userRepo, "docs", "staged_then_deleted.md"), "gone\n")
	runGit(t, userRepo, "add", "docs/staged_then_deleted.md")
	if err := os.Remove(filepath.Join(userRepo, "docs", "staged_then_deleted.md")); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(userRepo, "staged_secret.cartignored"), "secret\n")
	runGit(t, userRepo, "add", "staged_secret.cartignored")
	mustWrite(t, filepath.Join(userRepo, "force_staged", "ignored.tmp"), "forced\n")
	runGit(t, userRepo, "add", "-f", "force_staged/ignored.tmp")

	// 9. Untracked files (normal, spaced+UTF-8)
	mustWrite(t, filepath.Join(userRepo, "docs", "untracked.md"), "u\n")
	mustWrite(t, filepath.Join(userRepo, "docs", "untracked café note.md"), "u utf8\n")

	// 10. .gitignore-ignored file & ignored directory
	mustWrite(t, filepath.Join(userRepo, "sub", "ignored.tmp"), "gi\n")
	mustWrite(t, filepath.Join(userRepo, "ignored_dir", "deep", "secret.txt"), "gid\n")

	// 11. .cartignore-ignored untracked file & directory
	mustWrite(t, filepath.Join(userRepo, "local.cartignored"), "ci\n")
	mustWrite(t, filepath.Join(userRepo, "cart_scratch", "temp.txt"), "cid\n")

	// 12. Untrusted local edit to .cartignore MUST NOT override trusted HEAD:.cartignore.
	mustWrite(t, filepath.Join(userRepo, ".cartignore"), "*.cartignored\ncart_scratch/\n*.uncommitted_ignore\n")
	mustWrite(t, filepath.Join(userRepo, "kept.uncommitted_ignore"), "must be kept\n")

	st, err := Open(filepath.Join(t.TempDir(), "bare.git"), userRepo)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Preflight with includeDirty=false
	cleanPreflight, headFiles, statusFalse, err := st.ListPreflightFiles(ctx, false)
	if err != nil {
		t.Fatalf("ListPreflightFiles(false): %v", err)
	}
	// Preflight with includeDirty=true
	dirtyPreflight, headFilesTrue, statusTrue, err := st.ListPreflightFiles(ctx, true)
	if err != nil {
		t.Fatalf("ListPreflightFiles(true): %v", err)
	}
	if !reflect.DeepEqual(headFiles, headFilesTrue) {
		t.Fatalf("headFiles differed between includeDirty=false and true:\nfalse: %q\ntrue:  %q", headFiles, headFilesTrue)
	}
	if !reflect.DeepEqual(statusFalse, statusTrue) {
		t.Fatalf("WorktreeStatus differed between includeDirty=false and true:\nfalse: %+v\ntrue:  %+v", statusFalse, statusTrue)
	}

	// Verify exact parity with CaptureRoot(false) and CaptureRoot(true).
	_, cleanTree, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatalf("CaptureRoot(false): %v", err)
	}
	cleanCaptured, err := st.ListTreeFiles(ctx, cleanTree)
	if err != nil {
		t.Fatalf("ListTreeFiles(cleanTree): %v", err)
	}
	if !reflect.DeepEqual(cleanPreflight, cleanCaptured) {
		t.Fatalf("includeDirty=false parity mismatch:\npreflight: %q\ncaptured:  %q", cleanPreflight, cleanCaptured)
	}
	if !reflect.DeepEqual(headFiles, cleanCaptured) {
		t.Fatalf("headFiles mismatch with clean CaptureRoot:\nhead:     %q\ncaptured: %q", headFiles, cleanCaptured)
	}

	_, dirtyTree, err := st.CaptureRoot(ctx, true)
	if err != nil {
		t.Fatalf("CaptureRoot(true): %v", err)
	}
	dirtyCaptured, err := st.ListTreeFiles(ctx, dirtyTree)
	if err != nil {
		t.Fatalf("ListTreeFiles(dirtyTree): %v", err)
	}
	if !reflect.DeepEqual(dirtyPreflight, dirtyCaptured) {
		t.Fatalf("includeDirty=true parity mismatch:\npreflight: %q\ncaptured:  %q", dirtyPreflight, dirtyCaptured)
	}

	// Verify WorktreeStatus classifications and lookup helpers.
	stRes := statusFalse
	for _, wantStaged := range []string{
		"docs/cart/2026-12-17-spec.md",
		"docs/new name café.md",
		"docs/staged 日本語 file.md",
	} {
		if !stRes.HasStagedAdded(wantStaged) {
			t.Errorf("expected %q in StagedAdded, got %q", wantStaged, stRes.StagedAdded)
		}
	}
	for _, wantUntracked := range []string{
		"docs/untracked.md",
		"docs/untracked café note.md",
		"kept.uncommitted_ignore",
	} {
		if !stRes.HasUntracked(wantUntracked) {
			t.Errorf("expected %q in Untracked, got %q", wantUntracked, stRes.Untracked)
		}
	}
	// .cartignore'd untracked files must be moved out of Untracked into Ignored.
	for _, movedToIgnored := range []string{
		"local.cartignored",
		"cart_scratch/temp.txt",
	} {
		if stRes.HasUntracked(movedToIgnored) {
			t.Errorf("expected %q removed from Untracked, still in %q", movedToIgnored, stRes.Untracked)
		}
		if !stRes.HasIgnored(movedToIgnored) {
			t.Errorf("expected %q in Ignored, got %q", movedToIgnored, stRes.Ignored)
		}
	}
	for _, wantIgnored := range []string{
		"sub/ignored.tmp",
		"ignored_dir/",
		"ignored_dir/deep/secret.txt",
		"staged_secret.cartignored",
		"force_staged/ignored.tmp",
	} {
		if !stRes.HasIgnored(wantIgnored) {
			t.Errorf("expected HasIgnored(%q)=true, Ignored=%q", wantIgnored, stRes.Ignored)
		}
	}
	if matches := stRes.MatchIgnored("ignored_dir/deep/secret.txt"); len(matches) == 0 {
		t.Errorf("expected MatchIgnored to match ignored directory entry for ignored_dir/deep/secret.txt, Ignored=%q", stRes.Ignored)
	}
	for _, wantModified := range []string{
		".cartignore",
		"docs/deleted_disk.md",
		"docs/deleted_staged.md",
		"docs/old name.md",
		"docs/rename_del_src.md",
		"docs/rm_cached.md",
		"docs/staged_mod.md",
		"pkg/billing/bill.go",
	} {
		if !stRes.HasModified(wantModified) {
			t.Errorf("expected %q in Modified, got %q", wantModified, stRes.Modified)
		}
	}
}

func TestListPreflightFilesZeroMutation(t *testing.T) {
	ctx := context.Background()
	userRepo := initUserRepo(t)
	bareDir := filepath.Join(t.TempDir(), "bare.git")

	// Create uncommitted changes + .cartignore to exercise all preflight code paths.
	mustWrite(t, filepath.Join(userRepo, ".cartignore"), "*.secret\n")
	runGit(t, userRepo, "add", ".cartignore")
	runGit(t, userRepo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "add cartignore")

	mustWrite(t, filepath.Join(userRepo, "docs", "staged.md"), "staged\n")
	runGit(t, userRepo, "add", "docs/staged.md")
	mustWrite(t, filepath.Join(userRepo, "docs", "untracked.md"), "untracked\n")
	mustWrite(t, filepath.Join(userRepo, "token.secret"), "secret\n")
	mustWrite(t, filepath.Join(userRepo, "pkg", "auth", "auth.go"), "package auth\n// modified\n")

	// Touch a clean tracked file's mtime so a naive `git status` without
	// GIT_OPTIONAL_LOCKS=0 / --no-optional-locks would rewrite .git/index!
	readmePath := filepath.Join(userRepo, "README.md")
	future := time.Now().Add(30 * time.Second)
	if err := os.Chtimes(readmePath, future, future); err != nil {
		t.Fatalf("chtimes README.md: %v", err)
	}

	st, err := Open(bareDir, userRepo)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	headBefore := runGit(t, userRepo, "rev-parse", "HEAD")
	indexPath := filepath.Join(userRepo, ".git", "index")
	indexHashBefore := sha256File(t, indexPath)
	userObjectsBefore := listFilesRecursive(t, filepath.Join(userRepo, ".git", "objects"))
	bareRefsBefore := runGit(t, "", "--git-dir", bareDir, "for-each-ref")
	bareObjectsBefore := listFilesRecursive(t, filepath.Join(bareDir, "objects"))

	for i := 0; i < 3; i++ {
		if _, _, _, err := st.ListPreflightFiles(ctx, false); err != nil {
			t.Fatalf("ListPreflightFiles(false) iter %d: %v", i, err)
		}
		if _, _, _, err := st.ListPreflightFiles(ctx, true); err != nil {
			t.Fatalf("ListPreflightFiles(true) iter %d: %v", i, err)
		}
		if _, err := st.InspectWorktreeStatus(ctx); err != nil {
			t.Fatalf("InspectWorktreeStatus iter %d: %v", i, err)
		}
	}

	headAfter := runGit(t, userRepo, "rev-parse", "HEAD")
	indexHashAfter := sha256File(t, indexPath)
	userObjectsAfter := listFilesRecursive(t, filepath.Join(userRepo, ".git", "objects"))
	bareRefsAfter := runGit(t, "", "--git-dir", bareDir, "for-each-ref")
	bareObjectsAfter := listFilesRecursive(t, filepath.Join(bareDir, "objects"))

	if headBefore != headAfter {
		t.Fatalf("HEAD mutated: before=%q after=%q", headBefore, headAfter)
	}
	if indexHashBefore != indexHashAfter {
		t.Fatalf(".git/index mutated: before=%s after=%s", indexHashBefore, indexHashAfter)
	}
	if !reflect.DeepEqual(userObjectsBefore, userObjectsAfter) {
		t.Fatalf("user repo .git/objects mutated:\nbefore=%q\nafter=%q", userObjectsBefore, userObjectsAfter)
	}
	if bareRefsBefore != bareRefsAfter {
		t.Fatalf("bareDir refs mutated: before=%q after=%q", bareRefsBefore, bareRefsAfter)
	}
	if !reflect.DeepEqual(bareObjectsBefore, bareObjectsAfter) {
		t.Fatalf("bareDir objects mutated:\nbefore=%q\nafter=%q", bareObjectsBefore, bareObjectsAfter)
	}
}

func TestParsePorcelainV1ZRenameCopyAlignment(t *testing.T) {
	raw := strings.Join([]string{
		"R  docs/dest file.md",
		"docs/src file.md",
		"C  docs/copy café.md",
		"docs/orig café.md",
		"RM docs/rm dest.md",
		"docs/rm src.md",
		"A   leading space.md",
		" M pkg/auth/auth.go",
		"?? untracked 日本語.txt",
		"!! ignored_dir/",
		"",
	}, "\x00")

	got := parsePorcelainV1Z([]byte(raw))
	want := []porcelainEntry{
		{x: 'R', y: ' ', path: "docs/dest file.md", origPath: "docs/src file.md"},
		{x: 'C', y: ' ', path: "docs/copy café.md", origPath: "docs/orig café.md"},
		{x: 'R', y: 'M', path: "docs/rm dest.md", origPath: "docs/rm src.md"},
		{x: 'A', y: ' ', path: " leading space.md"},
		{x: ' ', y: 'M', path: "pkg/auth/auth.go"},
		{x: '?', y: '?', path: "untracked 日本語.txt"},
		{x: '!', y: '!', path: "ignored_dir/"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parsePorcelainV1Z mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
}

func TestCartIgnoreFallbackWhenAbsentFromHEAD(t *testing.T) {
	ctx := context.Background()
	userRepo := initUserRepo(t)
	st, err := Open(filepath.Join(t.TempDir(), "bare.git"), userRepo)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Regular file .cartignore when absent from HEAD is honored.
	mustWrite(t, filepath.Join(userRepo, ".cartignore"), "*.local_secret\n")
	mustWrite(t, filepath.Join(userRepo, "dev.local_secret"), "secret\n")
	mustWrite(t, filepath.Join(userRepo, "dev.normal"), "ok\n")

	snapDirty, _, status, err := st.ListPreflightFiles(ctx, true)
	if err != nil {
		t.Fatalf("ListPreflightFiles(true): %v", err)
	}
	if status.HasUntracked("dev.local_secret") || !status.HasIgnored("dev.local_secret") {
		t.Fatalf("expected dev.local_secret moved from Untracked to Ignored, got status=%+v", status)
	}
	if !status.HasUntracked("dev.normal") {
		t.Fatalf("expected dev.normal in Untracked, got status=%+v", status)
	}
	if sortedContains(snapDirty, "dev.local_secret") {
		t.Fatalf("expected dev.local_secret excluded from dirty snapshotFiles, got %q", snapDirty)
	}
	if !sortedContains(snapDirty, "dev.normal") {
		t.Fatalf("expected dev.normal included in dirty snapshotFiles, got %q", snapDirty)
	}

	// Symlink .cartignore when absent from HEAD must NOT be trusted.
	if err := os.Remove(filepath.Join(userRepo, ".cartignore")); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "external-ignore")
	mustWrite(t, target, "*.local_secret\n")
	if err := os.Symlink(target, filepath.Join(userRepo, ".cartignore")); err != nil {
		t.Fatal(err)
	}
	_, _, symStatus, err := st.ListPreflightFiles(ctx, true)
	if err != nil {
		t.Fatalf("ListPreflightFiles(true) with symlink .cartignore: %v", err)
	}
	if !symStatus.HasUntracked("dev.local_secret") {
		t.Fatalf("expected symlink .cartignore to be ignored (dev.local_secret stays Untracked), got %+v", symStatus)
	}
}

func TestIsLiteralDirectory(t *testing.T) {
	files := []string{
		"README.md",
		"docs/cart/2026-12-17-spec.md",
		"pkg/auth/auth.go",
	}

	cases := []struct {
		pat  string
		want bool
	}{
		{"docs", true},
		{"docs/cart", true},
		{"docs/cart/", true},
		{"pkg/auth", true},
		{"docs/car", false},
		{"docs/cart/2026-12-17-spec.md", false},
		{"README.md", false},
		{"docs/**", false},
		{"docs/*", false},
		{"docs/c?rt", false},
		{"docs/[c]art", false},
		{"nonexistent", false},
		{"", false},
		{".", false},
		{"../docs", false},
	}
	for _, tc := range cases {
		if got := IsLiteralDirectory(files, tc.pat); got != tc.want {
			t.Errorf("IsLiteralDirectory(files, %q) = %v, want %v", tc.pat, got, tc.want)
		}
	}
	if IsLiteralDirectory(nil, "docs") {
		t.Errorf("expected IsLiteralDirectory(nil, \"docs\") = false")
	}
}

func TestListPreflightFilesUnbornHeadReturnsError(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "empty-repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "init", "-b", "main")
	mustWrite(t, filepath.Join(dir, "README.md"), "uncommitted\n")

	snap, head, status, err := ListRepoPreflightFiles(ctx, dir, false)
	if err == nil {
		t.Fatalf("expected error on unborn HEAD, got snap=%q head=%q status=%+v", snap, head, status)
	}
	if len(snap) != 0 || len(head) != 0 {
		t.Fatalf("expected empty slices on unborn HEAD error, got snap=%q head=%q", snap, head)
	}
}
