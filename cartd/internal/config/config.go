package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultSandboxImage is the built-in default OCI sandbox image reference.
const DefaultSandboxImage = "cart-sandbox:local"

// HarnessConfig holds per-harness execution limits and user legal-risk acknowledgment.
type HarnessConfig struct {
	Name            string   `json:"name"`
	Binary          string   `json:"binary"`
	ContainerBinary string   `json:"container_binary,omitempty"`
	MaxConcurrency  int      `json:"max_concurrency"`
	RiskAcked       bool     `json:"risk_acked"`
	RiskAckedAt     string   `json:"risk_acked_at,omitempty"`
	EnvAllowlist    []string `json:"env_allowlist,omitempty"`
}

// RemoteConfig configures the opt-in remote TLS/TCP gRPC listener.
type RemoteConfig struct {
	ListenAddr  string `json:"listen_addr,omitempty"`
	TLSCertFile string `json:"tls_cert_file,omitempty"`
	TLSKeyFile  string `json:"tls_key_file,omitempty"`
	BearerToken string `json:"bearer_token,omitempty"`
}

// SandboxConfig configures OCI container isolation for isolated execution mode.
type SandboxConfig struct {
	Runtime          string            `json:"runtime,omitempty"`            // "auto" (default), "podman", or "docker"
	DefaultImage     string            `json:"default_image,omitempty"`      // Default: "cart-sandbox:local"
	RepoImages       map[string]string `json:"repo_images,omitempty"`        // Optional abs_repo_dir -> image ref
	PullPolicy       string            `json:"pull_policy,omitempty"`        // "never" (default) or "missing"
	MemoryLimit      string            `json:"memory_limit,omitempty"`       // Default: "4g"
	CPULimit         string            `json:"cpu_limit,omitempty"`          // Default: "2"
	PIDsLimit        int               `json:"pids_limit,omitempty"`         // Default: 512
	TmpfsSize        string            `json:"tmpfs_size,omitempty"`         // Default: "512m"
	SELinuxRelabel   string            `json:"selinux_relabel,omitempty"`    // "auto" (default), "none", "shared", "private"
	ExecTimeoutSec   int               `json:"exec_timeout_sec,omitempty"`   // Default: 900 (15m)
	OracleTimeoutSec int               `json:"oracle_timeout_sec,omitempty"` // Default: 300 (5m)
}

// DefaultSandboxConfig returns safe defaults for OCI container isolation.
func DefaultSandboxConfig() SandboxConfig {
	return SandboxConfig{
		Runtime:          "auto",
		DefaultImage:     DefaultSandboxImage,
		PullPolicy:       "never",
		MemoryLimit:      "4g",
		CPULimit:         "2",
		PIDsLimit:        512,
		TmpfsSize:        "512m",
		SELinuxRelabel:   "auto",
		ExecTimeoutSec:   900,
		OracleTimeoutSec: 300,
	}
}

// EffectiveDefaultImage returns the configured global default sandbox image,
// falling back to DefaultSandboxImage ("cart-sandbox:local") when unset.
func (s SandboxConfig) EffectiveDefaultImage() string {
	if img := strings.TrimSpace(s.DefaultImage); img != "" {
		return img
	}
	return DefaultSandboxImage
}

// ResolveImageForRepo returns the effective sandbox image reference for repoDir,
// following precedence: repo_images[abs_repo] > default_image > "cart-sandbox:local".
func (s SandboxConfig) ResolveImageForRepo(repoDir string) string {
	if strings.TrimSpace(repoDir) != "" && len(s.RepoImages) > 0 {
		absRepo := filepath.Clean(repoDir)
		if resolved, err := filepath.Abs(repoDir); err == nil {
			absRepo = resolved
		}
		if img := lookupRepoImage(s.RepoImages, absRepo); img != "" {
			return img
		}
		if evalRepo, err := filepath.EvalSymlinks(absRepo); err == nil && evalRepo != absRepo {
			if img := lookupRepoImage(s.RepoImages, evalRepo); img != "" {
				return img
			}
		}
	}
	return s.EffectiveDefaultImage()
}

func lookupRepoImage(repoImages map[string]string, targetAbs string) string {
	if img := strings.TrimSpace(repoImages[targetAbs]); img != "" {
		return img
	}
	keys := make([]string, 0, len(repoImages))
	for k := range repoImages {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if filepath.Clean(k) == targetAbs {
			if img := strings.TrimSpace(repoImages[k]); img != "" {
				return img
			}
		}
	}
	return ""
}

func applySandboxDefaults(s *SandboxConfig) {
	def := DefaultSandboxConfig()
	if strings.TrimSpace(s.Runtime) == "" {
		s.Runtime = def.Runtime
	}
	if strings.TrimSpace(s.DefaultImage) == "" {
		s.DefaultImage = def.DefaultImage
	}
	if strings.TrimSpace(s.PullPolicy) == "" {
		s.PullPolicy = def.PullPolicy
	}
	if strings.TrimSpace(s.MemoryLimit) == "" {
		s.MemoryLimit = def.MemoryLimit
	}
	if strings.TrimSpace(s.CPULimit) == "" {
		s.CPULimit = def.CPULimit
	}
	if s.PIDsLimit <= 0 {
		s.PIDsLimit = def.PIDsLimit
	}
	if strings.TrimSpace(s.TmpfsSize) == "" {
		s.TmpfsSize = def.TmpfsSize
	}
	if strings.TrimSpace(s.SELinuxRelabel) == "" {
		s.SELinuxRelabel = def.SELinuxRelabel
	}
	if s.ExecTimeoutSec <= 0 {
		s.ExecTimeoutSec = def.ExecTimeoutSec
	}
	if s.OracleTimeoutSec <= 0 {
		s.OracleTimeoutSec = def.OracleTimeoutSec
	}
}

// Config is the persistent local configuration for cartd and the headless cart CLI.
type Config struct {
	mu         sync.RWMutex
	SocketPath string                    `json:"socket_path"`
	StateDir   string                    `json:"state_dir"`
	Remote     RemoteConfig              `json:"remote,omitempty"`
	Sandbox    SandboxConfig             `json:"sandbox,omitempty"`
	Harnesses  map[string]*HarnessConfig `json:"harnesses"`
}

// Default returns a Config populated with safe Linux-first defaults.
func Default() *Config {
	stateDir := defaultStateDir()
	socketPath := defaultSocketPath(stateDir)
	return &Config{
		SocketPath: socketPath,
		StateDir:   stateDir,
		Sandbox:    DefaultSandboxConfig(),
		Harnesses: map[string]*HarnessConfig{
			"agy": {
				Name:            "agy",
				Binary:          "agy",
				ContainerBinary: "agy",
				MaxConcurrency:  1,
				RiskAcked:       false,
			},
			"claude": {
				Name:            "claude",
				Binary:          "claude",
				ContainerBinary: "claude",
				MaxConcurrency:  2,
				RiskAcked:       false,
			},
			"mock": {
				Name:            "mock",
				Binary:          "mock",
				ContainerBinary: "mock",
				MaxConcurrency:  4,
				RiskAcked:       true,
				RiskAckedAt:     "builtin-test-harness",
			},
		},
	}
}

func defaultStateDir() string {
	if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(xdg, "cart")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "state", "cart")
	}
	return filepath.Join(os.TempDir(), "cart-state")
}

func defaultSocketPath(stateDir string) string {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		return filepath.Join(runtimeDir, "cart", "cartd.sock")
	}
	return filepath.Join(stateDir, "cartd.sock")
}

// DefaultPath returns the default configuration file path for cart.
func DefaultPath() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "cart", "config.json")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "cart", "config.json")
	}
	return filepath.Join(os.TempDir(), "cart-config.json")
}

// Load reads Config from path, returning Default() when the file does not exist.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Default(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	cfg := Default()
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}
	if cfg.Harnesses == nil {
		cfg.Harnesses = map[string]*HarnessConfig{}
	}
	for name, def := range Default().Harnesses {
		if existing, ok := cfg.Harnesses[name]; !ok || existing == nil {
			cfg.Harnesses[name] = def
		}
	}
	for name, h := range cfg.Harnesses {
		if h == nil {
			continue
		}
		if h.Name == "" {
			h.Name = name
		}
		if strings.TrimSpace(h.ContainerBinary) == "" {
			h.ContainerBinary = h.Name
		}
	}
	applySandboxDefaults(&cfg.Sandbox)
	if cfg.StateDir == "" {
		cfg.StateDir = defaultStateDir()
	}
	if cfg.SocketPath == "" {
		cfg.SocketPath = defaultSocketPath(cfg.StateDir)
	}
	return cfg, nil
}

// Save atomically persists cfg to path with 0600 permissions.
func Save(path string, cfg *Config) error {
	if cfg == nil {
		return errors.New("config is nil")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config dir %q: %w", dir, err)
	}
	cfg.mu.RLock()
	data, err := json.MarshalIndent(cfg, "", "  ")
	cfg.mu.RUnlock()
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp config: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename temp config: %w", err)
	}
	cleanup = false
	return nil
}

// AckRisk records explicit user acknowledgment of legal/ToS responsibility for a harness.
func (c *Config) AckRisk(harness string, now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	h, ok := c.Harnesses[harness]
	if !ok {
		return fmt.Errorf("unknown harness %q", harness)
	}
	h.RiskAcked = true
	h.RiskAckedAt = now.UTC().Format(time.RFC3339)
	return nil
}

// RequireAcked verifies that harness exists and has been explicitly acknowledged by the user.
func (c *Config) RequireAcked(harness string) error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	h, ok := c.Harnesses[harness]
	if !ok {
		return fmt.Errorf("unknown harness %q", harness)
	}
	if !h.RiskAcked {
		return fmt.Errorf("harness %q requires explicit user legal-risk acknowledgment (run `cart ack %s`)", harness, harness)
	}
	return nil
}

// ConcurrencyFor returns the configured per-harness max_concurrency (minimum 1).
func (c *Config) ConcurrencyFor(harness string) int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	h, ok := c.Harnesses[harness]
	if !ok || h.MaxConcurrency < 1 {
		return 1
	}
	return h.MaxConcurrency
}

// SandboxSnapshot returns a thread-safe value copy of SandboxConfig.
func (c *Config) SandboxSnapshot() SandboxConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	cp := c.Sandbox
	if len(c.Sandbox.RepoImages) > 0 {
		cp.RepoImages = make(map[string]string, len(c.Sandbox.RepoImages))
		for k, v := range c.Sandbox.RepoImages {
			cp.RepoImages[k] = v
		}
	} else {
		cp.RepoImages = nil
	}
	return cp
}

// HarnessSnapshot returns a thread-safe value copy of a single HarnessConfig.
func (c *Config) HarnessSnapshot(harness string) (HarnessConfig, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	h, ok := c.Harnesses[harness]
	if !ok || h == nil {
		return HarnessConfig{}, false
	}
	cp := *h
	if len(h.EnvAllowlist) > 0 {
		cp.EnvAllowlist = append([]string(nil), h.EnvAllowlist...)
	}
	return cp, true
}

// SnapshotHarnesses returns a thread-safe, name-sorted slice of HarnessConfig value copies.
func (c *Config) SnapshotHarnesses() []HarnessConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	names := make([]string, 0, len(c.Harnesses))
	for name := range c.Harnesses {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]HarnessConfig, 0, len(names))
	for _, name := range names {
		h := c.Harnesses[name]
		if h == nil {
			continue
		}
		cp := *h
		if cp.Name == "" {
			cp.Name = name
		}
		if len(h.EnvAllowlist) > 0 {
			cp.EnvAllowlist = append([]string(nil), h.EnvAllowlist...)
		}
		out = append(out, cp)
	}
	return out
}
