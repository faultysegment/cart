package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"sync"
	"syscall"
	"time"
)

var safeBaselineEnvKeys = []string{
	"PATH",
	"HOME",
	"USER",
	"LOGNAME",
	"SHELL",
	"TERM",
	"LANG",
	"LC_ALL",
	"TMPDIR",
	"XDG_CONFIG_HOME",
	"XDG_CACHE_HOME",
	"XDG_DATA_HOME",
	"XDG_STATE_HOME",
	"XDG_RUNTIME_DIR",
	"GOPATH",
	"GOMODCACHE",
	"GOCACHE",
	"GOPROXY",
	"CGO_ENABLED",
	"CART_MOCK_CMD",
	"CART_MOCK_PLAN_CMD",
}

// BuildScrubbedEnv constructs a minimal subprocess environment containing only safe baseline
// developer variables plus explicitly allowlisted keys, preventing daemon secrets such as
// CART_BEARER_TOKEN from leaking into untrusted Executor or Oracle subprocesses.
func BuildScrubbedEnv(allowlist []string) []string {
	allowed := make(map[string]bool, len(safeBaselineEnvKeys)+len(allowlist))
	for _, k := range safeBaselineEnvKeys {
		allowed[k] = true
	}
	for _, k := range allowlist {
		if k != "" {
			allowed[k] = true
		}
	}
	keys := make([]string, 0, len(allowed))
	for k := range allowed {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	env := make([]string, 0, len(keys)+1)
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	env = append(env, "GIT_TERMINAL_PROMPT=0")
	return env
}

// SandboxMount describes one host-to-container bind mount.
type SandboxMount struct {
	HostPath      string
	ContainerPath string
	ReadOnly      bool
}

// SandboxSpec configures isolated OCI container execution for a ProcessRequest.
type SandboxSpec struct {
	Image          string            // Pinned immutable digest (or ref)
	WorkDir        string            // Default "/workspace"
	Mounts         []SandboxMount    // /workspace (rw), optional /candidates (ro), optional /home/cart (rw for Executor)
	EphemeralHome  bool              // True for Oracle containers: mounts empty --tmpfs /home/cart:rw,nosuid,nodev,size=128m
	NetworkMode    string            // "none" (Oracles/probes) or "default" (Executors)
	MemoryLimit    string            // e.g. "4g"
	CPULimit       string            // e.g. "2"
	PIDsLimit      int               // e.g. 512
	TmpfsSize      string            // e.g. "512m"
	SELinuxRelabel string            // "auto", "none", "shared", or "private"
	ContainerName  string            // Unique deterministic name for guaranteed cleanup
	Labels         map[string]string // cart.managed=true, cart.run_id, cart.node_id, cart.attempt, cart.role
}

// ProcessRequest describes a single isolated subprocess invocation.
type ProcessRequest struct {
	Command  []string
	Dir      string
	Env      []string
	Timeout  time.Duration
	OnOutput func([]byte)
	Sandbox  *SandboxSpec
}

// ProcessResult holds the exit code, captured output, and wall-clock duration of a process run.
type ProcessResult struct {
	ExitCode int
	Output   []byte
	Duration time.Duration
}

// Runner abstracts process execution so stricter OS or container sandboxes can replace
// LocalSubprocessRunner post-prototype without changing orchestration logic.
type Runner interface {
	Run(ctx context.Context, req ProcessRequest) (*ProcessResult, error)
}

// LocalSubprocessRunner executes commands directly as local OS subprocesses in isolated workdirs.
type LocalSubprocessRunner struct{}

// NewLocalSubprocessRunner creates a v1 local subprocess runner.
func NewLocalSubprocessRunner() *LocalSubprocessRunner {
	return &LocalSubprocessRunner{}
}

// Run executes req.Command inside req.Dir, streaming combined stdout/stderr to req.OnOutput
// and cleanly killing the process group on cancellation or timeout.
func (r *LocalSubprocessRunner) Run(ctx context.Context, req ProcessRequest) (*ProcessResult, error) {
	if req.Sandbox != nil {
		return nil, errors.New("refusing to run isolated SandboxSpec on LocalSubprocessRunner")
	}
	if len(req.Command) == 0 {
		return nil, fmt.Errorf("empty command")
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if req.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	cmd := exec.Command(req.Command[0], req.Command[1:]...)
	if req.Dir != "" {
		cmd.Dir = req.Dir
	}
	if len(req.Env) > 0 {
		cmd.Env = req.Env
	} else {
		cmd.Env = os.Environ()
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	start := time.Now()
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, fmt.Errorf("start %q: %w", req.Command[0], err)
	}

	// Kill the entire process group if context cancels.
	doneWatch := make(chan struct{})
	go func() {
		select {
		case <-runCtx.Done():
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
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
			n, err := pr.Read(chunk)
			if n > 0 {
				data := append([]byte(nil), chunk[:n]...)
				buf.Write(data)
				if req.OnOutput != nil {
					req.OnOutput(data)
				}
			}
			if err != nil {
				return
			}
		}
	}()

	waitErr := cmd.Wait()
	close(doneWatch)
	_ = pw.Close()
	readWG.Wait()
	_ = pr.Close()

	dur := time.Since(start)
	res := &ProcessResult{
		Output:   buf.Bytes(),
		Duration: dur,
	}
	if waitErr == nil {
		res.ExitCode = 0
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
	return res, waitErr
}
