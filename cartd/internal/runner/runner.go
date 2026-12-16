package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// ProcessRequest describes a single isolated subprocess invocation.
type ProcessRequest struct {
	Command  []string
	Dir      string
	Env      []string
	Timeout  time.Duration
	OnOutput func([]byte)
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
