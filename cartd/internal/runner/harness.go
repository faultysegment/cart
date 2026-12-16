package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// BlockedMarker is an optional stdout line prefix allowing an Executor to signal an
// impossible Plan premise and trigger an immediate pause without burning retries.
const BlockedMarker = "CART_BLOCKED:"

// ReadinessStatus summarizes whether a local vendor CLI is installed and healthy.
type ReadinessStatus struct {
	Name      string
	Binary    string
	Installed bool
	Ready     bool
	Detail    string
}

// HarnessAdapter encapsulates vendor-specific unmodified CLI invocation without touching OAuth.
type HarnessAdapter interface {
	Name() string
	CheckReady(ctx context.Context, bin string) ReadinessStatus
	LoginCommand(bin string) []string
	PlanCommand(bin string, initialPrompt string) []string
	BuildExecCommand(bin string, prompt string, workDir string) []string
}

// Registry maps harness names to their adapters.
type Registry struct {
	adapters map[string]HarnessAdapter
}

// DefaultRegistry returns the prototype adapter registry (agy, claude, mock).
func DefaultRegistry() *Registry {
	r := &Registry{adapters: make(map[string]HarnessAdapter)}
	r.Register(agyAdapter{})
	r.Register(claudeAdapter{})
	r.Register(&MockAdapter{})
	return r
}

// Register adds or replaces a HarnessAdapter in the registry.
func (r *Registry) Register(a HarnessAdapter) {
	r.adapters[a.Name()] = a
}

// Get retrieves a HarnessAdapter by name.
func (r *Registry) Get(name string) (HarnessAdapter, error) {
	a, ok := r.adapters[name]
	if !ok {
		return nil, fmt.Errorf("unknown harness adapter %q", name)
	}
	return a, nil
}

// Names returns all registered harness names.
func (r *Registry) Names() []string {
	out := make([]string, 0, len(r.adapters))
	for k := range r.adapters {
		out = append(out, k)
	}
	return out
}

func checkBinaryVersion(ctx context.Context, name, bin string, args ...string) ReadinessStatus {
	st := ReadinessStatus{Name: name, Binary: bin}
	resolved, err := exec.LookPath(bin)
	if err != nil {
		st.Detail = fmt.Sprintf("binary %q not found in PATH", bin)
		return st
	}
	st.Installed = true
	st.Binary = resolved

	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, resolved, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		st.Detail = fmt.Sprintf("%s %v failed: %v", bin, args, err)
		return st
	}
	st.Ready = true
	st.Detail = strings.TrimSpace(string(out))
	return st
}

// agyAdapter drives the unmodified Google Antigravity CLI (`agy`).
type agyAdapter struct{}

func (agyAdapter) Name() string { return "agy" }
func (agyAdapter) CheckReady(ctx context.Context, bin string) ReadinessStatus {
	if bin == "" {
		bin = "agy"
	}
	return checkBinaryVersion(ctx, "agy", bin, "--version")
}
func (agyAdapter) LoginCommand(bin string) []string {
	if bin == "" {
		bin = "agy"
	}
	// agy has no `login` subcommand; launching interactive `agy` triggers first-run auth / `/login`.
	return []string{bin}
}
func (agyAdapter) PlanCommand(bin, initialPrompt string) []string {
	if bin == "" {
		bin = "agy"
	}
	if initialPrompt == "" {
		return []string{bin}
	}
	return []string{bin, "-i", initialPrompt}
}
func (agyAdapter) BuildExecCommand(bin, prompt, _ string) []string {
	if bin == "" {
		bin = "agy"
	}
	return []string{bin, "-p", prompt, "--sandbox", "--dangerously-skip-permissions"}
}

// claudeAdapter drives the unmodified Anthropic Claude Code CLI (`claude`).
type claudeAdapter struct{}

func (claudeAdapter) Name() string { return "claude" }
func (claudeAdapter) CheckReady(ctx context.Context, bin string) ReadinessStatus {
	if bin == "" {
		bin = "claude"
	}
	return checkBinaryVersion(ctx, "claude", bin, "--version")
}
func (claudeAdapter) LoginCommand(bin string) []string {
	if bin == "" {
		bin = "claude"
	}
	return []string{bin, "auth", "login"}
}
func (claudeAdapter) PlanCommand(bin, initialPrompt string) []string {
	if bin == "" {
		bin = "claude"
	}
	if initialPrompt == "" {
		return []string{bin}
	}
	return []string{bin, initialPrompt}
}
func (claudeAdapter) BuildExecCommand(bin, prompt, _ string) []string {
	if bin == "" {
		bin = "claude"
	}
	return []string{bin, "-p", prompt, "--permission-mode", "acceptEdits", "--output-format", "stream-json"}
}

// MockAdapter is a deterministic harness for automated tests and local smoke runs.
// If bin is an executable path (not "mock"), it invokes `[bin, prompt, workDir]`.
// Otherwise, if CART_MOCK_CMD is set in env, it runs `sh -c "$CART_MOCK_CMD" -- <prompt> <workDir>`.
type MockAdapter struct{}

func (*MockAdapter) Name() string { return "mock" }
func (*MockAdapter) CheckReady(_ context.Context, bin string) ReadinessStatus {
	return ReadinessStatus{
		Name:      "mock",
		Binary:    bin,
		Installed: true,
		Ready:     true,
		Detail:    "built-in deterministic test harness",
	}
}
func (*MockAdapter) LoginCommand(_ string) []string {
	return []string{"sh", "-c", "echo 'mock harness requires no login'"}
}
func (*MockAdapter) PlanCommand(_ string, initialPrompt string) []string {
	if script := os.Getenv("CART_MOCK_PLAN_CMD"); script != "" {
		return []string{"sh", "-c", script, "cart-mock-plan", initialPrompt}
	}
	return []string{"sh", "-c", "printf 'mock planner session\\n'"}
}
func (*MockAdapter) BuildExecCommand(bin, prompt, workDir string) []string {
	if bin != "" && bin != "mock" {
		return []string{bin, prompt, workDir}
	}
	if script := os.Getenv("CART_MOCK_CMD"); script != "" {
		return []string{"sh", "-c", script, "cart-mock", prompt, workDir}
	}
	return []string{"sh", "-c", "true"}
}

// DetectBlockedReason scans process output for an explicit CART_BLOCKED: line.
func DetectBlockedReason(output []byte) (string, bool) {
	for _, line := range strings.Split(string(output), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, BlockedMarker) {
			reason := strings.TrimSpace(strings.TrimPrefix(trimmed, BlockedMarker))
			if reason == "" {
				reason = "executor reported blocked premise"
			}
			return reason, true
		}
	}
	return "", false
}
