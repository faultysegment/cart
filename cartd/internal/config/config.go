package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// HarnessConfig holds per-harness execution limits and user legal-risk acknowledgment.
type HarnessConfig struct {
	Name           string   `json:"name"`
	Binary         string   `json:"binary"`
	MaxConcurrency int      `json:"max_concurrency"`
	RiskAcked      bool     `json:"risk_acked"`
	RiskAckedAt    string   `json:"risk_acked_at,omitempty"`
	EnvAllowlist   []string `json:"env_allowlist,omitempty"`
}

// RemoteConfig configures the opt-in remote TLS/TCP gRPC listener.
type RemoteConfig struct {
	ListenAddr  string `json:"listen_addr,omitempty"`
	TLSCertFile string `json:"tls_cert_file,omitempty"`
	TLSKeyFile  string `json:"tls_key_file,omitempty"`
	BearerToken string `json:"bearer_token,omitempty"`
}

// Config is the persistent local configuration for cartd and the headless cart CLI.
type Config struct {
	mu         sync.RWMutex
	SocketPath string                    `json:"socket_path"`
	StateDir   string                    `json:"state_dir"`
	Remote     RemoteConfig              `json:"remote,omitempty"`
	Harnesses  map[string]*HarnessConfig `json:"harnesses"`
}

// Default returns a Config populated with safe Linux-first defaults.
func Default() *Config {
	stateDir := defaultStateDir()
	socketPath := defaultSocketPath(stateDir)
	return &Config{
		SocketPath: socketPath,
		StateDir:   stateDir,
		Harnesses: map[string]*HarnessConfig{
			"agy": {
				Name:           "agy",
				Binary:         "agy",
				MaxConcurrency: 1,
				RiskAcked:      false,
			},
			"claude": {
				Name:           "claude",
				Binary:         "claude",
				MaxConcurrency: 2,
				RiskAcked:      false,
			},
			"mock": {
				Name:           "mock",
				Binary:         "mock",
				MaxConcurrency: 4,
				RiskAcked:      true,
				RiskAckedAt:    "builtin-test-harness",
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
		if _, ok := cfg.Harnesses[name]; !ok {
			cfg.Harnesses[name] = def
		}
	}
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
