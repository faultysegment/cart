package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
	"google.golang.org/grpc"
)

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runTestGit(t, dir, "init", "-q")
	runTestGit(t, dir, "config", "user.name", "Test User")
	runTestGit(t, dir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runTestGit(t, dir, "add", "README.md")
	runTestGit(t, dir, "commit", "-q", "-m", "initial commit")
	return dir
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return string(out)
}

func fileSHA256(t *testing.T, path string) [32]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return sha256.Sum256(data)
}

func TestSpecGitReminder_StatusesAndZeroMutation(t *testing.T) {
	ctx := context.Background()
	repo := initTestGitRepo(t)
	specRel := "docs/cart/2026-12-17-feature-spec.md"
	specAbs := filepath.Join(repo, filepath.FromSlash(specRel))

	// 1. Non-existent spec prints nothing.
	var buf bytes.Buffer
	maybePrintSpecGitReminder(ctx, repo, specRel, &buf)
	if buf.Len() != 0 {
		t.Fatalf("expected empty reminder for missing spec, got: %q", buf.String())
	}

	// 2. Untracked spec.
	if err := os.MkdirAll(filepath.Dir(specAbs), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(specAbs, []byte("# Spec v1\n"), 0o644); err != nil {
		t.Fatalf("write spec: %v", err)
	}

	headBefore := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD"))
	indexBefore := fileSHA256(t, filepath.Join(repo, ".git", "index"))

	buf.Reset()
	maybePrintSpecGitReminder(ctx, repo, specRel, &buf)
	got := buf.String()
	for _, want := range []string{
		`note: spec "docs/cart/2026-12-17-feature-spec.md" is untracked`,
		`git add -- docs/cart/2026-12-17-feature-spec.md && git commit --only -m "docs(cart): add spec 2026-12-17-feature-spec.md" -- docs/cart/2026-12-17-feature-spec.md`,
		`--include-dirty`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("untracked reminder missing %q; got:\n%s", want, got)
		}
	}

	// Verify read-only behavior (HEAD and .git/index unchanged).
	headAfter := strings.TrimSpace(runTestGit(t, repo, "rev-parse", "HEAD"))
	indexAfter := fileSHA256(t, filepath.Join(repo, ".git", "index"))
	if headBefore != headAfter || indexBefore != indexAfter {
		t.Fatalf("expected zero Git mutation during spec status inspection")
	}

	// 3. Staged new spec (also test passing absolute spec path).
	runTestGit(t, repo, "add", "--", specRel)
	buf.Reset()
	maybePrintSpecGitReminder(ctx, repo, specAbs, &buf)
	got = buf.String()
	for _, want := range []string{
		`note: spec "docs/cart/2026-12-17-feature-spec.md" is staged`,
		`git add -- docs/cart/2026-12-17-feature-spec.md && git commit --only -m "docs(cart): add spec 2026-12-17-feature-spec.md" -- docs/cart/2026-12-17-feature-spec.md`,
		`--include-dirty`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("staged reminder missing %q; got:\n%s", want, got)
		}
	}

	// 4. Committed and clean spec prints nothing.
	runTestGit(t, repo, "commit", "-q", "--only", "-m", "docs(cart): add spec", "--", specRel)
	buf.Reset()
	maybePrintSpecGitReminder(ctx, repo, specRel, &buf)
	if buf.Len() != 0 {
		t.Fatalf("expected empty reminder for committed clean spec, got: %q", buf.String())
	}

	// 5. Modified tracked spec.
	if err := os.WriteFile(specAbs, []byte("# Spec v2\n"), 0o644); err != nil {
		t.Fatalf("modify spec: %v", err)
	}
	buf.Reset()
	maybePrintSpecGitReminder(ctx, repo, specRel, &buf)
	got = buf.String()
	for _, want := range []string{
		`note: spec "docs/cart/2026-12-17-feature-spec.md" is modified`,
		`git add -- docs/cart/2026-12-17-feature-spec.md && git commit --only -m "docs(cart): add spec 2026-12-17-feature-spec.md" -- docs/cart/2026-12-17-feature-spec.md`,
		`--include-dirty`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("modified reminder missing %q; got:\n%s", want, got)
		}
	}

	// 6. Staged modification to tracked spec.
	runTestGit(t, repo, "add", "--", specRel)
	buf.Reset()
	maybePrintSpecGitReminder(ctx, repo, specRel, &buf)
	got = buf.String()
	if !strings.Contains(got, `is staged`) {
		t.Errorf("expected staged reminder for staged modification, got:\n%s", got)
	}
}

func TestSpecGitReminder_IgnoredFileAndDirectory(t *testing.T) {
	ctx := context.Background()
	repo := initTestGitRepo(t)

	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("docs/ignored-dir/\n*.ignored.md\n"), 0o644); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}

	// Ignored by file pattern.
	fileSpec := "docs/cart/secret.ignored.md"
	fileSpecAbs := filepath.Join(repo, filepath.FromSlash(fileSpec))
	if err := os.MkdirAll(filepath.Dir(fileSpecAbs), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(fileSpecAbs, []byte("# ignored\n"), 0o644); err != nil {
		t.Fatalf("write ignored spec: %v", err)
	}
	var buf bytes.Buffer
	maybePrintSpecGitReminder(ctx, repo, fileSpec, &buf)
	got := buf.String()
	for _, want := range []string{
		`note: spec "docs/cart/secret.ignored.md" is ignored`,
		`git add -f -- docs/cart/secret.ignored.md && git commit --only -m "docs(cart): add spec secret.ignored.md" -- docs/cart/secret.ignored.md`,
		`--include-dirty`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("ignored file reminder missing %q; got:\n%s", want, got)
		}
	}

	// Ignored by directory rule.
	dirSpec := "docs/ignored-dir/nested-spec.md"
	dirSpecAbs := filepath.Join(repo, filepath.FromSlash(dirSpec))
	if err := os.MkdirAll(filepath.Dir(dirSpecAbs), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(dirSpecAbs, []byte("# ignored dir\n"), 0o644); err != nil {
		t.Fatalf("write ignored dir spec: %v", err)
	}
	buf.Reset()
	maybePrintSpecGitReminder(ctx, repo, dirSpec, &buf)
	got = buf.String()
	if !strings.Contains(got, `note: spec "docs/ignored-dir/nested-spec.md" is ignored`) {
		t.Errorf("expected ignored reminder for file inside ignored directory, got:\n%s", got)
	}
}

func TestSpecGitReminder_NonRepoOutsideAndRemoteGuard(t *testing.T) {
	ctx := context.Background()

	// Non-Git directory prints nothing.
	nonGitDir := t.TempDir()
	nonGitSpec := filepath.Join(nonGitDir, "spec.md")
	if err := os.WriteFile(nonGitSpec, []byte("# spec\n"), 0o644); err != nil {
		t.Fatalf("write spec: %v", err)
	}
	var buf bytes.Buffer
	maybePrintSpecGitReminder(ctx, nonGitDir, "spec.md", &buf)
	if buf.Len() != 0 {
		t.Fatalf("expected empty reminder outside git repo, got: %q", buf.String())
	}

	// Spec file outside Git repo prints nothing.
	repo := initTestGitRepo(t)
	outsideSpec := filepath.Join(t.TempDir(), "outside-spec.md")
	if err := os.WriteFile(outsideSpec, []byte("# outside\n"), 0o644); err != nil {
		t.Fatalf("write outside spec: %v", err)
	}
	buf.Reset()
	maybePrintSpecGitReminder(ctx, repo, outsideSpec, &buf)
	if buf.Len() != 0 {
		t.Fatalf("expected empty reminder for spec outside repo, got: %q", buf.String())
	}

	// CART_REMOTE suppresses local Git inspection in postAnalyzeSpecCheck.
	untracked := filepath.Join(repo, "docs", "cart", "remote-spec.md")
	if err := os.MkdirAll(filepath.Dir(untracked), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(untracked, []byte("# remote\n"), 0o644); err != nil {
		t.Fatalf("write spec: %v", err)
	}
	t.Setenv("CART_REMOTE", "127.0.0.1:9443")
	buf.Reset()
	postAnalyzeSpecCheck(repo, "docs/cart/remote-spec.md", &buf)
	if buf.Len() != 0 {
		t.Fatalf("expected empty reminder when CART_REMOTE is set, got: %q", buf.String())
	}
}

func TestClassifySpecPorcelainZ_HandlesRenames(t *testing.T) {
	// R  new.md\0old.md\0?? docs/cart/target-spec.md\0
	raw := []byte("R  new.md\x00old.md\x00?? docs/cart/target-spec.md\x00")
	if got := classifySpecPorcelainZ(raw, "docs/cart/target-spec.md"); got != "untracked" {
		t.Fatalf("classifySpecPorcelainZ() = %q, want %q", got, "untracked")
	}
	if got := classifySpecPorcelainZ(raw, "new.md"); got != "staged" {
		t.Fatalf("classifySpecPorcelainZ(new.md) = %q, want %q", got, "staged")
	}
	if got := classifySpecPorcelainZ(raw, "old.md"); got != "" {
		t.Fatalf("classifySpecPorcelainZ(old.md) = %q, want empty", got)
	}
}

type fakeCartClient struct {
	cartv1.CartServiceClient

	evalResp      *cartv1.EvalPlanResponse
	evalErr       error
	preflightResp *cartv1.PreflightPlanResponse
	preflightErr  error
	startResp     *cartv1.ApproveAndStartRunResponse
	startErr      error

	preflightReqs []*cartv1.PreflightPlanRequest
	startReqs     []*cartv1.ApproveAndStartRunRequest
}

func (f *fakeCartClient) EvalPlan(_ context.Context, _ *cartv1.EvalPlanRequest, _ ...grpc.CallOption) (*cartv1.EvalPlanResponse, error) {
	if f.evalErr != nil {
		return nil, f.evalErr
	}
	return f.evalResp, nil
}

func (f *fakeCartClient) PreflightPlan(_ context.Context, req *cartv1.PreflightPlanRequest, _ ...grpc.CallOption) (*cartv1.PreflightPlanResponse, error) {
	f.preflightReqs = append(f.preflightReqs, req)
	if f.preflightErr != nil {
		return nil, f.preflightErr
	}
	return f.preflightResp, nil
}

func (f *fakeCartClient) ApproveAndStartRun(_ context.Context, req *cartv1.ApproveAndStartRunRequest, _ ...grpc.CallOption) (*cartv1.ApproveAndStartRunResponse, error) {
	f.startReqs = append(f.startReqs, req)
	if f.startErr != nil {
		return nil, f.startErr
	}
	return f.startResp, nil
}

func writeTempPlanFile(t *testing.T) (string, []byte) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "plan.star")
	src := []byte("def plan(ctx):\n    return root()\n")
	if err := os.WriteFile(p, src, 0o644); err != nil {
		t.Fatalf("write plan: %v", err)
	}
	return p, src
}

func TestRunCmdRun_PreviewClean(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	planPath, src := writeTempPlanFile(t)
	repoDir := t.TempDir()

	client := &fakeCartClient{
		evalResp: &cartv1.EvalPlanResponse{
			Graph:   &cartv1.GraphIR{Digest: "sha256:abc"},
			Preview: "Graph Preview\n",
		},
		preflightResp: &cartv1.PreflightPlanResponse{
			GraphDigest: "sha256:abc",
		},
	}

	var stdout, stderr bytes.Buffer
	code := runCmdRun(context.Background(), client, []string{"--repo", repoDir, planPath}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Graph Preview\n") {
		t.Errorf("stdout missing preview: %q", stdout.String())
	}
	if !strings.Contains(stdout.String(), "Plan evaluated. Re-run with --approve to freeze and execute.") {
		t.Errorf("stdout missing preview hint: %q", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("expected empty stderr, got: %q", stderr.String())
	}
	if len(client.preflightReqs) != 1 {
		t.Fatalf("expected 1 PreflightPlan call, got %d", len(client.preflightReqs))
	}
	req := client.preflightReqs[0]
	if req.GetRepoDir() != repoDir || req.GetFilename() != "plan.star" || !bytes.Equal(req.GetSource(), src) || req.GetIncludeDirty() {
		t.Errorf("unexpected PreflightPlanRequest: %+v", req)
	}
	if len(client.startReqs) != 0 {
		t.Fatalf("expected 0 ApproveAndStartRun calls in preview mode, got %d", len(client.startReqs))
	}
}

func TestRunCmdRun_PreviewDirtyOnlyIsNonBlocking(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	planPath, _ := writeTempPlanFile(t)
	repoDir := t.TempDir()

	client := &fakeCartClient{
		evalResp: &cartv1.EvalPlanResponse{
			Graph:   &cartv1.GraphIR{Digest: "sha256:abc"},
			Preview: "Graph Preview\n",
		},
		preflightResp: &cartv1.PreflightPlanResponse{
			GraphDigest: "sha256:abc",
			DirtyInputs: []*cartv1.InputIssue{
				{
					NodeId:  "impl",
					Pattern: "docs/spec.md",
					Kind:    cartv1.InputIssueKind_INPUT_ISSUE_KIND_MODIFIED,
					Detail:  `input "docs/spec.md" has uncommitted local changes (docs/spec.md); HEAD version will be used unless committed or --include-dirty is enabled`,
				},
			},
		},
	}

	var stdout, stderr bytes.Buffer
	code := runCmdRun(context.Background(), client, []string{"--repo", repoDir, planPath}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "warning:") || !strings.Contains(stderr.String(), "[impl] docs/spec.md:") {
		t.Errorf("expected dirty input warning on stderr, got: %q", stderr.String())
	}
	if !strings.Contains(stdout.String(), "Plan evaluated. Re-run with --approve to freeze and execute.") {
		t.Errorf("expected preview success line on stdout, got: %q", stdout.String())
	}
}

func TestRunCmdRun_PreviewMissingInputsExitsNonZero(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	planPath, _ := writeTempPlanFile(t)
	repoDir := t.TempDir()

	client := &fakeCartClient{
		evalResp: &cartv1.EvalPlanResponse{
			Graph:   &cartv1.GraphIR{Digest: "sha256:abc"},
			Preview: "Graph Preview\n",
		},
		preflightResp: &cartv1.PreflightPlanResponse{
			GraphDigest: "sha256:abc",
			DirtyInputs: []*cartv1.InputIssue{
				{
					NodeId:  "n0",
					Pattern: "README.md",
					Kind:    cartv1.InputIssueKind_INPUT_ISSUE_KIND_MODIFIED,
					Detail:  `input "README.md" has uncommitted local changes`,
				},
			},
			MissingInputs: []*cartv1.InputIssue{
				{
					NodeId:  "n1",
					Pattern: "docs/cart/new-spec.md",
					Kind:    cartv1.InputIssueKind_INPUT_ISSUE_KIND_STAGED,
					Detail:  `input "docs/cart/new-spec.md" is missing from HEAD snapshot, but exists staged in your Git index (not committed)`,
				},
			},
		},
	}

	var stdout, stderr bytes.Buffer
	code := runCmdRun(context.Background(), client, []string{"--repo", repoDir, planPath}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if strings.Contains(stdout.String(), "Re-run with --approve") {
		t.Errorf("should not print approval hint when missing inputs exist; stdout=%q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "[n0] README.md:") {
		t.Errorf("expected dirty warning on stderr, got: %q", stderr.String())
	}
	if !strings.Contains(stderr.String(), "error: pre-flight input validation failed (1 missing input(s)):") ||
		!strings.Contains(stderr.String(), "[n1] docs/cart/new-spec.md:") {
		t.Errorf("expected missing input diagnostics on stderr, got: %q", stderr.String())
	}
	if len(client.startReqs) != 0 {
		t.Fatalf("expected 0 ApproveAndStartRun calls, got %d", len(client.startReqs))
	}
}

func TestRunCmdRun_ApproveMissingInputsFailsFastWithoutStartingRun(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	planPath, _ := writeTempPlanFile(t)
	repoDir := t.TempDir()

	client := &fakeCartClient{
		evalResp: &cartv1.EvalPlanResponse{
			Graph:   &cartv1.GraphIR{Digest: "sha256:abc"},
			Preview: "Graph Preview\n",
		},
		preflightResp: &cartv1.PreflightPlanResponse{
			GraphDigest: "sha256:abc",
			MissingInputs: []*cartv1.InputIssue{
				{
					NodeId:  "node-a",
					Pattern: "docs/cart/spec.md",
					Kind:    cartv1.InputIssueKind_INPUT_ISSUE_KIND_STAGED,
					Detail:  `input "docs/cart/spec.md" is missing from HEAD snapshot, but exists staged in your Git index`,
				},
			},
		},
	}

	var stdout, stderr bytes.Buffer
	code := runCmdRun(context.Background(), client, []string{"--approve", "--repo", repoDir, planPath}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if len(client.startReqs) != 0 {
		t.Fatalf("expected 0 ApproveAndStartRun calls when pre-flight reports missing inputs, got %d", len(client.startReqs))
	}
	if !strings.Contains(stderr.String(), "[node-a] docs/cart/spec.md:") {
		t.Errorf("expected missing input diagnostic on stderr, got: %q", stderr.String())
	}
}

func TestRunCmdRun_ApproveResolvesRelativeRepoAndForwardsIncludeDirty(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	planPath, _ := writeTempPlanFile(t)

	base := t.TempDir()
	relSub := "myrepo"
	absRepo := filepath.Join(base, relSub)
	if err := os.MkdirAll(absRepo, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(base); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	client := &fakeCartClient{
		evalResp: &cartv1.EvalPlanResponse{
			Graph:   &cartv1.GraphIR{Digest: "sha256:deadbeef"},
			Preview: "Graph Preview\n",
		},
		preflightResp: &cartv1.PreflightPlanResponse{
			GraphDigest: "sha256:deadbeef",
			DirtyInputs: []*cartv1.InputIssue{
				{
					NodeId:  "n1",
					Pattern: "foo.go",
					Kind:    cartv1.InputIssueKind_INPUT_ISSUE_KIND_MODIFIED,
					Detail:  `input "foo.go" has uncommitted local changes`,
				},
			},
		},
		startResp: &cartv1.ApproveAndStartRunResponse{
			RunId:       "run-123",
			GraphDigest: "sha256:deadbeef",
		},
	}

	var stdout, stderr bytes.Buffer
	code := runCmdRun(context.Background(), client, []string{"--approve", "--include-dirty", "--revalidate", "--repo", relSub, planPath}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
	}
	if len(client.preflightReqs) != 1 || len(client.startReqs) != 1 {
		t.Fatalf("expected 1 preflight and 1 start call, got preflight=%d start=%d", len(client.preflightReqs), len(client.startReqs))
	}
	wantAbs, _ := filepath.Abs(absRepo)
	if got := client.preflightReqs[0].GetRepoDir(); got != wantAbs {
		t.Errorf("preflight RepoDir = %q, want %q", got, wantAbs)
	}
	if !client.preflightReqs[0].GetIncludeDirty() {
		t.Errorf("expected preflight IncludeDirty=true")
	}
	if got := client.startReqs[0].GetRepoDir(); got != wantAbs {
		t.Errorf("start RepoDir = %q, want %q", got, wantAbs)
	}
	if !client.startReqs[0].GetIncludeDirty() || !client.startReqs[0].GetRevalidate() {
		t.Errorf("expected start IncludeDirty=true and Revalidate=true")
	}
	if !strings.Contains(stderr.String(), "[n1] foo.go:") {
		t.Errorf("expected dirty input warning on stderr in --approve mode, got: %q", stderr.String())
	}
	if !strings.Contains(stdout.String(), "run_id=run-123\ndigest=sha256:deadbeef\n") {
		t.Errorf("expected run_id/digest on stdout, got: %q", stdout.String())
	}
}

func TestRunCmdRun_PreflightRPCErrorExitsNonZero(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	planPath, _ := writeTempPlanFile(t)
	repoDir := t.TempDir()

	client := &fakeCartClient{
		evalResp: &cartv1.EvalPlanResponse{
			Graph:   &cartv1.GraphIR{Digest: "sha256:abc"},
			Preview: "Graph Preview\n",
		},
		preflightErr: errors.New("not a git repository"),
	}

	var stdout, stderr bytes.Buffer
	code := runCmdRun(context.Background(), client, []string{"--approve", "--repo", repoDir, planPath}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "error: pre-flight failed: not a git repository") {
		t.Errorf("unexpected stderr: %q", stderr.String())
	}
	if len(client.startReqs) != 0 {
		t.Fatalf("expected 0 ApproveAndStartRun calls on preflight error, got %d", len(client.startReqs))
	}
}
