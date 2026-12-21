package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/faultysegment/cart/cartd/internal/plan"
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

// ModeAwareHarnessAdapter is an optional extension implemented by HarnessAdapters whose
// execution flags differ between isolated (container) and unisolated (host) modes.
type ModeAwareHarnessAdapter interface {
	BuildExecCommandForMode(bin string, prompt string, workDir string, mode plan.ExecutionMode) []string
}

// LoginPortsProvider is an optional extension implemented by HarnessAdapters that bind
// fixed localhost OAuth callback ports during interactive isolated container login.
type LoginPortsProvider interface {
	DefaultLoginPorts() []uint32
}

// BuildExecCommandForMode invokes the adapter's mode-aware exec command builder when
// implemented, falling back to BuildExecCommand for custom adapters.
func BuildExecCommandForMode(a HarnessAdapter, bin string, prompt string, workDir string, mode plan.ExecutionMode) []string {
	if ma, ok := a.(ModeAwareHarnessAdapter); ok {
		return ma.BuildExecCommandForMode(bin, prompt, workDir, mode)
	}
	return a.BuildExecCommand(bin, prompt, workDir)
}

// DefaultLoginPorts returns any fixed localhost callback ports declared by the adapter,
// or nil when the adapter does not declare fixed login ports.
func DefaultLoginPorts(a HarnessAdapter) []uint32 {
	if lp, ok := a.(LoginPortsProvider); ok {
		return lp.DefaultLoginPorts()
	}
	return nil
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
func (a agyAdapter) BuildExecCommand(bin, prompt, workDir string) []string {
	return a.BuildExecCommandForMode(bin, prompt, workDir, plan.ModeUnisolated)
}
func (agyAdapter) BuildExecCommandForMode(bin, prompt, _ string, mode plan.ExecutionMode) []string {
	if bin == "" {
		bin = "agy"
	}
	if mode == plan.ModeIsolated {
		// Omit nested --sandbox inside cart's OCI container (--cap-drop=ALL and
		// --security-opt=no-new-privileges already provide kernel confinement and
		// block nested user-namespace creation).
		return []string{bin, "-p", prompt, "--dangerously-skip-permissions"}
	}
	return []string{bin, "-p", prompt, "--sandbox", "--dangerously-skip-permissions"}
}
func (agyAdapter) DefaultLoginPorts() []uint32 { return nil }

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
func (c claudeAdapter) BuildExecCommand(bin, prompt, workDir string) []string {
	return c.BuildExecCommandForMode(bin, prompt, workDir, plan.ModeUnisolated)
}
func (claudeAdapter) BuildExecCommandForMode(bin, prompt, _ string, _ plan.ExecutionMode) []string {
	if bin == "" {
		bin = "claude"
	}
	return []string{bin, "-p", prompt, "--permission-mode", "acceptEdits", "--output-format", "stream-json"}
}
func (claudeAdapter) DefaultLoginPorts() []uint32 { return nil }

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
func (m *MockAdapter) BuildExecCommand(bin, prompt, workDir string) []string {
	return m.BuildExecCommandForMode(bin, prompt, workDir, plan.ModeUnisolated)
}
func (*MockAdapter) BuildExecCommandForMode(bin, prompt, workDir string, mode plan.ExecutionMode) []string {
	effectiveDir := workDir
	if mode == plan.ModeIsolated {
		effectiveDir = "/workspace"
	}
	if bin != "" && bin != "mock" {
		return []string{bin, prompt, effectiveDir}
	}
	if script := os.Getenv("CART_MOCK_CMD"); script != "" {
		return []string{"sh", "-c", script, "cart-mock", prompt, effectiveDir}
	}
	return []string{"sh", "-c", "true"}
}
func (*MockAdapter) DefaultLoginPorts() []uint32 { return nil }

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
