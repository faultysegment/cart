package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/faultysegment/cart/cartd/internal/config"
	"github.com/faultysegment/cart/cartd/internal/plan"
	"github.com/faultysegment/cart/cartd/internal/store"
)

func TestOracleNonHermeticDefaultNeverCaches(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	workDir := t.TempDir()
	counterFile := filepath.Join(t.TempDir(), "count.txt")
	spec := plan.OracleSpec{
		Kind:     plan.OracleCmd,
		Command:  "echo x >> " + counterFile,
		Hermetic: false,
	}

	oe := NewOracleExecutor(NewLocalSubprocessRunner(), st)
	o1, err := oe.Evaluate(ctx, workDir, "tree-sha-1", spec, false)
	if err != nil || !o1.Passed || o1.CacheHit {
		t.Fatalf("first non-hermetic run unexpected: %+v err=%v", o1, err)
	}
	o2, err := oe.Evaluate(ctx, workDir, "tree-sha-1", spec, false)
	if err != nil || !o2.Passed || o2.CacheHit {
		t.Fatalf("second non-hermetic run must NOT hit cache: %+v err=%v", o2, err)
	}
	raw, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected non-hermetic oracle to run twice, got %d executions", len(lines))
	}
}

func TestOracleHermeticCachesAndInvalidatesOnEnvChange(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	workDir := t.TempDir()
	counterFile := filepath.Join(t.TempDir(), "hcount.txt")
	t.Setenv("CART_TEST_VAR", "v1")

	spec := plan.OracleSpec{
		Kind:      plan.OracleCmd,
		Command:   "echo h >> " + counterFile,
		Hermetic:  true,
		EnvVars:   []string{"CART_TEST_VAR"},
		Toolchain: []string{"echo tool-1.0"},
	}

	oe := NewOracleExecutor(NewLocalSubprocessRunner(), st)
	o1, err := oe.Evaluate(ctx, workDir, "tree-sha-h", spec, false)
	if err != nil || !o1.Passed || o1.CacheHit {
		t.Fatalf("first hermetic run unexpected: %+v err=%v", o1, err)
	}
	o2, err := oe.Evaluate(ctx, workDir, "tree-sha-h", spec, false)
	if err != nil || !o2.Passed || !o2.CacheHit {
		t.Fatalf("second identical hermetic run must hit cache: %+v err=%v", o2, err)
	}

	// Changing declared env var must miss cache.
	t.Setenv("CART_TEST_VAR", "v2")
	o3, err := oe.Evaluate(ctx, workDir, "tree-sha-h", spec, false)
	if err != nil || !o3.Passed || o3.CacheHit {
		t.Fatalf("env change must invalidate hermetic cache: %+v err=%v", o3, err)
	}

	// revalidate=true must bypass cache even with same env/tree.
	o4, err := oe.Evaluate(ctx, workDir, "tree-sha-h", spec, true)
	if err != nil || !o4.Passed || o4.CacheHit {
		t.Fatalf("revalidate=true must bypass cache: %+v err=%v", o4, err)
	}

	raw, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 actual executions (miss, hit, env-miss, revalidate), got %d", len(lines))
	}
}

func TestFailureSummaryRespectsByteBudget(t *testing.T) {
	big := strings.Repeat("FAIL: line of test output\n", 3000)
	summary := FormatOracleFailure("go test ./...", 1, []byte(big), "check nil pointer", 4096)
	if len(summary) > 4096 {
		t.Fatalf("summary exceeded budget: %d > 4096", len(summary))
	}
	if !strings.Contains(summary, "go test ./...") || !strings.Contains(summary, "exit code: 1") || !strings.Contains(summary, "check nil pointer") {
		t.Fatalf("summary missing required metadata: %q", summary)
	}
	bsum := FormatBoundaryFailure([]string{"path \"README.md\" outside allow_write"}, 4096)
	if !strings.Contains(bsum, "README.md") {
		t.Fatalf("boundary summary missing violation: %q", bsum)
	}
}

func TestHarnessAdaptersCommandShapes(t *testing.T) {
	reg := DefaultRegistry()
	agy, err := reg.Get("agy")
	if err != nil {
		t.Fatal(err)
	}
	if cmd := agy.LoginCommand("agy"); len(cmd) != 1 || cmd[0] != "agy" {
		t.Fatalf("unexpected agy login cmd: %v", cmd)
	}
	if cmd := agy.BuildExecCommand("agy", "do x", "/tmp/w"); len(cmd) < 5 || cmd[0] != "agy" || cmd[1] != "-p" || cmd[3] != "--sandbox" || cmd[4] != "--dangerously-skip-permissions" {
		t.Fatalf("unexpected agy exec cmd: %v", cmd)
	}
	if cmd := agy.PlanCommand("agy", "make plan"); len(cmd) != 3 || cmd[0] != "agy" || cmd[1] != "-i" || cmd[2] != "make plan" {
		t.Fatalf("unexpected agy plan cmd: %v", cmd)
	}
	if cmd := agy.PlanCommand("agy", ""); len(cmd) != 1 || cmd[0] != "agy" {
		t.Fatalf("unexpected agy empty plan cmd: %v", cmd)
	}

	claude, err := reg.Get("claude")
	if err != nil {
		t.Fatal(err)
	}
	if cmd := claude.LoginCommand("claude"); len(cmd) != 3 || cmd[0] != "claude" || cmd[1] != "auth" || cmd[2] != "login" {
		t.Fatalf("unexpected claude login cmd: %v", cmd)
	}
	if cmd := claude.BuildExecCommand("claude", "do y", "/tmp/w"); len(cmd) < 5 || cmd[0] != "claude" || cmd[1] != "-p" || cmd[3] != "--permission-mode" || cmd[4] != "acceptEdits" {
		t.Fatalf("unexpected claude exec cmd: %v", cmd)
	}
	if cmd := claude.PlanCommand("claude", "make plan"); len(cmd) != 2 || cmd[0] != "claude" || cmd[1] != "make plan" {
		t.Fatalf("unexpected claude plan cmd: %v", cmd)
	}
	if cmd := claude.PlanCommand("claude", ""); len(cmd) != 1 || cmd[0] != "claude" {
		t.Fatalf("unexpected claude empty plan cmd: %v", cmd)
	}

	// Verify LocalSubprocessRunner streams output and enforces timeout.
	r := NewLocalSubprocessRunner()
	var streamed strings.Builder
	res, err := r.Run(context.Background(), ProcessRequest{
		Command:  []string{"sh", "-c", "printf 'streamed-ok'"},
		Dir:      t.TempDir(),
		Timeout:  5 * time.Second,
		OnOutput: func(b []byte) { streamed.Write(b) },
	})
	if err != nil || res.ExitCode != 0 || streamed.String() != "streamed-ok" {
		t.Fatalf("unexpected LocalSubprocessRunner result: res=%+v streamed=%q err=%v", res, streamed.String(), err)
	}
}

func TestOracleCanceledHermeticDoesNotPoisonCache(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	workDir := t.TempDir()
	spec := plan.OracleSpec{
		Kind:     plan.OracleCmd,
		Command:  "sleep 2 && echo ok",
		Hermetic: true,
	}
	oe := NewOracleExecutor(NewLocalSubprocessRunner(), st)

	cctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	if _, err := oe.Evaluate(cctx, workDir, "tree-cancel", spec, false); err == nil {
		t.Fatal("expected canceled oracle to return context error")
	}

	// Next non-canceled run on same tree must NOT see a cached failure!
	fastSpec := plan.OracleSpec{
		Kind:     plan.OracleCmd,
		Command:  "sleep 2 && echo ok",
		Hermetic: true,
	}
	okCtx, okCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer okCancel()
	out, err := oe.Evaluate(okCtx, workDir, "tree-cancel", fastSpec, false)
	if err != nil || !out.Passed || out.CacheHit {
		t.Fatalf("expected fresh passing run after canceled run, got out=%+v err=%v", out, err)
	}
}

func TestScrubbedEnvStripsDaemonSecretsAndHonorsAllowlist(t *testing.T) {
	t.Setenv("CART_BEARER_TOKEN", "top-secret-daemon-token")
	t.Setenv("CUSTOM_ALLOWED_KEY", "allowed-value")
	t.Setenv("UNRELATED_SECRET_KEY", "do-not-leak")

	env := BuildScrubbedEnv([]string{"CUSTOM_ALLOWED_KEY"})
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "top-secret-daemon-token") {
		t.Fatal("daemon CART_BEARER_TOKEN leaked into scrubbed env")
	}
	if strings.Contains(joined, "do-not-leak") {
		t.Fatal("unrelated secret env var leaked into scrubbed env")
	}
	if !strings.Contains(joined, "CUSTOM_ALLOWED_KEY=allowed-value") {
		t.Fatal("explicitly allowlisted env var missing from scrubbed env")
	}
}

type recordingRunner struct {
	mu       sync.Mutex
	requests []ProcessRequest
	runFn    func(ctx context.Context, req ProcessRequest) (*ProcessResult, error)
}

func (r *recordingRunner) Run(ctx context.Context, req ProcessRequest) (*ProcessResult, error) {
	r.mu.Lock()
	reqCopy := req
	reqCopy.Command = append([]string(nil), req.Command...)
	reqCopy.Env = append([]string(nil), req.Env...)
	if req.Sandbox != nil {
		sb := *req.Sandbox
		sb.Mounts = append([]SandboxMount(nil), req.Sandbox.Mounts...)
		if req.Sandbox.Labels != nil {
			sb.Labels = make(map[string]string, len(req.Sandbox.Labels))
			for k, v := range req.Sandbox.Labels {
				sb.Labels[k] = v
			}
		}
		reqCopy.Sandbox = &sb
	}
	r.requests = append(r.requests, reqCopy)
	fn := r.runFn
	r.mu.Unlock()

	if fn != nil {
		return fn(ctx, req)
	}
	return &ProcessResult{ExitCode: 0, Output: []byte("ok\n")}, nil
}

func (r *recordingRunner) Requests() []ProcessRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]ProcessRequest(nil), r.requests...)
}

func TestOracleIsolatedFailClosedWithoutRunnerOrImageDigest(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	hostRunner := &recordingRunner{}
	oe := NewOracleExecutor(hostRunner, st)
	spec := plan.OracleSpec{Kind: plan.OracleCmd, Command: "echo test"}

	t.Run("nil runner fails closed without falling back to host runner", func(t *testing.T) {
		_, err := oe.EvaluateWithContext(ctx, OracleExecContext{
			Mode:        plan.ModeIsolated,
			Runner:      nil,
			ImageDigest: "sha256:" + strings.Repeat("a", 64),
			Platform:    "linux/amd64",
		}, t.TempDir(), "tree-1", spec, false)
		if err == nil {
			t.Fatal("expected fail-closed error when isolated Runner is nil")
		}
		if len(hostRunner.Requests()) != 0 {
			t.Fatalf("host runner must never be invoked for isolated oracle, got %d calls", len(hostRunner.Requests()))
		}
	})

	t.Run("empty image digest fails closed", func(t *testing.T) {
		containerRunner := &recordingRunner{}
		_, err := oe.EvaluateWithContext(ctx, OracleExecContext{
			Mode:        plan.ModeIsolated,
			Runner:      containerRunner,
			ImageDigest: "",
			Platform:    "linux/amd64",
		}, t.TempDir(), "tree-1", spec, false)
		if err == nil {
			t.Fatal("expected fail-closed error when isolated ImageDigest is empty")
		}
		if len(containerRunner.Requests()) != 0 {
			t.Fatalf("container runner must not be invoked without ImageDigest, got %d calls", len(containerRunner.Requests()))
		}
	})
}

func TestOracleIsolatedNetworkNoneEphemeralHomeAndNoProfileMount(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	t.Setenv("CART_BEARER_TOKEN", "secret-token")
	t.Setenv("ORACLE_ALLOWED_FLAG", "yes-123")

	hostRunner := &recordingRunner{}
	containerRunner := &recordingRunner{}
	oe := NewOracleExecutor(hostRunner, st)

	workDir := t.TempDir()
	digest := "sha256:" + strings.Repeat("b", 64)
	sbCfg := config.SandboxConfig{
		MemoryLimit:      "2g",
		CPULimit:         "1.5",
		PIDsLimit:        256,
		TmpfsSize:        "256m",
		SELinuxRelabel:   "none",
		OracleTimeoutSec: 90,
	}
	execCtx := OracleExecContext{
		Mode:        plan.ModeIsolated,
		Runner:      containerRunner,
		ImageDigest: digest,
		Platform:    "linux/amd64",
		SandboxCfg:  sbCfg,
		RunID:       "run-20261221-abc",
		NodeID:      "step-1",
	}
	spec := plan.OracleSpec{
		Kind:    plan.OracleCmd,
		Command: "go test ./...",
		EnvVars: []string{"ORACLE_ALLOWED_FLAG"},
	}

	out, err := oe.EvaluateWithContext(ctx, execCtx, workDir, "tree-iso-1", spec, false)
	if err != nil || !out.Passed {
		t.Fatalf("expected isolated oracle pass, got out=%+v err=%v", out, err)
	}
	if len(hostRunner.Requests()) != 0 {
		t.Fatalf("host runner must not run for isolated oracle, got %d calls", len(hostRunner.Requests()))
	}

	reqs := containerRunner.Requests()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 container run, got %d", len(reqs))
	}
	req := reqs[0]
	if !reflect.DeepEqual(req.Command, []string{"sh", "-c", "go test ./..."}) {
		t.Fatalf("unexpected oracle command: %v", req.Command)
	}
	if req.Timeout != 90*time.Second {
		t.Fatalf("expected timeout 90s from SandboxCfg, got %v", req.Timeout)
	}
	if req.Sandbox == nil {
		t.Fatal("expected non-nil SandboxSpec for isolated oracle")
	}
	sb := req.Sandbox
	if sb.Image != digest {
		t.Fatalf("expected pinned digest %q, got %q", digest, sb.Image)
	}
	if sb.WorkDir != "/workspace" {
		t.Fatalf("expected WorkDir /workspace, got %q", sb.WorkDir)
	}
	if !sb.EphemeralHome {
		t.Fatal("expected EphemeralHome=true on oracle container")
	}
	if sb.NetworkMode != "none" {
		t.Fatalf("expected NetworkMode=none by default, got %q", sb.NetworkMode)
	}
	wantMounts := []SandboxMount{{HostPath: workDir, ContainerPath: "/workspace", ReadOnly: false}}
	if !reflect.DeepEqual(sb.Mounts, wantMounts) {
		t.Fatalf("unexpected mounts (must ONLY mount workDir->/workspace, never harness profile): got %+v want %+v", sb.Mounts, wantMounts)
	}
	if sb.MemoryLimit != "2g" || sb.CPULimit != "1.5" || sb.PIDsLimit != 256 || sb.TmpfsSize != "256m" || sb.SELinuxRelabel != "none" {
		t.Fatalf("resource limits not propagated from SandboxCfg: %+v", sb)
	}
	if sb.ContainerName == "" {
		t.Fatal("expected unique ContainerName on oracle SandboxSpec")
	}
	if sb.Labels["cart.managed"] != "true" || sb.Labels["cart.role"] != "oracle" || sb.Labels["cart.run_id"] != "run-20261221-abc" || sb.Labels["cart.node_id"] != "step-1" {
		t.Fatalf("unexpected oracle labels: %+v", sb.Labels)
	}

	envJoined := strings.Join(req.Env, "\n")
	for _, want := range []string{
		"HOME=/home/cart",
		"TMPDIR=/tmp",
		"XDG_CACHE_HOME=/tmp/.cart-cache",
		"GOCACHE=/tmp/go-build",
		"ORACLE_ALLOWED_FLAG=yes-123",
	} {
		if !slices.Contains(req.Env, want) {
			t.Fatalf("expected %q in container env, got:\n%s", want, envJoined)
		}
	}
	if strings.Contains(envJoined, "secret-token") {
		t.Fatalf("daemon secret leaked into isolated oracle env:\n%s", envJoined)
	}

	// Verify BuildRunArgs produces --network=none, ephemeral /home/cart tmpfs, and no profile bind mount.
	oci := NewCLIOciClient()
	rt := OCIRuntimeInfo{Kind: "podman", Binary: "/usr/bin/podman", Version: "5.2.0", Available: true, Rootless: true}
	args, err := oci.BuildRunArgs(rt, req)
	if err != nil {
		t.Fatalf("BuildRunArgs rejected oracle ProcessRequest: %v", err)
	}
	if !slices.Contains(args, "--network=none") {
		t.Fatalf("expected --network=none in OCI args: %v", args)
	}
	if !slices.Contains(args, "/home/cart:rw,nosuid,nodev,size=128m") {
		t.Fatalf("expected ephemeral /home/cart tmpfs in OCI args: %v", args)
	}
	for _, a := range args {
		if strings.Contains(a, "dst=/home/cart") || strings.Contains(a, "profiles/") {
			t.Fatalf("oracle container must never mount harness profile at /home/cart: %v", args)
		}
	}
}

func TestOracleIsolatedNetworkOptInAndAllOfPerChildNetwork(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	containerRunner := &recordingRunner{}
	oe := NewOracleExecutor(NewLocalSubprocessRunner(), st)
	digest := "sha256:" + strings.Repeat("c", 64)
	execCtx := OracleExecContext{
		Mode:        plan.ModeIsolated,
		Runner:      containerRunner,
		ImageDigest: digest,
		Platform:    "linux/amd64",
		SandboxCfg:  config.DefaultSandboxConfig(),
		RunID:       "run-net",
		NodeID:      "node-net",
	}

	spec := plan.OracleSpec{
		Kind: plan.OracleAllOf,
		Children: []plan.OracleSpec{
			{Kind: plan.OracleCmd, Command: "echo offline", Network: false},
			{Kind: plan.OracleCmd, Command: "echo online", Network: true},
		},
	}

	out, err := oe.EvaluateWithContext(ctx, execCtx, t.TempDir(), "tree-net", spec, false)
	if err != nil || !out.Passed {
		t.Fatalf("expected all_of isolated oracle pass, got out=%+v err=%v", out, err)
	}

	reqs := containerRunner.Requests()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 child oracle container executions, got %d", len(reqs))
	}
	if reqs[0].Sandbox.NetworkMode != "none" {
		t.Fatalf("first child without network=True must use NetworkMode=none, got %q", reqs[0].Sandbox.NetworkMode)
	}
	if reqs[1].Sandbox.NetworkMode != "default" {
		t.Fatalf("second child with network=True must use NetworkMode=default, got %q", reqs[1].Sandbox.NetworkMode)
	}
	if reqs[0].Sandbox.ContainerName == reqs[1].Sandbox.ContainerName {
		t.Fatalf("each leaf OracleCmd must get a unique container name, got duplicate %q", reqs[0].Sandbox.ContainerName)
	}

	// Verify OCI BuildRunArgs omits --network=none when NetworkMode=="default".
	oci := NewCLIOciClient()
	rt := OCIRuntimeInfo{Kind: "docker", Binary: "/usr/bin/docker", Version: "27.0.0", Available: true}
	netArgs, err := oci.BuildRunArgs(rt, reqs[1])
	if err != nil {
		t.Fatalf("BuildRunArgs failed for network=True oracle: %v", err)
	}
	if slices.Contains(netArgs, "--network=none") {
		t.Fatalf("network=True oracle must not pass --network=none: %v", netArgs)
	}
}

func TestOracleRejectsHermeticWithNetwork(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	containerRunner := &recordingRunner{}
	hostRunner := &recordingRunner{}
	oe := NewOracleExecutor(hostRunner, st)

	spec := plan.OracleSpec{
		Kind:     plan.OracleCmd,
		Command:  "curl -sf https://example.com",
		Hermetic: true,
		Network:  true,
	}

	t.Run("isolated mode", func(t *testing.T) {
		_, err := oe.EvaluateWithContext(ctx, OracleExecContext{
			Mode:        plan.ModeIsolated,
			Runner:      containerRunner,
			ImageDigest: "sha256:" + strings.Repeat("d", 64),
			Platform:    "linux/amd64",
		}, t.TempDir(), "tree-hn", spec, false)
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "hermetic") || !strings.Contains(strings.ToLower(err.Error()), "network") {
			t.Fatalf("expected defensive hermetic+network rejection error, got %v", err)
		}
		if len(containerRunner.Requests()) != 0 {
			t.Fatalf("runner must not be called for rejected hermetic+network oracle, got %d calls", len(containerRunner.Requests()))
		}
	})

	t.Run("unisolated mode", func(t *testing.T) {
		_, err := oe.Evaluate(ctx, t.TempDir(), "tree-hn", spec, false)
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "hermetic") || !strings.Contains(strings.ToLower(err.Error()), "network") {
			t.Fatalf("expected defensive hermetic+network rejection error in unisolated mode, got %v", err)
		}
		if len(hostRunner.Requests()) != 0 {
			t.Fatalf("host runner must not be called for rejected hermetic+network oracle, got %d calls", len(hostRunner.Requests()))
		}
	})
}

func TestOracleHermeticInvalidatesOnImageDigestAndPlatformChange(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	containerRunner := &recordingRunner{}
	oe := NewOracleExecutor(NewLocalSubprocessRunner(), st)
	workDir := t.TempDir()

	spec := plan.OracleSpec{
		Kind:     plan.OracleCmd,
		Command:  "go test ./...",
		Hermetic: true,
	}

	digestA := "sha256:" + strings.Repeat("1", 64)
	digestB := "sha256:" + strings.Repeat("2", 64)

	execCtxA := OracleExecContext{
		Mode:        plan.ModeIsolated,
		Runner:      containerRunner,
		ImageDigest: digestA,
		Platform:    "linux/amd64",
		SandboxCfg:  config.DefaultSandboxConfig(),
	}

	o1, err := oe.EvaluateWithContext(ctx, execCtxA, workDir, "tree-digest", spec, false)
	if err != nil || !o1.Passed || o1.CacheHit {
		t.Fatalf("first isolated hermetic run should miss cache: out=%+v err=%v", o1, err)
	}
	o2, err := oe.EvaluateWithContext(ctx, execCtxA, workDir, "tree-digest", spec, false)
	if err != nil || !o2.Passed || !o2.CacheHit {
		t.Fatalf("second identical isolated hermetic run should hit cache: out=%+v err=%v", o2, err)
	}
	if o1.EffectKey != o2.EffectKey {
		t.Fatalf("expected matching effect keys, got %q vs %q", o1.EffectKey, o2.EffectKey)
	}

	// Changing ImageDigest must invalidate cache.
	execCtxB := execCtxA
	execCtxB.ImageDigest = digestB
	o3, err := oe.EvaluateWithContext(ctx, execCtxB, workDir, "tree-digest", spec, false)
	if err != nil || !o3.Passed || o3.CacheHit {
		t.Fatalf("image digest change must invalidate hermetic cache: out=%+v err=%v", o3, err)
	}
	if o3.EffectKey == o1.EffectKey {
		t.Fatalf("effect key must differ across image digests: %q", o3.EffectKey)
	}

	// Changing Platform must invalidate cache.
	execCtxArm := execCtxB
	execCtxArm.Platform = "linux/arm64"
	o4, err := oe.EvaluateWithContext(ctx, execCtxArm, workDir, "tree-digest", spec, false)
	if err != nil || !o4.Passed || o4.CacheHit {
		t.Fatalf("platform change must invalidate hermetic cache: out=%+v err=%v", o4, err)
	}
	if o4.EffectKey == o3.EffectKey {
		t.Fatalf("effect key must differ across platforms: %q", o4.EffectKey)
	}

	// Unisolated mode must have a distinct key from isolated mode even for identical tree/command.
	hostRunner := &recordingRunner{}
	o5, err := oe.EvaluateWithContext(ctx, OracleExecContext{
		Mode:     plan.ModeUnisolated,
		Runner:   hostRunner,
		Platform: "linux/amd64",
	}, workDir, "tree-digest", spec, false)
	if err != nil || !o5.Passed || o5.CacheHit {
		t.Fatalf("unisolated mode must not collide with isolated cache entry: out=%+v err=%v", o5, err)
	}
	if o5.EffectKey == o1.EffectKey || o5.EffectKey == o3.EffectKey {
		t.Fatalf("unisolated effect key collided with isolated key: %q", o5.EffectKey)
	}

	if got := len(containerRunner.Requests()); got != 3 {
		t.Fatalf("expected 3 container executions (digestA miss, digestB miss, arm64 miss), got %d", got)
	}
}

func TestOracleIsolatedToolchainProbesRunInNetworkNoneContainers(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	hostRunner := &recordingRunner{
		runFn: func(ctx context.Context, req ProcessRequest) (*ProcessResult, error) {
			t.Errorf("host runner must NEVER be invoked for isolated toolchain probes or oracle: %+v", req)
			return nil, errors.New("host runner called unexpectedly")
		},
	}

	probeVersion := "go1.27.0"
	containerRunner := &recordingRunner{
		runFn: func(ctx context.Context, req ProcessRequest) (*ProcessResult, error) {
			if len(req.Command) == 3 && req.Command[0] == "sh" && req.Command[1] == "-c" {
				switch req.Command[2] {
				case "a-probe --version":
					return &ProcessResult{ExitCode: 0, Output: []byte(probeVersion + "\n")}, nil
				case "z-probe --version":
					return &ProcessResult{ExitCode: 0, Output: []byte("node v22.0.0\n")}, nil
				case "go test ./...":
					return &ProcessResult{ExitCode: 0, Output: []byte("PASS\n")}, nil
				}
			}
			return &ProcessResult{ExitCode: 0, Output: []byte("ok\n")}, nil
		},
	}

	oe := NewOracleExecutor(hostRunner, st)
	digest := "sha256:" + strings.Repeat("e", 64)
	execCtx := OracleExecContext{
		Mode:        plan.ModeIsolated,
		Runner:      containerRunner,
		ImageDigest: digest,
		Platform:    "linux/amd64",
		SandboxCfg:  config.DefaultSandboxConfig(),
		RunID:       "run-probe",
		NodeID:      "node-probe",
	}

	spec := plan.OracleSpec{
		Kind:      plan.OracleCmd,
		Command:   "go test ./...",
		Hermetic:  true,
		Toolchain: []string{"z-probe --version", "a-probe --version"},
	}

	workDir := t.TempDir()
	o1, err := oe.EvaluateWithContext(ctx, execCtx, workDir, "tree-probe", spec, false)
	if err != nil || !o1.Passed || o1.CacheHit {
		t.Fatalf("first isolated hermetic run with probes failed: out=%+v err=%v", o1, err)
	}

	reqs := containerRunner.Requests()
	if len(reqs) != 3 {
		t.Fatalf("expected 2 sorted probe containers + 1 oracle container, got %d requests", len(reqs))
	}
	// Verify probes ran in sorted order inside --network=none containers of execCtx.ImageDigest with 10s timeout.
	if !reflect.DeepEqual(reqs[0].Command, []string{"sh", "-c", "a-probe --version"}) {
		t.Fatalf("expected first probe to be sorted 'a-probe --version', got %v", reqs[0].Command)
	}
	if !reflect.DeepEqual(reqs[1].Command, []string{"sh", "-c", "z-probe --version"}) {
		t.Fatalf("expected second probe to be sorted 'z-probe --version', got %v", reqs[1].Command)
	}
	for i, probeReq := range reqs[:2] {
		if probeReq.Timeout != 10*time.Second {
			t.Fatalf("probe %d expected 10s timeout, got %v", i, probeReq.Timeout)
		}
		if probeReq.Sandbox == nil {
			t.Fatalf("probe %d must run inside container SandboxSpec", i)
		}
		if probeReq.Sandbox.Image != digest {
			t.Fatalf("probe %d expected digest %q, got %q", i, digest, probeReq.Sandbox.Image)
		}
		if probeReq.Sandbox.NetworkMode != "none" {
			t.Fatalf("probe %d must use --network=none, got %q", i, probeReq.Sandbox.NetworkMode)
		}
		if !probeReq.Sandbox.EphemeralHome {
			t.Fatalf("probe %d must set EphemeralHome=true", i)
		}
		for _, m := range probeReq.Sandbox.Mounts {
			if filepath.Clean(m.ContainerPath) == "/home/cart" {
				t.Fatalf("probe %d must never mount harness profile at /home/cart", i)
			}
		}
	}

	// Same probe outputs -> cache hit (probes run to compute key, oracle command itself is NOT re-executed).
	o2, err := oe.EvaluateWithContext(ctx, execCtx, workDir, "tree-probe", spec, false)
	if err != nil || !o2.Passed || !o2.CacheHit {
		t.Fatalf("second run with identical container probe output should hit cache: out=%+v err=%v", o2, err)
	}
	if len(containerRunner.Requests()) != 5 {
		t.Fatalf("expected only 2 probe runs on cache hit (total 5), got %d", len(containerRunner.Requests()))
	}

	// Changed container probe output -> cache miss and oracle re-executes.
	probeVersion = "go1.27.1"
	o3, err := oe.EvaluateWithContext(ctx, execCtx, workDir, "tree-probe", spec, false)
	if err != nil || !o3.Passed || o3.CacheHit {
		t.Fatalf("changed container probe output must invalidate cache: out=%+v err=%v", o3, err)
	}
	if len(containerRunner.Requests()) != 8 {
		t.Fatalf("expected 2 probes + 1 oracle re-run on probe change (total 8), got %d", len(containerRunner.Requests()))
	}

	// Probe runner error must attribute the exact failing probe command.
	errRunner := &recordingRunner{
		runFn: func(ctx context.Context, req ProcessRequest) (*ProcessResult, error) {
			return nil, errors.New("container start failed")
		},
	}
	errCtx := execCtx
	errCtx.Runner = errRunner
	_, err = oe.EvaluateWithContext(ctx, errCtx, workDir, "tree-probe", spec, false)
	if err == nil || !strings.Contains(err.Error(), `toolchain probe "a-probe --version"`) {
		t.Fatalf("expected per-probe error attribution, got %v", err)
	}
}

func TestOracleIsolatedExit137AnnotatesOOMInFailureSummary(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	containerRunner := &recordingRunner{
		runFn: func(ctx context.Context, req ProcessRequest) (*ProcessResult, error) {
			return &ProcessResult{ExitCode: 137, Output: []byte("Killed\n")}, nil
		},
	}
	oe := NewOracleExecutor(NewLocalSubprocessRunner(), st)
	execCtx := OracleExecContext{
		Mode:        plan.ModeIsolated,
		Runner:      containerRunner,
		ImageDigest: "sha256:" + strings.Repeat("f", 64),
		Platform:    "linux/amd64",
		SandboxCfg:  config.DefaultSandboxConfig(),
	}

	out, err := oe.EvaluateWithContext(ctx, execCtx, t.TempDir(), "tree-oom", plan.OracleSpec{
		Kind:    plan.OracleCmd,
		Command: "go test -race ./...",
	}, false)
	if err != nil {
		t.Fatalf("unexpected Go error on exit 137 oracle failure: %v", err)
	}
	if out.Passed || out.ExitCode != 137 {
		t.Fatalf("expected failed exit 137 outcome, got %+v", out)
	}
	if !strings.Contains(out.Summary, ContainerOOMMessage) {
		t.Fatalf("expected exit 137 OOM annotation in summary, got:\n%s", out.Summary)
	}
}

func TestOracleEvaluateWithContextRejectsEmptyOrUnknownMode(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cmdSpec := plan.OracleSpec{
		Kind:    plan.OracleCmd,
		Command: "echo should-not-run",
	}
	allOfSpec := plan.OracleSpec{
		Kind: plan.OracleAllOf,
		Children: []plan.OracleSpec{
			{Kind: plan.OracleCmd, Command: "echo child-1"},
			{Kind: plan.OracleCmd, Command: "echo child-2"},
		},
	}

	cases := []struct {
		name      string
		mode      plan.ExecutionMode
		spec      plan.OracleSpec
		withCtxRn bool
		wantErr   string
	}{
		{
			name:      "empty mode with OracleCmd and explicit runner",
			mode:      "",
			spec:      cmdSpec,
			withCtxRn: true,
			wantErr:   `unsupported oracle execution mode "" (expected "isolated" or "unisolated")`,
		},
		{
			name:      "empty mode with OracleCmd and nil runner",
			mode:      "",
			spec:      cmdSpec,
			withCtxRn: false,
			wantErr:   `unsupported oracle execution mode "" (expected "isolated" or "unisolated")`,
		},
		{
			name:      "empty mode with OracleAllOf",
			mode:      "",
			spec:      allOfSpec,
			withCtxRn: true,
			wantErr:   `unsupported oracle execution mode "" (expected "isolated" or "unisolated")`,
		},
		{
			name:      "unrecognized mode with OracleCmd",
			mode:      plan.ExecutionMode("bogus"),
			spec:      cmdSpec,
			withCtxRn: true,
			wantErr:   `unsupported oracle execution mode "bogus" (expected "isolated" or "unisolated")`,
		},
		{
			name:      "unrecognized mode with OracleAllOf",
			mode:      plan.ExecutionMode("bogus"),
			spec:      allOfSpec,
			withCtxRn: true,
			wantErr:   `unsupported oracle execution mode "bogus" (expected "isolated" or "unisolated")`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hostRunner := &recordingRunner{}
			ctxRunner := &recordingRunner{}
			oe := NewOracleExecutor(hostRunner, st)

			execCtx := OracleExecContext{
				Mode:     tc.mode,
				Platform: "linux/amd64",
			}
			if tc.withCtxRn {
				execCtx.Runner = ctxRunner
			}

			out, err := oe.EvaluateWithContext(ctx, execCtx, t.TempDir(), "tree-invalid-mode", tc.spec, false)
			if err == nil {
				t.Fatalf("expected error for mode %q, got outcome %+v", tc.mode, out)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %q", tc.wantErr, err.Error())
			}
			if got := len(ctxRunner.Requests()); got != 0 {
				t.Fatalf("expected 0 commands on context runner, got %d", got)
			}
			if got := len(hostRunner.Requests()); got != 0 {
				t.Fatalf("expected 0 commands on host runner, got %d", got)
			}
		})
	}
}
