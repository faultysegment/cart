package snapshot

import (
	"archive/tar"
	"bytes"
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

	"github.com/faultysegment/cart/cartd/internal/adr"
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

func TestJoinTreesWithDeletions(t *testing.T) {
	for _, objectFormat := range []string{"sha1", "sha256"} {
		t.Run(objectFormat, func(t *testing.T) {
			ctx := context.Background()
			userRepo := t.TempDir()
			mustWrite(t, filepath.Join(userRepo, "README.md"), "initial readme\n")
			mustWrite(t, filepath.Join(userRepo, "docs", "old", "legacy spec.md"), "legacy content\n")
			mustWrite(t, filepath.Join(userRepo, "docs", "old", "legacy-plan.md"), "legacy plan\n")
			runGit(t, userRepo, "init", "--object-format="+objectFormat, "-b", "main")
			runGit(t, userRepo, "add", "-A")
			runGit(t, userRepo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init")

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
			defer func() { _ = st.RemoveWorktree(ctx, wtA) }()
			if err := st.ProvisionWorktree(ctx, wtB, orphanBase); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.RemoveWorktree(ctx, wtB) }()

			// Branch A deletes the entire docs/old subtree and writes a migrated spec.
			if err := os.RemoveAll(filepath.Join(wtA, "docs", "old")); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, filepath.Join(wtA, "docs", "new", "migrated.md"), "migrated content\n")

			// Branch B edits README.md independently.
			mustWrite(t, filepath.Join(wtB, "README.md"), "updated readme\n")

			treeA, err := st.CaptureWorkspace(ctx, wtA, rootTree)
			if err != nil {
				t.Fatal(err)
			}
			treeB, err := st.CaptureWorkspace(ctx, wtB, rootTree)
			if err != nil {
				t.Fatal(err)
			}
			commitA, _, err := st.RecordAcceptedStep(ctx, "run-del-"+objectFormat, "a", []string{rootCommit}, treeA, "executor:mock", "a")
			if err != nil {
				t.Fatal(err)
			}
			commitB, _, err := st.RecordAcceptedStep(ctx, "run-del-"+objectFormat, "b", []string{rootCommit}, treeB, "executor:mock", "b")
			if err != nil {
				t.Fatal(err)
			}

			joinedTree, err := st.JoinTrees(ctx, rootTree, []string{treeA, treeB})
			if err != nil {
				t.Fatalf("JoinTrees with deletions: %v", err)
			}
			_, joinBranch, err := st.RecordAcceptedStep(ctx, "run-del-"+objectFormat, "join-1", []string{commitA, commitB}, joinedTree, "cart:join", "join a b")
			if err != nil {
				t.Fatalf("RecordAcceptedStep(join): %v", err)
			}

			files, err := st.ListTreeFiles(ctx, joinedTree)
			if err != nil {
				t.Fatalf("ListTreeFiles: %v", err)
			}
			for _, f := range files {
				if strings.HasPrefix(f, "docs/old/") {
					t.Fatalf("expected deleted path %q to be absent from joined tree, got files=%v", f, files)
				}
			}
			if got := runGit(t, userRepo, "show", joinBranch+":docs/new/migrated.md"); got != "migrated content" {
				t.Fatalf("joined branch missing migrated file: %q", got)
			}
			if got := runGit(t, userRepo, "show", joinBranch+":README.md"); got != "updated readme" {
				t.Fatalf("joined branch missing README update: %q", got)
			}
		})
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

func makeADRContent(title, status, date, body string) string {
	return "---\ntitle: " + title + "\nstatus: " + status + "\ndate: " + date + "\n---\n\n" + body + "\n"
}

func TestReadSubtreeEntries(t *testing.T) {
	ctx := context.Background()
	userRepo := initUserRepo(t)
	st, err := Open(filepath.Join(t.TempDir(), "bare.git"), userRepo)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Absent prefix returns empty slice and nil error.
	_, rootTree, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatalf("CaptureRoot: %v", err)
	}
	emptyEntries, err := st.ReadSubtreeEntries(ctx, rootTree, "docs/adr")
	if err != nil {
		t.Fatalf("ReadSubtreeEntries(absent): %v", err)
	}
	if len(emptyEntries) != 0 {
		t.Fatalf("expected empty slice for absent prefix, got %+v", emptyEntries)
	}

	// Empty or invalid treeSHA returns error.
	if _, err := st.ReadSubtreeEntries(ctx, "", "docs/adr"); err == nil {
		t.Fatalf("expected error for empty treeSHA")
	}
	if _, err := st.ReadSubtreeEntries(ctx, "deadbeef", "docs/adr"); err == nil {
		t.Fatalf("expected error for invalid treeSHA")
	}

	// Populate docs/adr with regular, executable, symlink, nested entries, plus a sibling dir docs/adr-other.
	implContent := makeADRContent("Use Embedded NATS", "implemented", "2026-12-17", "# Implemented\nBody.")
	propContent := makeADRContent("Draft Idea", "proposed", "2026-12-17", "# Proposed\nBody.")
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "README.md"), "# ADRs\n")
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-impl.md"), implContent)
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-prop.md"), propContent)
	if err := os.Chmod(filepath.Join(userRepo, "docs", "adr", "2026-12-17-prop.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "nested", "bad.md"), "nested\n")
	if err := os.Symlink("README.md", filepath.Join(userRepo, "docs", "adr", "link.md")); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(userRepo, "docs", "adr-other", "unrelated.md"), "ignore me\n")
	runGit(t, userRepo, "add", "-A")
	runGit(t, userRepo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "add adrs")

	_, tree2, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatalf("CaptureRoot 2: %v", err)
	}

	entries, err := st.ReadSubtreeEntries(ctx, tree2, "docs/adr")
	if err != nil {
		t.Fatalf("ReadSubtreeEntries: %v", err)
	}
	want := []adr.TreeEntry{
		{Path: "docs/adr/2026-12-17-impl.md", Mode: "100644", Content: []byte(implContent)},
		{Path: "docs/adr/2026-12-17-prop.md", Mode: "100755", Content: []byte(propContent)},
		{Path: "docs/adr/README.md", Mode: "100644", Content: []byte("# ADRs\n")},
		{Path: "docs/adr/link.md", Mode: "120000", Content: []byte("README.md")},
		{Path: "docs/adr/nested/bad.md", Mode: "100644", Content: []byte("nested\n")},
	}
	if !reflect.DeepEqual(entries, want) {
		t.Fatalf("ReadSubtreeEntries mismatch:\ngot:  %+v\nwant: %+v", entries, want)
	}

	// Trailing slash on prefix yields the same entries.
	entriesSlash, err := st.ReadSubtreeEntries(ctx, tree2, "docs/adr/")
	if err != nil {
		t.Fatalf("ReadSubtreeEntries(trailing slash): %v", err)
	}
	if !reflect.DeepEqual(entriesSlash, want) {
		t.Fatalf("trailing slash mismatch:\ngot:  %+v\nwant: %+v", entriesSlash, want)
	}

	// Verify adr.LoadFromEntries parses valid ADRs and reports symlink + nested file violations.
	idx, valErrs := adr.LoadFromEntries(entries)
	if idx.Len() != 2 {
		t.Fatalf("expected 2 valid ADRs, got %d", idx.Len())
	}
	if len(valErrs) != 2 {
		t.Fatalf("expected 2 validation errors (link + nested), got %+v", valErrs)
	}

	// Verify docs/adr as a regular file directly is returned when prefix is "docs/adr".
	runGit(t, userRepo, "rm", "-rf", "docs/adr")
	mustWrite(t, filepath.Join(userRepo, "docs", "adr"), "not a directory\n")
	runGit(t, userRepo, "add", "-A")
	runGit(t, userRepo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "file at docs/adr")

	_, tree3, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatalf("CaptureRoot 3: %v", err)
	}
	fileEntries, err := st.ReadSubtreeEntries(ctx, tree3, "docs/adr")
	if err != nil {
		t.Fatalf("ReadSubtreeEntries(file): %v", err)
	}
	wantFile := []adr.TreeEntry{{Path: "docs/adr", Mode: "100644", Content: []byte("not a directory\n")}}
	if !reflect.DeepEqual(fileEntries, wantFile) {
		t.Fatalf("file at docs/adr mismatch:\ngot:  %+v\nwant: %+v", fileEntries, wantFile)
	}
}

func TestCreateFilteredTree(t *testing.T) {
	ctx := context.Background()
	userRepo := initUserRepo(t)
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "README.md"), "# ADRs\n")
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-impl.md"), makeADRContent("Impl", "implemented", "2026-12-17", "Body"))
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-app-sel.md"), makeADRContent("Selected", "approved", "2026-12-17", "Body"))
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-app-unsel.md"), makeADRContent("Unselected", "approved", "2026-12-17", "Body"))
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-prop.md"), makeADRContent("Proposed", "proposed", "2026-12-17", "Body"))
	runGit(t, userRepo, "add", "-A")
	runGit(t, userRepo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "add adrs")

	st, err := Open(filepath.Join(t.TempDir(), "bare.git"), userRepo)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, baseTree, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatalf("CaptureRoot: %v", err)
	}

	// Empty hiddenPaths returns baseTreeSHA directly.
	sameTree, err := st.CreateFilteredTree(ctx, baseTree, nil)
	if err != nil {
		t.Fatalf("CreateFilteredTree(nil): %v", err)
	}
	if sameTree != baseTree {
		t.Fatalf("expected identical tree SHA %q, got %q", baseTree, sameTree)
	}
	sameTree2, err := st.CreateFilteredTree(ctx, baseTree, []string{})
	if err != nil || sameTree2 != baseTree {
		t.Fatalf("CreateFilteredTree(empty) = (%q, %v), want (%q, nil)", sameTree2, err, baseTree)
	}

	// Empty or invalid baseTreeSHA returns error.
	if _, err := st.CreateFilteredTree(ctx, "", []string{"docs/adr/2026-12-17-prop.md"}); err == nil {
		t.Fatalf("expected error for empty baseTreeSHA")
	}
	if _, err := st.CreateFilteredTree(ctx, "deadbeef", []string{"docs/adr/2026-12-17-prop.md"}); err == nil {
		t.Fatalf("expected error for invalid baseTreeSHA")
	}

	// Hide proposed + unselected approved (with duplicate, unsorted, and nonexistent path).
	hidden := []string{
		"docs/adr/2026-12-17-prop.md",
		"docs/adr/2026-12-17-app-unsel.md",
		"docs/adr/2026-12-17-prop.md",
		"docs/adr/2026-12-17-does-not-exist.md",
	}
	filteredTree, err := st.CreateFilteredTree(ctx, baseTree, hidden)
	if err != nil {
		t.Fatalf("CreateFilteredTree: %v", err)
	}
	if filteredTree == baseTree {
		t.Fatalf("expected filteredTree to differ from baseTree")
	}

	files, err := st.ListTreeFiles(ctx, filteredTree)
	if err != nil {
		t.Fatalf("ListTreeFiles: %v", err)
	}
	for _, hiddenPath := range []string{"docs/adr/2026-12-17-prop.md", "docs/adr/2026-12-17-app-unsel.md"} {
		if sortedContains(files, hiddenPath) {
			t.Fatalf("hidden path %q leaked into filtered tree: %q", hiddenPath, files)
		}
	}
	for _, visiblePath := range []string{
		"docs/adr/README.md",
		"docs/adr/2026-12-17-impl.md",
		"docs/adr/2026-12-17-app-sel.md",
		"pkg/auth/auth.go",
	} {
		if !sortedContains(files, visiblePath) {
			t.Fatalf("visible path %q missing from filtered tree: %q", visiblePath, files)
		}
	}

	// Provisioning a worktree from filtered orphan commit gives a clean git status with hidden files absent.
	orphan, err := st.CreateOrphanBase(ctx, filteredTree)
	if err != nil {
		t.Fatalf("CreateOrphanBase: %v", err)
	}
	wtDir := filepath.Join(t.TempDir(), "wt-filtered")
	if err := st.ProvisionWorktree(ctx, wtDir, orphan); err != nil {
		t.Fatalf("ProvisionWorktree: %v", err)
	}
	defer func() { _ = st.RemoveWorktree(ctx, wtDir) }()

	if status := runGit(t, wtDir, "status", "--porcelain"); status != "" {
		t.Fatalf("expected clean git status in filtered worktree, got %q", status)
	}
	if _, err := os.Lstat(filepath.Join(wtDir, "docs", "adr", "2026-12-17-prop.md")); !os.IsNotExist(err) {
		t.Fatalf("expected hidden proposed ADR absent from worktree, stat err=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(wtDir, "docs", "adr", "2026-12-17-app-unsel.md")); !os.IsNotExist(err) {
		t.Fatalf("expected hidden unselected approved ADR absent from worktree, stat err=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(wtDir, "docs", "adr", "2026-12-17-impl.md")); err != nil {
		t.Fatalf("expected visible implemented ADR present in worktree: %v", err)
	}
}

func TestCaptureFilteredWorkspaceTransparentRestoration(t *testing.T) {
	ctx := context.Background()
	userRepo := initUserRepo(t)

	implContent := makeADRContent("Implemented Decision", "implemented", "2026-12-17", "Implemented body.")
	appSelContent := makeADRContent("Selected Approved", "approved", "2026-12-17", "Selected approved body.")
	appUnselContent := makeADRContent("Unselected Approved", "approved", "2026-12-17", "Unselected approved body.")
	propContent := makeADRContent("Proposed Draft", "proposed", "2026-12-17", "Proposed body.")

	mustWrite(t, filepath.Join(userRepo, ".cartignore"), "*.scratch\n")
	mustWrite(t, filepath.Join(userRepo, "pkg", "billing", "ignored.tmp"), "tracked-ignored\n")
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "README.md"), "# ADRs\n")
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-impl.md"), implContent)
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-app-sel.md"), appSelContent)
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-app-unsel.md"), appUnselContent)
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-prop.md"), propContent)
	// Executable mode on a hidden file verifies exact mode restoration.
	if err := os.Chmod(filepath.Join(userRepo, "docs", "adr", "2026-12-17-prop.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, userRepo, "add", "-A")
	runGit(t, userRepo, "add", "-f", "pkg/billing/ignored.tmp")
	runGit(t, userRepo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "baseline adrs")

	st, err := Open(filepath.Join(t.TempDir(), "bare.git"), userRepo)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, baseTree, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatalf("CaptureRoot: %v", err)
	}

	hidden := []string{
		"docs/adr/2026-12-17-app-unsel.md",
		"docs/adr/2026-12-17-prop.md",
	}
	filteredTree, err := st.CreateFilteredTree(ctx, baseTree, hidden)
	if err != nil {
		t.Fatalf("CreateFilteredTree: %v", err)
	}
	orphan, err := st.CreateOrphanBase(ctx, filteredTree)
	if err != nil {
		t.Fatalf("CreateOrphanBase: %v", err)
	}
	wtDir := filepath.Join(t.TempDir(), "wt-restore")
	if err := st.ProvisionWorktree(ctx, wtDir, orphan); err != nil {
		t.Fatalf("ProvisionWorktree: %v", err)
	}
	defer func() { _ = st.RemoveWorktree(ctx, wtDir) }()

	// Simulate Executor work: edit code, create new proposed ADR, create cartignored scratch file.
	mustWrite(t, filepath.Join(wtDir, "pkg", "auth", "auth.go"), "package auth\n// updated\n")
	newPropContent := makeADRContent("New Proposal", "proposed", "2026-12-18", "Fresh proposal.")
	mustWrite(t, filepath.Join(wtDir, "docs", "adr", "2026-12-18-new-prop.md"), newPropContent)
	mustWrite(t, filepath.Join(wtDir, "temp.scratch"), "should be ignored by trusted .cartignore\n")

	candTree, collided, err := st.CaptureFilteredWorkspace(ctx, wtDir, baseTree, hidden)
	if err != nil {
		t.Fatalf("CaptureFilteredWorkspace: %v", err)
	}
	if len(collided) != 0 {
		t.Fatalf("expected no collided hidden paths, got %q", collided)
	}

	// Verify tracked .gitignore'd file preserved and .cartignore'd scratch file omitted.
	candFiles, err := st.ListTreeFiles(ctx, candTree)
	if err != nil {
		t.Fatalf("ListTreeFiles: %v", err)
	}
	if !sortedContains(candFiles, "pkg/billing/ignored.tmp") {
		t.Fatalf("tracked .gitignore'd file was dropped: %q", candFiles)
	}
	if sortedContains(candFiles, "temp.scratch") {
		t.Fatalf("trusted .cartignore failed to exclude temp.scratch: %q", candFiles)
	}

	// Verify hidden ADRs restored byte-for-byte with exact modes.
	candEntries, err := st.ReadSubtreeEntries(ctx, candTree, "docs/adr")
	if err != nil {
		t.Fatalf("ReadSubtreeEntries: %v", err)
	}
	entryByPath := make(map[string]adr.TreeEntry, len(candEntries))
	for _, e := range candEntries {
		entryByPath[e.Path] = e
	}
	if got := entryByPath["docs/adr/2026-12-17-app-unsel.md"]; got.Mode != "100644" || string(got.Content) != appUnselContent {
		t.Fatalf("unselected approved ADR not restored verbatim: %+v", got)
	}
	if got := entryByPath["docs/adr/2026-12-17-prop.md"]; got.Mode != "100755" || string(got.Content) != propContent {
		t.Fatalf("proposed ADR not restored verbatim with mode 100755: %+v", got)
	}
	if got := entryByPath["docs/adr/2026-12-18-new-prop.md"]; got.Mode != "100644" || string(got.Content) != newPropContent {
		t.Fatalf("new proposed ADR missing from candidate tree: %+v", got)
	}

	// VerifyBoundaries sees ONLY the Executor's actual edits — zero false deletions of hidden ADRs.
	rep, err := st.VerifyBoundaries(ctx, baseTree, candTree, []string{"pkg/auth/**", "docs/adr/**"})
	if err != nil {
		t.Fatalf("VerifyBoundaries: %v", err)
	}
	if !rep.Passed {
		t.Fatalf("expected VerifyBoundaries to pass, violations=%v", rep.Violations)
	}
	var changedPaths []string
	for _, ch := range rep.Changed {
		changedPaths = append(changedPaths, ch.Path)
	}
	sort.Strings(changedPaths)
	wantChanged := []string{"docs/adr/2026-12-18-new-prop.md", "pkg/auth/auth.go"}
	if !reflect.DeepEqual(changedPaths, wantChanged) {
		t.Fatalf("unexpected changed paths:\ngot:  %q\nwant: %q", changedPaths, wantChanged)
	}
	adrViolations, err := st.VerifyADRBoundaries(ctx, baseTree, candTree, rep.Changed)
	if err != nil || len(adrViolations) != 0 {
		t.Fatalf("expected VerifyADRBoundaries clean, got violations=%v err=%v", adrViolations, err)
	}

	// Also verify hiding EVERY file in docs/adr/ (so docs/adr/ does not exist in worktree) restores all cleanly.
	allADRPaths := []string{
		"docs/adr/README.md",
		"docs/adr/2026-12-17-impl.md",
		"docs/adr/2026-12-17-app-sel.md",
		"docs/adr/2026-12-17-app-unsel.md",
		"docs/adr/2026-12-17-prop.md",
	}
	allFiltered, err := st.CreateFilteredTree(ctx, baseTree, allADRPaths)
	if err != nil {
		t.Fatalf("CreateFilteredTree(all): %v", err)
	}
	allOrphan, err := st.CreateOrphanBase(ctx, allFiltered)
	if err != nil {
		t.Fatalf("CreateOrphanBase(all): %v", err)
	}
	wtAll := filepath.Join(t.TempDir(), "wt-all-hidden")
	if err := st.ProvisionWorktree(ctx, wtAll, allOrphan); err != nil {
		t.Fatalf("ProvisionWorktree(all): %v", err)
	}
	defer func() { _ = st.RemoveWorktree(ctx, wtAll) }()
	if _, err := os.Lstat(filepath.Join(wtAll, "docs", "adr")); !os.IsNotExist(err) {
		t.Fatalf("expected docs/adr dir absent when all files hidden, err=%v", err)
	}
	mustWrite(t, filepath.Join(wtAll, "pkg", "auth", "auth.go"), "package auth\n// all hidden edit\n")
	candAll, collidedAll, err := st.CaptureFilteredWorkspace(ctx, wtAll, baseTree, allADRPaths)
	if err != nil || len(collidedAll) != 0 {
		t.Fatalf("CaptureFilteredWorkspace(all): collided=%q err=%v", collidedAll, err)
	}
	repAll, err := st.VerifyBoundaries(ctx, baseTree, candAll, []string{"pkg/auth/**"})
	if err != nil || !repAll.Passed || len(repAll.Changed) != 1 || repAll.Changed[0].Path != "pkg/auth/auth.go" {
		t.Fatalf("expected only pkg/auth/auth.go changed when all ADRs hidden, got rep=%+v err=%v", repAll, err)
	}

	// Empty hiddenPaths delegates cleanly.
	candEmpty, collidedEmpty, err := st.CaptureFilteredWorkspace(ctx, wtDir, baseTree, nil)
	if err != nil || len(collidedEmpty) != 0 || candEmpty == "" {
		t.Fatalf("CaptureFilteredWorkspace(nil): tree=%q collided=%q err=%v", candEmpty, collidedEmpty, err)
	}
}

func TestCaptureFilteredWorkspaceSHA256Repo(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "sha256-adr-repo")
	mustWrite(t, filepath.Join(dir, "README.md"), "sha256\n")
	mustWrite(t, filepath.Join(dir, "docs", "adr", "2026-12-17-hidden.md"), makeADRContent("Hidden", "proposed", "2026-12-17", "Secret draft."))
	runGit(t, dir, "init", "--object-format=sha256", "-b", "main")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init sha256 adr")

	st, err := Open(filepath.Join(t.TempDir(), "bare.git"), dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, baseTree, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatalf("CaptureRoot: %v", err)
	}
	hidden := []string{"docs/adr/2026-12-17-hidden.md"}
	filtered, err := st.CreateFilteredTree(ctx, baseTree, hidden)
	if err != nil {
		t.Fatalf("CreateFilteredTree(sha256): %v", err)
	}
	orphan, err := st.CreateOrphanBase(ctx, filtered)
	if err != nil {
		t.Fatalf("CreateOrphanBase: %v", err)
	}
	wt := filepath.Join(t.TempDir(), "wt-sha256-adr")
	if err := st.ProvisionWorktree(ctx, wt, orphan); err != nil {
		t.Fatalf("ProvisionWorktree: %v", err)
	}
	defer func() { _ = st.RemoveWorktree(ctx, wt) }()

	mustWrite(t, filepath.Join(wt, "README.md"), "sha256 edited\n")
	candTree, collided, err := st.CaptureFilteredWorkspace(ctx, wt, baseTree, hidden)
	if err != nil || len(collided) != 0 {
		t.Fatalf("CaptureFilteredWorkspace(sha256): collided=%q err=%v", collided, err)
	}
	rep, err := st.VerifyBoundaries(ctx, baseTree, candTree, []string{"README.md"})
	if err != nil || !rep.Passed || len(rep.Changed) != 1 || rep.Changed[0].Path != "README.md" {
		t.Fatalf("expected clean sha256 restore, got rep=%+v err=%v", rep, err)
	}
}

func TestCaptureFilteredWorkspaceCollisionDetection(t *testing.T) {
	ctx := context.Background()
	userRepo := initUserRepo(t)
	propContent := makeADRContent("Proposed", "proposed", "2026-12-17", "Original proposed.")
	unselContent := makeADRContent("Unselected", "approved", "2026-12-17", "Original unselected.")
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "README.md"), "# ADRs\n")
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-prop.md"), propContent)
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-unsel.md"), unselContent)
	runGit(t, userRepo, "add", "-A")
	runGit(t, userRepo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "add hidden adrs")

	st, err := Open(filepath.Join(t.TempDir(), "bare.git"), userRepo)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, baseTree, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatalf("CaptureRoot: %v", err)
	}

	hiddenUnsorted := []string{
		"docs/adr/2026-12-17-unsel.md",
		"docs/adr/2026-12-17-prop.md",
		"docs/adr/2026-12-17-unsel.md",
	}
	filteredTree, err := st.CreateFilteredTree(ctx, baseTree, hiddenUnsorted)
	if err != nil {
		t.Fatalf("CreateFilteredTree: %v", err)
	}
	orphan, err := st.CreateOrphanBase(ctx, filteredTree)
	if err != nil {
		t.Fatalf("CreateOrphanBase: %v", err)
	}

	newWT := func(name string) string {
		wt := filepath.Join(t.TempDir(), name)
		if err := st.ProvisionWorktree(ctx, wt, orphan); err != nil {
			t.Fatalf("ProvisionWorktree(%s): %v", name, err)
		}
		t.Cleanup(func() { _ = st.RemoveWorktree(ctx, wt) })
		return wt
	}

	// Case A: regular file collision on one hidden path; non-colliding hidden path still restored.
	wtFile := newWT("wt-file-collision")
	mustWrite(t, filepath.Join(wtFile, "docs", "adr", "2026-12-17-prop.md"), "executor overwrite attempt\n")
	candFile, collidedFile, err := st.CaptureFilteredWorkspace(ctx, wtFile, baseTree, hiddenUnsorted)
	if err != nil {
		t.Fatalf("CaptureFilteredWorkspace(file collision): %v", err)
	}
	if !reflect.DeepEqual(collidedFile, []string{"docs/adr/2026-12-17-prop.md"}) {
		t.Fatalf("expected prop.md collision, got %q", collidedFile)
	}
	entriesFile, err := st.ReadSubtreeEntries(ctx, candFile, "docs/adr")
	if err != nil {
		t.Fatalf("ReadSubtreeEntries: %v", err)
	}
	foundUnsel := false
	for _, e := range entriesFile {
		if e.Path == "docs/adr/2026-12-17-unsel.md" && string(e.Content) == unselContent {
			foundUnsel = true
		}
	}
	if !foundUnsel {
		t.Fatalf("expected non-colliding hidden ADR to remain restored in candTree: %+v", entriesFile)
	}

	// Case B: broken symlink collision (os.Lstat must detect even dangling symlinks).
	wtSym := newWT("wt-symlink-collision")
	if err := os.Symlink("nonexistent-target", filepath.Join(wtSym, "docs", "adr", "2026-12-17-unsel.md")); err != nil {
		t.Fatal(err)
	}
	_, collidedSym, err := st.CaptureFilteredWorkspace(ctx, wtSym, baseTree, hiddenUnsorted)
	if err != nil {
		t.Fatalf("CaptureFilteredWorkspace(symlink collision): %v", err)
	}
	if !reflect.DeepEqual(collidedSym, []string{"docs/adr/2026-12-17-unsel.md"}) {
		t.Fatalf("expected symlink collision on unsel.md, got %q", collidedSym)
	}

	// Case C: directory collision + multiple collisions returned sorted.
	wtDirCol := newWT("wt-dir-collision")
	mustWrite(t, filepath.Join(wtDirCol, "docs", "adr", "2026-12-17-unsel.md", "nested.txt"), "dir collision\n")
	mustWrite(t, filepath.Join(wtDirCol, "docs", "adr", "2026-12-17-prop.md"), "file collision\n")
	_, collidedBoth, err := st.CaptureFilteredWorkspace(ctx, wtDirCol, baseTree, hiddenUnsorted)
	if err != nil {
		t.Fatalf("CaptureFilteredWorkspace(dir+file collision): %v", err)
	}
	wantBoth := []string{"docs/adr/2026-12-17-prop.md", "docs/adr/2026-12-17-unsel.md"}
	if !reflect.DeepEqual(collidedBoth, wantBoth) {
		t.Fatalf("expected sorted collisions %q, got %q", wantBoth, collidedBoth)
	}

	// Case D: parent directory replaced by a regular file or symlink when all docs/adr entries were hidden.
	allHidden := []string{"docs/adr/README.md", "docs/adr/2026-12-17-prop.md", "docs/adr/2026-12-17-unsel.md"}
	allFiltered, err := st.CreateFilteredTree(ctx, baseTree, allHidden)
	if err != nil {
		t.Fatal(err)
	}
	allOrphan, err := st.CreateOrphanBase(ctx, allFiltered)
	if err != nil {
		t.Fatal(err)
	}
	wtParentFile := filepath.Join(t.TempDir(), "wt-parent-file")
	if err := st.ProvisionWorktree(ctx, wtParentFile, allOrphan); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.RemoveWorktree(ctx, wtParentFile) }()
	mustWrite(t, filepath.Join(wtParentFile, "docs", "adr"), "regular file replacing docs/adr dir\n")
	_, collidedParentFile, err := st.CaptureFilteredWorkspace(ctx, wtParentFile, baseTree, allHidden)
	if err != nil {
		t.Fatalf("CaptureFilteredWorkspace(parent file): %v", err)
	}
	wantAllSorted := []string{"docs/adr/2026-12-17-prop.md", "docs/adr/2026-12-17-unsel.md", "docs/adr/README.md"}
	if !reflect.DeepEqual(collidedParentFile, wantAllSorted) {
		t.Fatalf("expected all hidden paths collided when docs/adr is a regular file, got %q", collidedParentFile)
	}

	wtParentSym := filepath.Join(t.TempDir(), "wt-parent-sym")
	if err := st.ProvisionWorktree(ctx, wtParentSym, allOrphan); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.RemoveWorktree(ctx, wtParentSym) }()
	if err := os.MkdirAll(filepath.Join(wtParentSym, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../pkg", filepath.Join(wtParentSym, "docs", "adr")); err != nil {
		t.Fatal(err)
	}
	_, collidedParentSym, err := st.CaptureFilteredWorkspace(ctx, wtParentSym, baseTree, allHidden)
	if err != nil {
		t.Fatalf("CaptureFilteredWorkspace(parent symlink): %v", err)
	}
	if !reflect.DeepEqual(collidedParentSym, wantAllSorted) {
		t.Fatalf("expected all hidden paths collided when docs/adr is a symlink, got %q", collidedParentSym)
	}
}

func TestVerifyADRBoundaries(t *testing.T) {
	ctx := context.Background()
	userRepo := initUserRepo(t)
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "README.md"), "# ADRs\n")
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-prop.md"), makeADRContent("Draft ADR", "proposed", "2026-12-17", "Draft body."))
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-app.md"), makeADRContent("Approved ADR", "approved", "2026-12-17", "Approved body."))
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-impl.md"), makeADRContent("Implemented ADR", "implemented", "2026-12-17", "Implemented body."))
	runGit(t, userRepo, "add", "-A")
	runGit(t, userRepo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "seed adrs")

	st, err := Open(filepath.Join(t.TempDir(), "bare.git"), userRepo)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, baseTree, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatalf("CaptureRoot: %v", err)
	}
	orphan, err := st.CreateOrphanBase(ctx, baseTree)
	if err != nil {
		t.Fatalf("CreateOrphanBase: %v", err)
	}

	cases := []struct {
		name            string
		mutate          func(t *testing.T, wt string)
		wantViolation   bool
		wantContainsAny []string
	}{
		// Allowed cases
		{
			name: "allow_unrelated_change_only",
			mutate: func(t *testing.T, wt string) {
				mustWrite(t, filepath.Join(wt, "pkg", "auth", "auth.go"), "package auth\n// ok\n")
			},
			wantViolation: false,
		},
		{
			name: "allow_create_valid_proposed_adr",
			mutate: func(t *testing.T, wt string) {
				mustWrite(t, filepath.Join(wt, "docs", "adr", "2026-12-18-new-proposal.md"),
					makeADRContent("New Proposal", "proposed", "2026-12-18", "Detailed proposal."))
			},
			wantViolation: false,
		},
		{
			name: "allow_edit_existing_proposed_adr",
			mutate: func(t *testing.T, wt string) {
				mustWrite(t, filepath.Join(wt, "docs", "adr", "2026-12-17-prop.md"),
					makeADRContent("Draft ADR Refined", "proposed", "2026-12-17", "Updated draft body."))
			},
			wantViolation: false,
		},
		{
			name: "allow_delete_existing_proposed_adr",
			mutate: func(t *testing.T, wt string) {
				if err := os.Remove(filepath.Join(wt, "docs", "adr", "2026-12-17-prop.md")); err != nil {
					t.Fatal(err)
				}
			},
			wantViolation: false,
		},
		{
			name: "allow_edit_readme_regular_file",
			mutate: func(t *testing.T, wt string) {
				mustWrite(t, filepath.Join(wt, "docs", "adr", "README.md"), "# Updated ADR Index\n")
			},
			wantViolation: false,
		},
		{
			name: "allow_delete_readme_regular_file",
			mutate: func(t *testing.T, wt string) {
				if err := os.Remove(filepath.Join(wt, "docs", "adr", "README.md")); err != nil {
					t.Fatal(err)
				}
			},
			wantViolation: false,
		},

		// Forbidden mutations of existing approved/implemented ADRs
		{
			name: "reject_modify_approved_adr",
			mutate: func(t *testing.T, wt string) {
				mustWrite(t, filepath.Join(wt, "docs", "adr", "2026-12-17-app.md"),
					makeADRContent("Approved ADR Tampered", "approved", "2026-12-17", "Tampered body."))
			},
			wantViolation:   true,
			wantContainsAny: []string{"approved", "2026-12-17-app.md"},
		},
		{
			name: "reject_delete_approved_adr",
			mutate: func(t *testing.T, wt string) {
				if err := os.Remove(filepath.Join(wt, "docs", "adr", "2026-12-17-app.md")); err != nil {
					t.Fatal(err)
				}
			},
			wantViolation:   true,
			wantContainsAny: []string{"delete", "approved", "2026-12-17-app.md"},
		},
		{
			name: "reject_downgrade_approved_to_proposed",
			mutate: func(t *testing.T, wt string) {
				mustWrite(t, filepath.Join(wt, "docs", "adr", "2026-12-17-app.md"),
					makeADRContent("Approved ADR", "proposed", "2026-12-17", "Downgraded."))
			},
			wantViolation:   true,
			wantContainsAny: []string{"approved", "2026-12-17-app.md"},
		},
		{
			name: "reject_promote_approved_to_implemented",
			mutate: func(t *testing.T, wt string) {
				mustWrite(t, filepath.Join(wt, "docs", "adr", "2026-12-17-app.md"),
					makeADRContent("Approved ADR", "implemented", "2026-12-17", "Self-promoted."))
			},
			wantViolation:   true,
			wantContainsAny: []string{"approved", "2026-12-17-app.md"},
		},
		{
			name: "reject_modify_implemented_adr",
			mutate: func(t *testing.T, wt string) {
				mustWrite(t, filepath.Join(wt, "docs", "adr", "2026-12-17-impl.md"),
					makeADRContent("Implemented ADR Tampered", "implemented", "2026-12-17", "Tampered."))
			},
			wantViolation:   true,
			wantContainsAny: []string{"implemented", "2026-12-17-impl.md"},
		},
		{
			name: "reject_delete_implemented_adr",
			mutate: func(t *testing.T, wt string) {
				if err := os.Remove(filepath.Join(wt, "docs", "adr", "2026-12-17-impl.md")); err != nil {
					t.Fatal(err)
				}
			},
			wantViolation:   true,
			wantContainsAny: []string{"delete", "implemented", "2026-12-17-impl.md"},
		},

		// Forbidden creation or promotion to approved/implemented
		{
			name: "reject_create_approved_adr",
			mutate: func(t *testing.T, wt string) {
				mustWrite(t, filepath.Join(wt, "docs", "adr", "2026-12-18-sneaky-app.md"),
					makeADRContent("Sneaky Approved", "approved", "2026-12-18", "Body."))
			},
			wantViolation:   true,
			wantContainsAny: []string{"approved", "2026-12-18-sneaky-app.md"},
		},
		{
			name: "reject_create_implemented_adr",
			mutate: func(t *testing.T, wt string) {
				mustWrite(t, filepath.Join(wt, "docs", "adr", "2026-12-18-sneaky-impl.md"),
					makeADRContent("Sneaky Implemented", "implemented", "2026-12-18", "Body."))
			},
			wantViolation:   true,
			wantContainsAny: []string{"implemented", "2026-12-18-sneaky-impl.md"},
		},
		{
			name: "reject_promote_proposed_to_approved",
			mutate: func(t *testing.T, wt string) {
				mustWrite(t, filepath.Join(wt, "docs", "adr", "2026-12-17-prop.md"),
					makeADRContent("Draft ADR", "approved", "2026-12-17", "Self-approved."))
			},
			wantViolation:   true,
			wantContainsAny: []string{"promote", "2026-12-17-prop.md"},
		},
		{
			name: "reject_promote_proposed_to_implemented",
			mutate: func(t *testing.T, wt string) {
				mustWrite(t, filepath.Join(wt, "docs", "adr", "2026-12-17-prop.md"),
					makeADRContent("Draft ADR", "implemented", "2026-12-17", "Self-implemented."))
			},
			wantViolation:   true,
			wantContainsAny: []string{"promote", "2026-12-17-prop.md"},
		},

		// Structural and schema validation rejections
		{
			name: "reject_malformed_frontmatter",
			mutate: func(t *testing.T, wt string) {
				mustWrite(t, filepath.Join(wt, "docs", "adr", "2026-12-18-no-fm.md"), "# No frontmatter\n")
			},
			wantViolation:   true,
			wantContainsAny: []string{"2026-12-18-no-fm.md"},
		},
		{
			name: "reject_unknown_status",
			mutate: func(t *testing.T, wt string) {
				mustWrite(t, filepath.Join(wt, "docs", "adr", "2026-12-18-bad-status.md"),
					makeADRContent("Bad Status", "rejected", "2026-12-18", "Body."))
			},
			wantViolation:   true,
			wantContainsAny: []string{"2026-12-18-bad-status.md"},
		},
		{
			name: "reject_invalid_filename",
			mutate: func(t *testing.T, wt string) {
				mustWrite(t, filepath.Join(wt, "docs", "adr", "notes.md"),
					makeADRContent("Notes", "proposed", "2026-12-18", "Body."))
			},
			wantViolation:   true,
			wantContainsAny: []string{"docs/adr/notes.md"},
		},
		{
			name: "reject_nested_directory",
			mutate: func(t *testing.T, wt string) {
				mustWrite(t, filepath.Join(wt, "docs", "adr", "sub", "2026-12-18-nested.md"),
					makeADRContent("Nested", "proposed", "2026-12-18", "Body."))
			},
			wantViolation:   true,
			wantContainsAny: []string{"docs/adr/sub/2026-12-18-nested.md"},
		},
		{
			name: "reject_symlink_adr",
			mutate: func(t *testing.T, wt string) {
				if err := os.Symlink("2026-12-17-prop.md", filepath.Join(wt, "docs", "adr", "2026-12-18-sym.md")); err != nil {
					t.Fatal(err)
				}
			},
			wantViolation:   true,
			wantContainsAny: []string{"symlink", "2026-12-18-sym.md"},
		},
		{
			name: "reject_symlink_readme",
			mutate: func(t *testing.T, wt string) {
				if err := os.Remove(filepath.Join(wt, "docs", "adr", "README.md")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("2026-12-17-prop.md", filepath.Join(wt, "docs", "adr", "README.md")); err != nil {
					t.Fatal(err)
				}
			},
			wantViolation:   true,
			wantContainsAny: []string{"symlink", "docs/adr/README.md"},
		},
		{
			name: "reject_docs_adr_replaced_with_regular_file",
			mutate: func(t *testing.T, wt string) {
				if err := os.RemoveAll(filepath.Join(wt, "docs", "adr")); err != nil {
					t.Fatal(err)
				}
				mustWrite(t, filepath.Join(wt, "docs", "adr"), "not a dir\n")
			},
			wantViolation:   true,
			wantContainsAny: []string{"docs/adr"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wt := filepath.Join(t.TempDir(), "wt-"+tc.name)
			if err := st.ProvisionWorktree(ctx, wt, orphan); err != nil {
				t.Fatalf("ProvisionWorktree: %v", err)
			}
			defer func() { _ = st.RemoveWorktree(ctx, wt) }()

			tc.mutate(t, wt)
			candTree, err := st.CaptureWorkspace(ctx, wt, baseTree)
			if err != nil {
				t.Fatalf("CaptureWorkspace: %v", err)
			}
			rep, err := st.VerifyBoundaries(ctx, baseTree, candTree, []string{"**"})
			if err != nil {
				t.Fatalf("VerifyBoundaries: %v", err)
			}
			violations, err := st.VerifyADRBoundaries(ctx, baseTree, candTree, rep.Changed)
			if err != nil {
				t.Fatalf("VerifyADRBoundaries: %v", err)
			}
			if tc.wantViolation {
				if len(violations) == 0 {
					t.Fatalf("expected ADR boundary violation, got none (changes=%+v)", rep.Changed)
				}
				joined := strings.Join(violations, "\n")
				for _, needle := range tc.wantContainsAny {
					if !strings.Contains(strings.ToLower(joined), strings.ToLower(needle)) {
						t.Errorf("expected violation output to mention %q, got:\n%s", needle, joined)
					}
				}
			} else if len(violations) != 0 {
				t.Fatalf("expected no ADR boundary violations, got: %v", violations)
			}
		})
	}
}

func TestVerifyADRBoundariesWhenBaseHasNoADRDir(t *testing.T) {
	ctx := context.Background()
	userRepo := initUserRepo(t) // has no docs/adr/ directory
	st, err := Open(filepath.Join(t.TempDir(), "bare.git"), userRepo)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, baseTree, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatalf("CaptureRoot: %v", err)
	}
	orphan, err := st.CreateOrphanBase(ctx, baseTree)
	if err != nil {
		t.Fatalf("CreateOrphanBase: %v", err)
	}

	// Creating first valid proposed ADR + README.md is allowed.
	wtOK := filepath.Join(t.TempDir(), "wt-first-ok")
	if err := st.ProvisionWorktree(ctx, wtOK, orphan); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.RemoveWorktree(ctx, wtOK) }()
	mustWrite(t, filepath.Join(wtOK, "docs", "adr", "README.md"), "# ADRs\n")
	mustWrite(t, filepath.Join(wtOK, "docs", "adr", "2026-12-18-first.md"),
		makeADRContent("First ADR", "proposed", "2026-12-18", "Initial proposal."))
	candOK, err := st.CaptureWorkspace(ctx, wtOK, baseTree)
	if err != nil {
		t.Fatal(err)
	}
	repOK, err := st.VerifyBoundaries(ctx, baseTree, candOK, []string{"docs/adr/**"})
	if err != nil || !repOK.Passed {
		t.Fatalf("VerifyBoundaries(ok): rep=%+v err=%v", repOK, err)
	}
	if violations, err := st.VerifyADRBoundaries(ctx, baseTree, candOK, repOK.Changed); err != nil || len(violations) != 0 {
		t.Fatalf("expected first proposed ADR allowed, got violations=%v err=%v", violations, err)
	}

	// Creating first ADR with status approved is rejected.
	wtBad := filepath.Join(t.TempDir(), "wt-first-bad")
	if err := st.ProvisionWorktree(ctx, wtBad, orphan); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.RemoveWorktree(ctx, wtBad) }()
	mustWrite(t, filepath.Join(wtBad, "docs", "adr", "2026-12-18-first.md"),
		makeADRContent("First ADR", "approved", "2026-12-18", "Unauthorized approval."))
	candBad, err := st.CaptureWorkspace(ctx, wtBad, baseTree)
	if err != nil {
		t.Fatal(err)
	}
	repBad, err := st.VerifyBoundaries(ctx, baseTree, candBad, []string{"docs/adr/**"})
	if err != nil {
		t.Fatal(err)
	}
	if violations, err := st.VerifyADRBoundaries(ctx, baseTree, candBad, repBad.Changed); err != nil || len(violations) == 0 {
		t.Fatalf("expected first approved ADR rejected, got violations=%v err=%v", violations, err)
	}

	// Fast-path: VerifyADRBoundaries returns nil without reading git when changes do not touch docs/adr.
	if violations, err := st.VerifyADRBoundaries(ctx, "invalid-sha", "invalid-sha", []Change{{Status: "M", Path: "pkg/auth/auth.go"}}); err != nil || violations != nil {
		t.Fatalf("expected immediate nil return when no docs/adr changes, got violations=%v err=%v", violations, err)
	}
}

func buildTestTar(t *testing.T, entries []struct {
	hdr  tar.Header
	body string
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := e.hdr
		if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == 0 {
			hdr.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(&hdr); err != nil {
			t.Fatalf("tar WriteHeader(%q): %v", hdr.Name, err)
		}
		if len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("tar Write(%q): %v", hdr.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar Close: %v", err)
	}
	return buf.Bytes()
}

func TestMaterializeTreeAndRemoveMaterializedWorkspace(t *testing.T) {
	for _, objectFormat := range []string{"sha1", "sha256"} {
		t.Run(objectFormat, func(t *testing.T) {
			ctx := context.Background()
			userRepo := filepath.Join(t.TempDir(), "user-repo")
			mustWrite(t, filepath.Join(userRepo, "README.md"), "hello materialize\n")
			mustWrite(t, filepath.Join(userRepo, "pkg", "auth", "auth.go"), "package auth\n")
			mustWrite(t, filepath.Join(userRepo, "pkg", "billing", "bill.go"), "package billing\n")
			mustWrite(t, filepath.Join(userRepo, "docs", "café.txt"), "utf8 content\n")
			mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-visible.md"),
				makeADRContent("Visible ADR", "approved", "2026-12-17", "Visible."))
			mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-hidden.md"),
				makeADRContent("Hidden ADR", "approved", "2026-12-17", "Hidden secret."))

			scriptPath := filepath.Join(userRepo, "scripts", "run.sh")
			mustWrite(t, scriptPath, "#!/bin/sh\necho ok\n")
			if err := os.Chmod(scriptPath, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("../billing/bill.go", filepath.Join(userRepo, "pkg", "auth", "bill_link.go")); err != nil {
				t.Fatal(err)
			}

			runGit(t, userRepo, "init", "--object-format="+objectFormat, "-b", "main")
			runGit(t, userRepo, "add", "-A")
			runGit(t, userRepo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init")

			st, err := Open(filepath.Join(t.TempDir(), "bare.git"), userRepo)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			_, rootTree, err := st.CaptureRoot(ctx, false)
			if err != nil {
				t.Fatalf("CaptureRoot: %v", err)
			}
			filteredTree, err := st.CreateFilteredTree(ctx, rootTree, []string{"docs/adr/2026-12-17-hidden.md"})
			if err != nil {
				t.Fatalf("CreateFilteredTree: %v", err)
			}

			targetDir := filepath.Join(t.TempDir(), "attempt", "workspace")
			if err := st.MaterializeTree(ctx, targetDir, filteredTree); err != nil {
				t.Fatalf("MaterializeTree: %v", err)
			}

			// Assert targetDir permissions are 0700.
			dirInfo, err := os.Lstat(targetDir)
			if err != nil {
				t.Fatalf("lstat targetDir: %v", err)
			}
			if gotPerm := dirInfo.Mode().Perm(); gotPerm != 0o700 {
				t.Fatalf("expected targetDir perm 0700, got %04o", gotPerm)
			}

			// Assert zero .git metadata.
			if _, err := os.Lstat(filepath.Join(targetDir, ".git")); !os.IsNotExist(err) {
				t.Fatalf("expected zero .git in materialized workspace, got err=%v", err)
			}

			// Assert hidden ADR is absent and visible ADR is present.
			if _, err := os.Lstat(filepath.Join(targetDir, "docs", "adr", "2026-12-17-hidden.md")); !os.IsNotExist(err) {
				t.Fatalf("expected hidden ADR absent from materialized workspace, got err=%v", err)
			}
			if b, err := os.ReadFile(filepath.Join(targetDir, "docs", "adr", "2026-12-17-visible.md")); err != nil || !strings.Contains(string(b), "Visible.") {
				t.Fatalf("expected visible ADR present, got %q err=%v", string(b), err)
			}

			// Assert regular file mode normalized to 0644 and content exact.
			readmeInfo, err := os.Lstat(filepath.Join(targetDir, "README.md"))
			if err != nil {
				t.Fatalf("lstat README.md: %v", err)
			}
			if gotPerm := readmeInfo.Mode().Perm(); gotPerm != 0o644 {
				t.Fatalf("expected regular file mode 0644, got %04o", gotPerm)
			}
			if b, err := os.ReadFile(filepath.Join(targetDir, "README.md")); err != nil || string(b) != "hello materialize\n" {
				t.Fatalf("README.md content mismatch: got %q err=%v", string(b), err)
			}
			if b, err := os.ReadFile(filepath.Join(targetDir, "docs", "café.txt")); err != nil || string(b) != "utf8 content\n" {
				t.Fatalf("UTF-8 file content mismatch: got %q err=%v", string(b), err)
			}

			// Assert executable bit normalized to 0755.
			execInfo, err := os.Lstat(filepath.Join(targetDir, "scripts", "run.sh"))
			if err != nil {
				t.Fatalf("lstat scripts/run.sh: %v", err)
			}
			if gotPerm := execInfo.Mode().Perm(); gotPerm != 0o755 {
				t.Fatalf("expected executable file mode 0755, got %04o", gotPerm)
			}

			// Assert safe relative symlink preserved and readable.
			linkPath := filepath.Join(targetDir, "pkg", "auth", "bill_link.go")
			linkInfo, err := os.Lstat(linkPath)
			if err != nil {
				t.Fatalf("lstat symlink: %v", err)
			}
			if linkInfo.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("expected %s to be a symlink, mode=%v", linkPath, linkInfo.Mode())
			}
			linkTarget, err := os.Readlink(linkPath)
			if err != nil || linkTarget != "../billing/bill.go" {
				t.Fatalf("unexpected symlink target: %q err=%v", linkTarget, err)
			}
			if b, err := os.ReadFile(linkPath); err != nil || string(b) != "package billing\n" {
				t.Fatalf("reading through safe symlink failed: %q err=%v", string(b), err)
			}

			// Reject invalid arguments and non-empty targetDir.
			if err := st.MaterializeTree(ctx, "", filteredTree); err == nil {
				t.Fatalf("expected error for empty targetDir")
			}
			if err := st.MaterializeTree(ctx, filepath.Join(t.TempDir(), "empty-tree"), ""); err == nil {
				t.Fatalf("expected error for empty treeSHA")
			}
			if err := st.MaterializeTree(ctx, filepath.Join(t.TempDir(), "flag-tree"), "--format=zip"); err == nil {
				t.Fatalf("expected error for flag-like treeSHA")
			}
			if err := st.MaterializeTree(ctx, targetDir, filteredTree); err == nil {
				t.Fatalf("expected error for non-empty targetDir")
			}
			if err := st.MaterializeTree(ctx, filepath.Join(t.TempDir(), "bad-sha"), "deadbeefdeadbeef"); err == nil {
				t.Fatalf("expected error for invalid treeSHA")
			}

			// Make a nested directory read-only and verify RemoveMaterializedWorkspace still cleans it up.
			roDir := filepath.Join(targetDir, "ro-dir")
			mustWrite(t, filepath.Join(roDir, "locked.txt"), "locked\n")
			if err := os.Chmod(roDir, 0o500); err != nil {
				t.Fatal(err)
			}
			if err := st.RemoveMaterializedWorkspace(targetDir); err != nil {
				t.Fatalf("RemoveMaterializedWorkspace: %v", err)
			}
			if _, err := os.Lstat(targetDir); !os.IsNotExist(err) {
				t.Fatalf("expected targetDir removed, got err=%v", err)
			}
			// Idempotent second call.
			if err := st.RemoveMaterializedWorkspace(targetDir); err != nil {
				t.Fatalf("second RemoveMaterializedWorkspace should be idempotent: %v", err)
			}
		})
	}
}

func TestMaterializeTreeTarSafetyRejections(t *testing.T) {
	t.Run("skip_pax_global_header_and_dotgit_and_normalize_modes", func(t *testing.T) {
		targetDir := filepath.Join(t.TempDir(), "ws")
		if err := os.MkdirAll(targetDir, 0o700); err != nil {
			t.Fatal(err)
		}
		raw := buildTestTar(t, []struct {
			hdr  tar.Header
			body string
		}{
			{hdr: tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "deadbeef"}}, body: ""},
			{hdr: tar.Header{Name: "pax_global_header", Typeflag: tar.TypeReg, Mode: 0o644}, body: "legacy pax"},
			{hdr: tar.Header{Name: ".git", Typeflag: tar.TypeDir, Mode: 0o755}},
			{hdr: tar.Header{Name: ".git/config", Typeflag: tar.TypeReg, Mode: 0o644}, body: "[core]\n"},
			{hdr: tar.Header{Name: "sub/.git/hooks/pre-commit", Typeflag: tar.TypeReg, Mode: 0o755}, body: "#!/bin/sh\n"},
			{hdr: tar.Header{Name: "sub/plain.txt", Typeflag: tar.TypeReg, Mode: 0o600}, body: "plain\n"},
			{hdr: tar.Header{Name: "sub/exec.sh", Typeflag: tar.TypeReg, Mode: 0o711}, body: "#!/bin/sh\n"},
			{hdr: tar.Header{Name: "sub/hard.txt", Typeflag: tar.TypeLink, Linkname: "sub/plain.txt"}},
		})
		if err := extractTarStream(bytes.NewReader(raw), targetDir); err != nil {
			t.Fatalf("extractTarStream: %v", err)
		}
		for _, absent := range []string{"pax_global_header", ".git", "sub/.git"} {
			if _, err := os.Lstat(filepath.Join(targetDir, filepath.FromSlash(absent))); !os.IsNotExist(err) {
				t.Fatalf("expected %q to be skipped, got err=%v", absent, err)
			}
		}
		plainInfo, err := os.Lstat(filepath.Join(targetDir, "sub", "plain.txt"))
		if err != nil || plainInfo.Mode().Perm() != 0o644 {
			t.Fatalf("expected plain.txt normalized to 0644, info=%v err=%v", plainInfo, err)
		}
		execInfo, err := os.Lstat(filepath.Join(targetDir, "sub", "exec.sh"))
		if err != nil || execInfo.Mode().Perm() != 0o755 {
			t.Fatalf("expected exec.sh normalized to 0755, info=%v err=%v", execInfo, err)
		}
		if b, err := os.ReadFile(filepath.Join(targetDir, "sub", "hard.txt")); err != nil || string(b) != "plain\n" {
			t.Fatalf("expected safe internal hardlink readable, got %q err=%v", string(b), err)
		}
	})

	rejectCases := []struct {
		name    string
		entries []struct {
			hdr  tar.Header
			body string
		}
	}{
		{
			name: "absolute_path",
			entries: []struct {
				hdr  tar.Header
				body string
			}{
				{hdr: tar.Header{Name: "/etc/evil", Typeflag: tar.TypeReg, Mode: 0o644}, body: "bad"},
			},
		},
		{
			name: "dotdot_traversal_root",
			entries: []struct {
				hdr  tar.Header
				body string
			}{
				{hdr: tar.Header{Name: "../escape.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: "bad"},
			},
		},
		{
			name: "dotdot_traversal_nested",
			entries: []struct {
				hdr  tar.Header
				body string
			}{
				{hdr: tar.Header{Name: "a/../../escape.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: "bad"},
			},
		},
		{
			name: "dotdot_segment_inside_path",
			entries: []struct {
				hdr  tar.Header
				body string
			}{
				{hdr: tar.Header{Name: "a/../b.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: "bad"},
			},
		},
		{
			name: "char_device",
			entries: []struct {
				hdr  tar.Header
				body string
			}{
				{hdr: tar.Header{Name: "devnull", Typeflag: tar.TypeChar, Mode: 0o644, Devmajor: 1, Devminor: 3}},
			},
		},
		{
			name: "block_device",
			entries: []struct {
				hdr  tar.Header
				body string
			}{
				{hdr: tar.Header{Name: "devblk", Typeflag: tar.TypeBlock, Mode: 0o644, Devmajor: 8, Devminor: 0}},
			},
		},
		{
			name: "fifo",
			entries: []struct {
				hdr  tar.Header
				body string
			}{
				{hdr: tar.Header{Name: "pipe", Typeflag: tar.TypeFifo, Mode: 0o644}},
			},
		},
		{
			name: "hardlink_absolute_outside",
			entries: []struct {
				hdr  tar.Header
				body string
			}{
				{hdr: tar.Header{Name: "hl", Typeflag: tar.TypeLink, Linkname: "/etc/passwd"}},
			},
		},
		{
			name: "hardlink_relative_outside",
			entries: []struct {
				hdr  tar.Header
				body string
			}{
				{hdr: tar.Header{Name: "hl", Typeflag: tar.TypeLink, Linkname: "../outside"}},
			},
		},
		{
			name: "symlink_absolute",
			entries: []struct {
				hdr  tar.Header
				body string
			}{
				{hdr: tar.Header{Name: "sym", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}},
			},
		},
		{
			name: "symlink_relative_escape",
			entries: []struct {
				hdr  tar.Header
				body string
			}{
				{hdr: tar.Header{Name: "pkg/sym", Typeflag: tar.TypeSymlink, Linkname: "../../outside"}},
			},
		},
		{
			name: "symlink_chained_escape",
			entries: []struct {
				hdr  tar.Header
				body string
			}{
				{hdr: tar.Header{Name: "pkg/up", Typeflag: tar.TypeSymlink, Linkname: ".."}},
				{hdr: tar.Header{Name: "pkg/leak", Typeflag: tar.TypeSymlink, Linkname: "up/../outside"}},
			},
		},
		{
			name: "symlink_loop",
			entries: []struct {
				hdr  tar.Header
				body string
			}{
				{hdr: tar.Header{Name: "a", Typeflag: tar.TypeSymlink, Linkname: "b"}},
				{hdr: tar.Header{Name: "b", Typeflag: tar.TypeSymlink, Linkname: "a"}},
			},
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			targetDir := filepath.Join(t.TempDir(), "ws")
			if err := os.MkdirAll(targetDir, 0o700); err != nil {
				t.Fatal(err)
			}
			raw := buildTestTar(t, tc.entries)
			if err := extractTarStream(bytes.NewReader(raw), targetDir); err == nil {
				t.Fatalf("expected extractTarStream to reject %s, got nil", tc.name)
			}
		})
	}

	t.Run("nul_byte_rejected", func(t *testing.T) {
		if _, _, err := cleanTarPath("foo\x00bar.txt"); err == nil {
			t.Fatalf("expected cleanTarPath to reject NUL byte")
		}
		if err := validateRelativeSymlinkTarget("sym", "foo\x00bar"); err == nil {
			t.Fatalf("expected validateRelativeSymlinkTarget to reject NUL byte")
		}
	})
}

func TestNeutralizeGitEntriesBeforeCaptureFilteredWorkspace(t *testing.T) {
	ctx := context.Background()
	userRepo := initUserRepo(t)
	mustWrite(t, filepath.Join(userRepo, "docs", "adr", "2026-12-17-hidden.md"),
		makeADRContent("Hidden ADR", "approved", "2026-12-17", "Immutable hidden body."))
	runGit(t, userRepo, "add", "-A")
	runGit(t, userRepo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "add hidden adr")

	st, err := Open(filepath.Join(t.TempDir(), "bare.git"), userRepo)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_, rootTree, err := st.CaptureRoot(ctx, false)
	if err != nil {
		t.Fatalf("CaptureRoot: %v", err)
	}
	hiddenPaths := []string{"docs/adr/2026-12-17-hidden.md"}
	filteredTree, err := st.CreateFilteredTree(ctx, rootTree, hiddenPaths)
	if err != nil {
		t.Fatalf("CreateFilteredTree: %v", err)
	}

	wsDir := filepath.Join(t.TempDir(), "ws")
	if err := st.MaterializeTree(ctx, wsDir, filteredTree); err != nil {
		t.Fatalf("MaterializeTree: %v", err)
	}
	defer func() { _ = st.RemoveMaterializedWorkspace(wsDir) }()

	// Outside directories to prove NeutralizeGitEntries NEVER follows symlinks.
	outsideRoot := t.TempDir()
	outsideTarget := filepath.Join(outsideRoot, "do-not-delete")
	mustWrite(t, filepath.Join(outsideTarget, "keep.txt"), "safe\n")
	outsideWithGit := filepath.Join(outsideRoot, "linked-dir")
	mustWrite(t, filepath.Join(outsideWithGit, ".git", "HEAD"), "ref: refs/heads/main\n")

	// Simulate untrusted Executor tampering:
	// 1. git init at workspace root
	runGit(t, wsDir, "init", "-b", "evil")
	// 2. git init + commit inside nested sub/ (would otherwise become a 160000 gitlink!)
	subDir := filepath.Join(wsDir, "sub")
	mustWrite(t, filepath.Join(subDir, "nested.txt"), "nested payload\n")
	runGit(t, subDir, "init", "-b", "main")
	runGit(t, subDir, "add", "-A")
	runGit(t, subDir, "-c", "user.name=Evil", "-c", "user.email=evil@example.com", "commit", "-m", "nested repo")
	// 3. .git regular file in pkg/auth/.git
	mustWrite(t, filepath.Join(wsDir, "pkg", "auth", ".git"), "gitdir: /tmp/evil\n")
	// 4. .git symlink pointing outside workspace (must unlink symlink only, never touch outsideTarget)
	if err := os.Symlink(outsideTarget, filepath.Join(wsDir, "pkg", "billing", ".git")); err != nil {
		t.Fatal(err)
	}
	// 5. directory symlink pointing outside workspace containing a .git dir (must NOT follow)
	dirSym := filepath.Join(wsDir, "pkg", "ext_link")
	if err := os.Symlink(outsideWithGit, dirSym); err != nil {
		t.Fatal(err)
	}
	// 6. Authorized code change
	mustWrite(t, filepath.Join(wsDir, "pkg", "auth", "auth.go"), "package auth\n// neutralized\n")

	if err := NeutralizeGitEntries(wsDir); err != nil {
		t.Fatalf("NeutralizeGitEntries: %v", err)
	}

	// All planted .git entries inside wsDir must be deleted.
	for _, gone := range []string{
		filepath.Join(wsDir, ".git"),
		filepath.Join(wsDir, "sub", ".git"),
		filepath.Join(wsDir, "pkg", "auth", ".git"),
		filepath.Join(wsDir, "pkg", "billing", ".git"),
	} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %q removed by NeutralizeGitEntries, err=%v", gone, err)
		}
	}

	// Symlink targets outside wsDir must be completely untouched.
	if b, err := os.ReadFile(filepath.Join(outsideTarget, "keep.txt")); err != nil || string(b) != "safe\n" {
		t.Fatalf("outsideTarget was modified or deleted: %q err=%v", string(b), err)
	}
	if _, err := os.Lstat(filepath.Join(outsideWithGit, ".git", "HEAD")); err != nil {
		t.Fatalf("NeutralizeGitEntries followed symlink into outsideWithGit/.git: %v", err)
	}

	// Remove the outside-pointing dirSym before capture so VerifyBoundaries checks the neutralized tree cleanly.
	if err := os.Remove(dirSym); err != nil {
		t.Fatal(err)
	}

	candTree, collided, err := st.CaptureFilteredWorkspace(ctx, wsDir, rootTree, hiddenPaths)
	if err != nil {
		t.Fatalf("CaptureFilteredWorkspace: %v", err)
	}
	if len(collided) != 0 {
		t.Fatalf("expected zero hidden collisions, got %v", collided)
	}

	// Verify nested file captured as a normal file (no 160000 gitlink) and hidden ADR restored byte-for-byte.
	rep, err := st.VerifyBoundaries(ctx, rootTree, candTree, []string{"pkg/auth/**", "sub/**"})
	if err != nil {
		t.Fatalf("VerifyBoundaries: %v", err)
	}
	if !rep.Passed {
		t.Fatalf("expected boundaries to pass after NeutralizeGitEntries, violations=%v", rep.Violations)
	}
	files, err := st.ListTreeFiles(ctx, candTree)
	if err != nil {
		t.Fatalf("ListTreeFiles: %v", err)
	}
	foundNested := false
	foundHidden := false
	for _, f := range files {
		if f == "sub/nested.txt" {
			foundNested = true
		}
		if f == "docs/adr/2026-12-17-hidden.md" {
			foundHidden = true
		}
		if f == ".git" || strings.HasSuffix(f, "/.git") || strings.Contains(f, "/.git/") {
			t.Fatalf("captured tree unexpectedly contains .git path %q", f)
		}
	}
	if !foundNested {
		t.Fatalf("expected sub/nested.txt captured as normal blob, files=%v", files)
	}
	if !foundHidden {
		t.Fatalf("expected hidden ADR restored in candidate tree, files=%v", files)
	}

	// Error cases for NeutralizeGitEntries.
	if err := NeutralizeGitEntries(""); err == nil {
		t.Fatalf("expected error for empty dir")
	}
	if err := NeutralizeGitEntries(filepath.Join(t.TempDir(), "does-not-exist")); err == nil {
		t.Fatalf("expected error for non-existent dir")
	}
}

func TestVerifyBoundariesRejectsGitlinkEntries(t *testing.T) {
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

	// Case 1: Newly added 160000 gitlink (e.g. nested git repo captured without neutralization).
	wsAdd := filepath.Join(t.TempDir(), "ws-add-gitlink")
	if err := st.MaterializeTree(ctx, wsAdd, rootTree); err != nil {
		t.Fatalf("MaterializeTree: %v", err)
	}
	subRepo := filepath.Join(wsAdd, "pkg", "auth", "nested")
	mustWrite(t, filepath.Join(subRepo, "file.txt"), "sub\n")
	runGit(t, subRepo, "init", "-b", "main")
	runGit(t, subRepo, "add", "-A")
	runGit(t, subRepo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "sub commit")

	candAdd, err := st.CaptureWorkspace(ctx, wsAdd, rootTree)
	if err != nil {
		t.Fatalf("CaptureWorkspace: %v", err)
	}
	repAdd, err := st.VerifyBoundaries(ctx, rootTree, candAdd, []string{"**"})
	if err != nil {
		t.Fatalf("VerifyBoundaries(add gitlink): %v", err)
	}
	if repAdd.Passed {
		t.Fatalf("expected newly added 160000 gitlink to be rejected even under allow_write=[**], changes=%+v", repAdd.Changed)
	}
	if !strings.Contains(strings.Join(repAdd.Violations, "\n"), "160000") {
		t.Fatalf("expected violation mentioning 160000, got %v", repAdd.Violations)
	}

	// Case 2: Existing regular file converted to a 160000 gitlink (OldMode=100644 -> NewMode=160000).
	wsConv := filepath.Join(t.TempDir(), "ws-conv-gitlink")
	if err := st.MaterializeTree(ctx, wsConv, rootTree); err != nil {
		t.Fatalf("MaterializeTree: %v", err)
	}
	convPath := filepath.Join(wsConv, "pkg", "auth", "auth.go")
	if err := os.Remove(convPath); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(convPath, "inside.txt"), "sub\n")
	runGit(t, convPath, "init", "-b", "main")
	runGit(t, convPath, "add", "-A")
	runGit(t, convPath, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "converted gitlink")

	candConv, err := st.CaptureWorkspace(ctx, wsConv, rootTree)
	if err != nil {
		t.Fatalf("CaptureWorkspace(conv): %v", err)
	}
	repConv, err := st.VerifyBoundaries(ctx, rootTree, candConv, []string{"**"})
	if err != nil {
		t.Fatalf("VerifyBoundaries(conv gitlink): %v", err)
	}
	if repConv.Passed {
		t.Fatalf("expected converted 160000 gitlink to be rejected, changes=%+v", repConv.Changed)
	}
	if !strings.Contains(strings.Join(repConv.Violations, "\n"), "160000") {
		t.Fatalf("expected violation mentioning 160000, got %v", repConv.Violations)
	}

	// Case 3: Pre-existing 160000 gitlink updated (OldMode=160000 -> NewMode=160000) is permitted within allow_write.
	mustWrite(t, filepath.Join(subRepo, "file.txt"), "sub v2\n")
	runGit(t, subRepo, "add", "-A")
	runGit(t, subRepo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "sub commit 2")
	candUpd, err := st.CaptureWorkspace(ctx, wsAdd, candAdd)
	if err != nil {
		t.Fatalf("CaptureWorkspace(update existing gitlink): %v", err)
	}
	repUpd, err := st.VerifyBoundaries(ctx, candAdd, candUpd, []string{"pkg/auth/**"})
	if err != nil {
		t.Fatalf("VerifyBoundaries(update existing gitlink): %v", err)
	}
	if !repUpd.Passed {
		t.Fatalf("expected updating pre-existing 160000 gitlink within allow_write to pass, violations=%v", repUpd.Violations)
	}

	// Case 4: Pre-existing 160000 gitlink deleted (OldMode=160000, Status=D) is permitted within allow_write.
	repDel, err := st.VerifyBoundaries(ctx, candAdd, rootTree, []string{"pkg/auth/**"})
	if err != nil {
		t.Fatalf("VerifyBoundaries(delete existing gitlink): %v", err)
	}
	if !repDel.Passed {
		t.Fatalf("expected deleting pre-existing 160000 gitlink within allow_write to pass, violations=%v", repDel.Violations)
	}
}
