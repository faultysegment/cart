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

	"github.com/faultysegment/cart/cartd/internal/plan"
)

type fakeOCIClient struct {
	mu                sync.Mutex
	rt                OCIRuntimeInfo
	buildArgsFn       func(rt OCIRuntimeInfo, req ProcessRequest) ([]string, error)
	forceRemoved      []string
	forceRemoveCtxErr []error
}

func (f *fakeOCIClient) DetectRuntime(_ context.Context, _ string) OCIRuntimeInfo {
	return f.rt
}

func (f *fakeOCIClient) InspectImage(_ context.Context, _ OCIRuntimeInfo, ref string, _ string) (*ImageInfo, error) {
	return &ImageInfo{Ref: ref, Digest: "sha256:" + strings.Repeat("1", 64), Platform: "linux/amd64", User: "1000:1000"}, nil
}

func (f *fakeOCIClient) ProbeHarnessesInImage(_ context.Context, _ OCIRuntimeInfo, _ *ImageInfo, _ []HarnessProbeSpec) map[string]ReadinessStatus {
	return map[string]ReadinessStatus{}
}

func (f *fakeOCIClient) BuildRunArgs(rt OCIRuntimeInfo, req ProcessRequest) ([]string, error) {
	if f.buildArgsFn != nil {
		return f.buildArgsFn(rt, req)
	}
	return NewCLIOciClient().BuildRunArgs(rt, req)
}

func (f *fakeOCIClient) ForceRemove(ctx context.Context, _ OCIRuntimeInfo, containerName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forceRemoved = append(f.forceRemoved, containerName)
	f.forceRemoveCtxErr = append(f.forceRemoveCtxErr, ctx.Err())
	return nil
}

func writeFakeRuntimeScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-oci")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLocalSubprocessRunnerRejectsSandboxSpec(t *testing.T) {
	r := NewLocalSubprocessRunner()
	_, err := r.Run(context.Background(), ProcessRequest{
		Command: []string{"echo", "should-never-run"},
		Dir:     t.TempDir(),
		Sandbox: &SandboxSpec{
			Image: "cart-sandbox:local",
		},
	})
	if err == nil || !strings.Contains(err.Error(), "refusing to run isolated SandboxSpec on LocalSubprocessRunner") {
		t.Fatalf("expected fail-closed SandboxSpec rejection on LocalSubprocessRunner, got %v", err)
	}
}

func TestContainerRunnerFailClosedValidation(t *testing.T) {
	ctx := context.Background()

	t.Run("nil sandbox", func(t *testing.T) {
		cr := NewContainerRunner(&fakeOCIClient{rt: OCIRuntimeInfo{Kind: "podman", Binary: "/bin/true", Available: true}})
		if _, err := cr.Run(ctx, ProcessRequest{Command: []string{"true"}}); err == nil {
			t.Fatal("expected error for nil SandboxSpec")
		}
	})

	t.Run("empty image", func(t *testing.T) {
		cr := NewContainerRunner(&fakeOCIClient{rt: OCIRuntimeInfo{Kind: "podman", Binary: "/bin/true", Available: true}})
		if _, err := cr.Run(ctx, ProcessRequest{
			Command: []string{"true"},
			Sandbox: &SandboxSpec{Image: ""},
		}); err == nil {
			t.Fatal("expected error for empty SandboxSpec.Image")
		}
	})

	t.Run("runtime unavailable", func(t *testing.T) {
		cr := NewContainerRunner(&fakeOCIClient{rt: OCIRuntimeInfo{Available: false, Detail: "podman missing"}})
		_, err := cr.Run(ctx, ProcessRequest{
			Command: []string{"true"},
			Sandbox: &SandboxSpec{Image: "cart-sandbox:local"},
		})
		if err == nil || !strings.Contains(err.Error(), "podman missing") {
			t.Fatalf("expected runtime unavailable error, got %v", err)
		}
	})
}

func TestContainerRunnerStreamsOutputAndPassesHardenedArgs(t *testing.T) {
	fakeBin := writeFakeRuntimeScript(t, `
printf 'STDOUT_ARGS:%s\n' "$*"
printf 'STDERR_LINE\n' >&2
exit 0
`)

	fakeOCI := &fakeOCIClient{
		rt: OCIRuntimeInfo{
			Kind:      "podman",
			Binary:    fakeBin,
			Version:   "5.2.0",
			Available: true,
			Rootless:  true,
		},
	}

	var mu sync.Mutex
	var streamed strings.Builder
	cr := NewContainerRunner(fakeOCI)
	res, err := cr.Run(context.Background(), ProcessRequest{
		Command: []string{"sh", "-c", "echo hi"},
		Timeout: 5 * time.Second,
		OnOutput: func(b []byte) {
			mu.Lock()
			streamed.Write(b)
			mu.Unlock()
		},
		Sandbox: &SandboxSpec{
			Image:         "sha256:" + strings.Repeat("a", 64),
			NetworkMode:   "none",
			EphemeralHome: true,
			ContainerName: "cart-oracle-stream-1",
			Mounts: []SandboxMount{
				{HostPath: t.TempDir(), ContainerPath: "/workspace"},
			},
			Labels: map[string]string{
				"cart.role":    "oracle",
				"cart.run_id":  "run-1",
				"cart.node_id": "node-1",
			},
		},
	})
	if err != nil {
		t.Fatalf("ContainerRunner.Run failed: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("expected exit 0, got %d", res.ExitCode)
	}
	out := string(res.Output)
	if out != streamed.String() {
		t.Fatalf("streamed output mismatch: got %q vs %q", streamed.String(), out)
	}
	for _, want := range []string{
		"--rm",
		"--name cart-oracle-stream-1",
		"--read-only",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--network=none",
		"--tmpfs /home/cart:rw,nosuid,nodev,size=128m",
		"--init",
		"--entrypoint=",
		"STDERR_LINE",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in fake runtime output, got:\n%s", want, out)
		}
	}
	if len(fakeOCI.forceRemoved) != 0 {
		t.Fatalf("ForceRemove should not run on clean exit, got %v", fakeOCI.forceRemoved)
	}
}

func TestContainerRunnerNonZeroExitReturnsResultWithoutError(t *testing.T) {
	fakeBin := writeFakeRuntimeScript(t, `
printf 'oom boom\n' >&2
exit 137
`)
	fakeOCI := &fakeOCIClient{
		rt: OCIRuntimeInfo{Kind: "docker", Binary: fakeBin, Version: "27.0.0", Available: true},
	}
	cr := NewContainerRunner(fakeOCI)
	res, err := cr.Run(context.Background(), ProcessRequest{
		Command: []string{"true"},
		Sandbox: &SandboxSpec{
			Image:         "cart-sandbox:local",
			ContainerName: "cart-oom-test",
		},
	})
	if err != nil {
		t.Fatalf("expected nil Go error on non-zero container exit, got %v", err)
	}
	if res.ExitCode != 137 {
		t.Fatalf("expected exit code 137, got %d", res.ExitCode)
	}
	msg, isOOM := DetectContainerOOM(res.ExitCode, false)
	if !isOOM || msg != ContainerOOMMessage {
		t.Fatalf("expected OOM detection for exit 137, got isOOM=%v msg=%q", isOOM, msg)
	}
}

func TestContainerRunnerForceRemovesOnCancelAndTimeout(t *testing.T) {
	fakeBin := writeFakeRuntimeScript(t, `
printf 'started\n'
sleep 30
`)

	t.Run("timeout triggers detached ForceRemove", func(t *testing.T) {
		fakeOCI := &fakeOCIClient{
			rt: OCIRuntimeInfo{Kind: "podman", Binary: fakeBin, Version: "5.2.0", Available: true, Rootless: true},
		}
		cr := NewContainerRunner(fakeOCI)
		_, err := cr.Run(context.Background(), ProcessRequest{
			Command: []string{"sleep", "30"},
			Timeout: 120 * time.Millisecond,
			Sandbox: &SandboxSpec{
				Image:         "cart-sandbox:local",
				ContainerName: "cart-timeout-target",
			},
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		fakeOCI.mu.Lock()
		defer fakeOCI.mu.Unlock()
		if !slices.Contains(fakeOCI.forceRemoved, "cart-timeout-target") {
			t.Fatalf("expected ForceRemove for cart-timeout-target, got %v", fakeOCI.forceRemoved)
		}
		if len(fakeOCI.forceRemoveCtxErr) == 0 || fakeOCI.forceRemoveCtxErr[0] != nil {
			t.Fatalf("expected ForceRemove to receive detached non-canceled context, got %v", fakeOCI.forceRemoveCtxErr)
		}
	})

	t.Run("parent context cancel triggers detached ForceRemove with generated name", func(t *testing.T) {
		fakeOCI := &fakeOCIClient{
			rt: OCIRuntimeInfo{Kind: "docker", Binary: fakeBin, Version: "27.0.0", Available: true},
		}
		cr := NewContainerRunner(fakeOCI)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(120 * time.Millisecond)
			cancel()
		}()
		_, err := cr.Run(ctx, ProcessRequest{
			Command: []string{"sleep", "30"},
			Sandbox: &SandboxSpec{
				Image: "cart-sandbox:local",
				Labels: map[string]string{
					"cart.role":   "executor",
					"cart.run_id": "run-cancel",
				},
			},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		fakeOCI.mu.Lock()
		defer fakeOCI.mu.Unlock()
		if len(fakeOCI.forceRemoved) != 1 || !strings.HasPrefix(fakeOCI.forceRemoved[0], "cart-executor-run-cancel-") {
			t.Fatalf("expected ForceRemove with generated container name, got %v", fakeOCI.forceRemoved)
		}
		if fakeOCI.forceRemoveCtxErr[0] != nil {
			t.Fatalf("expected detached context for ForceRemove, got err=%v", fakeOCI.forceRemoveCtxErr[0])
		}
	})
}

func TestModeAwareHarnessAdaptersAndLoginPorts(t *testing.T) {
	reg := DefaultRegistry()

	t.Run("agy omits --sandbox in isolated mode and keeps it in unisolated mode", func(t *testing.T) {
		agy, err := reg.Get("agy")
		if err != nil {
			t.Fatal(err)
		}
		uniso := BuildExecCommandForMode(agy, "agy", "do task", "/host/wt", plan.ModeUnisolated)
		if !reflect.DeepEqual(uniso, []string{"agy", "-p", "do task", "--sandbox", "--dangerously-skip-permissions"}) {
			t.Fatalf("unexpected agy unisolated cmd: %v", uniso)
		}
		iso := BuildExecCommandForMode(agy, "agy", "do task", "/workspace", plan.ModeIsolated)
		if !reflect.DeepEqual(iso, []string{"agy", "-p", "do task", "--dangerously-skip-permissions"}) {
			t.Fatalf("unexpected agy isolated cmd: %v", iso)
		}
		if ports := DefaultLoginPorts(agy); len(ports) != 0 {
			t.Fatalf("expected empty default login ports for agy, got %v", ports)
		}
	})

	t.Run("claude unchanged across modes", func(t *testing.T) {
		claude, err := reg.Get("claude")
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"claude", "-p", "do task", "--permission-mode", "acceptEdits", "--output-format", "stream-json"}
		if got := BuildExecCommandForMode(claude, "claude", "do task", "/host/wt", plan.ModeUnisolated); !reflect.DeepEqual(got, want) {
			t.Fatalf("unexpected claude unisolated cmd: %v", got)
		}
		if got := BuildExecCommandForMode(claude, "claude", "do task", "/workspace", plan.ModeIsolated); !reflect.DeepEqual(got, want) {
			t.Fatalf("unexpected claude isolated cmd: %v", got)
		}
		if ports := DefaultLoginPorts(claude); len(ports) != 0 {
			t.Fatalf("expected empty default login ports for claude, got %v", ports)
		}
	})

	t.Run("mock supports isolated mode via sh -c and CART_MOCK_CMD using /workspace", func(t *testing.T) {
		mock, err := reg.Get("mock")
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("CART_MOCK_CMD", "echo hello > out.txt")
		iso := BuildExecCommandForMode(mock, "mock", "goal prompt", "/host/should-not-leak", plan.ModeIsolated)
		want := []string{"sh", "-c", "echo hello > out.txt", "cart-mock", "goal prompt", "/workspace"}
		if !reflect.DeepEqual(iso, want) {
			t.Fatalf("unexpected mock isolated cmd: got %v want %v", iso, want)
		}
		customBin := BuildExecCommandForMode(mock, "/usr/local/bin/custom-mock", "goal prompt", "/host/wt", plan.ModeIsolated)
		if !reflect.DeepEqual(customBin, []string{"/usr/local/bin/custom-mock", "goal prompt", "/workspace"}) {
			t.Fatalf("unexpected mock custom binary isolated cmd: %v", customBin)
		}
		uniso := BuildExecCommandForMode(mock, "mock", "goal prompt", "/host/wt", plan.ModeUnisolated)
		if !reflect.DeepEqual(uniso, []string{"sh", "-c", "echo hello > out.txt", "cart-mock", "goal prompt", "/host/wt"}) {
			t.Fatalf("unexpected mock unisolated cmd: %v", uniso)
		}
	})
}

func TestDetectContainerOOMAndSummaryFormatting(t *testing.T) {
	if msg, ok := DetectContainerOOM(137, false); !ok || msg != "container terminated (exit 137; possible OOM — increase sandbox.memory_limit)" {
		t.Fatalf("expected OOM message for exit 137, got ok=%v msg=%q", ok, msg)
	}
	if msg, ok := DetectContainerOOM(1, true); !ok || msg != ContainerOOMMessage {
		t.Fatalf("expected OOM message for oomKilled=true, got ok=%v msg=%q", ok, msg)
	}
	if msg, ok := DetectContainerOOM(1, false); ok || msg != "" {
		t.Fatalf("unexpected OOM detection for exit 1: ok=%v msg=%q", ok, msg)
	}

	summary := FormatContainerFailure("go test ./...", 137, false, []byte(strings.Repeat("killed\n", 1000)), "reduce parallelism", 1024)
	if len(summary) > 1024 {
		t.Fatalf("summary exceeded maxBytes: %d > 1024", len(summary))
	}
	if !strings.Contains(summary, ContainerOOMMessage) || !strings.Contains(summary, "reduce parallelism") {
		t.Fatalf("summary missing OOM diagnostic or hint: %q", summary)
	}
}
