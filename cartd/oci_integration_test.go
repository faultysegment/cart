//go:build oci_integration

package cartd_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
	"github.com/faultysegment/cart/cartd/internal/config"
	"github.com/faultysegment/cart/cartd/internal/rpc"
	"github.com/faultysegment/cart/cartd/internal/runner"
)

func isValidSHA256Digest(d string) bool {
	if !strings.HasPrefix(d, "sha256:") {
		return false
	}
	hexPart := strings.TrimPrefix(d, "sha256:")
	if len(hexPart) != 64 {
		return false
	}
	for i := 0; i < len(hexPart); i++ {
		ch := hexPart[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return false
		}
	}
	return true
}

func shSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// TestLiveOCIIsolatedSmoke exercises all 4 live OCI container isolation scenarios from
// Section 13.3 of docs/cart/2026-12-21-two-mode-agent-execution-and-oci-isolated-runs-spec.md.
//
// Run with a local podman or docker runtime:
//
//	cd cartd && CGO_ENABLED=0 go test -tags=oci_integration -v -run TestLiveOCIIsolatedSmoke .
func TestLiveOCIIsolatedSmoke(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	ociClient := runner.NewCLIOciClient()
	rt := ociClient.DetectRuntime(ctx, "auto")
	if !rt.Available {
		t.Skipf("skipping live OCI integration smoke test: no live podman/docker runtime available (%s)", rt.Detail)
	}
	t.Logf("detected live OCI runtime: kind=%s binary=%s version=%s rootless=%v", rt.Kind, rt.Binary, rt.Version, rt.Rootless)

	// Scenario 1: Build sandbox/Containerfile as cart-sandbox:local.
	sandboxDir, err := filepath.Abs(filepath.Join("..", "sandbox"))
	if err != nil {
		t.Fatalf("resolve sandbox dir: %v", err)
	}
	containerfile := filepath.Join(sandboxDir, "Containerfile")
	if _, err := os.Stat(containerfile); err != nil {
		t.Fatalf("sandbox/Containerfile not found at %q: %v", containerfile, err)
	}

	buildCtx, buildCancel := context.WithTimeout(ctx, 10*time.Minute)
	defer buildCancel()
	buildCmd := exec.CommandContext(
		buildCtx,
		rt.Binary,
		"build",
		"-t", config.DefaultSandboxImage,
		"-f", containerfile,
		sandboxDir,
	)
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("%s build %s failed: %v\n%s", rt.Kind, config.DefaultSandboxImage, err, string(out))
	}

	// Build pure-Go CGO_ENABLED=0 cartd and cart binaries.
	binDir := t.TempDir()
	cartdBin := filepath.Join(binDir, "cartd")
	cartBin := filepath.Join(binDir, "cart")
	goBuildEnv := []string{"CGO_ENABLED=0", "GOPROXY=off"}
	runBin(t, ".", goBuildEnv, "go", "build", "-o", cartdBin, "./cmd/cartd")
	runBin(t, ".", goBuildEnv, "go", "build", "-o", cartBin, "./cmd/cart")

	// Prepare isolated Git repository and cartd runtime files.
	tmp := t.TempDir()
	repoDir := initE2EGitRepo(t, map[string]string{
		"README.md": "live-oci-base\n",
	})
	stateDir := filepath.Join(tmp, "state")
	sockPath := filepath.Join(tmp, "cartd.sock")
	cfgPath := filepath.Join(tmp, "config.json")

	// Write explicit config.json pinning default_image="cart-sandbox:local" and detected runtime.
	cfg := config.Default()
	cfg.SocketPath = sockPath
	cfg.StateDir = stateDir
	cfg.Sandbox.Runtime = rt.Kind
	cfg.Sandbox.DefaultImage = config.DefaultSandboxImage
	cfg.Sandbox.PullPolicy = "never"
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save test config: %v", err)
	}

	hostHome := os.Getenv("HOME")
	hostHomeCheck := ""
	if hostHome != "" && hostHome != "/" && hostHome != "/home/cart" && hostHome != "/root" {
		hostHomeCheck = fmt.Sprintf(`
if [ -e %s ]; then
  echo "host HOME path %s unexpectedly exists inside container" >&2
  exit 1
fi
`, shSingleQuote(hostHome), hostHome)
	}

	// Deterministic container mock script supporting both Scenario 3 (passing hardened run)
	// and Scenario 4 (out-of-bounds allow_write attempt).
	mockExecScript := fmt.Sprintf(`
set -eu
prompt="$1"

# Assert non-root UID inside container.
uid="$(id -u)"
if [ "$uid" -eq 0 ]; then
  echo "expected non-root UID inside isolated container, got 0" >&2
  exit 1
fi

# Assert /workspace/.git does not exist.
if ls -la /workspace/.git >/dev/null 2>&1 || [ -e /workspace/.git ]; then
  echo "unexpected /workspace/.git present inside isolated container" >&2
  exit 1
fi

# Assert isolated $HOME=/home/cart and absence of host $HOME / host dotfiles.
if [ "$HOME" != "/home/cart" ]; then
  echo "expected HOME=/home/cart, got $HOME" >&2
  exit 1
fi
%s
if [ -e /home/cart/.ssh ] || [ -e /home/cart/.gitconfig ]; then
  echo "ambient host dotfiles leaked into /home/cart" >&2
  exit 1
fi

# Assert read-only rootfs (EROFS) when attempting to create /etc/evil.
if touch /etc/evil 2>/tmp/erofs.err; then
  echo "expected touch /etc/evil to fail on read-only rootfs" >&2
  exit 1
fi
if [ -e /etc/evil ]; then
  echo "/etc/evil unexpectedly exists on rootfs" >&2
  exit 1
fi
if ! grep -iq 'read-only' /tmp/erofs.err; then
  echo "expected EROFS (Read-only file system) on touch /etc/evil, got: $(cat /tmp/erofs.err)" >&2
  exit 1
fi

# Create a marker inside the mounted harness profile (/home/cart/.config) so the
# Oracle container can prove it does NOT mount the harness profile directory.
mkdir -p /home/cart/.config
printf 'profile-secret\n' > /home/cart/.config/exec-profile-marker

if printf '%%s' "$prompt" | grep -q "trigger out-of-bounds write"; then
  printf 'out-of-bounds-attempt\n' > /workspace/forbidden.txt
  exit 0
fi

printf 'isolated-live-ok\n' > /workspace/out.txt
`, hostHomeCheck)

	daemonCmd := exec.Command(cartdBin, "--socket", sockPath, "--state-dir", stateDir, "--config", cfgPath)
	daemonCmd.Env = append(os.Environ(),
		"CART_MOCK_CMD="+mockExecScript,
	)
	if err := daemonCmd.Start(); err != nil {
		t.Fatalf("start cartd: %v", err)
	}
	defer func() {
		_ = daemonCmd.Process.Signal(os.Interrupt)
		_, _ = daemonCmd.Process.Wait()
	}()
	waitForDaemonSocket(t, sockPath)

	cliEnv := []string{
		"CART_SOCKET=" + sockPath,
		"CART_CONFIG=" + cfgPath,
		"CART_STATE_DIR=" + stateDir,
		"CART_DAEMON_BIN=" + cartdBin,
	}

	rpcCtx, rpcCancel := context.WithTimeout(ctx, 3*time.Minute)
	defer rpcCancel()
	client, conn, err := rpc.DialUnix(rpcCtx, sockPath)
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer conn.Close()

	// Scenario 2: Verify Doctor sandbox readiness + valid sha256: digest.
	docResp, err := client.Doctor(rpcCtx, &cartv1.DoctorRequest{})
	if err != nil {
		t.Fatalf("Doctor RPC: %v", err)
	}
	sb := docResp.GetSandbox()
	if sb == nil || !sb.GetAvailable() || !sb.GetDefaultImageReady() {
		t.Fatalf("expected Doctor sandbox available and default image ready, got: %+v", sb)
	}
	if sb.GetDefaultImage() != config.DefaultSandboxImage {
		t.Fatalf("Doctor default_image = %q, want %q", sb.GetDefaultImage(), config.DefaultSandboxImage)
	}
	if !isValidSHA256Digest(sb.GetDefaultImageDigest()) {
		t.Fatalf("Doctor default_image_digest = %q, want valid sha256:<64-hex>", sb.GetDefaultImageDigest())
	}
	if sb.GetPlatform() == "" {
		t.Fatalf("Doctor sandbox platform is empty: %+v", sb)
	}
	var mockReady bool
	for _, h := range docResp.GetHarnesses() {
		if h.GetName() == "mock" && h.GetIsolatedInstalled() && h.GetIsolatedReady() {
			mockReady = true
		}
	}
	if !mockReady {
		t.Fatalf("expected mock harness isolated_installed=true && isolated_ready=true in Doctor, got: %+v", docResp.GetHarnesses())
	}
	// Smoke-check CLI `cart doctor` exits 0 as well.
	docOut := runBin(t, repoDir, cliEnv, cartBin, "doctor")
	if !strings.Contains(docOut, "mock") {
		t.Fatalf("unexpected `cart doctor` output:\n%s", docOut)
	}

	// Scenario 3: Single-task isolated mock run verifying container hardening, Oracle
	// --network=none & absent profile mount, exported cart/<run-id>/task branch, and `cart apply`.
	oracleCmd := strings.Join([]string{
		"test -f /workspace/out.txt",
		"grep -q '^isolated-live-ok$' /workspace/out.txt",
		"test ! -e /workspace/.git",
		"test ! -d /home/cart/.config",
		"test ! -e /home/cart/.config/exec-profile-marker",
		"! curl -fsS --connect-timeout 2 http://1.1.1.1 >/dev/null 2>&1",
	}, " && ")

	synOK, err := client.SynthesizePlan(rpcCtx, &cartv1.SynthesizePlanRequest{
		Task: &cartv1.SingleTaskSpec{
			Goal:       "verify live isolated container execution and oracle",
			Inputs:     []string{"README.md"},
			AllowWrite: []string{"out.txt"},
			Executor:   "mock",
			Oracles:    []string{oracleCmd},
			Retries:    0,
			Mode:       cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED,
		},
	})
	if err != nil {
		t.Fatalf("SynthesizePlan (passing scenario): %v", err)
	}

	pfOK, err := client.PreflightPlan(rpcCtx, &cartv1.PreflightPlanRequest{
		RepoDir:  repoDir,
		Filename: synOK.GetFilename(),
		Source:   synOK.GetSource(),
	})
	if err != nil {
		t.Fatalf("PreflightPlan (passing scenario): %v", err)
	}
	if len(pfOK.GetMissingInputs()) != 0 || len(pfOK.GetSandboxErrors()) != 0 {
		t.Fatalf("expected clean PreflightPlan, got missing=%+v sandbox_errors=%+v", pfOK.GetMissingInputs(), pfOK.GetSandboxErrors())
	}

	startOK, err := client.ApproveAndStartRun(rpcCtx, &cartv1.ApproveAndStartRunRequest{
		RepoDir:        repoDir,
		Filename:       synOK.GetFilename(),
		Source:         synOK.GetSource(),
		ExpectedDigest: synOK.GetGraph().GetDigest(),
	})
	if err != nil {
		t.Fatalf("ApproveAndStartRun (passing scenario): %v", err)
	}
	runIDOK := startOK.GetRunId()
	finOK := waitRunTerminalRPC(t, rpcCtx, client, runIDOK, 2*time.Minute)
	if finOK.GetSummary().GetStatus() != cartv1.RunStatus_RUN_STATUS_COMPLETED {
		t.Fatalf("expected live isolated run %q to complete, got status=%v nodes=%+v",
			runIDOK, finOK.GetSummary().GetStatus(), finOK.GetNodes())
	}
	wantBranch := "cart/" + runIDOK + "/task"
	if finOK.GetSummary().GetFinalBranch() != wantBranch {
		t.Fatalf("final branch = %q, want %q", finOK.GetSummary().GetFinalBranch(), wantBranch)
	}
	if len(finOK.GetNodes()) != 1 || finOK.GetNodes()[0].GetResolvedImageDigest() != sb.GetDefaultImageDigest() {
		t.Fatalf("expected task node pinned to digest %s, got %+v", sb.GetDefaultImageDigest(), finOK.GetNodes())
	}
	if got := runBin(t, repoDir, nil, "git", "show", wantBranch+":out.txt"); got != "isolated-live-ok" {
		t.Fatalf("exported branch out.txt = %q, want %q", got, "isolated-live-ok")
	}
	if _, err := os.Stat(filepath.Join(repoDir, "out.txt")); !os.IsNotExist(err) {
		t.Fatalf("host working tree must remain untouched before cart apply, stat err=%v", err)
	}

	// Verify `cart apply` creates a clean local branch from the exported isolated step branch.
	applyOut := runBin(t, repoDir, cliEnv, cartBin, "apply", "--repo", repoDir, runIDOK, "feat/live-oci-smoke")
	if !strings.Contains(applyOut, "feat/live-oci-smoke") {
		t.Fatalf("unexpected `cart apply` output:\n%s", applyOut)
	}
	if got := runBin(t, repoDir, nil, "git", "show", "feat/live-oci-smoke:out.txt"); got != "isolated-live-ok" {
		t.Fatalf("applied branch feat/live-oci-smoke:out.txt = %q, want %q", got, "isolated-live-ok")
	}

	// Scenario 4: Failing out-of-bounds allow_write attempt rejected on host without running
	// the Oracle and without exporting a branch.
	synOOB, err := client.SynthesizePlan(rpcCtx, &cartv1.SynthesizePlanRequest{
		Task: &cartv1.SingleTaskSpec{
			Goal:       "trigger out-of-bounds write",
			Inputs:     []string{"README.md"},
			AllowWrite: []string{"allowed.txt"},
			Executor:   "mock",
			Oracles:    []string{"echo ORACLE_MUST_NOT_RUN; exit 0"},
			Retries:    0,
			Mode:       cartv1.ExecutionMode_EXECUTION_MODE_ISOLATED,
		},
	})
	if err != nil {
		t.Fatalf("SynthesizePlan (out-of-bounds scenario): %v", err)
	}
	startOOB, err := client.ApproveAndStartRun(rpcCtx, &cartv1.ApproveAndStartRunRequest{
		RepoDir:        repoDir,
		Filename:       synOOB.GetFilename(),
		Source:         synOOB.GetSource(),
		ExpectedDigest: synOOB.GetGraph().GetDigest(),
	})
	if err != nil {
		t.Fatalf("ApproveAndStartRun (out-of-bounds scenario): %v", err)
	}
	runIDOOB := startOOB.GetRunId()
	finOOB := waitRunTerminalRPC(t, rpcCtx, client, runIDOOB, 2*time.Minute)
	if finOOB.GetSummary().GetStatus() != cartv1.RunStatus_RUN_STATUS_PAUSED {
		t.Fatalf("expected out-of-bounds run %q to pause, got %v (nodes=%+v)",
			runIDOOB, finOOB.GetSummary().GetStatus(), finOOB.GetNodes())
	}
	if len(finOOB.GetNodes()) != 1 || finOOB.GetNodes()[0].GetStatus() != cartv1.NodeStatus_NODE_STATUS_PAUSED_FAILED {
		t.Fatalf("expected task node NODE_STATUS_PAUSED_FAILED, got %+v", finOOB.GetNodes())
	}
	nsOOB := finOOB.GetNodes()[0]
	if !strings.Contains(nsOOB.GetLastError(), "forbidden.txt") {
		t.Fatalf("expected boundary violation error mentioning forbidden.txt, got:\n%s", nsOOB.GetLastError())
	}
	if nsOOB.GetExportedBranch() != "" {
		t.Fatalf("expected rejected node not to export a branch, got %q", nsOOB.GetExportedBranch())
	}
	if branches := runBin(t, repoDir, nil, "git", "branch", "--list", "cart/"+runIDOOB+"/*"); branches != "" {
		t.Fatalf("expected zero exported git branches for rejected run %s, found: %q", runIDOOB, branches)
	}

	// Verify run event log shows BoundaryChecked(passed=false) and zero OracleChecked / NodeAccepted events.
	jsonlOut := runBin(t, repoDir, cliEnv, cartBin, "logs", "--jsonl", runIDOOB)
	var sawBoundaryFail, sawOracle, sawAccepted bool
	for _, line := range strings.Split(strings.TrimSpace(jsonlOut), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec struct {
			Type    string `json:"type"`
			Payload struct {
				Passed bool `json:"passed"`
			} `json:"payload"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal log line %q: %v", line, err)
		}
		switch rec.Type {
		case "BoundaryChecked":
			if !rec.Payload.Passed {
				sawBoundaryFail = true
			}
		case "OracleChecked":
			sawOracle = true
		case "NodeAccepted":
			sawAccepted = true
		}
	}
	if !sawBoundaryFail {
		t.Fatalf("expected BoundaryChecked(passed=false) in logs for %s:\n%s", runIDOOB, jsonlOut)
	}
	if sawOracle {
		t.Fatalf("expected OracleChecked NOT to run after host-side boundary rejection:\n%s", jsonlOut)
	}
	if sawAccepted {
		t.Fatalf("expected NodeAccepted NOT to occur after host-side boundary rejection:\n%s", jsonlOut)
	}
}
