package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ContainerRunner executes ProcessRequests inside hardened OCI containers (`podman`/`docker`)
// behind the pluggable Runner interface.
type ContainerRunner struct {
	oci                OCIClient
	runtimePreference  string
	resolvedRuntime    *OCIRuntimeInfo
	forceRemoveTimeout time.Duration
}

// Compile-time check that ContainerRunner satisfies Runner.
var _ Runner = (*ContainerRunner)(nil)

// NewContainerRunner constructs a ContainerRunner backed by oci.
// If oci is nil, it defaults to NewCLIOciClient().
func NewContainerRunner(oci OCIClient) *ContainerRunner {
	if oci == nil {
		oci = NewCLIOciClient()
	}
	return &ContainerRunner{
		oci:                oci,
		runtimePreference:  "auto",
		forceRemoveTimeout: forceRemoveTimeout,
	}
}

// WithRuntimePreference returns a copy of ContainerRunner configured with preference
// ("auto", "podman", or "docker") for runtime detection when no pre-resolved runtime is pinned.
func (r *ContainerRunner) WithRuntimePreference(preference string) *ContainerRunner {
	cp := *r
	cp.runtimePreference = preference
	cp.resolvedRuntime = nil
	return &cp
}

// WithRuntime returns a copy of ContainerRunner pinned to a previously detected OCIRuntimeInfo.
func (r *ContainerRunner) WithRuntime(rt OCIRuntimeInfo) *ContainerRunner {
	cp := *r
	rtCopy := rt
	cp.resolvedRuntime = &rtCopy
	return &cp
}

// Run executes req.Command inside a hardened OCI container, streaming combined stdout/stderr
// to req.OnOutput. On context cancellation or timeout, it kills the local OCI CLI process group
// and runs a bounded 5-second detached ForceRemove to prevent orphaned containers.
func (r *ContainerRunner) Run(ctx context.Context, req ProcessRequest) (*ProcessResult, error) {
	if req.Sandbox == nil {
		return nil, errors.New("ContainerRunner requires non-nil ProcessRequest.Sandbox")
	}
	if strings.TrimSpace(req.Sandbox.Image) == "" {
		return nil, errors.New("ContainerRunner requires non-empty SandboxSpec.Image")
	}
	if len(req.Command) == 0 {
		return nil, errors.New("empty command")
	}

	ociClient := r.oci
	if ociClient == nil {
		ociClient = NewCLIOciClient()
	}

	var rt OCIRuntimeInfo
	if r.resolvedRuntime != nil {
		rt = *r.resolvedRuntime
	} else {
		rt = ociClient.DetectRuntime(ctx, r.runtimePreference)
	}
	if !rt.Available || strings.TrimSpace(rt.Binary) == "" {
		detail := strings.TrimSpace(rt.Detail)
		if detail == "" {
			detail = "no runtime detected"
		}
		return nil, fmt.Errorf("OCI runtime unavailable: %s", detail)
	}

	// Copy request and SandboxSpec so we never mutate caller-owned state while ensuring
	// ContainerName is deterministic for guaranteed ForceRemove cleanup.
	specCopy := *req.Sandbox
	if strings.TrimSpace(specCopy.ContainerName) == "" {
		role := specCopy.Labels["cart.role"]
		if role == "" {
			role = "run"
		}
		specCopy.ContainerName = GenerateContainerName(role, specCopy.Labels["cart.run_id"], specCopy.Labels["cart.node_id"], 0)
	}
	reqCopy := req
	reqCopy.Sandbox = &specCopy

	args, err := ociClient.BuildRunArgs(rt, reqCopy)
	if err != nil {
		return nil, fmt.Errorf("build container run args: %w", err)
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if req.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	cmd := exec.Command(rt.Binary, args...)
	// Keep the host environment for the local OCI CLI itself so it can locate its own socket
	// (XDG_RUNTIME_DIR, DOCKER_HOST, etc.). Container internals receive only explicit -e flags.
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	start := time.Now()
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, fmt.Errorf("start container runtime %q: %w", rt.Binary, err)
	}

	rmTimeout := r.forceRemoveTimeout
	if rmTimeout <= 0 {
		rmTimeout = forceRemoveTimeout
	}

	var forceRemoved atomic.Bool
	runForceRemove := func() {
		if !forceRemoved.CompareAndSwap(false, true) {
			return
		}
		rmCtx, rmCancel := context.WithTimeout(context.Background(), rmTimeout)
		defer rmCancel()
		_ = ociClient.ForceRemove(rmCtx, rt, specCopy.ContainerName)
	}

	doneWatch := make(chan struct{})
	var cancelWG sync.WaitGroup
	cancelWG.Add(1)
	go func() {
		defer cancelWG.Done()
		select {
		case <-runCtx.Done():
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
			runForceRemove()
		case <-doneWatch:
		}
	}()

	var buf bytes.Buffer
	var readWG sync.WaitGroup
	readWG.Add(1)
	go func() {
		defer readWG.Done()
		chunk := make([]byte, 4096)
		for {
			n, readErr := pr.Read(chunk)
			if n > 0 {
				data := append([]byte(nil), chunk[:n]...)
				buf.Write(data)
				if req.OnOutput != nil {
					req.OnOutput(data)
				}
			}
			if readErr != nil {
				return
			}
		}
	}()

	waitErr := cmd.Wait()
	close(doneWatch)
	_ = pw.Close()
	readWG.Wait()
	_ = pr.Close()
	cancelWG.Wait()

	// Ensure ForceRemove runs even if runCtx canceled right as cmd.Wait returned.
	if runCtx.Err() != nil {
		runForceRemove()
	}

	dur := time.Since(start)
	res := &ProcessResult{
		Output:   buf.Bytes(),
		Duration: dur,
	}
	if waitErr == nil {
		res.ExitCode = 0
		if runCtx.Err() != nil {
			return res, runCtx.Err()
		}
		return res, nil
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		if runCtx.Err() != nil {
			return res, runCtx.Err()
		}
		return res, nil
	}
	if runCtx.Err() != nil {
		return res, runCtx.Err()
	}
	return res, waitErr
}
