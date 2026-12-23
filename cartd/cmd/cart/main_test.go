package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
	synthResp     *cartv1.SynthesizePlanResponse
	synthErr      error
	preflightResp *cartv1.PreflightPlanResponse
	preflightErr  error
	startResp     *cartv1.ApproveAndStartRunResponse
	startErr      error
	getRunResp    *cartv1.GetRunResponse
	getRunErr     error
	listRunsResp  *cartv1.ListRunsResponse
	listRunsErr   error

	doctorResp        *cartv1.DoctorResponse
	doctorErr         error
	startPTYResp      *cartv1.StartPTYResponse
	startPTYErr       error
	listADRsResp      *cartv1.ListADRsResponse
	listADRsErr       error
	getADRResp        *cartv1.GetADRResponse
	getADRErr         error
	transitionADRResp *cartv1.TransitionADRResponse
	transitionADRErr  error
	validateADRsResp  *cartv1.ValidateADRsResponse
	validateADRsErr   error

	evalReqs          []*cartv1.EvalPlanRequest
	synthReqs         []*cartv1.SynthesizePlanRequest
	preflightReqs     []*cartv1.PreflightPlanRequest
	preflightCtxs     []context.Context
	startReqs         []*cartv1.ApproveAndStartRunRequest
	startCtxs         []context.Context
	getRunReqs        []*cartv1.GetRunRequest
	listRunsReqs      []*cartv1.ListRunsRequest
	doctorReqs        []*cartv1.DoctorRequest
	startPTYReqs      []*cartv1.StartPTYRequest
	listADRsReqs      []*cartv1.ListADRsRequest
	getADRReqs        []*cartv1.GetADRRequest
	transitionADRReqs []*cartv1.TransitionADRRequest
	validateADRsReqs  []*cartv1.ValidateADRsRequest
}

func (f *fakeCartClient) EvalPlan(_ context.Context, req *cartv1.EvalPlanRequest, _ ...grpc.CallOption) (*cartv1.EvalPlanResponse, error) {
	f.evalReqs = append(f.evalReqs, req)
	if f.evalErr != nil {
		return nil, f.evalErr
	}
	return f.evalResp, nil
}

func (f *fakeCartClient) SynthesizePlan(_ context.Context, req *cartv1.SynthesizePlanRequest, _ ...grpc.CallOption) (*cartv1.SynthesizePlanResponse, error) {
	f.synthReqs = append(f.synthReqs, req)
	if f.synthErr != nil {
		return nil, f.synthErr
	}
	return f.synthResp, nil
}

func (f *fakeCartClient) PreflightPlan(ctx context.Context, req *cartv1.PreflightPlanRequest, _ ...grpc.CallOption) (*cartv1.PreflightPlanResponse, error) {
	f.preflightCtxs = append(f.preflightCtxs, ctx)
	f.preflightReqs = append(f.preflightReqs, req)
	if f.preflightErr != nil {
		return nil, f.preflightErr
	}
	return f.preflightResp, nil
}

func (f *fakeCartClient) ApproveAndStartRun(ctx context.Context, req *cartv1.ApproveAndStartRunRequest, _ ...grpc.CallOption) (*cartv1.ApproveAndStartRunResponse, error) {
	f.startCtxs = append(f.startCtxs, ctx)
	f.startReqs = append(f.startReqs, req)
	if f.startErr != nil {
		return nil, f.startErr
	}
	return f.startResp, nil
}

func (f *fakeCartClient) GetRun(_ context.Context, req *cartv1.GetRunRequest, _ ...grpc.CallOption) (*cartv1.GetRunResponse, error) {
	f.getRunReqs = append(f.getRunReqs, req)
	if f.getRunErr != nil {
		return nil, f.getRunErr
	}
	return f.getRunResp, nil
}

func (f *fakeCartClient) ListRuns(_ context.Context, req *cartv1.ListRunsRequest, _ ...grpc.CallOption) (*cartv1.ListRunsResponse, error) {
	f.listRunsReqs = append(f.listRunsReqs, req)
	if f.listRunsErr != nil {
		return nil, f.listRunsErr
	}
	return f.listRunsResp, nil
}

func (f *fakeCartClient) Doctor(_ context.Context, req *cartv1.DoctorRequest, _ ...grpc.CallOption) (*cartv1.DoctorResponse, error) {
	f.doctorReqs = append(f.doctorReqs, req)
	if f.doctorErr != nil {
		return nil, f.doctorErr
	}
	return f.doctorResp, nil
}

func (f *fakeCartClient) StartPTY(_ context.Context, req *cartv1.StartPTYRequest, _ ...grpc.CallOption) (*cartv1.StartPTYResponse, error) {
	f.startPTYReqs = append(f.startPTYReqs, req)
	if f.startPTYErr != nil {
		return nil, f.startPTYErr
	}
	return f.startPTYResp, nil
}

func (f *fakeCartClient) ListADRs(_ context.Context, req *cartv1.ListADRsRequest, _ ...grpc.CallOption) (*cartv1.ListADRsResponse, error) {
	f.listADRsReqs = append(f.listADRsReqs, req)
	if f.listADRsErr != nil {
		return nil, f.listADRsErr
	}
	return f.listADRsResp, nil
}

func (f *fakeCartClient) GetADR(_ context.Context, req *cartv1.GetADRRequest, _ ...grpc.CallOption) (*cartv1.GetADRResponse, error) {
	f.getADRReqs = append(f.getADRReqs, req)
	if f.getADRErr != nil {
		return nil, f.getADRErr
	}
	return f.getADRResp, nil
}

func (f *fakeCartClient) TransitionADR(_ context.Context, req *cartv1.TransitionADRRequest, _ ...grpc.CallOption) (*cartv1.TransitionADRResponse, error) {
	f.transitionADRReqs = append(f.transitionADRReqs, req)
	if f.transitionADRErr != nil {
		return nil, f.transitionADRErr
	}
	return f.transitionADRResp, nil
}

func (f *fakeCartClient) ValidateADRs(_ context.Context, req *cartv1.ValidateADRsRequest, _ ...grpc.CallOption) (*cartv1.ValidateADRsResponse, error) {
	f.validateADRsReqs = append(f.validateADRsReqs, req)
	if f.validateADRsErr != nil {
		return nil, f.validateADRsErr
	}
	return f.validateADRsResp, nil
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

func TestUsageDocumentsADRCommandsAndFlags(t *testing.T) {
	var buf bytes.Buffer
	writeUsage(&buf)
	out := buf.String()
	for _, want := range []string{
		"cart analyze [--harness <name>] [--spec <path>] [--adr <id>...] [--repo <dir>] [goal...]",
		"cart plan [--harness <name>] [--plan <path>] [--spec <path>] [--adr <id>...] [--repo <dir>] [goal...]",
		"cart adr list [--status <proposed|approved|implemented>] [--json] [--repo <dir>]",
		"cart adr show [--repo <dir>] <id>",
		"cart adr propose [--harness <name>] [--adr <id>...] [--adr-path <path>] [--repo <dir>] [topic...]",
		"cart adr approve [--commit] [--repo <dir>] <id>",
		"cart adr implement [--commit] [--repo <dir>] <id>",
		"cart adr validate [--repo <dir>]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("usage() missing %q\ngot:\n%s", want, out)
		}
	}
}

func TestRunCmdADR_RoutingAndHelp(t *testing.T) {
	client := &fakeCartClient{}

	var stdout, stderr bytes.Buffer
	if code := runCmdADR(context.Background(), client, nil, &stdout, &stderr); code != 2 {
		t.Fatalf("empty args exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "cart adr list") {
		t.Errorf("expected adr usage on stderr, got: %q", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCmdADR(context.Background(), client, []string{"--help"}, &stdout, &stderr); code != 0 {
		t.Fatalf("--help exit code = %d, want 0", code)
	}
	if !strings.Contains(stdout.String(), "cart adr propose") {
		t.Errorf("expected adr usage on stdout, got: %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := runCmdADR(context.Background(), client, []string{"bogus"}, &stdout, &stderr); code != 2 {
		t.Fatalf("unknown subcommand exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), `unknown adr subcommand "bogus"`) {
		t.Errorf("unexpected stderr: %q", stderr.String())
	}
}

func TestRunCmdADRList_TableAndStatusFilter(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	repoDir := t.TempDir()

	client := &fakeCartClient{
		listADRsResp: &cartv1.ListADRsResponse{
			Adrs: []*cartv1.ADRInfo{
				{
					Id:     "2026-12-17-embedded-nats",
					Path:   "docs/adr/2026-12-17-embedded-nats.md",
					Title:  "Use Embedded NATS JetStream",
					Status: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED,
					Date:   "2026-12-17",
				},
				{
					Id:     "2026-12-18-adr-support",
					Path:   "docs/adr/2026-12-18-adr-support.md",
					Title:  "ADR Support",
					Status: cartv1.ADRStatus_ADR_STATUS_APPROVED,
					Date:   "2026-12-18",
				},
			},
		},
	}

	var stdout, stderr bytes.Buffer
	code := runCmdADR(context.Background(), client, []string{"list", "--status", "APPROVED", "--repo", repoDir}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("expected empty stderr, got: %q", stderr.String())
	}
	if len(client.listADRsReqs) != 1 {
		t.Fatalf("expected 1 ListADRs call, got %d", len(client.listADRsReqs))
	}
	req := client.listADRsReqs[0]
	if req.GetRepoDir() != repoDir || req.GetStatusFilter() != cartv1.ADRStatus_ADR_STATUS_APPROVED {
		t.Errorf("unexpected ListADRsRequest: %+v", req)
	}

	lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected header + 2 rows, got %d lines:\n%s", len(lines), stdout.String())
	}
	for _, col := range []string{"ID", "STATUS", "DATE", "TITLE", "PATH"} {
		if !strings.Contains(lines[0], col) {
			t.Errorf("header line missing column %q: %q", col, lines[0])
		}
	}
	if !strings.Contains(lines[1], "2026-12-17-embedded-nats") || !strings.Contains(lines[1], "implemented") || !strings.Contains(lines[1], "docs/adr/2026-12-17-embedded-nats.md") {
		t.Errorf("unexpected first row: %q", lines[1])
	}
	if !strings.Contains(lines[2], "2026-12-18-adr-support") || !strings.Contains(lines[2], "approved") || !strings.Contains(lines[2], "ADR Support") {
		t.Errorf("unexpected second row: %q", lines[2])
	}
}

func TestRunCmdADRList_JSONAndValidationErrors(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	repoDir := t.TempDir()

	client := &fakeCartClient{
		listADRsResp: &cartv1.ListADRsResponse{
			Adrs: []*cartv1.ADRInfo{
				{
					Id:         "2026-12-17-use-nats",
					Path:       "docs/adr/2026-12-17-use-nats.md",
					Title:      "Use NATS",
					Status:     cartv1.ADRStatus_ADR_STATUS_APPROVED,
					Date:       "2026-12-17",
					ApprovedAt: "2026-12-17T12:00:00Z",
				},
			},
			ValidationErrors: []*cartv1.ADRValidationError{
				{Path: "docs/adr/bad.md", Message: "invalid filename"},
			},
		},
	}

	var stdout, stderr bytes.Buffer
	code := runCmdADR(context.Background(), client, []string{"list", "--json", "--repo", repoDir}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1 when validation_errors non-empty", code)
	}
	if !strings.Contains(stderr.String(), "docs/adr/bad.md: invalid filename") {
		t.Errorf("expected validation error on stderr, got: %q", stderr.String())
	}

	var decoded []adrJSONRecord
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatalf("failed to unmarshal --json output: %v\noutput:\n%s", err, stdout.String())
	}
	if len(decoded) != 1 {
		t.Fatalf("expected 1 JSON record, got %d", len(decoded))
	}
	if decoded[0].ID != "2026-12-17-use-nats" || decoded[0].Status != "approved" || decoded[0].ApprovedAt != "2026-12-17T12:00:00Z" {
		t.Errorf("unexpected JSON record: %+v", decoded[0])
	}
}

func TestRunCmdADRList_InvalidStatusAndEmptyJSON(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	repoDir := t.TempDir()
	client := &fakeCartClient{
		listADRsResp: &cartv1.ListADRsResponse{},
	}

	var stdout, stderr bytes.Buffer
	code := runCmdADR(context.Background(), client, []string{"list", "--status", "rejected", "--repo", repoDir}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("expected non-zero exit code for invalid --status")
	}
	if len(client.listADRsReqs) != 0 {
		t.Fatalf("expected 0 RPC calls on invalid --status, got %d", len(client.listADRsReqs))
	}

	stdout.Reset()
	stderr.Reset()
	code = runCmdADR(context.Background(), client, []string{"list", "--json", "--repo", repoDir}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "[]" {
		t.Errorf("expected empty JSON array [], got: %q", stdout.String())
	}
}

func TestRunCmdADRShow(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	repoDir := t.TempDir()
	rawMD := "---\ntitle: Use Embedded NATS\nstatus: implemented\ndate: 2026-12-17\n---\n\n# Use Embedded NATS\n"

	client := &fakeCartClient{
		getADRResp: &cartv1.GetADRResponse{
			Info:    &cartv1.ADRInfo{Id: "2026-12-17-use-nats"},
			Content: rawMD,
		},
	}

	var stdout, stderr bytes.Buffer
	code := runCmdADR(context.Background(), client, []string{"show", "--repo", repoDir, "2026-12-17-use-nats"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
	}
	if stdout.String() != rawMD {
		t.Errorf("stdout = %q, want %q", stdout.String(), rawMD)
	}
	if stderr.Len() != 0 {
		t.Errorf("expected empty stderr, got: %q", stderr.String())
	}
	if len(client.getADRReqs) != 1 || client.getADRReqs[0].GetRepoDir() != repoDir || client.getADRReqs[0].GetId() != "2026-12-17-use-nats" {
		t.Errorf("unexpected GetADRRequest: %+v", client.getADRReqs)
	}

	// Missing <id> exits non-zero without calling RPC.
	stdout.Reset()
	stderr.Reset()
	if code := runCmdADR(context.Background(), client, []string{"show", "--repo", repoDir}, &stdout, &stderr); code == 0 {
		t.Fatalf("expected non-zero exit code when <id> missing")
	}

	// RPC error exits 1.
	client.getADRErr = errors.New("not found")
	stdout.Reset()
	stderr.Reset()
	if code := runCmdADR(context.Background(), client, []string{"show", "--repo", repoDir, "2026-12-17-missing"}, &stdout, &stderr); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "error: get ADR: not found") {
		t.Errorf("unexpected stderr: %q", stderr.String())
	}
}

func TestRunCmdADRApproveAndImplement(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	repoDir := t.TempDir()

	const wantReminder = "Note: updated in working tree; commit it or pass --include-dirty to 'cart run' so HEAD reflects the approved status."

	tests := []struct {
		name           string
		args           []string
		wantTarget     cartv1.ADRStatus
		wantCommit     bool
		resp           *cartv1.TransitionADRResponse
		wantInStdout   []string
		wantNoReminder bool
	}{
		{
			name:       "approve without commit prints working-tree reminder",
			args:       []string{"approve", "--repo", repoDir, "2026-12-17-my-adr"},
			wantTarget: cartv1.ADRStatus_ADR_STATUS_APPROVED,
			wantCommit: false,
			resp: &cartv1.TransitionADRResponse{
				Info:   &cartv1.ADRInfo{Id: "2026-12-17-my-adr", Status: cartv1.ADRStatus_ADR_STATUS_APPROVED},
				Detail: "updated docs/adr/2026-12-17-my-adr.md to approved in working tree",
			},
			wantInStdout: []string{
				"updated docs/adr/2026-12-17-my-adr.md to approved in working tree",
				wantReminder,
			},
		},
		{
			name:       "approve with commit omits working-tree reminder",
			args:       []string{"approve", "--commit", "--repo", repoDir, "2026-12-17-my-adr"},
			wantTarget: cartv1.ADRStatus_ADR_STATUS_APPROVED,
			wantCommit: true,
			resp: &cartv1.TransitionADRResponse{
				Info:      &cartv1.ADRInfo{Id: "2026-12-17-my-adr", Status: cartv1.ADRStatus_ADR_STATUS_APPROVED},
				Committed: true,
				CommitSha: "abc1234",
				Detail:    "updated docs/adr/2026-12-17-my-adr.md to approved and committed abc1234",
			},
			wantInStdout: []string{
				"updated docs/adr/2026-12-17-my-adr.md to approved and committed abc1234",
			},
			wantNoReminder: true,
		},
		{
			name:       "implement without commit prints same working-tree reminder",
			args:       []string{"implement", "--repo", repoDir, "2026-12-17-my-adr"},
			wantTarget: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED,
			wantCommit: false,
			resp: &cartv1.TransitionADRResponse{
				Info: &cartv1.ADRInfo{Id: "2026-12-17-my-adr", Status: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED},
			},
			wantInStdout: []string{
				"2026-12-17-my-adr: implemented",
				wantReminder,
			},
		},
		{
			name:       "implement with commit omits working-tree reminder",
			args:       []string{"implement", "--commit", "--repo", repoDir, "2026-12-17-my-adr"},
			wantTarget: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED,
			wantCommit: true,
			resp: &cartv1.TransitionADRResponse{
				Info:      &cartv1.ADRInfo{Id: "2026-12-17-my-adr", Status: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED},
				Committed: true,
				CommitSha: "def5678",
			},
			wantInStdout: []string{
				"2026-12-17-my-adr: implemented (committed def5678)",
			},
			wantNoReminder: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeCartClient{transitionADRResp: tc.resp}
			var stdout, stderr bytes.Buffer
			code := runCmdADR(context.Background(), client, tc.args, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
			}
			if stderr.Len() != 0 {
				t.Errorf("expected empty stderr, got: %q", stderr.String())
			}
			if len(client.transitionADRReqs) != 1 {
				t.Fatalf("expected 1 TransitionADR call, got %d", len(client.transitionADRReqs))
			}
			req := client.transitionADRReqs[0]
			if req.GetRepoDir() != repoDir || req.GetId() != "2026-12-17-my-adr" || req.GetTargetStatus() != tc.wantTarget || req.GetCommit() != tc.wantCommit {
				t.Errorf("unexpected TransitionADRRequest: %+v", req)
			}
			for _, want := range tc.wantInStdout {
				if !strings.Contains(stdout.String(), want) {
					t.Errorf("stdout missing %q; got:\n%s", want, stdout.String())
				}
			}
			if tc.wantNoReminder && strings.Contains(stdout.String(), wantReminder) {
				t.Errorf("expected no working-tree reminder when --commit is true; got:\n%s", stdout.String())
			}
		})
	}

	// RPC error propagates exit code 1.
	client := &fakeCartClient{transitionADRErr: errors.New("cannot transition proposed to implemented")}
	var stdout, stderr bytes.Buffer
	code := runCmdADR(context.Background(), client, []string{"implement", "--repo", repoDir, "2026-12-17-my-adr"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "error: implement ADR: cannot transition proposed to implemented") {
		t.Errorf("unexpected stderr: %q", stderr.String())
	}
}

func TestRunCmdADRValidate(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	repoDir := t.TempDir()

	// Valid ADRs -> exit 0 and "OK: N ADRs validated".
	client := &fakeCartClient{
		validateADRsResp: &cartv1.ValidateADRsResponse{
			Valid: true,
			Adrs: []*cartv1.ADRInfo{
				{Id: "2026-12-17-one"},
				{Id: "2026-12-17-two"},
			},
		},
	}
	var stdout, stderr bytes.Buffer
	code := runCmdADR(context.Background(), client, []string{"validate", "--repo", repoDir}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
	}
	if stdout.String() != "OK: 2 ADRs validated\n" {
		t.Errorf("stdout = %q, want %q", stdout.String(), "OK: 2 ADRs validated\n")
	}
	if stderr.Len() != 0 {
		t.Errorf("expected empty stderr, got: %q", stderr.String())
	}
	if len(client.validateADRsReqs) != 1 || client.validateADRsReqs[0].GetRepoDir() != repoDir {
		t.Errorf("unexpected ValidateADRsRequests: %+v", client.validateADRsReqs)
	}

	// Invalid ADRs -> exit 1 and "<path>: <message>" per error.
	client.validateADRsResp = &cartv1.ValidateADRsResponse{
		Valid: false,
		Errors: []*cartv1.ADRValidationError{
			{Path: "docs/adr/bad.md", Message: "invalid filename"},
			{Path: "docs/adr/2026-12-17-broken.md", Message: "missing status"},
		},
	}
	stdout.Reset()
	stderr.Reset()
	code = runCmdADR(context.Background(), client, []string{"validate", "--repo", repoDir}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if stdout.Len() != 0 {
		t.Errorf("expected empty stdout on invalid ADRs, got: %q", stdout.String())
	}
	wantErr := "docs/adr/bad.md: invalid filename\ndocs/adr/2026-12-17-broken.md: missing status\n"
	if stderr.String() != wantErr {
		t.Errorf("stderr = %q, want %q", stderr.String(), wantErr)
	}

	// RPC error -> exit 1.
	client.validateADRsErr = errors.New("daemon unavailable")
	stdout.Reset()
	stderr.Reset()
	if code := runCmdADR(context.Background(), client, []string{"validate", "--repo", repoDir}, &stdout, &stderr); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
}

func TestRepeatableADRFlagParsing(t *testing.T) {
	var stderr bytes.Buffer

	opts, code, ok := parseAnalyzeArgs([]string{
		"--adr", "2026-12-17-first",
		"--adr", " docs/adr/2026-12-18-second.md ",
		"--spec", "docs/cart/spec.md",
		"--harness", "claude",
		"design", "auth",
	}, &stderr)
	if !ok || code != 0 {
		t.Fatalf("parseAnalyzeArgs failed: ok=%v code=%d stderr=%q", ok, code, stderr.String())
	}
	wantADRs := []string{"2026-12-17-first", "docs/adr/2026-12-18-second.md"}
	if !reflect.DeepEqual(opts.adrIDs, wantADRs) {
		t.Errorf("adrIDs = %v, want %v", opts.adrIDs, wantADRs)
	}
	if opts.prompt != "design auth" || opts.specPath != "docs/cart/spec.md" || opts.harness != "claude" {
		t.Errorf("unexpected analyzeOptions: %+v", opts)
	}

	// Empty --adr value is rejected.
	stderr.Reset()
	if _, code, ok := parseAnalyzeArgs([]string{"--adr", "   "}, &stderr); ok || code != 2 {
		t.Fatalf("expected parse error for blank --adr, got ok=%v code=%d", ok, code)
	}

	// --help exits cleanly without error.
	stderr.Reset()
	if _, code, ok := parseADRProposeArgs([]string{"--help"}, &stderr); ok || code != 0 {
		t.Fatalf("expected help handled cleanly, got ok=%v code=%d", ok, code)
	}
	if !strings.Contains(stderr.String(), "--adr") || !strings.Contains(stderr.String(), "--adr-path") {
		t.Errorf("expected adr propose usage to mention --adr and --adr-path, got:\n%s", stderr.String())
	}
}

func TestStartPTYWiring_AnalyzePlanAndADRPropose(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	repoDir := t.TempDir()

	// 1. cart analyze forwards PTY_KIND_ANALYSIS and repeatable AdrIds.
	t.Run("analyze", func(t *testing.T) {
		client := &fakeCartClient{
			doctorResp: &cartv1.DoctorResponse{
				Harnesses: []*cartv1.HarnessStatus{
					{Name: "mock", Ready: true},
					{Name: "codex", Ready: true},
				},
			},
			startPTYResp: &cartv1.StartPTYResponse{SessionId: "sess-analyze"},
		}
		var stderr bytes.Buffer
		opts, code, ok := parseAnalyzeArgs([]string{
			"--spec", "docs/cart/2026-12-18-demo-spec.md",
			"--adr", "2026-12-17-alpha",
			"--adr", "2026-12-18-beta",
			"--repo", repoDir,
			"build", "feature",
		}, &stderr)
		if !ok || code != 0 {
			t.Fatalf("parseAnalyzeArgs failed: ok=%v code=%d stderr=%q", ok, code, stderr.String())
		}
		sessID, gotRepo, gotSpec, err := startAnalyzePTY(context.Background(), client, opts, 40, 120, &stderr)
		if err != nil {
			t.Fatalf("startAnalyzePTY error: %v", err)
		}
		if sessID != "sess-analyze" || gotRepo != repoDir || gotSpec != "docs/cart/2026-12-18-demo-spec.md" {
			t.Fatalf("unexpected return values: sessID=%q repo=%q spec=%q", sessID, gotRepo, gotSpec)
		}
		if len(client.startPTYReqs) != 1 {
			t.Fatalf("expected 1 StartPTY call, got %d", len(client.startPTYReqs))
		}
		req := client.startPTYReqs[0]
		if req.GetKind() != cartv1.PTYKind_PTY_KIND_ANALYSIS ||
			req.GetHarness() != "codex" ||
			req.GetRepoDir() != repoDir ||
			req.GetRows() != 40 ||
			req.GetCols() != 120 ||
			req.GetPrompt() != "build feature" ||
			req.GetSpecPath() != "docs/cart/2026-12-18-demo-spec.md" ||
			!reflect.DeepEqual(req.GetAdrIds(), []string{"2026-12-17-alpha", "2026-12-18-beta"}) {
			t.Errorf("unexpected StartPTYRequest for analyze: %+v", req)
		}
	})

	// 2. cart plan forwards PTY_KIND_PLANNING, PlanPath, SpecPath, and repeatable AdrIds.
	t.Run("plan", func(t *testing.T) {
		client := &fakeCartClient{
			startPTYResp: &cartv1.StartPTYResponse{SessionId: "sess-plan"},
		}
		var stderr bytes.Buffer
		opts, code, ok := parsePlanArgs([]string{
			"--harness", "claude",
			"--plan", "custom.star",
			"--spec", "docs/cart/spec.md",
			"--adr", "2026-12-17-one",
			"--adr", "docs/adr/2026-12-18-two.md",
			"--repo", repoDir,
			"wire", "plan",
		}, &stderr)
		if !ok || code != 0 {
			t.Fatalf("parsePlanArgs failed: ok=%v code=%d stderr=%q", ok, code, stderr.String())
		}
		sessID, err := startPlanPTY(context.Background(), client, opts, 30, 100, &stderr)
		if err != nil {
			t.Fatalf("startPlanPTY error: %v", err)
		}
		if sessID != "sess-plan" {
			t.Fatalf("sessionID = %q, want %q", sessID, "sess-plan")
		}
		if len(client.startPTYReqs) != 1 {
			t.Fatalf("expected 1 StartPTY call, got %d", len(client.startPTYReqs))
		}
		req := client.startPTYReqs[0]
		if req.GetKind() != cartv1.PTYKind_PTY_KIND_PLANNING ||
			req.GetHarness() != "claude" ||
			req.GetRepoDir() != repoDir ||
			req.GetPlanPath() != "custom.star" ||
			req.GetSpecPath() != "docs/cart/spec.md" ||
			req.GetPrompt() != "wire plan" ||
			!reflect.DeepEqual(req.GetAdrIds(), []string{"2026-12-17-one", "docs/adr/2026-12-18-two.md"}) {
			t.Errorf("unexpected StartPTYRequest for plan: %+v", req)
		}
	})

	// 3. cart adr propose forwards PTY_KIND_ADR_PROPOSE, AdrIds, and AdrPath.
	t.Run("adr propose", func(t *testing.T) {
		client := &fakeCartClient{
			doctorResp: &cartv1.DoctorResponse{
				Harnesses: []*cartv1.HarnessStatus{
					{Name: "mock", Ready: true},
					{Name: "agy", Ready: true},
				},
			},
			startPTYResp: &cartv1.StartPTYResponse{SessionId: "sess-adr"},
		}
		var stderr bytes.Buffer
		opts, code, ok := parseADRProposeArgs([]string{
			"--adr", "2026-12-17-base",
			"--adr", "2026-12-18-extra",
			"--adr-path", "docs/adr/2026-12-18-custom-topic.md",
			"--repo", repoDir,
			"adopt", "sqlite",
		}, &stderr)
		if !ok || code != 0 {
			t.Fatalf("parseADRProposeArgs failed: ok=%v code=%d stderr=%q", ok, code, stderr.String())
		}
		sessID, err := startADRProposePTY(context.Background(), client, opts, 24, 80, &stderr)
		if err != nil {
			t.Fatalf("startADRProposePTY error: %v", err)
		}
		if sessID != "sess-adr" {
			t.Fatalf("sessionID = %q, want %q", sessID, "sess-adr")
		}
		if len(client.startPTYReqs) != 1 {
			t.Fatalf("expected 1 StartPTY call, got %d", len(client.startPTYReqs))
		}
		req := client.startPTYReqs[0]
		if req.GetKind() != cartv1.PTYKind_PTY_KIND_ADR_PROPOSE ||
			req.GetHarness() != "agy" ||
			req.GetRepoDir() != repoDir ||
			req.GetRows() != 24 ||
			req.GetCols() != 80 ||
			req.GetPrompt() != "adopt sqlite" ||
			req.GetAdrPath() != "docs/adr/2026-12-18-custom-topic.md" ||
			!reflect.DeepEqual(req.GetAdrIds(), []string{"2026-12-17-base", "2026-12-18-extra"}) {
			t.Errorf("unexpected StartPTYRequest for adr propose: %+v", req)
		}
	})

	// 4. cart adr propose with --harness shell and omitted --adr-path leaves AdrPath empty for server generation.
	t.Run("adr propose shell default path", func(t *testing.T) {
		client := &fakeCartClient{
			startPTYResp: &cartv1.StartPTYResponse{SessionId: "sess-shell"},
		}
		var stderr bytes.Buffer
		opts, code, ok := parseADRProposeArgs([]string{"--harness", "shell", "--repo", repoDir, "caching"}, &stderr)
		if !ok || code != 0 {
			t.Fatalf("parseADRProposeArgs failed: ok=%v code=%d stderr=%q", ok, code, stderr.String())
		}
		if _, err := startADRProposePTY(context.Background(), client, opts, 24, 80, &stderr); err != nil {
			t.Fatalf("startADRProposePTY error: %v", err)
		}
		req := client.startPTYReqs[0]
		if req.GetKind() != cartv1.PTYKind_PTY_KIND_ADR_PROPOSE || req.GetHarness() != "" || req.GetAdrPath() != "" || len(req.GetAdrIds()) != 0 {
			t.Errorf("unexpected StartPTYRequest: %+v", req)
		}
		if len(client.doctorReqs) != 0 {
			t.Errorf("expected 0 Doctor calls when --harness shell specified, got %d", len(client.doctorReqs))
		}
	})
}

func TestUnwrapRPCError(t *testing.T) {
	if got := unwrapRPCError(nil); got != "" {
		t.Fatalf("unwrapRPCError(nil) = %q, want empty", got)
	}

	grpcErr := status.Error(codes.InvalidArgument, "starlark eval plan.star: plan.star:534:26: keyword argument may not follow *args")
	if got := unwrapRPCError(grpcErr); got != "starlark eval plan.star: plan.star:534:26: keyword argument may not follow *args" {
		t.Errorf("unwrapRPCError(InvalidArgument) = %q", got)
	}
	if strings.Contains(unwrapRPCError(grpcErr), "rpc error: code =") {
		t.Errorf("unwrapRPCError did not strip gRPC prefix: %q", unwrapRPCError(grpcErr))
	}

	blankMsgErr := status.Error(codes.Internal, "   ")
	if got := unwrapRPCError(blankMsgErr); got != blankMsgErr.Error() {
		t.Errorf("unwrapRPCError(blank message) = %q, want %q", got, blankMsgErr.Error())
	}

	plainErr := errors.New("plain failure")
	if got := unwrapRPCError(plainErr); got != "plain failure" {
		t.Errorf("unwrapRPCError(plainErr) = %q, want %q", got, "plain failure")
	}
}

func TestRunCmdEval_UnwrapsGRPCErrorAndPrintsPreview(t *testing.T) {
	planPath, src := writeTempPlanFile(t)

	t.Run("valid plan prints preview", func(t *testing.T) {
		client := &fakeCartClient{
			evalResp: &cartv1.EvalPlanResponse{
				Graph:   &cartv1.GraphIR{Digest: "sha256:abc"},
				Preview: "Graph digest: sha256:abc\n",
			},
		}
		var stdout, stderr bytes.Buffer
		code := runCmdEval(context.Background(), client, []string{planPath}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		if stdout.String() != "Graph digest: sha256:abc\n" {
			t.Errorf("stdout = %q, want preview", stdout.String())
		}
		if stderr.Len() != 0 {
			t.Errorf("expected empty stderr, got %q", stderr.String())
		}
		if len(client.evalReqs) != 1 || client.evalReqs[0].GetFilename() != "plan.star" || !bytes.Equal(client.evalReqs[0].GetSource(), src) {
			t.Errorf("unexpected EvalPlanRequest: %+v", client.evalReqs)
		}
	})

	t.Run("gRPC InvalidArgument error is unwrapped cleanly", func(t *testing.T) {
		client := &fakeCartClient{
			evalErr: status.Error(codes.InvalidArgument, "starlark eval plan.star: plan.star:10:5: keyword argument may not follow *args"),
		}
		var stdout, stderr bytes.Buffer
		code := runCmdEval(context.Background(), client, []string{planPath}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if stdout.Len() != 0 {
			t.Errorf("expected empty stdout, got %q", stdout.String())
		}
		want := "error: eval failed: starlark eval plan.star: plan.star:10:5: keyword argument may not follow *args\n"
		if stderr.String() != want {
			t.Errorf("stderr = %q, want %q", stderr.String(), want)
		}
		if strings.Contains(stderr.String(), "rpc error: code =") {
			t.Errorf("stderr should not contain raw gRPC prefix: %q", stderr.String())
		}
	})

	t.Run("missing file returns 1 without RPC", func(t *testing.T) {
		client := &fakeCartClient{}
		var stdout, stderr bytes.Buffer
		code := runCmdEval(context.Background(), client, []string{filepath.Join(t.TempDir(), "nope.star")}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "read plan:") {
			t.Errorf("unexpected stderr: %q", stderr.String())
		}
		if len(client.evalReqs) != 0 {
			t.Errorf("expected 0 EvalPlan calls, got %d", len(client.evalReqs))
		}
	})
}

func TestPostPlanEvalCheck_ValidPlan(t *testing.T) {
	t.Setenv("CART_REMOTE", "")

	t.Run("relative plan path", func(t *testing.T) {
		repoDir := t.TempDir()
		relPlan := filepath.Join("plans", "custom.star")
		absPlan := filepath.Join(repoDir, relPlan)
		if err := os.MkdirAll(filepath.Dir(absPlan), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		src := []byte("def plan(root):\n    return root\n")
		if err := os.WriteFile(absPlan, src, 0o644); err != nil {
			t.Fatalf("write plan: %v", err)
		}

		client := &fakeCartClient{
			evalResp: &cartv1.EvalPlanResponse{
				Graph: &cartv1.GraphIR{
					Digest: "sha256:1234abcd",
					Nodes: []*cartv1.NodeSpec{
						{Id: "root"},
						{Id: "step-1"},
					},
				},
			},
		}
		var stdout, stderr bytes.Buffer
		code := postPlanEvalCheck(context.Background(), client, repoDir, relPlan, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Errorf("expected empty stderr, got %q", stderr.String())
		}
		for _, want := range []string{"sha256:1234abcd", "2", "cart run --approve " + relPlan} {
			if !strings.Contains(stdout.String(), want) {
				t.Errorf("stdout missing %q; got:\n%s", want, stdout.String())
			}
		}
		if len(client.evalReqs) != 1 || client.evalReqs[0].GetFilename() != "custom.star" || !bytes.Equal(client.evalReqs[0].GetSource(), src) {
			t.Errorf("unexpected EvalPlanRequest: %+v", client.evalReqs)
		}
	})

	t.Run("blank plan path defaults to plan.star", func(t *testing.T) {
		repoDir := t.TempDir()
		src := []byte("def plan(root):\n    return root\n")
		if err := os.WriteFile(filepath.Join(repoDir, "plan.star"), src, 0o644); err != nil {
			t.Fatalf("write plan: %v", err)
		}

		client := &fakeCartClient{
			evalResp: &cartv1.EvalPlanResponse{
				Graph: &cartv1.GraphIR{
					Digest: "sha256:defaultdigest",
					Nodes:  []*cartv1.NodeSpec{{Id: "root"}},
				},
			},
		}
		var stdout, stderr bytes.Buffer
		code := postPlanEvalCheck(context.Background(), client, repoDir, "   ", &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		for _, want := range []string{"sha256:defaultdigest", "1", "cart run --approve plan.star"} {
			if !strings.Contains(stdout.String(), want) {
				t.Errorf("stdout missing %q; got:\n%s", want, stdout.String())
			}
		}
		if len(client.evalReqs) != 1 || client.evalReqs[0].GetFilename() != "plan.star" {
			t.Errorf("unexpected EvalPlanRequest: %+v", client.evalReqs)
		}
	})

	t.Run("absolute plan path used as-is", func(t *testing.T) {
		repoDir := t.TempDir()
		absPlan, src := writeTempPlanFile(t)

		client := &fakeCartClient{
			evalResp: &cartv1.EvalPlanResponse{
				Graph: &cartv1.GraphIR{
					Digest: "sha256:absdigest",
					Nodes:  []*cartv1.NodeSpec{{Id: "root"}, {Id: "n1"}, {Id: "n2"}},
				},
			},
		}
		var stdout, stderr bytes.Buffer
		code := postPlanEvalCheck(context.Background(), client, repoDir, absPlan, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		for _, want := range []string{"sha256:absdigest", "3", "cart run --approve " + absPlan} {
			if !strings.Contains(stdout.String(), want) {
				t.Errorf("stdout missing %q; got:\n%s", want, stdout.String())
			}
		}
		if len(client.evalReqs) != 1 || client.evalReqs[0].GetFilename() != filepath.Base(absPlan) || !bytes.Equal(client.evalReqs[0].GetSource(), src) {
			t.Errorf("unexpected EvalPlanRequest: %+v", client.evalReqs)
		}
	})
}

func TestPostPlanEvalCheck_MissingOrUnreadableFile(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	repoDir := t.TempDir()
	client := &fakeCartClient{}

	var stdout, stderr bytes.Buffer
	code := postPlanEvalCheck(context.Background(), client, repoDir, "plan.star", &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if stdout.Len() != 0 {
		t.Errorf("expected empty stdout, got %q", stdout.String())
	}
	for _, want := range []string{"plan evaluation failed:", "cart plan", "cart eval plan.star"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr missing %q; got:\n%s", want, stderr.String())
		}
	}
	if len(client.evalReqs) != 0 {
		t.Errorf("expected 0 EvalPlan calls for missing file, got %d", len(client.evalReqs))
	}

	// Directory instead of file is unreadable.
	dirAsPlan := filepath.Join(repoDir, "adir")
	if err := os.MkdirAll(dirAsPlan, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = postPlanEvalCheck(context.Background(), client, repoDir, "adir", &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code for directory = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "plan evaluation failed:") {
		t.Errorf("unexpected stderr for directory: %q", stderr.String())
	}
	if len(client.evalReqs) != 0 {
		t.Errorf("expected 0 EvalPlan calls for directory, got %d", len(client.evalReqs))
	}
}

func TestPostPlanEvalCheck_InvalidPlanUnwrapsGRPCError(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "plan.star"), []byte("bad("), 0o644); err != nil {
		t.Fatalf("write plan: %v", err)
	}

	client := &fakeCartClient{
		evalErr: status.Error(codes.InvalidArgument, "starlark eval plan.star: plan.star:534:26: keyword argument may not follow *args"),
	}
	var stdout, stderr bytes.Buffer
	code := postPlanEvalCheck(context.Background(), client, repoDir, "plan.star", &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if stdout.Len() != 0 {
		t.Errorf("expected empty stdout, got %q", stdout.String())
	}
	got := stderr.String()
	for _, want := range []string{
		"plan evaluation failed:\nstarlark eval plan.star: plan.star:534:26: keyword argument may not follow *args\n",
		"Fix plan.star and verify with 'cart eval plan.star', or re-run 'cart plan'.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("stderr missing %q; got:\n%s", want, got)
		}
	}
	if strings.Contains(got, "rpc error: code =") {
		t.Errorf("stderr should not contain raw gRPC error prefix; got:\n%s", got)
	}
}

func TestPostPlanEvalCheck_SkipsWhenCartRemoteSet(t *testing.T) {
	t.Setenv("CART_REMOTE", "127.0.0.1:9443")
	client := &fakeCartClient{
		evalErr: status.Error(codes.InvalidArgument, "should not be called"),
	}
	var stdout, stderr bytes.Buffer
	code := postPlanEvalCheck(context.Background(), client, t.TempDir(), "nonexistent.star", &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 when CART_REMOTE is set", code)
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Errorf("expected empty stdout/stderr when skipped, got stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if len(client.evalReqs) != 0 {
		t.Errorf("expected 0 EvalPlan calls when CART_REMOTE is set, got %d", len(client.evalReqs))
	}
}

func TestUsageDocumentsTwoModeAndSingleTaskCommands(t *testing.T) {
	var buf bytes.Buffer
	writeUsage(&buf)
	out := buf.String()
	for _, want := range []string{
		"cart run [--approve] [--revalidate] [--include-dirty] [--repo <dir>] <plan.star>",
		"cart run --goal <text> --executor <harness> --oracle <cmd>...",
		"--oracle-network",
		"--mode <isolated|unisolated>",
		"--image <ref>",
		"cart login [--isolated|--unisolated] [--image <ref>] [--port <port>...] <harness>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("usage() missing %q\ngot:\n%s", want, out)
		}
	}
}

func TestRunCmdRun_MutualExclusivityAndValidation(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	planPath, _ := writeTempPlanFile(t)

	const wantMutualExcl = "error: <plan.star> cannot be combined with single-task flags (--goal, --input, --allow-write, --executor, --oracle, --oracle-network, --adr, --retries, --mode, --image); edit plan.star to change node modes or images"

	mixCases := []struct {
		name string
		args []string
	}{
		{"goal", []string{"--goal", "fix bug", planPath}},
		{"input", []string{"--input", "README.md", planPath}},
		{"allow-write", []string{"--allow-write", "README.md", planPath}},
		{"executor", []string{"--executor", "mock", planPath}},
		{"oracle", []string{"--oracle", "true", planPath}},
		{"oracle-network true", []string{"--oracle-network", planPath}},
		{"oracle-network explicit false", []string{"--oracle-network=false", planPath}},
		{"adr", []string{"--adr", "2026-12-19-agent-isolated-run", planPath}},
		{"retries zero explicitly passed", []string{"--retries", "0", planPath}},
		{"mode", []string{"--mode", "unisolated", planPath}},
		{"image", []string{"--image", "cart-sandbox:local", planPath}},
	}
	for _, tc := range mixCases {
		t.Run("mix plan.star with "+tc.name, func(t *testing.T) {
			client := &fakeCartClient{}
			var stdout, stderr bytes.Buffer
			code := runCmdRun(context.Background(), client, tc.args, &stdout, &stderr)
			if code != 2 {
				t.Fatalf("exit code = %d, want 2; stderr=%q", code, stderr.String())
			}
			if strings.TrimSpace(stderr.String()) != wantMutualExcl {
				t.Errorf("stderr = %q, want %q", strings.TrimSpace(stderr.String()), wantMutualExcl)
			}
			if len(client.evalReqs) != 0 || len(client.synthReqs) != 0 || len(client.preflightReqs) != 0 || len(client.startReqs) != 0 {
				t.Errorf("expected 0 RPC calls on mutual exclusivity violation")
			}
		})
	}

	t.Run("too many positional args", func(t *testing.T) {
		client := &fakeCartClient{}
		var stdout, stderr bytes.Buffer
		code := runCmdRun(context.Background(), client, []string{planPath, planPath}, &stdout, &stderr)
		if code != 2 {
			t.Fatalf("exit code = %d, want 2; stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "at most one <plan.star>") {
			t.Errorf("unexpected stderr: %q", stderr.String())
		}
	})

	t.Run("no plan and no single-task flags", func(t *testing.T) {
		client := &fakeCartClient{}
		var stdout, stderr bytes.Buffer
		code := runCmdRun(context.Background(), client, []string{"--approve"}, &stdout, &stderr)
		if code != 2 {
			t.Fatalf("exit code = %d, want 2; stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "<plan.star>") || !strings.Contains(stderr.String(), "--goal <text>") {
			t.Errorf("expected usage for both forms on stderr, got: %q", stderr.String())
		}
	})

	validationCases := []struct {
		name     string
		args     []string
		wantText []string
	}{
		{
			name:     "missing goal",
			args:     []string{"--executor", "claude", "--oracle", "go test ./..."},
			wantText: []string{"--goal"},
		},
		{
			name:     "missing executor",
			args:     []string{"--goal", "fix bug", "--oracle", "go test ./..."},
			wantText: []string{"--executor"},
		},
		{
			name:     "missing oracle",
			args:     []string{"--goal", "fix bug", "--executor", "claude"},
			wantText: []string{"--oracle"},
		},
		{
			name:     "missing all required flags via mode only",
			args:     []string{"--mode", "isolated"},
			wantText: []string{"--goal", "--executor", "--oracle"},
		},
		{
			name:     "negative retries",
			args:     []string{"--goal", "fix", "--executor", "mock", "--oracle", "true", "--retries", "-1"},
			wantText: []string{"--retries"},
		},
		{
			name:     "invalid mode",
			args:     []string{"--goal", "fix", "--executor", "mock", "--oracle", "true", "--mode", "host"},
			wantText: []string{"invalid --mode"},
		},
		{
			name:     "image with unisolated",
			args:     []string{"--goal", "fix", "--executor", "mock", "--oracle", "true", "--mode", "unisolated", "--image", "custom:v1"},
			wantText: []string{"--image", "--mode unisolated"},
		},
		{
			name:     "oracle-network with unisolated",
			args:     []string{"--goal", "fix", "--executor", "mock", "--oracle", "true", "--mode", "unisolated", "--oracle-network"},
			wantText: []string{"--oracle-network", "--mode unisolated"},
		},
	}
	for _, tc := range validationCases {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeCartClient{}
			var stdout, stderr bytes.Buffer
			code := runCmdRun(context.Background(), client, tc.args, &stdout, &stderr)
			if code != 2 {
				t.Fatalf("exit code = %d, want 2; stderr=%q", code, stderr.String())
			}
			for _, w := range tc.wantText {
				if !strings.Contains(stderr.String(), w) {
					t.Errorf("stderr missing %q; got: %q", w, stderr.String())
				}
			}
			if len(client.synthReqs) != 0 {
				t.Errorf("expected 0 SynthesizePlan calls, got %d", len(client.synthReqs))
			}
		})
	}
}

func TestRunCmdRun_PlanModeSandboxWarningsAndErrors(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	planPath, _ := writeTempPlanFile(t)
	repoDir := t.TempDir()

	t.Run("sandbox warnings are non-blocking in plan mode", func(t *testing.T) {
		client := &fakeCartClient{
			evalResp: &cartv1.EvalPlanResponse{
				Graph:   &cartv1.GraphIR{Digest: "sha256:plan1"},
				Preview: "Graph Preview\n",
			},
			preflightResp: &cartv1.PreflightPlanResponse{
				GraphDigest: "sha256:plan1",
				SandboxWarnings: []*cartv1.SandboxIssue{
					{
						NodeId:  "build",
						Kind:    cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_PROFILE_UNINITIALIZED,
						Harness: "claude",
						Detail:  "run 'cart login claude' to authenticate inside the sandbox profile",
					},
				},
			},
		}
		var stdout, stderr bytes.Buffer
		code := runCmdRun(context.Background(), client, []string{"--repo", repoDir, planPath}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "warning: sandbox pre-flight reported 1 warning(s):") ||
			!strings.Contains(stderr.String(), "[build] profile_uninitialized:") {
			t.Errorf("expected sandbox warning on stderr, got: %q", stderr.String())
		}
		if !strings.Contains(stdout.String(), "Plan evaluated. Re-run with --approve to freeze and execute.") {
			t.Errorf("expected preview hint on stdout, got: %q", stdout.String())
		}
	})

	t.Run("sandbox errors fail non-zero and block approve in plan mode", func(t *testing.T) {
		client := &fakeCartClient{
			evalResp: &cartv1.EvalPlanResponse{
				Graph:   &cartv1.GraphIR{Digest: "sha256:plan2"},
				Preview: "Graph Preview\n",
			},
			preflightResp: &cartv1.PreflightPlanResponse{
				GraphDigest: "sha256:plan2",
				SandboxErrors: []*cartv1.SandboxIssue{
					{
						Kind:   cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_RUNTIME_UNAVAILABLE,
						Detail: "no OCI runtime (podman or docker) available",
					},
					{
						NodeId: "build",
						Kind:   cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_IMAGE_MISSING,
						Image:  "cart-sandbox:local",
						Detail: "image cart-sandbox:local not found locally",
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
			t.Fatalf("expected 0 ApproveAndStartRun calls on sandbox_errors, got %d", len(client.startReqs))
		}
		for _, want := range []string{
			"error: sandbox pre-flight validation failed (2 error(s)):",
			"[sandbox] runtime_unavailable: no OCI runtime (podman or docker) available",
			"[build] image_missing: image cart-sandbox:local not found locally",
		} {
			if !strings.Contains(stderr.String(), want) {
				t.Errorf("stderr missing %q; got:\n%s", want, stderr.String())
			}
		}
	})
}

func TestRunCmdRun_SingleTaskFlowAndTimeout(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	repoDir := t.TempDir()
	synthSrc := []byte("def plan(root):\n    return node(id=\"task\", base=root, goal=\"fix\", executor=\"claude\", oracle=cmd(\"go test ./...\"))\n")

	t.Run("preview synthesizes, prints preview, runs preflight, renders sandbox warnings", func(t *testing.T) {
		client := &fakeCartClient{
			synthResp: &cartv1.SynthesizePlanResponse{
				Filename: "synthesized-task.star",
				Source:   synthSrc,
				Graph:    &cartv1.GraphIR{Digest: "sha256:synth123"},
				Preview:  "  [node]  task (after: root) mode=isolated executor=claude\n",
			},
			preflightResp: &cartv1.PreflightPlanResponse{
				GraphDigest: "sha256:synth123",
				SandboxWarnings: []*cartv1.SandboxIssue{
					{
						Kind:   cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_ROOTLESS_DOCKER_UID_WARNING,
						Detail: "prefer rootless Podman",
					},
				},
			},
		}
		var stdout, stderr bytes.Buffer
		code := runCmdRun(context.Background(), client, []string{
			"--goal", "Fix parser edge case",
			"--executor", "claude",
			"--oracle", "go test ./internal/plan/...",
			"--oracle", "go vet ./...",
			"--oracle-network",
			"--input", "cartd/internal/plan/*.go",
			"--input", "README.md",
			"--allow-write", "cartd/internal/plan/glob.go",
			"--adr", "2026-12-19-agent-isolated-run",
			"--retries", "2",
			"--mode", "isolated",
			"--image", "my-go:1.27",
			"--include-dirty",
			"--repo", repoDir,
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		if len(client.synthReqs) != 1 {
			t.Fatalf("expected 1 SynthesizePlan call, got %d", len(client.synthReqs))
		}
		task := client.synthReqs[0].GetTask()
		if task.GetGoal() != "Fix parser edge case" ||
			task.GetExecutor() != "claude" ||
			!reflect.DeepEqual(task.GetOracles(), []string{"go test ./internal/plan/...", "go vet ./..."}) ||
			!task.GetOracleNetwork() ||
			!reflect.DeepEqual(task.GetInputs(), []string{"cartd/internal/plan/*.go", "README.md"}) ||
			!reflect.DeepEqual(task.GetAllowWrite(), []string{"cartd/internal/plan/glob.go"}) ||
			!reflect.DeepEqual(task.GetAdrs(), []string{"2026-12-19-agent-isolated-run"}) ||
			task.GetRetries() != 2 ||
			task.GetMode() != cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED ||
			task.GetImage() != "my-go:1.27" {
			t.Errorf("unexpected SingleTaskSpec: %+v", task)
		}
		if len(client.preflightReqs) != 1 {
			t.Fatalf("expected 1 PreflightPlan call, got %d", len(client.preflightReqs))
		}
		pf := client.preflightReqs[0]
		if pf.GetRepoDir() != repoDir || pf.GetFilename() != "synthesized-task.star" || !bytes.Equal(pf.GetSource(), synthSrc) || !pf.GetIncludeDirty() {
			t.Errorf("unexpected PreflightPlanRequest: %+v", pf)
		}
		if len(client.startReqs) != 0 {
			t.Fatalf("expected 0 ApproveAndStartRun calls without --approve, got %d", len(client.startReqs))
		}
		if !strings.Contains(stdout.String(), "[node]  task (after: root) mode=isolated executor=claude") ||
			!strings.Contains(stdout.String(), "Plan evaluated. Re-run with --approve to freeze and execute.") {
			t.Errorf("unexpected stdout:\n%s", stdout.String())
		}
		if !strings.Contains(stderr.String(), "[sandbox] rootless_docker_uid_warning: prefer rootless Podman") {
			t.Errorf("unexpected stderr:\n%s", stderr.String())
		}
	})

	t.Run("approve starts run with 5-minute RPC timeout and default isolated mode", func(t *testing.T) {
		client := &fakeCartClient{
			synthResp: &cartv1.SynthesizePlanResponse{
				Filename: "synthesized-task.star",
				Source:   synthSrc,
				Graph:    &cartv1.GraphIR{Digest: "sha256:synthapprove"},
				Preview:  "Synthesized Preview\n",
			},
			preflightResp: &cartv1.PreflightPlanResponse{
				GraphDigest: "sha256:synthapprove",
			},
			startResp: &cartv1.ApproveAndStartRunResponse{
				RunId:       "run-single-1",
				GraphDigest: "sha256:synthapprove",
			},
		}
		before := time.Now()
		var stdout, stderr bytes.Buffer
		code := runCmdRun(context.Background(), client, []string{
			"--goal", "Read-only audit",
			"--executor", "mock",
			"--oracle", "true",
			"--approve",
			"--revalidate",
			"--repo", repoDir,
		}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		if len(client.synthReqs) != 1 || client.synthReqs[0].GetTask().GetMode() != cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED {
			t.Fatalf("expected default isolated mode, got %+v", client.synthReqs)
		}
		if len(client.synthReqs[0].GetTask().GetAllowWrite()) != 0 {
			t.Errorf("expected empty allow_write when omitted, got %v", client.synthReqs[0].GetTask().GetAllowWrite())
		}
		if len(client.startReqs) != 1 {
			t.Fatalf("expected 1 ApproveAndStartRun call, got %d", len(client.startReqs))
		}
		sr := client.startReqs[0]
		if sr.GetRepoDir() != repoDir ||
			sr.GetFilename() != "synthesized-task.star" ||
			!bytes.Equal(sr.GetSource(), synthSrc) ||
			sr.GetExpectedDigest() != "sha256:synthapprove" ||
			!sr.GetRevalidate() {
			t.Errorf("unexpected ApproveAndStartRunRequest: %+v", sr)
		}
		deadline, ok := client.startCtxs[0].Deadline()
		if !ok {
			t.Fatalf("expected deadline on ApproveAndStartRun context")
		}
		remaining := deadline.Sub(before)
		if remaining < 4*time.Minute+50*time.Second || remaining > 5*time.Minute+10*time.Second {
			t.Errorf("ApproveAndStartRun timeout = %v, want ~5m", remaining)
		}
		if !strings.Contains(stdout.String(), "run_id=run-single-1\ndigest=sha256:synthapprove\n") {
			t.Errorf("unexpected stdout:\n%s", stdout.String())
		}
	})

	t.Run("single-task blocks on missing_inputs or sandbox_errors", func(t *testing.T) {
		client := &fakeCartClient{
			synthResp: &cartv1.SynthesizePlanResponse{
				Filename: "synthesized-task.star",
				Source:   synthSrc,
				Graph:    &cartv1.GraphIR{Digest: "sha256:synthfail"},
				Preview:  "Synthesized Preview\n",
			},
			preflightResp: &cartv1.PreflightPlanResponse{
				GraphDigest: "sha256:synthfail",
				MissingInputs: []*cartv1.InputIssue{
					{NodeId: "task", Pattern: "missing.go", Detail: "not found in HEAD"},
				},
				SandboxErrors: []*cartv1.SandboxIssue{
					{NodeId: "task", Kind: cartv1.SandboxIssueKind_SANDBOX_ISSUE_KIND_HARNESS_UNACKED, Harness: "claude", Detail: "run 'cart ack claude'"},
				},
			},
		}
		var stdout, stderr bytes.Buffer
		code := runCmdRun(context.Background(), client, []string{
			"--goal", "Fix bug",
			"--executor", "claude",
			"--oracle", "go test ./...",
			"--approve",
			"--repo", repoDir,
		}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if len(client.startReqs) != 0 {
			t.Fatalf("expected 0 ApproveAndStartRun calls, got %d", len(client.startReqs))
		}
		if !strings.Contains(stderr.String(), "[task] missing.go: not found in HEAD") ||
			!strings.Contains(stderr.String(), "[task] harness_unacked: run 'cart ack claude'") {
			t.Errorf("expected both missing_inputs and sandbox_errors on stderr, got:\n%s", stderr.String())
		}
	})

	t.Run("single-task synthesize RPC error unwraps cleanly", func(t *testing.T) {
		client := &fakeCartClient{
			synthErr: status.Error(codes.InvalidArgument, `node "task": invalid image reference "-bad"`),
		}
		var stdout, stderr bytes.Buffer
		code := runCmdRun(context.Background(), client, []string{
			"--goal", "Fix bug",
			"--executor", "claude",
			"--oracle", "go test ./...",
			"--image", "-bad",
			"--repo", repoDir,
		}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), `error: synthesize plan: node "task": invalid image reference "-bad"`) {
			t.Errorf("unexpected stderr: %q", stderr.String())
		}
		if strings.Contains(stderr.String(), "rpc error: code =") {
			t.Errorf("expected unwrapped gRPC error, got: %q", stderr.String())
		}
		if len(client.preflightReqs) != 0 {
			t.Errorf("expected 0 PreflightPlan calls after synthesize failure")
		}
	})
}

func TestRunCmdDoctor_SandboxHeaderAndHarnessTable(t *testing.T) {
	t.Run("ready sandbox and mixed harnesses", func(t *testing.T) {
		fullDigest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		client := &fakeCartClient{
			doctorResp: &cartv1.DoctorResponse{
				Sandbox: &cartv1.SandboxStatus{
					Runtime:            "podman",
					Binary:             "/usr/bin/podman",
					Version:            "5.2.0",
					Available:          true,
					Rootless:           true,
					DefaultImage:       "cart-sandbox:local",
					DefaultImageReady:  true,
					DefaultImageDigest: fullDigest,
					Platform:           "linux/amd64",
					Detail:             "rootless podman ready",
				},
				Harnesses: []*cartv1.HarnessStatus{
					{
						Name:               "agy",
						Installed:          true,
						Ready:              true,
						RiskAcked:          true,
						MaxConcurrency:     1,
						Detail:             "agy 1.2.3",
						IsolatedInstalled:  true,
						IsolatedReady:      true,
						IsolatedDetail:     "agy 1.2.3 (container)",
						ProfileDir:         "/state/profiles/agy",
						ProfileInitialized: true,
					},
					{
						Name:               "claude",
						Installed:          false,
						Ready:              false,
						RiskAcked:          false,
						MaxConcurrency:     2,
						Detail:             "not found in PATH",
						IsolatedInstalled:  true,
						IsolatedReady:      false,
						IsolatedDetail:     "needs login",
						ProfileDir:         "/state/profiles/claude",
						ProfileInitialized: false,
					},
				},
			},
		}

		var stdout, stderr bytes.Buffer
		code := runCmdDoctor(context.Background(), client, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Errorf("expected empty stderr, got %q", stderr.String())
		}
		out := stdout.String()
		for _, want := range []string{
			"Sandbox:",
			"runtime:       podman (available=true, rootless=true, version=5.2.0, binary=/usr/bin/podman)",
			"default_image: cart-sandbox:local (ready=true, digest=sha256:0123456789ab, platform=linux/amd64)",
			"detail:        rootless podman ready",
			"HARNESS",
			"HOST",
			"ISOLATED",
			"PROFILE",
			"RISK_ACKED",
			"MAX_CONC",
			"DETAIL",
			"agy",
			"initialized",
			"host: agy 1.2.3; isolated: agy 1.2.3 (container)",
			"claude",
			"missing",
			"installed",
			"empty",
			"host: not found in PATH; isolated: needs login",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("doctor output missing %q\ngot:\n%s", want, out)
			}
		}
		if strings.Contains(out, fullDigest) {
			t.Errorf("expected shortened digest, not full 64-hex digest:\n%s", out)
		}
	})

	t.Run("unavailable sandbox marks isolated unavailable", func(t *testing.T) {
		client := &fakeCartClient{
			doctorResp: &cartv1.DoctorResponse{
				Sandbox: &cartv1.SandboxStatus{
					Available:    false,
					DefaultImage: "cart-sandbox:local",
					Detail:       "podman/docker not found",
				},
				Harnesses: []*cartv1.HarnessStatus{
					{
						Name:           "mock",
						Installed:      true,
						Ready:          true,
						RiskAcked:      true,
						MaxConcurrency: 4,
						Detail:         "built-in mock",
						IsolatedDetail: "sandbox unavailable: podman/docker not found",
					},
				},
			},
		}
		var stdout, stderr bytes.Buffer
		code := runCmdDoctor(context.Background(), client, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		out := stdout.String()
		for _, want := range []string{
			"runtime:       none (available=false, rootless=false)",
			"default_image: cart-sandbox:local (ready=false)",
			"detail:        podman/docker not found",
			"unavailable",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("doctor output missing %q\ngot:\n%s", want, out)
			}
		}
	})

	t.Run("doctor RPC error returns 1", func(t *testing.T) {
		client := &fakeCartClient{
			doctorErr: status.Error(codes.Unavailable, "daemon down"),
		}
		var stdout, stderr bytes.Buffer
		code := runCmdDoctor(context.Background(), client, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "error: doctor: daemon down") {
			t.Errorf("unexpected stderr: %q", stderr.String())
		}
	})
}

func TestParseLoginArgs_ModesPortsAndValidation(t *testing.T) {
	t.Run("defaults to isolated", func(t *testing.T) {
		var stderr bytes.Buffer
		opts, code, ok := parseLoginArgs([]string{"claude"}, &stderr)
		if !ok || code != 0 {
			t.Fatalf("parseLoginArgs failed: ok=%v code=%d stderr=%q", ok, code, stderr.String())
		}
		if opts.harness != "claude" || opts.mode != cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED || opts.image != "" || len(opts.ports) != 0 {
			t.Errorf("unexpected loginOptions: %+v", opts)
		}
	})

	t.Run("explicit isolated with image and repeatable ports", func(t *testing.T) {
		var stderr bytes.Buffer
		opts, code, ok := parseLoginArgs([]string{"--isolated", "--image", "custom:v2", "--port", "8080", "--port", "9090", "agy"}, &stderr)
		if !ok || code != 0 {
			t.Fatalf("parseLoginArgs failed: ok=%v code=%d stderr=%q", ok, code, stderr.String())
		}
		if opts.harness != "agy" ||
			opts.mode != cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED ||
			opts.image != "custom:v2" ||
			!reflect.DeepEqual(opts.ports, []uint32{8080, 9090}) {
			t.Errorf("unexpected loginOptions: %+v", opts)
		}
	})

	t.Run("explicit unisolated", func(t *testing.T) {
		var stderr bytes.Buffer
		opts, code, ok := parseLoginArgs([]string{"--unisolated", "claude"}, &stderr)
		if !ok || code != 0 {
			t.Fatalf("parseLoginArgs failed: ok=%v code=%d stderr=%q", ok, code, stderr.String())
		}
		if opts.harness != "claude" || opts.mode != cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED {
			t.Errorf("unexpected loginOptions: %+v", opts)
		}
	})

	invalidCases := []struct {
		name     string
		args     []string
		wantText string
	}{
		{"both isolated and unisolated", []string{"--isolated", "--unisolated", "claude"}, "mutually exclusive"},
		{"image with unisolated", []string{"--unisolated", "--image", "my:img", "claude"}, "--image cannot be combined with --unisolated"},
		{"port with unisolated", []string{"--unisolated", "--port", "8080", "claude"}, "--port cannot be combined with --unisolated"},
		{"port too low", []string{"--port", "80", "claude"}, "1024 and 65535"},
		{"port too high", []string{"--port", "65536", "claude"}, "1024 and 65535"},
		{"port non-numeric", []string{"--port", "http", "claude"}, "invalid port"},
		{"missing harness", []string{"--isolated"}, "usage: cart login"},
		{"extra positional arg", []string{"claude", "extra"}, "usage: cart login"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			_, code, ok := parseLoginArgs(tc.args, &stderr)
			if ok || code != 2 {
				t.Fatalf("expected ok=false code=2, got ok=%v code=%d stderr=%q", ok, code, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.wantText) {
				t.Errorf("stderr missing %q; got: %q", tc.wantText, stderr.String())
			}
		})
	}

	t.Run("help exits cleanly", func(t *testing.T) {
		var stderr bytes.Buffer
		_, code, ok := parseLoginArgs([]string{"--help"}, &stderr)
		if ok || code != 0 {
			t.Fatalf("expected ok=false code=0 for --help, got ok=%v code=%d", ok, code)
		}
	})
}

func TestStartLoginPTY_WiringAndPlatformCallbackNote(t *testing.T) {
	cases := []struct {
		name     string
		opts     loginOptions
		goos     string
		wantNote bool
	}{
		{
			name:     "darwin isolated without port prints callback note",
			opts:     loginOptions{harness: "claude", mode: cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED},
			goos:     "darwin",
			wantNote: true,
		},
		{
			name:     "windows isolated without port prints callback note",
			opts:     loginOptions{harness: "agy", mode: cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED},
			goos:     "windows",
			wantNote: true,
		},
		{
			name:     "darwin isolated with explicit port omits callback note",
			opts:     loginOptions{harness: "claude", mode: cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED, image: "img:1", ports: []uint32{8080}},
			goos:     "darwin",
			wantNote: false,
		},
		{
			name:     "darwin unisolated omits callback note",
			opts:     loginOptions{harness: "claude", mode: cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED},
			goos:     "darwin",
			wantNote: false,
		},
		{
			name:     "linux isolated without port omits callback note",
			opts:     loginOptions{harness: "claude", mode: cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED},
			goos:     "linux",
			wantNote: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeCartClient{
				startPTYResp: &cartv1.StartPTYResponse{SessionId: "login-sess-1"},
			}
			var stderr bytes.Buffer
			sessID, err := startLoginPTY(context.Background(), client, tc.opts, "/repo", 30, 100, tc.goos, &stderr)
			if err != nil {
				t.Fatalf("startLoginPTY error: %v", err)
			}
			if sessID != "login-sess-1" {
				t.Fatalf("sessionID = %q, want %q", sessID, "login-sess-1")
			}
			if len(client.startPTYReqs) != 1 {
				t.Fatalf("expected 1 StartPTY call, got %d", len(client.startPTYReqs))
			}
			req := client.startPTYReqs[0]
			if req.GetKind() != cartv1.PTYKind_PTY_KIND_VENDOR_LOGIN ||
				req.GetHarness() != tc.opts.harness ||
				req.GetMode() != tc.opts.mode ||
				req.GetImage() != tc.opts.image ||
				!reflect.DeepEqual(req.GetForwardPorts(), tc.opts.ports) ||
				req.GetRepoDir() != "/repo" ||
				req.GetRows() != 30 ||
				req.GetCols() != 100 {
				t.Errorf("unexpected StartPTYRequest: %+v", req)
			}
			hasNote := strings.Contains(stderr.String(), "device-code") && strings.Contains(stderr.String(), "--port")
			if hasNote != tc.wantNote {
				t.Errorf("hasNote = %v, want %v; stderr=%q", hasNote, tc.wantNote, stderr.String())
			}
		})
	}

	t.Run("StartPTY RPC error suppresses callback note", func(t *testing.T) {
		client := &fakeCartClient{
			startPTYErr: status.Error(codes.FailedPrecondition, "OCI runtime unavailable"),
		}
		var stderr bytes.Buffer
		_, err := startLoginPTY(context.Background(), client, loginOptions{
			harness: "claude",
			mode:    cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED,
		}, "/repo", 24, 80, "darwin", &stderr)
		if err == nil || !strings.Contains(err.Error(), "OCI runtime unavailable") {
			t.Fatalf("expected OCI runtime unavailable error, got %v", err)
		}
		if stderr.Len() != 0 {
			t.Errorf("expected no callback note on error, got %q", stderr.String())
		}
	})
}

func TestRunCmdStatus_ExecutionModesAndListRuns(t *testing.T) {
	t.Run("run detail shows isolated, unisolated[HOST], and host-only join/gate modes", func(t *testing.T) {
		client := &fakeCartClient{
			getRunResp: &cartv1.GetRunResponse{
				Summary: &cartv1.RunSummary{
					RunId:       "run-abc",
					Status:      cartv1.RunStatus_RUN_STATUS_COMPLETED,
					GraphDigest: "sha256:digest123",
					FinalBranch: "cart/run-abc/merge",
				},
				Nodes: []*cartv1.NodeState{
					{
						Id:             "build-iso",
						Kind:           cartv1.NodeKind_NODE_KIND_NODE,
						Status:         cartv1.NodeStatus_NODE_STATUS_PASSED,
						Mode:           cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED,
						Attempt:        1,
						RetriesLeft:    1,
						ExportedBranch: "cart/run-abc/build-iso",
					},
					{
						Id:             "quick-host",
						Kind:           cartv1.NodeKind_NODE_KIND_NODE,
						Status:         cartv1.NodeStatus_NODE_STATUS_PASSED,
						Mode:           cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED,
						Attempt:        1,
						RetriesLeft:    0,
						ExportedBranch: "cart/run-abc/quick-host",
						LastError:      "line1\nline2",
					},
					{
						Id:     "review-gate",
						Kind:   cartv1.NodeKind_NODE_KIND_GATE,
						Status: cartv1.NodeStatus_NODE_STATUS_AWAITING_HUMAN,
						Mode:   cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED,
					},
				},
			},
		}
		var stdout, stderr bytes.Buffer
		code := runCmdStatus(context.Background(), client, []string{"run-abc"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Errorf("expected empty stderr, got %q", stderr.String())
		}
		out := stdout.String()
		for _, want := range []string{
			"Run: run-abc  Status: RUN_STATUS_COMPLETED  Digest: sha256:digest123  FinalBranch: cart/run-abc/merge",
			"build-iso",
			"mode=isolated",
			"quick-host",
			"mode=unisolated[HOST]",
			"last_error: line1 | line2",
			"review-gate",
			"mode=-",
			"next: cart approve run-abc review-gate",
			"Apply result with: cart apply run-abc <new-branch>",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("status output missing %q\ngot:\n%s", want, out)
			}
		}
	})

	t.Run("list runs without args", func(t *testing.T) {
		client := &fakeCartClient{
			listRunsResp: &cartv1.ListRunsResponse{
				Runs: []*cartv1.RunSummary{
					{
						RunId:       "run-1",
						Status:      cartv1.RunStatus_RUN_STATUS_RUNNING,
						FinalBranch: "",
						RepoDir:     "/tmp/repo",
					},
				},
			},
		}
		var stdout, stderr bytes.Buffer
		code := runCmdStatus(context.Background(), client, nil, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "run-1\tRUN_STATUS_RUNNING\t\t/tmp/repo\n") {
			t.Errorf("unexpected ListRuns stdout: %q", stdout.String())
		}
	})

	t.Run("GetRun RPC error returns 1", func(t *testing.T) {
		client := &fakeCartClient{
			getRunErr: status.Error(codes.NotFound, "run not found"),
		}
		var stdout, stderr bytes.Buffer
		code := runCmdStatus(context.Background(), client, []string{"run-missing"}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "error: get run: run not found") {
			t.Errorf("unexpected stderr: %q", stderr.String())
		}
	})
}

func TestExecutionModeEnforcement_FailsClosedOnUnspecifiedMode(t *testing.T) {
	t.Setenv("CART_REMOTE", "")
	planPath, _ := writeTempPlanFile(t)
	repoDir := t.TempDir()

	t.Run("runCmdEval rejects NODE with EXECUTION_MODE_UNSPECIFIED without printing preview", func(t *testing.T) {
		client := &fakeCartClient{
			evalResp: &cartv1.EvalPlanResponse{
				Graph: &cartv1.GraphIR{
					Digest: "sha256:stale1",
					Nodes: []*cartv1.NodeSpec{
						{Id: "stale-node", Kind: cartv1.NodeKind_NODE_KIND_NODE, Mode: cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED},
					},
				},
				Preview: "Graph Preview SHOULD NOT APPEAR\n",
			},
		}
		var stdout, stderr bytes.Buffer
		code := runCmdEval(context.Background(), client, []string{planPath}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if stdout.Len() != 0 {
			t.Errorf("expected empty stdout (no preview), got %q", stdout.String())
		}
		for _, want := range []string{"error: eval failed:", "stale-node", "restart cartd"} {
			if !strings.Contains(stderr.String(), want) {
				t.Errorf("stderr missing %q; got: %q", want, stderr.String())
			}
		}
	})

	t.Run("runCmdEval rejects MERGE with EXECUTION_MODE_UNSPECIFIED without printing preview", func(t *testing.T) {
		client := &fakeCartClient{
			evalResp: &cartv1.EvalPlanResponse{
				Graph: &cartv1.GraphIR{
					Digest: "sha256:stale2",
					Nodes: []*cartv1.NodeSpec{
						{Id: "ok-node", Kind: cartv1.NodeKind_NODE_KIND_NODE, Mode: cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED},
						{Id: "stale-merge", Kind: cartv1.NodeKind_NODE_KIND_MERGE, Mode: cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED},
					},
				},
				Preview: "Graph Preview SHOULD NOT APPEAR\n",
			},
		}
		var stdout, stderr bytes.Buffer
		code := runCmdEval(context.Background(), client, []string{planPath}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if stdout.Len() != 0 {
			t.Errorf("expected empty stdout (no preview), got %q", stdout.String())
		}
		for _, want := range []string{"error: eval failed:", "stale-merge", "restart cartd"} {
			if !strings.Contains(stderr.String(), want) {
				t.Errorf("stderr missing %q; got: %q", want, stderr.String())
			}
		}
	})

	t.Run("postPlanEvalCheck rejects NODE and MERGE with EXECUTION_MODE_UNSPECIFIED", func(t *testing.T) {
		planDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(planDir, "plan.star"), []byte("def plan(root):\n    return root\n"), 0o644); err != nil {
			t.Fatalf("write plan: %v", err)
		}
		client := &fakeCartClient{
			evalResp: &cartv1.EvalPlanResponse{
				Graph: &cartv1.GraphIR{
					Digest: "sha256:stale3",
					Nodes: []*cartv1.NodeSpec{
						{Id: "stale-node", Kind: cartv1.NodeKind_NODE_KIND_NODE, Mode: cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED},
						{Id: "stale-merge", Kind: cartv1.NodeKind_NODE_KIND_MERGE, Mode: cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED},
					},
				},
			},
		}
		var stdout, stderr bytes.Buffer
		code := postPlanEvalCheck(context.Background(), client, planDir, "plan.star", &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if stdout.Len() != 0 {
			t.Errorf("expected empty stdout, got %q", stdout.String())
		}
		for _, want := range []string{
			"plan evaluation failed:\n",
			"stale-node",
			"stale-merge",
			"restart cartd",
			"Fix plan.star and verify with 'cart eval plan.star', or re-run 'cart plan'.",
		} {
			if !strings.Contains(stderr.String(), want) {
				t.Errorf("stderr missing %q; got:\n%s", want, stderr.String())
			}
		}
	})

	t.Run("runCmdRun plan-file rejects NODE with EXECUTION_MODE_UNSPECIFIED without preflight or start", func(t *testing.T) {
		client := &fakeCartClient{
			evalResp: &cartv1.EvalPlanResponse{
				Graph: &cartv1.GraphIR{
					Digest: "sha256:stale4",
					Nodes: []*cartv1.NodeSpec{
						{Id: "stale-step", Kind: cartv1.NodeKind_NODE_KIND_NODE, Mode: cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED},
					},
				},
				Preview: "Graph Preview SHOULD NOT APPEAR\n",
			},
		}
		var stdout, stderr bytes.Buffer
		code := runCmdRun(context.Background(), client, []string{"--approve", "--repo", repoDir, planPath}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if stdout.Len() != 0 {
			t.Errorf("expected empty stdout (no preview), got %q", stdout.String())
		}
		for _, want := range []string{"error: eval failed:", "stale-step", "restart cartd"} {
			if !strings.Contains(stderr.String(), want) {
				t.Errorf("stderr missing %q; got: %q", want, stderr.String())
			}
		}
		if len(client.preflightReqs) != 0 {
			t.Errorf("expected 0 PreflightPlan calls, got %d", len(client.preflightReqs))
		}
		if len(client.startReqs) != 0 {
			t.Errorf("expected 0 ApproveAndStartRun calls, got %d", len(client.startReqs))
		}
	})

	t.Run("runCmdRun plan-file rejects MERGE with EXECUTION_MODE_UNSPECIFIED without preflight or start", func(t *testing.T) {
		client := &fakeCartClient{
			evalResp: &cartv1.EvalPlanResponse{
				Graph: &cartv1.GraphIR{
					Digest: "sha256:stale5",
					Nodes: []*cartv1.NodeSpec{
						{Id: "stale-merge", Kind: cartv1.NodeKind_NODE_KIND_MERGE, Mode: cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED},
					},
				},
				Preview: "Graph Preview SHOULD NOT APPEAR\n",
			},
		}
		var stdout, stderr bytes.Buffer
		code := runCmdRun(context.Background(), client, []string{"--approve", "--repo", repoDir, planPath}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if stdout.Len() != 0 {
			t.Errorf("expected empty stdout (no preview), got %q", stdout.String())
		}
		for _, want := range []string{"error: eval failed:", "stale-merge", "restart cartd"} {
			if !strings.Contains(stderr.String(), want) {
				t.Errorf("stderr missing %q; got: %q", want, stderr.String())
			}
		}
		if len(client.preflightReqs) != 0 {
			t.Errorf("expected 0 PreflightPlan calls, got %d", len(client.preflightReqs))
		}
		if len(client.startReqs) != 0 {
			t.Errorf("expected 0 ApproveAndStartRun calls, got %d", len(client.startReqs))
		}
	})

	t.Run("runCmdRun single-task rejects NODE with EXECUTION_MODE_UNSPECIFIED without preflight or start", func(t *testing.T) {
		client := &fakeCartClient{
			synthResp: &cartv1.SynthesizePlanResponse{
				Filename: "synthesized-task.star",
				Source:   []byte("def plan(root):\n    return root\n"),
				Graph: &cartv1.GraphIR{
					Digest: "sha256:stale6",
					Nodes: []*cartv1.NodeSpec{
						{Id: "task", Kind: cartv1.NodeKind_NODE_KIND_NODE, Mode: cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED},
					},
				},
				Preview: "Synthesized Preview SHOULD NOT APPEAR\n",
			},
		}
		var stdout, stderr bytes.Buffer
		code := runCmdRun(context.Background(), client, []string{
			"--goal", "Fix bug",
			"--executor", "mock",
			"--oracle", "true",
			"--approve",
			"--repo", repoDir,
		}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if stdout.Len() != 0 {
			t.Errorf("expected empty stdout (no preview), got %q", stdout.String())
		}
		for _, want := range []string{"error: synthesize plan:", "task", "restart cartd"} {
			if !strings.Contains(stderr.String(), want) {
				t.Errorf("stderr missing %q; got: %q", want, stderr.String())
			}
		}
		if len(client.preflightReqs) != 0 {
			t.Errorf("expected 0 PreflightPlan calls, got %d", len(client.preflightReqs))
		}
		if len(client.startReqs) != 0 {
			t.Errorf("expected 0 ApproveAndStartRun calls, got %d", len(client.startReqs))
		}
	})
}

func TestRunCmdStatus_UnspecifiedExecutableModeVsJoinGate(t *testing.T) {
	client := &fakeCartClient{
		getRunResp: &cartv1.GetRunResponse{
			Summary: &cartv1.RunSummary{
				RunId:       "run-legacy",
				Status:      cartv1.RunStatus_RUN_STATUS_PAUSED,
				GraphDigest: "sha256:legacy123",
			},
			Nodes: []*cartv1.NodeState{
				{
					Id:      "unspec-node",
					Kind:    cartv1.NodeKind_NODE_KIND_NODE,
					Status:  cartv1.NodeStatus_NODE_STATUS_PAUSED_BLOCKED,
					Mode:    cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED,
					Attempt: 1,
				},
				{
					Id:      "unspec-merge",
					Kind:    cartv1.NodeKind_NODE_KIND_MERGE,
					Status:  cartv1.NodeStatus_NODE_STATUS_PAUSED_BLOCKED,
					Mode:    cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED,
					Attempt: 1,
				},
				{
					Id:     "fan-in",
					Kind:   cartv1.NodeKind_NODE_KIND_JOIN,
					Status: cartv1.NodeStatus_NODE_STATUS_PASSED,
					Mode:   cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED,
				},
				{
					Id:     "human-gate",
					Kind:   cartv1.NodeKind_NODE_KIND_GATE,
					Status: cartv1.NodeStatus_NODE_STATUS_AWAITING_HUMAN,
					Mode:   cartv1.ExecutionMode_EXECUTION_MODE_UNSPECIFIED,
				},
				{
					Id:     "iso-node",
					Kind:   cartv1.NodeKind_NODE_KIND_NODE,
					Status: cartv1.NodeStatus_NODE_STATUS_PASSED,
					Mode:   cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED,
				},
				{
					Id:     "host-node",
					Kind:   cartv1.NodeKind_NODE_KIND_NODE,
					Status: cartv1.NodeStatus_NODE_STATUS_PASSED,
					Mode:   cartv1.ExecutionMode_EXECUTION_MODE_UNISOLATED,
				},
			},
		},
	}

	var stdout, stderr bytes.Buffer
	code := runCmdStatus(context.Background(), client, []string{"run-legacy"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr=%q", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("expected empty stderr, got %q", stderr.String())
	}

	lineFor := func(nodeID string) string {
		for _, line := range strings.Split(stdout.String(), "\n") {
			fields := strings.Fields(line)
			if len(fields) > 0 && fields[0] == nodeID {
				return line
			}
		}
		t.Fatalf("node %q not found in status output:\n%s", nodeID, stdout.String())
		return ""
	}

	cases := []struct {
		id         string
		wantMode   string
		forbidMode string
	}{
		{id: "unspec-node", wantMode: "mode=unspecified", forbidMode: "mode=-"},
		{id: "unspec-merge", wantMode: "mode=unspecified", forbidMode: "mode=-"},
		{id: "fan-in", wantMode: "mode=-", forbidMode: "mode=unspecified"},
		{id: "human-gate", wantMode: "mode=-", forbidMode: "mode=unspecified"},
		{id: "iso-node", wantMode: "mode=isolated", forbidMode: "mode=unspecified"},
		{id: "host-node", wantMode: "mode=unisolated[HOST]", forbidMode: "mode=unspecified"},
	}

	for _, tc := range cases {
		line := lineFor(tc.id)
		if !strings.Contains(line, tc.wantMode) {
			t.Errorf("node %q line missing %q: %q", tc.id, tc.wantMode, line)
		}
		if strings.Contains(line, tc.forbidMode) {
			t.Errorf("node %q line unexpectedly contained %q: %q", tc.id, tc.forbidMode, line)
		}
	}
}
