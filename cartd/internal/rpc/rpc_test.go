package rpc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
	"github.com/faultysegment/cart/cartd/internal/adr"
	"github.com/faultysegment/cart/cartd/internal/config"
	"github.com/faultysegment/cart/cartd/internal/engine"
	"github.com/faultysegment/cart/cartd/internal/plan"
	"github.com/faultysegment/cart/cartd/internal/ptymgr"
	"github.com/faultysegment/cart/cartd/internal/runner"
	"github.com/faultysegment/cart/cartd/internal/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(filepath.Join(dir, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a", "f.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"add", "-A"},
		{"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	return dir
}

func makeSelfSignedCert(t *testing.T, dir string) (certPath, keyPath string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, "server.crt")
	keyPath = filepath.Join(dir, "server.key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func newTestServer(t *testing.T) (*Server, func()) {
	t.Helper()
	stateDir := t.TempDir()
	cfgPath := filepath.Join(stateDir, "config.json")
	cfg := config.Default()
	cfg.StateDir = stateDir
	cfg.SocketPath = filepath.Join(stateDir, "cartd.sock")

	st, err := store.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	reg := runner.DefaultRegistry()
	orch := engine.NewOrchestrator(cfg, st, runner.NewLocalSubprocessRunner(), reg)
	ctx, cancel := context.WithCancel(context.Background())
	if err := orch.StartWorkers(ctx); err != nil {
		t.Fatal(err)
	}
	ptyMgr := ptymgr.NewManager(64 * 1024)
	srv := NewServer(Deps{
		Config:       cfg,
		ConfigPath:   cfgPath,
		Store:        st,
		Orchestrator: orch,
		Registry:     reg,
		PTYManager:   ptyMgr,
	})
	cleanup := func() {
		cancel()
		ptyMgr.CloseAll()
		orch.Stop()
		st.Close()
	}
	return srv, cleanup
}

func waitForUnixSocket(t *testing.T, sockPath string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		info, err := os.Stat(sockPath)
		if err == nil && info.Mode().Perm() == 0o600 {
			if c, derr := net.DialTimeout("unix", sockPath, 50*time.Millisecond); derr == nil {
				_ = c.Close()
				return
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for unix socket %q", sockPath)
}

func waitForTCPAddr(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.DialTimeout("tcp", addr, 50*time.Millisecond); err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for TCP listener %q", addr)
}

func TestUnixSocketPermissionsAndEvalRunStream(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()

	sockPath := filepath.Join(t.TempDir(), "cartd.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	go func() { _ = srv.ServeUnix(ctx, sockPath) }()
	waitForUnixSocket(t, sockPath)

	info, err := os.Stat(sockPath)
	if err != nil {
		t.Fatalf("Stat unix socket: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected unix socket mode 0600, got %o", info.Mode().Perm())
	}

	client, conn, err := DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer conn.Close()

	docResp, err := client.Doctor(ctx, &cartv1.DoctorRequest{})
	if err != nil || len(docResp.Harnesses) < 3 {
		t.Fatalf("Doctor unexpected: resp=%+v err=%v", docResp, err)
	}
	if _, err := client.AckHarnessRisk(ctx, &cartv1.AckHarnessRiskRequest{Harness: "agy"}); err != nil {
		t.Fatalf("AckHarnessRisk: %v", err)
	}

	planSrc := []byte(`
def plan(root):
    return node(id="n1", base=root, goal="noop", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
`)
	evalResp, err := client.EvalPlan(ctx, &cartv1.EvalPlanRequest{Filename: "p.star", Source: planSrc})
	if err != nil || evalResp.Graph.Digest == "" {
		t.Fatalf("EvalPlan failed: resp=%+v err=%v", evalResp, err)
	}

	startResp, err := client.ApproveAndStartRun(ctx, &cartv1.ApproveAndStartRunRequest{
		RepoDir:        initTestRepo(t),
		Filename:       "p.star",
		Source:         planSrc,
		ExpectedDigest: evalResp.Graph.Digest,
	})
	if err != nil || startResp.RunId == "" {
		t.Fatalf("ApproveAndStartRun failed: resp=%+v err=%v", startResp, err)
	}

	subCtx, subCancel := context.WithTimeout(ctx, 10*time.Second)
	defer subCancel()
	stream, err := client.SubscribeRunEvents(subCtx, &cartv1.SubscribeRunEventsRequest{RunId: startResp.RunId, FromSeq: 1})
	if err != nil {
		t.Fatalf("SubscribeRunEvents: %v", err)
	}
	sawAccepted := false
	for {
		ev, err := stream.Recv()
		if err != nil {
			t.Fatalf("stream.Recv before NodeAccepted: %v", err)
		}
		if ev.Type == "NodeAccepted" {
			sawAccepted = true
			break
		}
	}
	if !sawAccepted {
		t.Fatal("did not observe NodeAccepted on event stream")
	}
}

func TestRemoteTLSRequiresValidBearerToken(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()

	certPath, keyPath := makeSelfSignedCert(t, t.TempDir())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Empty bearer token must be rejected.
	if err := srv.ServeTLS(ctx, addr, certPath, keyPath, ""); err == nil {
		t.Fatal("expected ServeTLS with empty bearer token to fail")
	}

	go func() { _ = srv.ServeTLS(ctx, addr, certPath, keyPath, "secret-token-123") }()
	waitForTCPAddr(t, addr)

	// Wrong token must fail with Unauthenticated.
	badClient, badConn, err := DialTLS(ctx, addr, certPath, "wrong-token")
	if err != nil {
		t.Fatalf("DialTLS bad: %v", err)
	}
	defer badConn.Close()
	if _, err := badClient.Doctor(ctx, &cartv1.DoctorRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated with wrong token, got %v", err)
	}

	// Valid token must succeed.
	goodClient, goodConn, err := DialTLS(ctx, addr, certPath, "secret-token-123")
	if err != nil {
		t.Fatalf("DialTLS good: %v", err)
	}
	defer goodConn.Close()
	if resp, err := goodClient.Doctor(ctx, &cartv1.DoctorRequest{}); err != nil || len(resp.Harnesses) == 0 {
		t.Fatalf("expected Doctor to succeed with valid token, resp=%+v err=%v", resp, err)
	}
}

func TestAttachPTYBidirectionalStream(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()

	sockPath := filepath.Join(t.TempDir(), "pty.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	go func() { _ = srv.ServeUnix(ctx, sockPath) }()
	waitForUnixSocket(t, sockPath)

	client, conn, err := DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Start a vendor_login PTY using the built-in mock harness.
	startResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:    cartv1.PTYKind_PTY_KIND_VENDOR_LOGIN,
		Harness: "mock",
		Rows:    24,
		Cols:    80,
	})
	if err != nil || startResp.SessionId == "" {
		t.Fatalf("StartPTY failed: resp=%+v err=%v", startResp, err)
	}

	stream, err := client.AttachPTY(ctx)
	if err != nil {
		t.Fatalf("AttachPTY: %v", err)
	}
	if err := stream.Send(&cartv1.PTYFrame{
		SessionId: startResp.SessionId,
		Resize:    &cartv1.PTYResize{Rows: 30, Cols: 100},
	}); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	exited := false
	for {
		frame, err := stream.Recv()
		if err != nil {
			break
		}
		out.Write(frame.Data)
		if frame.Exited {
			exited = true
			break
		}
	}
	if !exited || !strings.Contains(out.String(), "mock harness requires no login") {
		t.Fatalf("unexpected PTY stream output: exited=%v out=%q", exited, out.String())
	}
}

func TestStartPTYPlanningUsesAdapterPlanCommandAndPrompt(t *testing.T) {
	t.Setenv("CART_MOCK_PLAN_CMD", `printf 'PLAN_PROMPT=%s\n' "$1"`)
	srv, cleanup := newTestServer(t)
	defer cleanup()

	sockPath := filepath.Join(t.TempDir(), "plan-pty.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() { _ = srv.ServeUnix(ctx, sockPath) }()
	waitForUnixSocket(t, sockPath)

	client, conn, err := DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	startResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:     cartv1.PTYKind_PTY_KIND_PLANNING,
		Harness:  "mock",
		RepoDir:  t.TempDir(),
		Rows:     24,
		Cols:     80,
		Prompt:   "add auth package",
		PlanPath: "custom.star",
	})
	if err != nil || startResp.SessionId == "" {
		t.Fatalf("StartPTY(PLANNING) failed: resp=%+v err=%v", startResp, err)
	}

	stream, err := client.AttachPTY(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&cartv1.PTYFrame{SessionId: startResp.SessionId}); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for {
		frame, rerr := stream.Recv()
		if rerr != nil {
			break
		}
		out.Write(frame.Data)
		if frame.Exited {
			break
		}
	}
	got := out.String()
	for _, want := range []string{"PLAN_PROMPT=", "custom.star", "add auth package", "def plan(root):"} {
		if !strings.Contains(got, want) {
			t.Fatalf("planning PTY output missing %q, got:\n%s", want, got)
		}
	}
}

func TestStartPTYPlanningFlowsSpecPathIntoPrompt(t *testing.T) {
	t.Setenv("CART_MOCK_PLAN_CMD", `printf 'PLAN_PROMPT=%s\n' "$1"`)
	srv, cleanup := newTestServer(t)
	defer cleanup()

	sockPath := filepath.Join(t.TempDir(), "plan-spec-pty.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() { _ = srv.ServeUnix(ctx, sockPath) }()
	waitForUnixSocket(t, sockPath)

	client, conn, err := DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	startResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:     cartv1.PTYKind_PTY_KIND_PLANNING,
		Harness:  "mock",
		RepoDir:  t.TempDir(),
		Rows:     24,
		Cols:     80,
		Prompt:   "implement spec",
		PlanPath: "plans/feature.star",
		SpecPath: "docs/feature-spec.md",
	})
	if err != nil || startResp.SessionId == "" {
		t.Fatalf("StartPTY(PLANNING with SpecPath) failed: resp=%+v err=%v", startResp, err)
	}

	stream, err := client.AttachPTY(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&cartv1.PTYFrame{SessionId: startResp.SessionId}); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for {
		frame, rerr := stream.Recv()
		if rerr != nil {
			break
		}
		out.Write(frame.Data)
		if frame.Exited {
			break
		}
	}
	got := out.String()
	for _, want := range []string{
		"PLAN_PROMPT=",
		"plans/feature.star",
		"docs/feature-spec.md",
		"Approved specification:",
		"implement spec",
		"def plan(root):",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("planning PTY output with spec missing %q, got:\n%s", want, got)
		}
	}
}

func TestStartPTYAnalysisHarnessShellFallbackAndInvalidHarness(t *testing.T) {
	t.Setenv("CART_MOCK_PLAN_CMD", `printf 'ANALYSIS_PROMPT=%s\nPWD=%s\nTERM=%s\n' "$1" "$PWD" "$TERM"`)
	t.Setenv("SHELL", "/bin/sh")
	srv, cleanup := newTestServer(t)
	defer cleanup()

	sockPath := filepath.Join(t.TempDir(), "analysis-pty.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go func() { _ = srv.ServeUnix(ctx, sockPath) }()
	waitForUnixSocket(t, sockPath)

	client, conn, err := DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// 1) Invalid harness must be rejected with InvalidArgument.
	if _, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:    cartv1.PTYKind_PTY_KIND_ANALYSIS,
		Harness: "nonexistent-harness",
		RepoDir: t.TempDir(),
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument for unknown harness in PTY_KIND_ANALYSIS, got %v", err)
	}

	// 2) Valid harness launches adapter.PlanCommand with BuildAnalysisPrompt as KindAnalysis.
	repoDir := t.TempDir()
	startResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:     cartv1.PTYKind_PTY_KIND_ANALYSIS,
		Harness:  "mock",
		RepoDir:  repoDir,
		Rows:     24,
		Cols:     80,
		Prompt:   "clarify cache eviction rules",
		SpecPath: "docs/cache-spec.md",
	})
	if err != nil || startResp.SessionId == "" {
		t.Fatalf("StartPTY(ANALYSIS, harness=mock) failed: resp=%+v err=%v", startResp, err)
	}
	info, err := srv.deps.PTYManager.GetInfo(startResp.SessionId)
	if err != nil {
		t.Fatalf("GetInfo(analysis): %v", err)
	}
	if info.Kind != ptymgr.KindAnalysis {
		t.Fatalf("expected PTY kind %q, got %q", ptymgr.KindAnalysis, info.Kind)
	}
	if info.Harness != "mock" {
		t.Fatalf("expected harness %q, got %q", "mock", info.Harness)
	}

	stream, err := client.AttachPTY(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&cartv1.PTYFrame{SessionId: startResp.SessionId}); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for {
		frame, rerr := stream.Recv()
		if rerr != nil {
			break
		}
		out.Write(frame.Data)
		if frame.Exited {
			break
		}
	}
	got := out.String()
	for _, want := range []string{
		"ANALYSIS_PROMPT=",
		"docs/cache-spec.md",
		"clarify cache eviction rules",
		"grill-with-doc",
		"do NOT write `plan.star` yet",
		"TERM=xterm-256color",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("analysis PTY output missing %q, got:\n%s", want, got)
		}
	}

	// 3) Empty harness falls back to $SHELL as KindAnalysis.
	shellResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:    cartv1.PTYKind_PTY_KIND_ANALYSIS,
		Harness: "",
		RepoDir: repoDir,
		Rows:    24,
		Cols:    80,
	})
	if err != nil || shellResp.SessionId == "" {
		t.Fatalf("StartPTY(ANALYSIS, shell fallback) failed: resp=%+v err=%v", shellResp, err)
	}
	shellInfo, err := srv.deps.PTYManager.GetInfo(shellResp.SessionId)
	if err != nil {
		t.Fatalf("GetInfo(shell fallback): %v", err)
	}
	if shellInfo.Kind != ptymgr.KindAnalysis {
		t.Fatalf("expected shell fallback PTY kind %q, got %q", ptymgr.KindAnalysis, shellInfo.Kind)
	}

	shellStream, err := client.AttachPTY(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := shellStream.Send(&cartv1.PTYFrame{
		SessionId: shellResp.SessionId,
		Data:      []byte("printf 'analysis-shell-fallback-ok\\n'; exit 0\n"),
	}); err != nil {
		t.Fatal(err)
	}
	var shellOut strings.Builder
	shellExited := false
	for {
		frame, rerr := shellStream.Recv()
		if rerr != nil {
			break
		}
		shellOut.Write(frame.Data)
		if frame.Exited {
			shellExited = true
			if frame.ExitCode != 0 {
				t.Fatalf("expected shell fallback exit code 0, got %d", frame.ExitCode)
			}
			break
		}
	}
	if !shellExited || !strings.Contains(shellOut.String(), "analysis-shell-fallback-ok") {
		t.Fatalf("unexpected shell fallback output: exited=%v out=%q", shellExited, shellOut.String())
	}
}

func TestStartPTYInterventionReusesPreservedWorktreeAndRejectsMismatchedSession(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()

	sockPath := filepath.Join(t.TempDir(), "int-pty.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go func() { _ = srv.ServeUnix(ctx, sockPath) }()
	waitForUnixSocket(t, sockPath)

	client, conn, err := DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	repo := initTestRepo(t)
	planSrc := []byte(`
def plan(root):
    return node(id="s1", base=root, goal="create ok.txt", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("test -f a/ok.txt"), retries=0)
`)
	startRunResp, err := client.ApproveAndStartRun(ctx, &cartv1.ApproveAndStartRunRequest{
		RepoDir:  repo,
		Filename: "plan.star",
		Source:   planSrc,
	})
	if err != nil {
		t.Fatalf("ApproveAndStartRun: %v", err)
	}
	runID := startRunResp.RunId

	// Wait until s1 pauses (failed oracle).
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		r, gerr := client.GetRun(ctx, &cartv1.GetRunRequest{RunId: runID})
		if gerr == nil && len(r.Nodes) == 1 && r.Nodes[0].Status == cartv1.NodeStatus_NODE_STATUS_PAUSED_FAILED {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 1) Start initial intervention -> provisions worktree wt1.
	int1, err := client.HumanAction(ctx, &cartv1.HumanActionRequest{
		RunId:  runID,
		NodeId: "s1",
		Action: cartv1.HumanActionKind_HUMAN_ACTION_KIND_START_PTY_INTERVENTION,
	})
	if err != nil || int1.SessionId == "" || int1.Detail == "" {
		t.Fatalf("START_PTY_INTERVENTION 1 failed: resp=%+v err=%v", int1, err)
	}
	wt1 := int1.Detail

	// Write a partial edit (still missing a/ok.txt) and attempt complete -> fails & preserves wt1.
	marker := filepath.Join(wt1, "a", "wip.txt")
	if err := os.WriteFile(marker, []byte("wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := client.HumanAction(ctx, &cartv1.HumanActionRequest{
		SessionId: int1.SessionId,
		Action:    cartv1.HumanActionKind_HUMAN_ACTION_KIND_COMPLETE_PTY_INTERVENTION,
	}); err == nil {
		t.Fatal("expected COMPLETE_PTY_INTERVENTION to fail without a/ok.txt")
	}

	// 2) Re-open shell passing previous session_id -> MUST reuse wt1 with wip.txt preserved!
	int2, err := client.HumanAction(ctx, &cartv1.HumanActionRequest{
		RunId:     runID,
		NodeId:    "s1",
		SessionId: int1.SessionId,
		Action:    cartv1.HumanActionKind_HUMAN_ACTION_KIND_START_PTY_INTERVENTION,
	})
	if err != nil {
		t.Fatalf("START_PTY_INTERVENTION reuse failed: %v", err)
	}
	if int2.Detail != wt1 {
		t.Fatalf("expected reused worktree %q, got %q", wt1, int2.Detail)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected marker file %q to survive reuse: %v", marker, err)
	}

	// 3) Review Focus #3: mismatched RunId/NodeId or wrong-kind session_id MUST be rejected.
	if _, err := client.HumanAction(ctx, &cartv1.HumanActionRequest{
		RunId:     "other-run",
		NodeId:    "s1",
		SessionId: int1.SessionId,
		Action:    cartv1.HumanActionKind_HUMAN_ACTION_KIND_START_PTY_INTERVENTION,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument for mismatched run_id, got %v", err)
	}
	planSess, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:    cartv1.PTYKind_PTY_KIND_PLANNING,
		Harness: "mock",
		RepoDir: repo,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.HumanAction(ctx, &cartv1.HumanActionRequest{
		RunId:     runID,
		NodeId:    "s1",
		SessionId: planSess.SessionId,
		Action:    cartv1.HumanActionKind_HUMAN_ACTION_KIND_START_PTY_INTERVENTION,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument for wrong-kind session_id, got %v", err)
	}
	analysisSess, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:    cartv1.PTYKind_PTY_KIND_ANALYSIS,
		Harness: "mock",
		RepoDir: repo,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.HumanAction(ctx, &cartv1.HumanActionRequest{
		RunId:     runID,
		NodeId:    "s1",
		SessionId: analysisSess.SessionId,
		Action:    cartv1.HumanActionKind_HUMAN_ACTION_KIND_START_PTY_INTERVENTION,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument for analysis session_id in START_PTY_INTERVENTION, got %v", err)
	}
	if _, err := client.HumanAction(ctx, &cartv1.HumanActionRequest{
		SessionId: analysisSess.SessionId,
		Action:    cartv1.HumanActionKind_HUMAN_ACTION_KIND_COMPLETE_PTY_INTERVENTION,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument for analysis session_id in COMPLETE_PTY_INTERVENTION, got %v", err)
	}
}

func TestStartPTYScrubbedEnvAllowlistUnsetShellFallbackAndPlanningInvalidHarness(t *testing.T) {
	t.Setenv("CART_BEARER_TOKEN", "top-secret-daemon-token")
	t.Setenv("CART_TEST_ALLOW_VAR", "allowlisted-value-42")
	t.Setenv("CART_MOCK_PLAN_CMD", `printf 'TOKEN=%s ALLOW=%s TERM=%s GIT=%s\n' "$CART_BEARER_TOKEN" "$CART_TEST_ALLOW_VAR" "$TERM" "$GIT_TERMINAL_PROMPT"`)
	t.Setenv("SHELL", "")

	srv, cleanup := newTestServer(t)
	defer cleanup()
	srv.deps.Config.Harnesses["mock"].EnvAllowlist = []string{"CART_TEST_ALLOW_VAR"}

	sockPath := filepath.Join(t.TempDir(), "env-pty.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go func() { _ = srv.ServeUnix(ctx, sockPath) }()
	waitForUnixSocket(t, sockPath)

	client, conn, err := DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// 1) Invalid harness in PTY_KIND_PLANNING must fail with InvalidArgument.
	if _, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:    cartv1.PTYKind_PTY_KIND_PLANNING,
		Harness: "nonexistent-planner",
		RepoDir: t.TempDir(),
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument for unknown harness in PTY_KIND_PLANNING, got %v", err)
	}

	// 2) Both ANALYSIS and PLANNING must scrub CART_BEARER_TOKEN while propagating EnvAllowlist + TERM + GIT_TERMINAL_PROMPT=0.
	repoDir := t.TempDir()
	for _, kind := range []cartv1.PTYKind{cartv1.PTYKind_PTY_KIND_ANALYSIS, cartv1.PTYKind_PTY_KIND_PLANNING} {
		resp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
			Kind:    kind,
			Harness: "mock",
			RepoDir: repoDir,
		})
		if err != nil {
			t.Fatalf("StartPTY(%v): %v", kind, err)
		}
		stream, err := client.AttachPTY(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := stream.Send(&cartv1.PTYFrame{SessionId: resp.SessionId}); err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		for {
			frame, rerr := stream.Recv()
			if rerr != nil {
				break
			}
			out.Write(frame.Data)
			if frame.Exited {
				break
			}
		}
		got := out.String()
		if strings.Contains(got, "top-secret-daemon-token") {
			t.Fatalf("StartPTY(%v) leaked CART_BEARER_TOKEN:\n%s", kind, got)
		}
		for _, want := range []string{"ALLOW=allowlisted-value-42", "TERM=xterm-256color", "GIT=0"} {
			if !strings.Contains(got, want) {
				t.Fatalf("StartPTY(%v) missing %q in env output:\n%s", kind, want, got)
			}
		}
	}

	// 3) Empty $SHELL + empty harness must fall back cleanly to /bin/sh and still scrub secrets.
	shellResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:    cartv1.PTYKind_PTY_KIND_ANALYSIS,
		Harness: "",
		RepoDir: repoDir,
	})
	if err != nil {
		t.Fatalf("StartPTY(ANALYSIS, empty SHELL fallback): %v", err)
	}
	shellStream, err := client.AttachPTY(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := shellStream.Send(&cartv1.PTYFrame{
		SessionId: shellResp.SessionId,
		Data:      []byte("printf 'BINSH_OK TOKEN=%s\\n' \"$CART_BEARER_TOKEN\"; exit 0\n"),
	}); err != nil {
		t.Fatal(err)
	}
	var shellOut strings.Builder
	for {
		frame, rerr := shellStream.Recv()
		if rerr != nil {
			break
		}
		shellOut.Write(frame.Data)
		if frame.Exited {
			break
		}
	}
	gotShell := shellOut.String()
	if !strings.Contains(gotShell, "BINSH_OK") {
		t.Fatalf("expected /bin/sh fallback output, got %q", gotShell)
	}
	if strings.Contains(gotShell, "top-secret-daemon-token") {
		t.Fatalf("/bin/sh fallback leaked CART_BEARER_TOKEN: %q", gotShell)
	}
}

func readPTYOutput(t *testing.T, ctx context.Context, client cartv1.CartServiceClient, sessionID string) string {
	t.Helper()
	stream, err := client.AttachPTY(ctx)
	if err != nil {
		t.Fatalf("AttachPTY(%s): %v", sessionID, err)
	}
	if err := stream.Send(&cartv1.PTYFrame{SessionId: sessionID}); err != nil {
		t.Fatalf("AttachPTY send(%s): %v", sessionID, err)
	}
	var out strings.Builder
	for {
		frame, rerr := stream.Recv()
		if rerr != nil {
			break
		}
		out.Write(frame.Data)
		if frame.Exited {
			break
		}
	}
	return out.String()
}

func TestStartPTYAnalysisSpecPathFallbackAndNoEagerMkdir(t *testing.T) {
	t.Setenv("CART_MOCK_PLAN_CMD", `printf 'ANALYSIS_PROMPT=%s\n' "$1"`)
	srv, cleanup := newTestServer(t)
	defer cleanup()

	sockPath := filepath.Join(t.TempDir(), "analysis-spec-fallback.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go func() { _ = srv.ServeUnix(ctx, sockPath) }()
	waitForUnixSocket(t, sockPath)

	client, conn, err := DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	t.Run("empty spec path generates dated slug without creating docs/cart", func(t *testing.T) {
		repoDir := t.TempDir()
		prompt := "Add OAuth Login Flow"
		before := time.Now()
		resp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
			Kind:     cartv1.PTYKind_PTY_KIND_ANALYSIS,
			Harness:  "mock",
			RepoDir:  repoDir,
			Rows:     24,
			Cols:     80,
			Prompt:   prompt,
			SpecPath: "",
		})
		after := time.Now()
		if err != nil || resp.SessionId == "" {
			t.Fatalf("StartPTY(ANALYSIS, empty SpecPath) failed: resp=%+v err=%v", resp, err)
		}

		got := readPTYOutput(t, ctx, client, resp.SessionId)
		wantBefore := plan.GenerateSpecPath(repoDir, prompt, before)
		wantAfter := plan.GenerateSpecPath(repoDir, prompt, after)
		if !strings.HasSuffix(wantBefore, "-add-oauth-login-flow-spec.md") || !strings.HasPrefix(wantBefore, "docs/cart/") {
			t.Fatalf("unexpected generated spec path format: %q", wantBefore)
		}
		matchedPath := wantBefore
		if !strings.Contains(got, "`"+wantBefore+"`") {
			if strings.Contains(got, "`"+wantAfter+"`") {
				matchedPath = wantAfter
			} else {
				t.Fatalf("analysis PTY output missing generated spec path %q (or %q), got:\n%s", wantBefore, wantAfter, got)
			}
		}
		for _, want := range []string{
			"Create parent directories (e.g., `docs/cart/`) if they do not exist when writing `" + matchedPath + "`",
			"stage and commit only `" + matchedPath + "`",
			"`git add -- " + matchedPath + ` && git commit --only -m "docs(cart): add spec ` + filepath.Base(matchedPath) + `" -- ` + matchedPath + "`",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("analysis PTY output missing %q, got:\n%s", want, got)
			}
		}
		if strings.Contains(got, "`"+plan.DefaultSpecFallback+"`") {
			t.Fatalf("analysis PTY output unexpectedly fell back to %q:\n%s", plan.DefaultSpecFallback, got)
		}
		if _, err := os.Stat(filepath.Join(repoDir, "docs", "cart")); !os.IsNotExist(err) {
			t.Fatalf("expected docs/cart NOT to be eagerly created, stat err=%v", err)
		}
	})

	t.Run("empty spec path with blank or punctuation-only prompt generates slugless dated path", func(t *testing.T) {
		for _, prompt := range []string{"", "   \t  ", "!!!///---"} {
			repoDir := t.TempDir()
			before := time.Now()
			resp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
				Kind:     cartv1.PTYKind_PTY_KIND_ANALYSIS,
				Harness:  "mock",
				RepoDir:  repoDir,
				Rows:     24,
				Cols:     80,
				Prompt:   prompt,
				SpecPath: "",
			})
			after := time.Now()
			if err != nil || resp.SessionId == "" {
				t.Fatalf("StartPTY(ANALYSIS, empty SpecPath, prompt=%q) failed: resp=%+v err=%v", prompt, resp, err)
			}

			got := readPTYOutput(t, ctx, client, resp.SessionId)
			wantBefore := plan.GenerateSpecPath(repoDir, prompt, before)
			wantAfter := plan.GenerateSpecPath(repoDir, prompt, after)
			if !strings.HasPrefix(wantBefore, "docs/cart/") || !strings.HasSuffix(wantBefore, "-spec.md") || strings.Count(filepath.Base(wantBefore), "-") != 3 {
				t.Fatalf("unexpected slugless spec path format for prompt %q: %q", prompt, wantBefore)
			}
			if !strings.Contains(got, "`"+wantBefore+"`") && !strings.Contains(got, "`"+wantAfter+"`") {
				t.Fatalf("analysis PTY output for prompt %q missing slugless path %q (or %q), got:\n%s", prompt, wantBefore, wantAfter, got)
			}
			if strings.Contains(got, "`"+plan.DefaultSpecFallback+"`") {
				t.Fatalf("analysis PTY output for prompt %q unexpectedly fell back to %q:\n%s", prompt, plan.DefaultSpecFallback, got)
			}
			if _, err := os.Stat(filepath.Join(repoDir, "docs", "cart")); !os.IsNotExist(err) {
				t.Fatalf("expected docs/cart NOT to be eagerly created for prompt %q, stat err=%v", prompt, err)
			}
		}
	})

	t.Run("whitespace spec path generates dated slug without creating docs/cart", func(t *testing.T) {
		repoDir := t.TempDir()
		prompt := "Cache Eviction Policy"
		before := time.Now()
		resp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
			Kind:     cartv1.PTYKind_PTY_KIND_ANALYSIS,
			Harness:  "mock",
			RepoDir:  repoDir,
			Rows:     24,
			Cols:     80,
			Prompt:   prompt,
			SpecPath: "   \t\n  ",
		})
		after := time.Now()
		if err != nil || resp.SessionId == "" {
			t.Fatalf("StartPTY(ANALYSIS, whitespace SpecPath) failed: resp=%+v err=%v", resp, err)
		}

		got := readPTYOutput(t, ctx, client, resp.SessionId)
		wantBefore := plan.GenerateSpecPath(repoDir, prompt, before)
		wantAfter := plan.GenerateSpecPath(repoDir, prompt, after)
		if !strings.HasSuffix(wantBefore, "-cache-eviction-policy-spec.md") || !strings.HasPrefix(wantBefore, "docs/cart/") {
			t.Fatalf("unexpected generated spec path format: %q", wantBefore)
		}
		if !strings.Contains(got, "`"+wantBefore+"`") && !strings.Contains(got, "`"+wantAfter+"`") {
			t.Fatalf("analysis PTY output missing generated spec path %q (or %q), got:\n%s", wantBefore, wantAfter, got)
		}
		if _, err := os.Stat(filepath.Join(repoDir, "docs", "cart")); !os.IsNotExist(err) {
			t.Fatalf("expected docs/cart NOT to be eagerly created, stat err=%v", err)
		}
	})

	t.Run("collision numbering appends -2-spec.md when base file exists", func(t *testing.T) {
		repoDir := t.TempDir()
		prompt := "Add OAuth Login Flow"
		before := time.Now()
		baseBefore := plan.GenerateSpecPath(repoDir, prompt, before)
		baseFull := filepath.Join(repoDir, filepath.FromSlash(baseBefore))
		if err := os.MkdirAll(filepath.Dir(baseFull), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(baseFull, []byte("# existing spec\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Guard against a midnight rollover during the test by pre-creating tomorrow's base file if needed.
		if nextDay := before.Add(5 * time.Minute); nextDay.Format("2006-01-02") != before.Format("2006-01-02") {
			nextBase := plan.GenerateSpecPath(repoDir, prompt, nextDay)
			nextFull := filepath.Join(repoDir, filepath.FromSlash(nextBase))
			if err := os.WriteFile(nextFull, []byte("# existing next-day spec\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		resp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
			Kind:     cartv1.PTYKind_PTY_KIND_ANALYSIS,
			Harness:  "mock",
			RepoDir:  repoDir,
			Rows:     24,
			Cols:     80,
			Prompt:   prompt,
			SpecPath: "",
		})
		after := time.Now()
		if err != nil || resp.SessionId == "" {
			t.Fatalf("StartPTY(ANALYSIS, collision) failed: resp=%+v err=%v", resp, err)
		}

		got := readPTYOutput(t, ctx, client, resp.SessionId)
		wantBefore := plan.GenerateSpecPath(repoDir, prompt, before)
		wantAfter := plan.GenerateSpecPath(repoDir, prompt, after)
		if !strings.HasSuffix(wantBefore, "-add-oauth-login-flow-2-spec.md") || !strings.HasSuffix(wantAfter, "-add-oauth-login-flow-2-spec.md") {
			t.Fatalf("expected collided spec path suffix -2-spec.md, got before=%q after=%q", wantBefore, wantAfter)
		}
		if !strings.Contains(got, "`"+wantBefore+"`") && !strings.Contains(got, "`"+wantAfter+"`") {
			t.Fatalf("analysis PTY output missing collided spec path %q (or %q), got:\n%s", wantBefore, wantAfter, got)
		}
		for _, candidate := range []string{wantBefore, wantAfter} {
			if _, err := os.Stat(filepath.Join(repoDir, filepath.FromSlash(candidate))); !os.IsNotExist(err) {
				t.Fatalf("expected collided spec file %q NOT to be created on disk, stat err=%v", candidate, err)
			}
		}
	})

	t.Run("explicit spec path passes through verbatim without creating directories", func(t *testing.T) {
		for _, tc := range []struct {
			input string
			want  string
		}{
			{input: "specs/custom/my-design.md", want: "specs/custom/my-design.md"},
			{input: "  specs/custom/trimmed-design.md  ", want: "specs/custom/trimmed-design.md"},
		} {
			repoDir := t.TempDir()
			resp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
				Kind:     cartv1.PTYKind_PTY_KIND_ANALYSIS,
				Harness:  "mock",
				RepoDir:  repoDir,
				Rows:     24,
				Cols:     80,
				Prompt:   "Add OAuth Login Flow",
				SpecPath: tc.input,
			})
			if err != nil || resp.SessionId == "" {
				t.Fatalf("StartPTY(ANALYSIS, explicit SpecPath=%q) failed: resp=%+v err=%v", tc.input, resp, err)
			}

			got := readPTYOutput(t, ctx, client, resp.SessionId)
			if !strings.Contains(got, "`"+tc.want+"`") {
				t.Fatalf("analysis PTY output missing explicit spec path %q, got:\n%s", tc.want, got)
			}
			if strings.Contains(got, "add-oauth-login-flow-spec.md") {
				t.Fatalf("analysis PTY output unexpectedly generated fallback path alongside explicit SpecPath:\n%s", got)
			}
			if _, err := os.Stat(filepath.Join(repoDir, "docs", "cart")); !os.IsNotExist(err) {
				t.Fatalf("expected docs/cart NOT to be eagerly created, stat err=%v", err)
			}
			if _, err := os.Stat(filepath.Join(repoDir, "specs")); !os.IsNotExist(err) {
				t.Fatalf("expected specs/ NOT to be eagerly created, stat err=%v", err)
			}
		}
	})
}

func runGitInTest(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, string(out))
	}
}

func TestPreflightPlanStructuredIssuesAndDirtyToggle(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()

	sockPath := filepath.Join(t.TempDir(), "preflight.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go func() { _ = srv.ServeUnix(ctx, sockPath) }()
	waitForUnixSocket(t, sockPath)

	client, conn, err := DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer conn.Close()

	repo := initTestRepo(t)
	// Commit .gitignore so ignored/secret.txt is classified as IGNORED under both include_dirty modes.
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("ignored/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitInTest(t, repo, "add", ".gitignore")
	runGitInTest(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "add gitignore")

	// 1) Modify committed file a/f.txt -> MODIFIED dirty_inputs warning when include_dirty=false.
	if err := os.WriteFile(filepath.Join(repo, "a", "f.txt"), []byte("modified locally\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 2) Stage new file docs/cart/staged-spec.md -> STAGED missing when include_dirty=false.
	if err := os.MkdirAll(filepath.Join(repo, "docs", "cart"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", "cart", "staged-spec.md"), []byte("# staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitInTest(t, repo, "add", "docs/cart/staged-spec.md")
	// 3) Untracked file docs/cart/untracked-spec.md -> UNTRACKED missing when include_dirty=false.
	if err := os.WriteFile(filepath.Join(repo, "docs", "cart", "untracked-spec.md"), []byte("# untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 4) Ignored file ignored/secret.txt -> IGNORED missing for both include_dirty=false and true.
	if err := os.MkdirAll(filepath.Join(repo, "ignored"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "ignored", "secret.txt"), []byte("secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	planSrc := []byte(`
def plan(root):
    return node(
        id="n1",
        base=root,
        goal="check preflight",
        inputs=[
            "a/f.txt",
            "docs/cart/staged-spec.md",
            "docs/cart/untracked-spec.md",
            "ignored/secret.txt",
            "a",
            "does/not/exist.txt",
        ],
        allow_write=["a/**"],
        executor="mock",
        oracle=cmd("true"),
        retries=0,
    )
`)

	// EvalPlan must remain pure and succeed even when declared inputs do not exist on disk.
	evalResp, err := client.EvalPlan(ctx, &cartv1.EvalPlanRequest{Source: planSrc})
	if err != nil {
		t.Fatalf("EvalPlan failed on nonexistent/uncommitted inputs: %v", err)
	}
	wantDigest := evalResp.GetGraph().GetDigest()
	if wantDigest == "" {
		t.Fatal("EvalPlan returned empty graph digest")
	}

	// PreflightPlan with include_dirty=false (and empty filename defaulting to "plan.star").
	cleanResp, err := client.PreflightPlan(ctx, &cartv1.PreflightPlanRequest{
		RepoDir:      repo,
		Source:       planSrc,
		IncludeDirty: false,
	})
	if err != nil {
		t.Fatalf("PreflightPlan(include_dirty=false): %v", err)
	}
	if cleanResp.GetGraphDigest() != wantDigest {
		t.Fatalf("PreflightPlan(include_dirty=false) digest=%q, want %q", cleanResp.GetGraphDigest(), wantDigest)
	}

	gotMissingClean := make(map[string]*cartv1.InputIssue, len(cleanResp.GetMissingInputs()))
	for _, iss := range cleanResp.GetMissingInputs() {
		if iss.GetNodeId() != "n1" {
			t.Fatalf("unexpected node_id %q on missing issue %+v", iss.GetNodeId(), iss)
		}
		if iss.GetDetail() == "" {
			t.Fatalf("expected non-empty detail on missing issue %+v", iss)
		}
		gotMissingClean[iss.GetPattern()] = iss
	}
	wantMissingClean := map[string]cartv1.InputIssueKind{
		"docs/cart/staged-spec.md":    cartv1.InputIssueKind_INPUT_ISSUE_KIND_STAGED,
		"docs/cart/untracked-spec.md": cartv1.InputIssueKind_INPUT_ISSUE_KIND_UNTRACKED,
		"ignored/secret.txt":          cartv1.InputIssueKind_INPUT_ISSUE_KIND_IGNORED,
		"a":                           cartv1.InputIssueKind_INPUT_ISSUE_KIND_DIRECTORY,
		"does/not/exist.txt":          cartv1.InputIssueKind_INPUT_ISSUE_KIND_ABSENT,
	}
	if len(gotMissingClean) != len(wantMissingClean) {
		t.Fatalf("PreflightPlan(include_dirty=false) missing count=%d, want %d: %+v", len(gotMissingClean), len(wantMissingClean), cleanResp.GetMissingInputs())
	}
	for pat, wantKind := range wantMissingClean {
		iss, ok := gotMissingClean[pat]
		if !ok {
			t.Fatalf("PreflightPlan(include_dirty=false) missing expected pattern %q", pat)
		}
		if iss.GetKind() != wantKind {
			t.Fatalf("pattern %q kind=%v, want %v", pat, iss.GetKind(), wantKind)
		}
	}
	if got := gotMissingClean["docs/cart/staged-spec.md"].GetMatchedPaths(); len(got) != 1 || got[0] != "docs/cart/staged-spec.md" {
		t.Fatalf("STAGED matched_paths=%v, want [docs/cart/staged-spec.md]", got)
	}
	if got := gotMissingClean["docs/cart/untracked-spec.md"].GetMatchedPaths(); len(got) != 1 || got[0] != "docs/cart/untracked-spec.md" {
		t.Fatalf("UNTRACKED matched_paths=%v, want [docs/cart/untracked-spec.md]", got)
	}
	if got := gotMissingClean["ignored/secret.txt"].GetMatchedPaths(); len(got) != 1 || got[0] != "ignored/" {
		t.Fatalf("IGNORED matched_paths=%v, want [ignored/]", got)
	}
	if !strings.Contains(gotMissingClean["a"].GetDetail(), "a/**") {
		t.Fatalf("DIRECTORY detail=%q, want hint for a/**", gotMissingClean["a"].GetDetail())
	}

	if len(cleanResp.GetDirtyInputs()) != 1 {
		t.Fatalf("PreflightPlan(include_dirty=false) dirty_inputs=%+v, want 1 MODIFIED issue", cleanResp.GetDirtyInputs())
	}
	dirtyIss := cleanResp.GetDirtyInputs()[0]
	if dirtyIss.GetNodeId() != "n1" || dirtyIss.GetPattern() != "a/f.txt" || dirtyIss.GetKind() != cartv1.InputIssueKind_INPUT_ISSUE_KIND_MODIFIED {
		t.Fatalf("unexpected dirty issue: %+v", dirtyIss)
	}
	if got := dirtyIss.GetMatchedPaths(); len(got) != 1 || got[0] != "a/f.txt" {
		t.Fatalf("MODIFIED matched_paths=%v, want [a/f.txt]", got)
	}
	if dirtyIss.GetDetail() == "" {
		t.Fatal("expected non-empty detail on MODIFIED dirty issue")
	}

	// PreflightPlan with include_dirty=true resolves STAGED, UNTRACKED, and MODIFIED,
	// while IGNORED, DIRECTORY, and ABSENT remain blocking missing_inputs.
	dirtyResp, err := client.PreflightPlan(ctx, &cartv1.PreflightPlanRequest{
		RepoDir:      repo,
		Filename:     "custom.star",
		Source:       planSrc,
		IncludeDirty: true,
	})
	if err != nil {
		t.Fatalf("PreflightPlan(include_dirty=true): %v", err)
	}
	if dirtyResp.GetGraphDigest() != wantDigest {
		t.Fatalf("PreflightPlan(include_dirty=true) digest=%q, want %q", dirtyResp.GetGraphDigest(), wantDigest)
	}
	if len(dirtyResp.GetDirtyInputs()) != 0 {
		t.Fatalf("PreflightPlan(include_dirty=true) expected 0 dirty_inputs, got %+v", dirtyResp.GetDirtyInputs())
	}
	gotMissingDirty := make(map[string]cartv1.InputIssueKind, len(dirtyResp.GetMissingInputs()))
	for _, iss := range dirtyResp.GetMissingInputs() {
		gotMissingDirty[iss.GetPattern()] = iss.GetKind()
	}
	wantMissingDirty := map[string]cartv1.InputIssueKind{
		"ignored/secret.txt": cartv1.InputIssueKind_INPUT_ISSUE_KIND_IGNORED,
		"a":                  cartv1.InputIssueKind_INPUT_ISSUE_KIND_DIRECTORY,
		"does/not/exist.txt": cartv1.InputIssueKind_INPUT_ISSUE_KIND_ABSENT,
	}
	if len(gotMissingDirty) != len(wantMissingDirty) {
		t.Fatalf("PreflightPlan(include_dirty=true) missing=%+v, want %+v", gotMissingDirty, wantMissingDirty)
	}
	for pat, wantKind := range wantMissingDirty {
		if gotMissingDirty[pat] != wantKind {
			t.Fatalf("PreflightPlan(include_dirty=true) pattern %q kind=%v, want %v", pat, gotMissingDirty[pat], wantKind)
		}
	}
}

func TestPreflightPlanValidationErrors(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()

	sockPath := filepath.Join(t.TempDir(), "preflight-err.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go func() { _ = srv.ServeUnix(ctx, sockPath) }()
	waitForUnixSocket(t, sockPath)

	client, conn, err := DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer conn.Close()

	validPlan := []byte(`
def plan(root):
    return node(id="n1", base=root, goal="noop", inputs=[], allow_write=["a/**"], executor="mock", oracle=cmd("true"), retries=0)
`)
	repo := initTestRepo(t)

	// Empty and whitespace-only repo_dir -> InvalidArgument.
	for _, repoDir := range []string{"", "   \t\n "} {
		if _, err := client.PreflightPlan(ctx, &cartv1.PreflightPlanRequest{
			RepoDir: repoDir,
			Source:  validPlan,
		}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("PreflightPlan(repo_dir=%q) code=%v (err=%v), want InvalidArgument", repoDir, status.Code(err), err)
		}
	}

	// Invalid Starlark -> InvalidArgument.
	if _, err := client.PreflightPlan(ctx, &cartv1.PreflightPlanRequest{
		RepoDir:  repo,
		Filename: "broken.star",
		Source:   []byte("def plan(:\n"),
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("PreflightPlan(invalid starlark) code=%v (err=%v), want InvalidArgument", status.Code(err), err)
	}

	// Non-Git directory -> FailedPrecondition.
	nonGitDir := t.TempDir()
	if _, err := client.PreflightPlan(ctx, &cartv1.PreflightPlanRequest{
		RepoDir: nonGitDir,
		Source:  validPlan,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("PreflightPlan(non-git dir) code=%v (err=%v), want FailedPrecondition", status.Code(err), err)
	}

	// Git repo with unborn/unresolvable HEAD -> FailedPrecondition.
	emptyGitDir := t.TempDir()
	runGitInTest(t, emptyGitDir, "init", "-b", "main")
	if _, err := client.PreflightPlan(ctx, &cartv1.PreflightPlanRequest{
		RepoDir: emptyGitDir,
		Source:  validPlan,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("PreflightPlan(unborn HEAD) code=%v (err=%v), want FailedPrecondition", status.Code(err), err)
	}
}

func TestEvalPlanPureAndApproveAndStartRunFailsFastOnMissingInputs(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()

	sockPath := filepath.Join(t.TempDir(), "preflight-start.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go func() { _ = srv.ServeUnix(ctx, sockPath) }()
	waitForUnixSocket(t, sockPath)

	client, conn, err := DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer conn.Close()

	repo := initTestRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, "docs", "cart"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", "cart", "staged-spec.md"), []byte("# spec\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitInTest(t, repo, "add", "docs/cart/staged-spec.md")

	planSrc := []byte(`
def plan(root):
    return node(
        id="n1",
        base=root,
        goal="read staged spec",
        inputs=["docs/cart/staged-spec.md", "docs/cart/nonexistent-spec.md"],
        allow_write=["a/**"],
        executor="mock",
        oracle=cmd("true"),
        retries=0,
    )
`)

	// EvalPlan remains pure and succeeds even when inputs do not exist on disk.
	evalResp, err := client.EvalPlan(ctx, &cartv1.EvalPlanRequest{
		Filename: "plan.star",
		Source:   planSrc,
	})
	if err != nil || evalResp.GetGraph().GetDigest() == "" {
		t.Fatalf("EvalPlan failed on missing inputs: resp=%+v err=%v", evalResp, err)
	}

	// ApproveAndStartRun must fail fast with FailedPrecondition and create zero runs.
	_, err = client.ApproveAndStartRun(ctx, &cartv1.ApproveAndStartRunRequest{
		RepoDir:        repo,
		Filename:       "plan.star",
		Source:         planSrc,
		ExpectedDigest: evalResp.GetGraph().GetDigest(),
		IncludeDirty:   false,
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("ApproveAndStartRun(missing inputs) code=%v (err=%v), want FailedPrecondition", status.Code(err), err)
	}
	if !strings.Contains(err.Error(), "docs/cart/staged-spec.md") || !strings.Contains(err.Error(), "docs/cart/nonexistent-spec.md") {
		t.Fatalf("ApproveAndStartRun error missing expected input diagnostics: %v", err)
	}

	runsResp, err := client.ListRuns(ctx, &cartv1.ListRunsRequest{})
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runsResp.GetRuns()) != 0 {
		t.Fatalf("expected 0 runs after failed ApproveAndStartRun, got %d: %+v", len(runsResp.GetRuns()), runsResp.GetRuns())
	}
}

func writeTestADR(t *testing.T, repoDir, id, title, st, date, extraFrontmatter, body string) string {
	t.Helper()
	relPath := adr.PathForID(id)
	fullPath := filepath.Join(repoDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(fullPath), err)
	}
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("title: " + title + "\n")
	b.WriteString("status: " + st + "\n")
	b.WriteString("date: " + date + "\n")
	if extraFrontmatter != "" {
		b.WriteString(extraFrontmatter)
		if !strings.HasSuffix(extraFrontmatter, "\n") {
			b.WriteByte('\n')
		}
	}
	b.WriteString("---\n\n")
	b.WriteString(body)
	if !strings.HasSuffix(body, "\n") {
		b.WriteByte('\n')
	}
	content := b.String()
	if err := os.WriteFile(fullPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write ADR %s: %v", relPath, err)
	}
	return content
}

func runGitOutputInTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, string(out))
	}
	return string(out)
}

func TestADRsRPCListGetValidate(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()

	sockPath := filepath.Join(t.TempDir(), "adr-rpc.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go func() { _ = srv.ServeUnix(ctx, sockPath) }()
	waitForUnixSocket(t, sockPath)

	client, conn, err := DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer conn.Close()

	// 1) Blank repo_dir must fail with InvalidArgument across all 4 ADR RPCs.
	for _, blank := range []string{"", "   \t\n"} {
		if _, err := client.ListADRs(ctx, &cartv1.ListADRsRequest{RepoDir: blank}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("ListADRs(repo_dir=%q) code=%v, want InvalidArgument", blank, status.Code(err))
		}
		if _, err := client.GetADR(ctx, &cartv1.GetADRRequest{RepoDir: blank, Id: "2026-12-17-a"}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("GetADR(repo_dir=%q) code=%v, want InvalidArgument", blank, status.Code(err))
		}
		if _, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
			RepoDir:      blank,
			Id:           "2026-12-17-a",
			TargetStatus: cartv1.ADRStatus_ADR_STATUS_APPROVED,
		}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("TransitionADR(repo_dir=%q) code=%v, want InvalidArgument", blank, status.Code(err))
		}
		if _, err := client.ValidateADRs(ctx, &cartv1.ValidateADRsRequest{RepoDir: blank}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("ValidateADRs(repo_dir=%q) code=%v, want InvalidArgument", blank, status.Code(err))
		}
	}

	// 2) Missing docs/adr/ directory is valid and represents zero ADRs.
	repo := t.TempDir()
	emptyList, err := client.ListADRs(ctx, &cartv1.ListADRsRequest{RepoDir: repo})
	if err != nil || len(emptyList.GetAdrs()) != 0 || len(emptyList.GetValidationErrors()) != 0 {
		t.Fatalf("ListADRs(missing dir) = %+v, err=%v", emptyList, err)
	}
	emptyVal, err := client.ValidateADRs(ctx, &cartv1.ValidateADRsRequest{RepoDir: repo})
	if err != nil || !emptyVal.GetValid() || len(emptyVal.GetAdrs()) != 0 || len(emptyVal.GetErrors()) != 0 {
		t.Fatalf("ValidateADRs(missing dir) = %+v, err=%v", emptyVal, err)
	}
	if _, err := client.GetADR(ctx, &cartv1.GetADRRequest{RepoDir: repo, Id: "2026-12-17-missing"}); status.Code(err) != codes.NotFound {
		t.Fatalf("GetADR(missing dir) code=%v, want NotFound", status.Code(err))
	}

	// 3) Populate docs/adr/ with README.md and 3 ADRs (written out of order to test sorting).
	rawProp := writeTestADR(t, repo, "2026-12-17-zeta-proposal", "Zeta Proposal", "proposed", "2026-12-17", "", "# Zeta\n\nProposal body.")
	rawAppr := writeTestADR(t, repo, "2026-12-17-beta-approved", "Beta Approved", "approved", "2026-12-17", "approved_at: 2026-12-17T10:00:00Z", "# Beta\n\nApproved body.")
	rawImpl := writeTestADR(t, repo, "2026-12-17-alpha-impl", "Alpha Implemented", "implemented", "2026-12-17", "approved_at: 2026-12-16T09:00:00Z\nimplemented_at: 2026-12-17T11:00:00Z", "# Alpha\n\nImplemented body.")
	if err := os.WriteFile(filepath.Join(repo, "docs", "adr", "README.md"), []byte("# ADR Index\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// ListADRs with UNSPECIFIED returns all 3 sorted ascending by ID.
	allResp, err := client.ListADRs(ctx, &cartv1.ListADRsRequest{RepoDir: repo})
	if err != nil {
		t.Fatalf("ListADRs(all): %v", err)
	}
	if len(allResp.GetValidationErrors()) != 0 {
		t.Fatalf("unexpected validation errors: %+v", allResp.GetValidationErrors())
	}
	if len(allResp.GetAdrs()) != 3 {
		t.Fatalf("ListADRs(all) count=%d, want 3: %+v", len(allResp.GetAdrs()), allResp.GetAdrs())
	}
	wantIDs := []string{"2026-12-17-alpha-impl", "2026-12-17-beta-approved", "2026-12-17-zeta-proposal"}
	for i, wantID := range wantIDs {
		if got := allResp.GetAdrs()[i].GetId(); got != wantID {
			t.Fatalf("ListADRs[%d].Id = %q, want %q", i, got, wantID)
		}
	}
	if a := allResp.GetAdrs()[0]; a.GetStatus() != cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED ||
		a.GetTitle() != "Alpha Implemented" ||
		a.GetDate() != "2026-12-17" ||
		a.GetApprovedAt() != "2026-12-16T09:00:00Z" ||
		a.GetImplementedAt() != "2026-12-17T11:00:00Z" ||
		a.GetPath() != "docs/adr/2026-12-17-alpha-impl.md" {
		t.Fatalf("unexpected ADRInfo metadata: %+v", a)
	}

	// ListADRs with status_filter.
	for _, tc := range []struct {
		filter cartv1.ADRStatus
		wantID string
	}{
		{cartv1.ADRStatus_ADR_STATUS_PROPOSED, "2026-12-17-zeta-proposal"},
		{cartv1.ADRStatus_ADR_STATUS_APPROVED, "2026-12-17-beta-approved"},
		{cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED, "2026-12-17-alpha-impl"},
	} {
		resp, err := client.ListADRs(ctx, &cartv1.ListADRsRequest{RepoDir: repo, StatusFilter: tc.filter})
		if err != nil {
			t.Fatalf("ListADRs(filter=%v): %v", tc.filter, err)
		}
		if len(resp.GetAdrs()) != 1 || resp.GetAdrs()[0].GetId() != tc.wantID {
			t.Fatalf("ListADRs(filter=%v) = %+v, want [%s]", tc.filter, resp.GetAdrs(), tc.wantID)
		}
	}
	if _, err := client.ListADRs(ctx, &cartv1.ListADRsRequest{RepoDir: repo, StatusFilter: cartv1.ADRStatus(99)}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("ListADRs(unknown filter) code=%v, want InvalidArgument", status.Code(err))
	}

	// GetADR by canonical ID and by repo-relative path.
	getByID, err := client.GetADR(ctx, &cartv1.GetADRRequest{RepoDir: repo, Id: "2026-12-17-beta-approved"})
	if err != nil {
		t.Fatalf("GetADR(by ID): %v", err)
	}
	if getByID.GetInfo().GetId() != "2026-12-17-beta-approved" || getByID.GetInfo().GetStatus() != cartv1.ADRStatus_ADR_STATUS_APPROVED || getByID.GetContent() != rawAppr {
		t.Fatalf("GetADR(by ID) mismatch: info=%+v content=%q", getByID.GetInfo(), getByID.GetContent())
	}
	getByPath, err := client.GetADR(ctx, &cartv1.GetADRRequest{RepoDir: repo, Id: "docs/adr/2026-12-17-zeta-proposal.md"})
	if err != nil {
		t.Fatalf("GetADR(by path): %v", err)
	}
	if getByPath.GetInfo().GetId() != "2026-12-17-zeta-proposal" || getByPath.GetContent() != rawProp {
		t.Fatalf("GetADR(by path) mismatch: info=%+v content=%q", getByPath.GetInfo(), getByPath.GetContent())
	}
	getImpl, err := client.GetADR(ctx, &cartv1.GetADRRequest{RepoDir: repo, Id: "2026-12-17-alpha-impl"})
	if err != nil || getImpl.GetContent() != rawImpl {
		t.Fatalf("GetADR(impl) err=%v content=%q", err, getImpl.GetContent())
	}

	// GetADR invalid syntax -> InvalidArgument, absent -> NotFound.
	for _, badRef := range []string{"", "not-a-valid-id", "../2026-12-17-alpha-impl", "docs/adr/README.md"} {
		if _, err := client.GetADR(ctx, &cartv1.GetADRRequest{RepoDir: repo, Id: badRef}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("GetADR(id=%q) code=%v, want InvalidArgument", badRef, status.Code(err))
		}
	}
	if _, err := client.GetADR(ctx, &cartv1.GetADRRequest{RepoDir: repo, Id: "2026-12-17-absent"}); status.Code(err) != codes.NotFound {
		t.Fatalf("GetADR(absent) code=%v, want NotFound", status.Code(err))
	}

	// ValidateADRs when clean.
	valClean, err := client.ValidateADRs(ctx, &cartv1.ValidateADRsRequest{RepoDir: repo})
	if err != nil || !valClean.GetValid() || len(valClean.GetAdrs()) != 3 || len(valClean.GetErrors()) != 0 {
		t.Fatalf("ValidateADRs(clean) = %+v, err=%v", valClean, err)
	}

	// 4) Add a malformed ADR file and a forbidden subdirectory -> verify validation_errors and GetADR FailedPrecondition.
	if err := os.WriteFile(filepath.Join(repo, "docs", "adr", "2026-12-18-broken.md"), []byte("no frontmatter\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "docs", "adr", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}

	listBroken, err := client.ListADRs(ctx, &cartv1.ListADRsRequest{RepoDir: repo})
	if err != nil {
		t.Fatalf("ListADRs(with broken): %v", err)
	}
	if len(listBroken.GetAdrs()) != 3 || len(listBroken.GetValidationErrors()) != 2 {
		t.Fatalf("ListADRs(with broken) adrs=%d errs=%+v", len(listBroken.GetAdrs()), listBroken.GetValidationErrors())
	}

	valBroken, err := client.ValidateADRs(ctx, &cartv1.ValidateADRsRequest{RepoDir: repo})
	if err != nil {
		t.Fatalf("ValidateADRs(with broken): %v", err)
	}
	if valBroken.GetValid() || len(valBroken.GetAdrs()) != 3 || len(valBroken.GetErrors()) != 2 {
		t.Fatalf("ValidateADRs(with broken) = %+v", valBroken)
	}

	// GetADR on the broken ADR returns FailedPrecondition; valid ADR still succeeds; absent still returns NotFound.
	if _, err := client.GetADR(ctx, &cartv1.GetADRRequest{RepoDir: repo, Id: "2026-12-18-broken"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("GetADR(broken) code=%v (err=%v), want FailedPrecondition", status.Code(err), err)
	}
	if _, err := client.GetADR(ctx, &cartv1.GetADRRequest{RepoDir: repo, Id: "2026-12-17-alpha-impl"}); err != nil {
		t.Fatalf("GetADR(valid while another is broken) failed: %v", err)
	}
	if _, err := client.GetADR(ctx, &cartv1.GetADRRequest{RepoDir: repo, Id: "2026-12-18-absent"}); status.Code(err) != codes.NotFound {
		t.Fatalf("GetADR(absent while another is broken) code=%v, want NotFound", status.Code(err))
	}
}

func TestTransitionADRLifecycleIllegalCodesAndCommitIsolation(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()

	sockPath := filepath.Join(t.TempDir(), "adr-transition.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go func() { _ = srv.ServeUnix(ctx, sockPath) }()
	waitForUnixSocket(t, sockPath)

	client, conn, err := DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer conn.Close()

	// 1) Non-git directory with commit=true fails with FailedPrecondition and leaves file untouched.
	nonGitDir := t.TempDir()
	nonGitID := "2026-12-17-non-git"
	nonGitOrig := writeTestADR(t, nonGitDir, nonGitID, "Non Git", "proposed", "2026-12-17", "", "# Body")
	if _, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
		RepoDir:      nonGitDir,
		Id:           nonGitID,
		TargetStatus: cartv1.ADRStatus_ADR_STATUS_APPROVED,
		Commit:       true,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("TransitionADR(non-git, commit=true) code=%v (err=%v), want FailedPrecondition", status.Code(err), err)
	}
	diskNonGit, err := os.ReadFile(filepath.Join(nonGitDir, filepath.FromSlash(adr.PathForID(nonGitID))))
	if err != nil || string(diskNonGit) != nonGitOrig {
		t.Fatalf("non-git ADR was modified despite commit precheck failure: err=%v got=%q", err, string(diskNonGit))
	}

	// 2) Set up a Git repo with local git identity (so TransitionFile's git commit succeeds).
	repo := initTestRepo(t)
	runGitInTest(t, repo, "config", "user.name", "Test User")
	runGitInTest(t, repo, "config", "user.email", "test@example.com")
	runGitInTest(t, repo, "config", "commit.gpgsign", "false")

	idCommit := "2026-12-17-commit-isolation"
	idNoCommit := "2026-12-17-working-tree-only"
	idBroken := "2026-12-17-broken-adr"
	writeTestADR(t, repo, idCommit, "Commit Isolation", "proposed", "2026-12-17", "", "# Commit Isolation\n\nBody.")
	writeTestADR(t, repo, idNoCommit, "Working Tree Only", "proposed", "2026-12-17", "", "# Working Tree\n\nBody.")
	if err := os.WriteFile(filepath.Join(repo, "docs", "adr", idBroken+".md"), []byte("broken content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitInTest(t, repo, "add", "docs/adr/"+idCommit+".md", "docs/adr/"+idNoCommit+".md", "dirty.txt")
	runGitInTest(t, repo, "commit", "-m", "add test ADRs and dirty.txt")
	headBefore := strings.TrimSpace(runGitOutputInTest(t, repo, "rev-parse", "HEAD"))

	// Create unrelated staged, unstaged-modified, and untracked files to verify --commit isolation.
	if err := os.WriteFile(filepath.Join(repo, "staged.txt"), []byte("staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitInTest(t, repo, "add", "staged.txt")
	if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("v2-unstaged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3) Validate InvalidArgument, NotFound, and FailedPrecondition error codes.
	for _, badTarget := range []cartv1.ADRStatus{
		cartv1.ADRStatus_ADR_STATUS_UNSPECIFIED,
		cartv1.ADRStatus_ADR_STATUS_PROPOSED,
		cartv1.ADRStatus(99),
	} {
		if _, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
			RepoDir:      repo,
			Id:           idCommit,
			TargetStatus: badTarget,
		}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("TransitionADR(target=%v) code=%v, want InvalidArgument", badTarget, status.Code(err))
		}
	}
	if _, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
		RepoDir:      repo,
		Id:           "bad-ref-syntax",
		TargetStatus: cartv1.ADRStatus_ADR_STATUS_APPROVED,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("TransitionADR(bad id) code=%v, want InvalidArgument", status.Code(err))
	}
	if _, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
		RepoDir:      repo,
		Id:           "2026-12-17-does-not-exist",
		TargetStatus: cartv1.ADRStatus_ADR_STATUS_APPROVED,
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("TransitionADR(missing) code=%v, want NotFound", status.Code(err))
	}
	if _, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
		RepoDir:      repo,
		Id:           idBroken,
		TargetStatus: cartv1.ADRStatus_ADR_STATUS_APPROVED,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("TransitionADR(broken ADR) code=%v, want FailedPrecondition", status.Code(err))
	}

	// Illegal: proposed -> implemented.
	if _, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
		RepoDir:      repo,
		Id:           idCommit,
		TargetStatus: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("TransitionADR(proposed->implemented) code=%v, want FailedPrecondition", status.Code(err))
	}

	// 4) Working-tree transition (commit=false) updates disk without creating a commit.
	wtResp, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
		RepoDir:      repo,
		Id:           idNoCommit,
		TargetStatus: cartv1.ADRStatus_ADR_STATUS_APPROVED,
		Commit:       false,
	})
	if err != nil {
		t.Fatalf("TransitionADR(commit=false): %v", err)
	}
	if wtResp.GetCommitted() || wtResp.GetCommitSha() != "" || wtResp.GetDetail() == "" {
		t.Fatalf("unexpected commit=false response: %+v", wtResp)
	}
	if wtResp.GetInfo().GetStatus() != cartv1.ADRStatus_ADR_STATUS_APPROVED || wtResp.GetInfo().GetApprovedAt() == "" {
		t.Fatalf("unexpected ADRInfo after commit=false approve: %+v", wtResp.GetInfo())
	}
	if headNow := strings.TrimSpace(runGitOutputInTest(t, repo, "rev-parse", "HEAD")); headNow != headBefore {
		t.Fatalf("commit=false unexpectedly moved HEAD from %s to %s", headBefore, headNow)
	}

	// 5) Committed transition proposed -> approved (using repo-relative path) isolates only the target ADR file.
	approveResp, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
		RepoDir:      repo,
		Id:           adr.PathForID(idCommit),
		TargetStatus: cartv1.ADRStatus_ADR_STATUS_APPROVED,
		Commit:       true,
	})
	if err != nil {
		t.Fatalf("TransitionADR(approve, commit=true): %v", err)
	}
	if !approveResp.GetCommitted() || approveResp.GetCommitSha() == "" || approveResp.GetInfo().GetStatus() != cartv1.ADRStatus_ADR_STATUS_APPROVED || approveResp.GetInfo().GetApprovedAt() == "" {
		t.Fatalf("unexpected approve commit response: %+v", approveResp)
	}
	if msg := strings.TrimSpace(runGitOutputInTest(t, repo, "log", "-1", "--format=%s")); msg != "adr: approve "+idCommit {
		t.Fatalf("approve commit msg=%q, want %q", msg, "adr: approve "+idCommit)
	}
	if touched := strings.TrimSpace(runGitOutputInTest(t, repo, "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD")); touched != adr.PathForID(idCommit) {
		t.Fatalf("approve commit touched %q, want ONLY %q", touched, adr.PathForID(idCommit))
	}
	gitStatus := runGitOutputInTest(t, repo, "status", "--porcelain")
	for _, wantLine := range []string{"A  staged.txt", " M dirty.txt", "?? untracked.txt"} {
		if !strings.Contains(gitStatus, wantLine) {
			t.Fatalf("unrelated working tree entry %q lost after commit=true approve; git status:\n%s", wantLine, gitStatus)
		}
	}

	// Illegal: approved -> approved.
	if _, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
		RepoDir:      repo,
		Id:           idCommit,
		TargetStatus: cartv1.ADRStatus_ADR_STATUS_APPROVED,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("TransitionADR(approved->approved) code=%v, want FailedPrecondition", status.Code(err))
	}

	// 6) Committed transition approved -> implemented (using canonical ID).
	implResp, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
		RepoDir:      repo,
		Id:           idCommit,
		TargetStatus: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED,
		Commit:       true,
	})
	if err != nil {
		t.Fatalf("TransitionADR(implement, commit=true): %v", err)
	}
	if !implResp.GetCommitted() || implResp.GetCommitSha() == "" || implResp.GetCommitSha() == approveResp.GetCommitSha() {
		t.Fatalf("unexpected implement commit response: %+v", implResp)
	}
	if implResp.GetInfo().GetStatus() != cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED ||
		implResp.GetInfo().GetApprovedAt() == "" ||
		implResp.GetInfo().GetImplementedAt() == "" {
		t.Fatalf("unexpected ADRInfo after implement: %+v", implResp.GetInfo())
	}
	if msg := strings.TrimSpace(runGitOutputInTest(t, repo, "log", "-1", "--format=%s")); msg != "adr: implement "+idCommit {
		t.Fatalf("implement commit msg=%q, want %q", msg, "adr: implement "+idCommit)
	}
	if touched := strings.TrimSpace(runGitOutputInTest(t, repo, "diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD")); touched != adr.PathForID(idCommit) {
		t.Fatalf("implement commit touched %q, want ONLY %q", touched, adr.PathForID(idCommit))
	}

	// Illegal: implemented -> approved and implemented -> implemented.
	if _, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
		RepoDir:      repo,
		Id:           idCommit,
		TargetStatus: cartv1.ADRStatus_ADR_STATUS_APPROVED,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("TransitionADR(implemented->approved) code=%v, want FailedPrecondition", status.Code(err))
	}
	if _, err := client.TransitionADR(ctx, &cartv1.TransitionADRRequest{
		RepoDir:      repo,
		Id:           idCommit,
		TargetStatus: cartv1.ADRStatus_ADR_STATUS_IMPLEMENTED,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("TransitionADR(implemented->implemented) code=%v, want FailedPrecondition", status.Code(err))
	}
}

func TestEvalPlanAndGetRunPropagateNodeSpecAdrs(t *testing.T) {
	srv, cleanup := newTestServer(t)
	defer cleanup()

	sockPath := filepath.Join(t.TempDir(), "node-adrs.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go func() { _ = srv.ServeUnix(ctx, sockPath) }()
	waitForUnixSocket(t, sockPath)

	client, conn, err := DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer conn.Close()

	planSrc := []byte(`
def plan(root):
    s1 = node(
        id="n1",
        base=root,
        goal="step 1",
        inputs=[],
        allow_write=["a/**"],
        adrs=["docs/adr/2026-12-17-beta.md", "2026-12-17-alpha", "2026-12-17-alpha"],
        executor="mock",
        oracle=cmd("true"),
        retries=0,
    )
    s2 = node(
        id="n2",
        base=root,
        goal="step 2",
        inputs=[],
        allow_write=["b/**"],
        executor="mock",
        oracle=cmd("true"),
        retries=0,
    )
    return merge(
        id="m1",
        base=root,
        candidates=[s1, s2],
        goal="merge branches",
        inputs=[],
        allow_write=["a/**", "b/**"],
        adrs=["docs/adr/2026-12-17-alpha.md"],
        executor="mock",
        oracle=cmd("true"),
        retries=0,
    )
`)

	evalResp, err := client.EvalPlan(ctx, &cartv1.EvalPlanRequest{Filename: "plan.star", Source: planSrc})
	if err != nil {
		t.Fatalf("EvalPlan: %v", err)
	}
	assertNodeADRs := func(label string, g *cartv1.GraphIR) {
		t.Helper()
		byID := make(map[string]*cartv1.NodeSpec, len(g.GetNodes()))
		for _, n := range g.GetNodes() {
			byID[n.GetId()] = n
		}
		gotN1 := byID["n1"].GetAdrs()
		if len(gotN1) != 2 || gotN1[0] != "2026-12-17-alpha" || gotN1[1] != "2026-12-17-beta" {
			t.Fatalf("%s: n1.Adrs = %v, want [2026-12-17-alpha 2026-12-17-beta]", label, gotN1)
		}
		if gotN2 := byID["n2"].GetAdrs(); len(gotN2) != 0 {
			t.Fatalf("%s: n2.Adrs = %v, want empty", label, gotN2)
		}
		gotM1 := byID["m1"].GetAdrs()
		if len(gotM1) != 1 || gotM1[0] != "2026-12-17-alpha" {
			t.Fatalf("%s: m1.Adrs = %v, want [2026-12-17-alpha]", label, gotM1)
		}
	}
	assertNodeADRs("EvalPlan", evalResp.GetGraph())

	// Also verify GetRun propagates NodeSpec.Adrs via graphToProto.
	repo := initTestRepo(t)
	writeTestADR(t, repo, "2026-12-17-alpha", "Alpha", "approved", "2026-12-17", "", "# Alpha")
	writeTestADR(t, repo, "2026-12-17-beta", "Beta", "approved", "2026-12-17", "", "# Beta")
	runGitInTest(t, repo, "add", "docs/adr")
	runGitInTest(t, repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "add approved ADRs")

	startResp, err := client.ApproveAndStartRun(ctx, &cartv1.ApproveAndStartRunRequest{
		RepoDir:        repo,
		Filename:       "plan.star",
		Source:         planSrc,
		ExpectedDigest: evalResp.GetGraph().GetDigest(),
	})
	if err != nil {
		t.Fatalf("ApproveAndStartRun: %v", err)
	}
	runResp, err := client.GetRun(ctx, &cartv1.GetRunRequest{RunId: startResp.GetRunId()})
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	assertNodeADRs("GetRun", runResp.GetGraph())
}

func TestStartPTYADRProposeAndADRIdsInjection(t *testing.T) {
	t.Setenv("CART_BEARER_TOKEN", "top-secret-adr-token")
	t.Setenv("CART_MOCK_PLAN_CMD", `printf 'PROMPT_BEGIN\n%s\nPROMPT_END\nTOKEN=%s\n' "$1" "$CART_BEARER_TOKEN"`)
	t.Setenv("SHELL", "/bin/sh")

	srv, cleanup := newTestServer(t)
	defer cleanup()

	sockPath := filepath.Join(t.TempDir(), "adr-pty.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go func() { _ = srv.ServeUnix(ctx, sockPath) }()
	waitForUnixSocket(t, sockPath)

	client, conn, err := DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer conn.Close()

	repo := t.TempDir()
	implID := "2026-12-17-embedded-nats"
	apprOneID := "2026-12-17-adr-enforcement"
	apprTwoID := "2026-12-17-zero-cgo-policy"
	propID := "2026-12-17-draft-idea"
	writeTestADR(t, repo, implID, "Use Embedded NATS", "implemented", "2026-12-17", "", "# Embedded NATS")
	writeTestADR(t, repo, apprOneID, "ADR Enforcement", "approved", "2026-12-17", "", "# ADR Enforcement")
	writeTestADR(t, repo, apprTwoID, "Zero CGO Policy", "approved", "2026-12-17", "", "# Zero CGO")
	writeTestADR(t, repo, propID, "Draft Idea", "proposed", "2026-12-17", "", "# Draft")

	// 1) PTY_KIND_ANALYSIS injects Implemented + selected Approved ADRs and rejects proposed/unknown ADRs.
	analysisResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:     cartv1.PTYKind_PTY_KIND_ANALYSIS,
		Harness:  "mock",
		RepoDir:  repo,
		Prompt:   "design cache",
		SpecPath: "docs/cart/cache-spec.md",
		AdrIds:   []string{adr.PathForID(apprOneID), implID},
	})
	if err != nil {
		t.Fatalf("StartPTY(ANALYSIS with adr_ids): %v", err)
	}
	analysisOut := readPTYOutput(t, ctx, client, analysisResp.GetSessionId())
	for _, want := range []string{
		"Implemented ADRs",
		implID + " [implemented] — Use Embedded NATS (docs/adr/" + implID + ".md)",
		"Selected Approved ADRs",
		apprOneID + " [approved] — ADR Enforcement (docs/adr/" + apprOneID + ".md)",
	} {
		if !strings.Contains(analysisOut, want) {
			t.Fatalf("ANALYSIS prompt missing %q:\n%s", want, analysisOut)
		}
	}
	for _, forbidden := range []string{apprTwoID, propID, "top-secret-adr-token"} {
		if strings.Contains(analysisOut, forbidden) {
			t.Fatalf("ANALYSIS prompt unexpectedly contained %q:\n%s", forbidden, analysisOut)
		}
	}

	// 2) PTY_KIND_PLANNING injects ADR section + selected Approved IDs (excluding already-implemented IDs).
	planResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:     cartv1.PTYKind_PTY_KIND_PLANNING,
		Harness:  "mock",
		RepoDir:  repo,
		Prompt:   "build plan",
		PlanPath: "plan.star",
		AdrIds:   []string{apprOneID, implID},
	})
	if err != nil {
		t.Fatalf("StartPTY(PLANNING with adr_ids): %v", err)
	}
	planOut := readPTYOutput(t, ctx, client, planResp.GetSessionId())
	for _, want := range []string{
		"Implemented ADRs",
		implID + " [implemented]",
		"Selected Approved ADRs",
		apprOneID + " [approved]",
		"Selected Approved ADR IDs to wire into relevant `node(...)` and `merge(...)` steps via `adrs=[...]`: " + apprOneID,
		"adrs=[...]",
	} {
		if !strings.Contains(planOut, want) {
			t.Fatalf("PLANNING prompt missing %q:\n%s", want, planOut)
		}
	}
	for _, forbidden := range []string{apprTwoID, propID, "via `adrs=[...]`: " + apprOneID + ", " + implID} {
		if strings.Contains(planOut, forbidden) {
			t.Fatalf("PLANNING prompt unexpectedly contained %q:\n%s", forbidden, planOut)
		}
	}

	// 3) PTY_KIND_ADR_PROPOSE with explicit adr_path + selected Approved ADR.
	explicitADRPath := "docs/adr/2026-12-18-new-cache.md"
	proposeResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:    cartv1.PTYKind_PTY_KIND_ADR_PROPOSE,
		Harness: "mock",
		RepoDir: repo,
		Prompt:  "introduce cache layer",
		AdrPath: explicitADRPath,
		AdrIds:  []string{apprTwoID},
	})
	if err != nil {
		t.Fatalf("StartPTY(ADR_PROPOSE explicit path): %v", err)
	}
	info, err := srv.deps.PTYManager.GetInfo(proposeResp.GetSessionId())
	if err != nil {
		t.Fatalf("GetInfo(ADR_PROPOSE): %v", err)
	}
	if info.Kind != ptymgr.KindADRPropose {
		t.Fatalf("PTY kind = %q, want %q", info.Kind, ptymgr.KindADRPropose)
	}
	proposeOut := readPTYOutput(t, ctx, client, proposeResp.GetSessionId())
	for _, want := range []string{
		"`" + explicitADRPath + "`",
		"introduce cache layer",
		"status: proposed",
		"Implemented ADRs",
		implID + " [implemented]",
		"Selected Approved ADRs",
		apprTwoID + " [approved]",
	} {
		if !strings.Contains(proposeOut, want) {
			t.Fatalf("ADR_PROPOSE prompt missing %q:\n%s", want, proposeOut)
		}
	}
	for _, forbidden := range []string{apprOneID, propID, "top-secret-adr-token"} {
		if strings.Contains(proposeOut, forbidden) {
			t.Fatalf("ADR_PROPOSE prompt unexpectedly contained %q:\n%s", forbidden, proposeOut)
		}
	}

	// 4) PTY_KIND_ADR_PROPOSE with omitted adr_path auto-generates docs/adr/YYYY-MM-DD-<slug>.md without eager file creation.
	topic := "Adopt Pure Go Cache"
	before := time.Now()
	autoResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:    cartv1.PTYKind_PTY_KIND_ADR_PROPOSE,
		Harness: "mock",
		RepoDir: repo,
		Prompt:  topic,
	})
	after := time.Now()
	if err != nil {
		t.Fatalf("StartPTY(ADR_PROPOSE auto path): %v", err)
	}
	autoOut := readPTYOutput(t, ctx, client, autoResp.GetSessionId())
	wantBefore := adr.GeneratePath(repo, topic, before)
	wantAfter := adr.GeneratePath(repo, topic, after)
	if !strings.Contains(autoOut, "`"+wantBefore+"`") && !strings.Contains(autoOut, "`"+wantAfter+"`") {
		t.Fatalf("ADR_PROPOSE auto prompt missing generated path %q (or %q):\n%s", wantBefore, wantAfter, autoOut)
	}
	if _, err := os.Stat(filepath.Join(repo, filepath.FromSlash(wantBefore))); !os.IsNotExist(err) {
		t.Fatalf("expected auto-generated ADR file %q NOT to be created eagerly", wantBefore)
	}

	// 5) PTY_KIND_ADR_PROPOSE rejects invalid adr_path and unknown harness with InvalidArgument.
	for _, badPath := range []string{
		"docs/adr/README.md",
		"docs/adr/nested/2026-12-18-a.md",
		"../docs/adr/2026-12-18-a.md",
		"docs/adr/not-dated.md",
		"other/2026-12-18-a.md",
	} {
		if _, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
			Kind:    cartv1.PTYKind_PTY_KIND_ADR_PROPOSE,
			Harness: "mock",
			RepoDir: repo,
			AdrPath: badPath,
		}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("StartPTY(ADR_PROPOSE, adr_path=%q) code=%v, want InvalidArgument", badPath, status.Code(err))
		}
	}
	if _, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:    cartv1.PTYKind_PTY_KIND_ADR_PROPOSE,
		Harness: "nonexistent-harness",
		RepoDir: repo,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("StartPTY(ADR_PROPOSE, unknown harness) code=%v, want InvalidArgument", status.Code(err))
	}

	// 6) Proposed and unknown ADR IDs MUST be rejected with FailedPrecondition across ANALYSIS, PLANNING, and ADR_PROPOSE.
	for _, kind := range []cartv1.PTYKind{
		cartv1.PTYKind_PTY_KIND_ANALYSIS,
		cartv1.PTYKind_PTY_KIND_PLANNING,
		cartv1.PTYKind_PTY_KIND_ADR_PROPOSE,
	} {
		if _, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
			Kind:    kind,
			Harness: "mock",
			RepoDir: repo,
			AdrIds:  []string{propID},
		}); status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("StartPTY(%v, proposed ADR) code=%v (err=%v), want FailedPrecondition", kind, status.Code(err), err)
		}
		if _, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
			Kind:    kind,
			Harness: "mock",
			RepoDir: repo,
			AdrIds:  []string{"2026-12-17-unknown-adr"},
		}); status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("StartPTY(%v, unknown ADR) code=%v (err=%v), want FailedPrecondition", kind, status.Code(err), err)
		}
	}

	// 7) Broken docs/adr/ file fails fast with FailedPrecondition across all 3 PTY kinds even when adr_ids is empty.
	if err := os.WriteFile(filepath.Join(repo, "docs", "adr", "2026-12-18-corrupt.md"), []byte("invalid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []cartv1.PTYKind{
		cartv1.PTYKind_PTY_KIND_ANALYSIS,
		cartv1.PTYKind_PTY_KIND_PLANNING,
		cartv1.PTYKind_PTY_KIND_ADR_PROPOSE,
	} {
		if _, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
			Kind:    kind,
			Harness: "mock",
			RepoDir: repo,
		}); status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("StartPTY(%v, broken docs/adr with empty adr_ids) code=%v (err=%v), want FailedPrecondition", kind, status.Code(err), err)
		}
	}
}

func TestAugmentPlanningEnv(t *testing.T) {
	sep := string(os.PathListSeparator)

	lookupAll := func(env []string, key string) []string {
		prefix := key + "="
		var vals []string
		for _, kv := range env {
			if strings.HasPrefix(kv, prefix) {
				vals = append(vals, strings.TrimPrefix(kv, prefix))
			}
		}
		return vals
	}

	t.Run("sets CART_SOCKET and prepends siblingDir without mutating baseEnv", func(t *testing.T) {
		base := []string{"HOME=/tmp/home", "PATH=/usr/bin" + sep + "/bin"}
		baseCopy := append([]string(nil), base...)

		got := augmentPlanningEnv(base, "/run/cart/cartd.sock", "/opt/cart/bin")

		for i := range base {
			if base[i] != baseCopy[i] {
				t.Fatalf("baseEnv mutated at %d: got %q, want %q", i, base[i], baseCopy[i])
			}
		}
		if vals := lookupAll(got, "CART_SOCKET"); len(vals) != 1 || vals[0] != "/run/cart/cartd.sock" {
			t.Fatalf("CART_SOCKET = %v, want [/run/cart/cartd.sock]", vals)
		}
		wantPath := "/opt/cart/bin" + sep + "/usr/bin" + sep + "/bin"
		if vals := lookupAll(got, "PATH"); len(vals) != 1 || vals[0] != wantPath {
			t.Fatalf("PATH = %v, want [%s]", vals, wantPath)
		}
		if vals := lookupAll(got, "HOME"); len(vals) != 1 || vals[0] != "/tmp/home" {
			t.Fatalf("HOME = %v, want [/tmp/home]", vals)
		}
	})

	t.Run("empty socketPath never injects CART_SOCKET", func(t *testing.T) {
		base := []string{"HOME=/tmp/home", "PATH=/usr/bin"}
		got := augmentPlanningEnv(base, "", "/opt/cart/bin")

		if vals := lookupAll(got, "CART_SOCKET"); len(vals) != 0 {
			t.Fatalf("expected no CART_SOCKET when socketPath is empty, got %v", vals)
		}
		wantPath := "/opt/cart/bin" + sep + "/usr/bin"
		if vals := lookupAll(got, "PATH"); len(vals) != 1 || vals[0] != wantPath {
			t.Fatalf("PATH = %v, want [%s]", vals, wantPath)
		}
	})

	t.Run("missing PATH adds PATH with no trailing separator", func(t *testing.T) {
		base := []string{"HOME=/tmp/home"}
		got := augmentPlanningEnv(base, "/tmp/cart.sock", "/opt/cart/bin")

		if vals := lookupAll(got, "PATH"); len(vals) != 1 || vals[0] != "/opt/cart/bin" {
			t.Fatalf("PATH = %v, want [/opt/cart/bin]", vals)
		}
		if vals := lookupAll(got, "CART_SOCKET"); len(vals) != 1 || vals[0] != "/tmp/cart.sock" {
			t.Fatalf("CART_SOCKET = %v, want [/tmp/cart.sock]", vals)
		}
	})

	t.Run("empty PATH value gets siblingDir with no trailing separator", func(t *testing.T) {
		base := []string{"PATH="}
		got := augmentPlanningEnv(base, "", "/opt/cart/bin")

		if vals := lookupAll(got, "PATH"); len(vals) != 1 || vals[0] != "/opt/cart/bin" {
			t.Fatalf("PATH = %v, want [/opt/cart/bin]", vals)
		}
	})

	t.Run("duplicate first PATH prefix is not duplicated", func(t *testing.T) {
		existing := "/opt/cart/bin" + sep + "/usr/bin"
		got := augmentPlanningEnv([]string{"PATH=" + existing}, "", "/opt/cart/bin")
		if vals := lookupAll(got, "PATH"); len(vals) != 1 || vals[0] != existing {
			t.Fatalf("PATH = %v, want [%s]", vals, existing)
		}

		gotSingle := augmentPlanningEnv([]string{"PATH=/opt/cart/bin"}, "", "/opt/cart/bin")
		if vals := lookupAll(gotSingle, "PATH"); len(vals) != 1 || vals[0] != "/opt/cart/bin" {
			t.Fatalf("PATH = %v, want [/opt/cart/bin]", vals)
		}

		// Similar directory name prefix must still prepend siblingDir.
		similar := "/opt/cart/bin2" + sep + "/usr/bin"
		gotSimilar := augmentPlanningEnv([]string{"PATH=" + similar}, "", "/opt/cart/bin")
		wantSimilar := "/opt/cart/bin" + sep + similar
		if vals := lookupAll(gotSimilar, "PATH"); len(vals) != 1 || vals[0] != wantSimilar {
			t.Fatalf("PATH = %v, want [%s]", vals, wantSimilar)
		}
	})

	t.Run("replaces existing CART_SOCKET without duplicates", func(t *testing.T) {
		base := []string{"CART_SOCKET=/old1.sock", "HOME=/tmp/home", "CART_SOCKET=/old2.sock"}
		got := augmentPlanningEnv(base, "/new.sock", "")

		if vals := lookupAll(got, "CART_SOCKET"); len(vals) != 1 || vals[0] != "/new.sock" {
			t.Fatalf("CART_SOCKET = %v, want [/new.sock]", vals)
		}
	})
}

func TestActiveUnixSocketPathLifecycleAndFallback(t *testing.T) {
	// Nil config with no active listener returns empty string.
	bare := NewServer(Deps{})
	if got := bare.activeUnixSocketPath(); got != "" {
		t.Fatalf("bare.activeUnixSocketPath() = %q, want empty", got)
	}

	srv, cleanup := newTestServer(t)
	defer cleanup()

	cfgSock := srv.deps.Config.SocketPath
	if cfgSock == "" {
		t.Fatal("expected non-empty default test config SocketPath")
	}
	if got := srv.activeUnixSocketPath(); got != cfgSock {
		t.Fatalf("activeUnixSocketPath() before ServeUnix = %q, want fallback %q", got, cfgSock)
	}

	activeSock := filepath.Join(t.TempDir(), "active-cartd.sock")
	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.ServeUnix(ctx, activeSock)
	}()
	waitForUnixSocket(t, activeSock)

	// Concurrent reads while active must see activeSock and be race-free.
	doneReads := make(chan struct{})
	go func() {
		defer close(doneReads)
		for i := 0; i < 50; i++ {
			_ = srv.activeUnixSocketPath()
		}
	}()
	if got := srv.activeUnixSocketPath(); got != activeSock {
		t.Fatalf("activeUnixSocketPath() while serving = %q, want %q", got, activeSock)
	}
	<-doneReads

	// After ServeUnix exits, unixSocketPath must be cleared and fall back to Config.SocketPath.
	cancel()
	select {
	case <-serveDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ServeUnix to exit")
	}
	if got := srv.activeUnixSocketPath(); got != cfgSock {
		t.Fatalf("activeUnixSocketPath() after ServeUnix exit = %q, want fallback %q", got, cfgSock)
	}
}

func TestSiblingCartDirResolution(t *testing.T) {
	t.Run("regular executable sibling cart resolves directory", func(t *testing.T) {
		dir := t.TempDir()
		cartBin := filepath.Join(dir, "cart")
		if err := os.WriteFile(cartBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		got := siblingCartDirForExecutable(filepath.Join(dir, "cartd"))
		if got != dir {
			t.Fatalf("siblingCartDirForExecutable() = %q, want %q", got, dir)
		}
	})

	t.Run("missing sibling cart returns empty", func(t *testing.T) {
		dir := t.TempDir()
		if got := siblingCartDirForExecutable(filepath.Join(dir, "cartd")); got != "" {
			t.Fatalf("siblingCartDirForExecutable() = %q, want empty", got)
		}
	})

	t.Run("non-executable sibling cart file returns empty", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "cart"), []byte("not executable"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := siblingCartDirForExecutable(filepath.Join(dir, "cartd")); got != "" {
			t.Fatalf("siblingCartDirForExecutable() = %q, want empty", got)
		}
	})

	t.Run("directory named cart returns empty", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "cart"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := siblingCartDirForExecutable(filepath.Join(dir, "cartd")); got != "" {
			t.Fatalf("siblingCartDirForExecutable() = %q, want empty", got)
		}
	})
}

func TestStartPTYPlanningEnvIsolationAndSocketInjection(t *testing.T) {
	t.Setenv("CART_SOCKET", "/stale/host/cartd.sock")
	t.Setenv("CART_BEARER_TOKEN", "secret-bearer-token-xyz")
	t.Setenv("CART_REMOTE", "127.0.0.1:9443")
	t.Setenv("CART_TLS_CA", "/etc/cart/ca.pem")
	t.Setenv("CART_MOCK_PLAN_CMD", `printf 'SOCK=[%s]\nPATH=[%s]\nBEARER=[%s]\nREMOTE=[%s]\nTLS_CA=[%s]\n' "$CART_SOCKET" "$PATH" "$CART_BEARER_TOKEN" "$CART_REMOTE" "$CART_TLS_CA"`)
	t.Setenv("SHELL", "/bin/sh")

	srv, cleanup := newTestServer(t)
	defer cleanup()

	siblingDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(siblingDir, "cart"), []byte("#!/bin/sh\necho sibling-cart-ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv.executablePath = func() (string, error) {
		return filepath.Join(siblingDir, "cartd"), nil
	}

	sockPath := filepath.Join(t.TempDir(), "planning-env.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	go func() { _ = srv.ServeUnix(ctx, sockPath) }()
	waitForUnixSocket(t, sockPath)

	client, conn, err := DialUnix(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer conn.Close()

	repo := t.TempDir()
	sep := string(os.PathListSeparator)

	// 1) PTY_KIND_PLANNING receives active CART_SOCKET (not stale host env) and sibling PATH prefix while scrubbing secrets.
	planResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:    cartv1.PTYKind_PTY_KIND_PLANNING,
		Harness: "mock",
		RepoDir: repo,
		Rows:    24,
		Cols:    200,
	})
	if err != nil {
		t.Fatalf("StartPTY(PLANNING): %v", err)
	}
	planOut := readPTYOutput(t, ctx, client, planResp.GetSessionId())
	for _, want := range []string{
		"SOCK=[" + sockPath + "]",
		"PATH=[" + siblingDir + sep,
		"BEARER=[]",
		"REMOTE=[]",
		"TLS_CA=[]",
	} {
		if !strings.Contains(planOut, want) {
			t.Fatalf("PTY_KIND_PLANNING output missing %q:\n%s", want, planOut)
		}
	}
	for _, forbidden := range []string{"/stale/host/cartd.sock", "secret-bearer-token-xyz", "127.0.0.1:9443", "/etc/cart/ca.pem"} {
		if strings.Contains(planOut, forbidden) {
			t.Fatalf("PTY_KIND_PLANNING leaked %q:\n%s", forbidden, planOut)
		}
	}

	// 2) PTY_KIND_ANALYSIS must NOT receive CART_SOCKET or sibling PATH injection, and must scrub secrets.
	analysisResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:    cartv1.PTYKind_PTY_KIND_ANALYSIS,
		Harness: "mock",
		RepoDir: repo,
		Rows:    24,
		Cols:    200,
	})
	if err != nil {
		t.Fatalf("StartPTY(ANALYSIS): %v", err)
	}
	analysisOut := readPTYOutput(t, ctx, client, analysisResp.GetSessionId())
	for _, want := range []string{
		"SOCK=[]",
		"BEARER=[]",
		"REMOTE=[]",
		"TLS_CA=[]",
	} {
		if !strings.Contains(analysisOut, want) {
			t.Fatalf("PTY_KIND_ANALYSIS output missing %q:\n%s", want, analysisOut)
		}
	}
	for _, forbidden := range []string{sockPath, "/stale/host/cartd.sock", siblingDir, "secret-bearer-token-xyz", "127.0.0.1:9443", "/etc/cart/ca.pem"} {
		if strings.Contains(analysisOut, forbidden) {
			t.Fatalf("PTY_KIND_ANALYSIS unexpectedly contained %q:\n%s", forbidden, analysisOut)
		}
	}

	// 3) PTY_KIND_ADR_PROPOSE must NOT receive CART_SOCKET or sibling PATH injection.
	adrResp, err := client.StartPTY(ctx, &cartv1.StartPTYRequest{
		Kind:    cartv1.PTYKind_PTY_KIND_ADR_PROPOSE,
		Harness: "mock",
		RepoDir: repo,
		Rows:    24,
		Cols:    200,
	})
	if err != nil {
		t.Fatalf("StartPTY(ADR_PROPOSE): %v", err)
	}
	adrOut := readPTYOutput(t, ctx, client, adrResp.GetSessionId())
	if !strings.Contains(adrOut, "SOCK=[]") {
		t.Fatalf("PTY_KIND_ADR_PROPOSE expected empty CART_SOCKET, got:\n%s", adrOut)
	}
	for _, forbidden := range []string{sockPath, "/stale/host/cartd.sock", siblingDir, "secret-bearer-token-xyz", "127.0.0.1:9443", "/etc/cart/ca.pem"} {
		if strings.Contains(adrOut, forbidden) {
			t.Fatalf("PTY_KIND_ADR_PROPOSE unexpectedly contained %q:\n%s", forbidden, adrOut)
		}
	}
}
