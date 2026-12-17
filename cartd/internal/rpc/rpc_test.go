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
			"`git add -- " + matchedPath + "`",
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
