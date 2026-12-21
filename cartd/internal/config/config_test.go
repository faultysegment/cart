package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDefaultHarnessesAndRiskAckGate(t *testing.T) {
	cfg := Default()
	if cfg.ConcurrencyFor("agy") != 1 {
		t.Fatalf("expected agy default concurrency 1, got %d", cfg.ConcurrencyFor("agy"))
	}
	if cfg.ConcurrencyFor("claude") < 1 {
		t.Fatalf("expected claude default concurrency >= 1, got %d", cfg.ConcurrencyFor("claude"))
	}
	if err := cfg.RequireAcked("agy"); err == nil {
		t.Fatal("expected unacknowledged harness agy to fail RequireAcked")
	}
	if err := cfg.RequireAcked("claude"); err == nil {
		t.Fatal("expected unacknowledged harness claude to fail RequireAcked")
	}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	if err := cfg.AckRisk("agy", now); err != nil {
		t.Fatalf("AckRisk failed: %v", err)
	}
	if err := cfg.RequireAcked("agy"); err != nil {
		t.Fatalf("expected acked harness agy to pass, got %v", err)
	}
	if err := cfg.RequireAcked("claude"); err == nil {
		t.Fatal("acking agy must not implicitly ack claude")
	}
	if err := cfg.RequireAcked("unknown-harness"); err == nil {
		t.Fatal("expected unknown harness to fail RequireAcked")
	}
}

func TestSaveLoadRoundTripAndAtomicWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "config.json")
	cfg := Default()
	if err := cfg.AckRisk("claude", time.Unix(1700000000, 0).UTC()); err != nil {
		t.Fatalf("AckRisk failed: %v", err)
	}
	cfg.Harnesses["agy"].MaxConcurrency = 3
	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat failed: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected config file mode 0600, got %o", info.Mode().Perm())
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if loaded.ConcurrencyFor("agy") != 3 || loaded.RequireAcked("claude") != nil {
		t.Fatalf("round-trip mismatch: %+v", loaded)
	}
}

func TestConfigConcurrentAckAndReadRaceFree(t *testing.T) {
	cfg := Default()
	path := filepath.Join(t.TempDir(), "race-config.json")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			_ = cfg.AckRisk("agy", time.Now().UTC())
			_ = Save(path, cfg)
		}
	}()
	for i := 0; i < 50; i++ {
		_ = cfg.RequireAcked("agy")
		_ = cfg.ConcurrencyFor("agy")
		_ = cfg.SnapshotHarnesses()
		_ = cfg.SandboxSnapshot()
	}
	<-done
}

func TestDefaultSandboxAndContainerBinaries(t *testing.T) {
	def := DefaultSandboxConfig()
	if def.Runtime != "auto" {
		t.Fatalf("expected default runtime auto, got %q", def.Runtime)
	}
	if def.DefaultImage != "cart-sandbox:local" {
		t.Fatalf("expected default image cart-sandbox:local, got %q", def.DefaultImage)
	}
	if DefaultSandboxImage != "cart-sandbox:local" {
		t.Fatalf("expected DefaultSandboxImage constant cart-sandbox:local, got %q", DefaultSandboxImage)
	}
	if def.RepoImages != nil {
		t.Fatalf("expected nil default repo_images, got %#v", def.RepoImages)
	}
	if def.PullPolicy != "never" {
		t.Fatalf("expected default pull_policy never, got %q", def.PullPolicy)
	}
	if def.MemoryLimit != "4g" {
		t.Fatalf("expected default memory_limit 4g, got %q", def.MemoryLimit)
	}
	if def.CPULimit != "2" {
		t.Fatalf("expected default cpu_limit 2, got %q", def.CPULimit)
	}
	if def.PIDsLimit != 512 {
		t.Fatalf("expected default pids_limit 512, got %d", def.PIDsLimit)
	}
	if def.TmpfsSize != "512m" {
		t.Fatalf("expected default tmpfs_size 512m, got %q", def.TmpfsSize)
	}
	if def.SELinuxRelabel != "auto" {
		t.Fatalf("expected default selinux_relabel auto, got %q", def.SELinuxRelabel)
	}
	if def.ExecTimeoutSec != 900 {
		t.Fatalf("expected default exec_timeout_sec 900, got %d", def.ExecTimeoutSec)
	}
	if def.OracleTimeoutSec != 300 {
		t.Fatalf("expected default oracle_timeout_sec 300, got %d", def.OracleTimeoutSec)
	}

	cfg := Default()
	if snap := cfg.SandboxSnapshot(); snap.Runtime != def.Runtime ||
		snap.DefaultImage != def.DefaultImage ||
		snap.PullPolicy != def.PullPolicy ||
		snap.MemoryLimit != def.MemoryLimit ||
		snap.CPULimit != def.CPULimit ||
		snap.PIDsLimit != def.PIDsLimit ||
		snap.TmpfsSize != def.TmpfsSize ||
		snap.SELinuxRelabel != def.SELinuxRelabel ||
		snap.ExecTimeoutSec != def.ExecTimeoutSec ||
		snap.OracleTimeoutSec != def.OracleTimeoutSec {
		t.Fatalf("Default().Sandbox mismatch: got %+v, want %+v", snap, def)
	}

	for _, name := range []string{"agy", "claude", "mock"} {
		h, ok := cfg.HarnessSnapshot(name)
		if !ok {
			t.Fatalf("expected default harness %q", name)
		}
		if h.ContainerBinary != name {
			t.Fatalf("expected harness %q default container_binary %q, got %q", name, name, h.ContainerBinary)
		}
	}

	missingPath := filepath.Join(t.TempDir(), "does-not-exist.json")
	loaded, err := Load(missingPath)
	if err != nil {
		t.Fatalf("Load on missing path failed: %v", err)
	}
	if loaded.SandboxSnapshot().DefaultImage != "cart-sandbox:local" {
		t.Fatalf("expected default sandbox image on missing config file, got %+v", loaded.SandboxSnapshot())
	}
}

func TestLoadUpgradesLegacyConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	// Legacy Milestone 1/2 config.json: no "sandbox" field, no "container_binary" on agy/custom,
	// host absolute binary paths, missing "mock" entry, and a custom harness with omitted "name".
	legacyJSON := `{
  "socket_path": "/tmp/cartd.sock",
  "state_dir": "/tmp/cart-state",
  "harnesses": {
    "agy": {
      "name": "agy",
      "binary": "/home/alice/.local/bin/agy",
      "max_concurrency": 1,
      "risk_acked": true,
      "risk_acked_at": "2026-12-18T00:00:00Z"
    },
    "claude": {
      "name": "claude",
      "binary": "/Users/alice/.local/bin/claude",
      "container_binary": "/opt/vendor/bin/claude",
      "max_concurrency": 3,
      "risk_acked": true
    },
    "custom": {
      "name": "custom",
      "binary": "/usr/local/bin/custom-agent",
      "max_concurrency": 2,
      "risk_acked": true
    },
    "nameless": {
      "binary": "/usr/local/bin/nameless-agent",
      "max_concurrency": 1,
      "risk_acked": false
    }
  }
}
`
	if err := os.WriteFile(path, []byte(legacyJSON), 0o600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load legacy config failed: %v", err)
	}

	def := DefaultSandboxConfig()
	sb := cfg.SandboxSnapshot()
	if sb.Runtime != def.Runtime ||
		sb.DefaultImage != def.DefaultImage ||
		sb.PullPolicy != def.PullPolicy ||
		sb.MemoryLimit != def.MemoryLimit ||
		sb.CPULimit != def.CPULimit ||
		sb.PIDsLimit != def.PIDsLimit ||
		sb.TmpfsSize != def.TmpfsSize ||
		sb.SELinuxRelabel != def.SELinuxRelabel ||
		sb.ExecTimeoutSec != def.ExecTimeoutSec ||
		sb.OracleTimeoutSec != def.OracleTimeoutSec {
		t.Fatalf("expected legacy config to receive DefaultSandboxConfig(), got %+v", sb)
	}

	agy, ok := cfg.HarnessSnapshot("agy")
	if !ok {
		t.Fatal("expected agy harness")
	}
	if agy.Binary != "/home/alice/.local/bin/agy" {
		t.Fatalf("expected agy host binary preserved, got %q", agy.Binary)
	}
	if agy.ContainerBinary != "agy" {
		t.Fatalf("expected agy container_binary backfilled to name \"agy\" (not host path), got %q", agy.ContainerBinary)
	}

	claude, ok := cfg.HarnessSnapshot("claude")
	if !ok {
		t.Fatal("expected claude harness")
	}
	if claude.ContainerBinary != "/opt/vendor/bin/claude" {
		t.Fatalf("expected explicit claude container_binary preserved, got %q", claude.ContainerBinary)
	}

	custom, ok := cfg.HarnessSnapshot("custom")
	if !ok {
		t.Fatal("expected custom harness")
	}
	if custom.ContainerBinary != "custom" {
		t.Fatalf("expected custom container_binary backfilled to \"custom\", got %q", custom.ContainerBinary)
	}

	nameless, ok := cfg.HarnessSnapshot("nameless")
	if !ok {
		t.Fatal("expected nameless harness")
	}
	if nameless.Name != "nameless" || nameless.ContainerBinary != "nameless" {
		t.Fatalf("expected nameless Name and ContainerBinary backfilled to \"nameless\", got %+v", nameless)
	}

	mock, ok := cfg.HarnessSnapshot("mock")
	if !ok {
		t.Fatal("expected missing built-in mock harness to be populated")
	}
	if mock.ContainerBinary != "mock" {
		t.Fatalf("expected mock container_binary \"mock\", got %q", mock.ContainerBinary)
	}
}

func TestLoadBackfillsPartialAndZeroSandboxFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "partial.json")
	partialJSON := `{
  "sandbox": {
    "runtime": "docker",
    "default_image": "",
    "repo_images": {
      "/repos/alpha": "alpha-sandbox:v1"
    },
    "pull_policy": "missing",
    "pids_limit": 0,
    "exec_timeout_sec": -5,
    "oracle_timeout_sec": 600
  }
}
`
	if err := os.WriteFile(path, []byte(partialJSON), 0o600); err != nil {
		t.Fatalf("write partial config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load partial config failed: %v", err)
	}
	sb := cfg.SandboxSnapshot()
	if sb.Runtime != "docker" {
		t.Fatalf("expected runtime docker preserved, got %q", sb.Runtime)
	}
	if sb.DefaultImage != DefaultSandboxImage {
		t.Fatalf("expected empty default_image backfilled to %q, got %q", DefaultSandboxImage, sb.DefaultImage)
	}
	if sb.PullPolicy != "missing" {
		t.Fatalf("expected pull_policy missing preserved, got %q", sb.PullPolicy)
	}
	if sb.MemoryLimit != "4g" || sb.CPULimit != "2" || sb.TmpfsSize != "512m" || sb.SELinuxRelabel != "auto" {
		t.Fatalf("expected missing string defaults backfilled, got %+v", sb)
	}
	if sb.PIDsLimit != 512 {
		t.Fatalf("expected zero pids_limit backfilled to 512, got %d", sb.PIDsLimit)
	}
	if sb.ExecTimeoutSec != 900 {
		t.Fatalf("expected negative exec_timeout_sec backfilled to 900, got %d", sb.ExecTimeoutSec)
	}
	if sb.OracleTimeoutSec != 600 {
		t.Fatalf("expected positive oracle_timeout_sec 600 preserved, got %d", sb.OracleTimeoutSec)
	}
	if sb.RepoImages["/repos/alpha"] != "alpha-sandbox:v1" {
		t.Fatalf("expected repo_images preserved, got %#v", sb.RepoImages)
	}
}

func TestSaveLoadSandboxAndContainerBinaryRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "roundtrip.json")
	cfg := Default()
	cfg.Sandbox = SandboxConfig{
		Runtime:          "podman",
		DefaultImage:     "registry.example.com/cart:v2",
		RepoImages:       map[string]string{"/work/repo-a": "repo-a:dev"},
		PullPolicy:       "missing",
		MemoryLimit:      "8g",
		CPULimit:         "4",
		PIDsLimit:        1024,
		TmpfsSize:        "1g",
		SELinuxRelabel:   "shared",
		ExecTimeoutSec:   1200,
		OracleTimeoutSec: 450,
	}
	cfg.Harnesses["claude"].ContainerBinary = "/usr/local/bin/claude-sandbox"

	if err := Save(path, cfg); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	sb := loaded.SandboxSnapshot()
	if sb.Runtime != "podman" ||
		sb.DefaultImage != "registry.example.com/cart:v2" ||
		sb.RepoImages["/work/repo-a"] != "repo-a:dev" ||
		sb.PullPolicy != "missing" ||
		sb.MemoryLimit != "8g" ||
		sb.CPULimit != "4" ||
		sb.PIDsLimit != 1024 ||
		sb.TmpfsSize != "1g" ||
		sb.SELinuxRelabel != "shared" ||
		sb.ExecTimeoutSec != 1200 ||
		sb.OracleTimeoutSec != 450 {
		t.Fatalf("SandboxConfig round-trip mismatch: %+v", sb)
	}
	claude, ok := loaded.HarnessSnapshot("claude")
	if !ok || claude.ContainerBinary != "/usr/local/bin/claude-sandbox" {
		t.Fatalf("ContainerBinary round-trip mismatch: %+v", claude)
	}
}

func TestSandboxSnapshotDeepCopy(t *testing.T) {
	cfg := Default()
	cfg.Sandbox.RepoImages = map[string]string{
		"/repos/one": "img:one",
	}

	snap := cfg.SandboxSnapshot()
	snap.Runtime = "docker"
	snap.RepoImages["/repos/one"] = "mutated:image"
	snap.RepoImages["/repos/two"] = "injected:image"

	again := cfg.SandboxSnapshot()
	if again.Runtime != "auto" {
		t.Fatalf("mutating snapshot altered config Runtime: %q", again.Runtime)
	}
	if again.RepoImages["/repos/one"] != "img:one" {
		t.Fatalf("mutating snapshot RepoImages altered config: %#v", again.RepoImages)
	}
	if _, exists := again.RepoImages["/repos/two"]; exists {
		t.Fatalf("inserting into snapshot RepoImages altered config: %#v", again.RepoImages)
	}
}

func TestSandboxImageResolutionPrecedence(t *testing.T) {
	// EffectiveDefaultImage fallback behavior.
	if got := (SandboxConfig{}).EffectiveDefaultImage(); got != "cart-sandbox:local" {
		t.Fatalf("expected fallback cart-sandbox:local, got %q", got)
	}
	if got := (SandboxConfig{DefaultImage: "   "}).EffectiveDefaultImage(); got != "cart-sandbox:local" {
		t.Fatalf("expected whitespace DefaultImage fallback cart-sandbox:local, got %q", got)
	}
	if got := (SandboxConfig{DefaultImage: "custom-default:1.0"}).EffectiveDefaultImage(); got != "custom-default:1.0" {
		t.Fatalf("expected configured default_image, got %q", got)
	}

	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repo-a")
	repoB := filepath.Join(tmp, "repo-b")
	repoEmpty := filepath.Join(tmp, "repo-empty")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatalf("mkdir repoA: %v", err)
	}
	if err := os.MkdirAll(repoB, 0o755); err != nil {
		t.Fatalf("mkdir repoB: %v", err)
	}
	symlinkToA := filepath.Join(tmp, "link-to-a")
	if err := os.Symlink(repoA, symlinkToA); err != nil {
		t.Fatalf("symlink repoA: %v", err)
	}

	sb := SandboxConfig{
		DefaultImage: "global-default:v1",
		RepoImages: map[string]string{
			repoA:                            "repo-a-image:v2",
			repoB + string(os.PathSeparator): "repo-b-image:v3",
			repoEmpty:                        "   ",
		},
	}

	// 1. repo_images[abs_repo] > default_image > "cart-sandbox:local"
	if got := sb.ResolveImageForRepo(repoA); got != "repo-a-image:v2" {
		t.Fatalf("expected repoA override, got %q", got)
	}

	// 2. Trailing slash in repo_images key still matches cleaned abs repo path.
	if got := sb.ResolveImageForRepo(repoB); got != "repo-b-image:v3" {
		t.Fatalf("expected repoB override despite trailing slash key, got %q", got)
	}

	// 3. Relative repoDir resolves to abs_repo and matches repo_images.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(repoA); err != nil {
		t.Fatalf("chdir repoA: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	if got := sb.ResolveImageForRepo("."); got != "repo-a-image:v2" {
		t.Fatalf("expected relative '.' to match repoA override, got %q", got)
	}

	// 4. Symlinked repoDir resolves and matches repo_images.
	if got := sb.ResolveImageForRepo(symlinkToA); got != "repo-a-image:v2" {
		t.Fatalf("expected symlinked repoA to match repoA override, got %q", got)
	}

	// 5. Empty/whitespace repo override falls back to default_image.
	if got := sb.ResolveImageForRepo(repoEmpty); got != "global-default:v1" {
		t.Fatalf("expected empty repo override to fall back to default_image, got %q", got)
	}

	// 6. Unmatched repo falls back to default_image.
	if got := sb.ResolveImageForRepo(filepath.Join(tmp, "other-repo")); got != "global-default:v1" {
		t.Fatalf("expected unmatched repo to fall back to default_image, got %q", got)
	}

	// 7. Empty repoDir falls back to default_image.
	if got := sb.ResolveImageForRepo(""); got != "global-default:v1" {
		t.Fatalf("expected empty repoDir to fall back to default_image, got %q", got)
	}

	// 8. When default_image is unset and repo is unmatched, falls back to "cart-sandbox:local".
	sbNoDefault := SandboxConfig{
		RepoImages: map[string]string{
			repoA: "repo-a-image:v2",
		},
	}
	if got := sbNoDefault.ResolveImageForRepo(repoA); got != "repo-a-image:v2" {
		t.Fatalf("expected repoA override without default_image, got %q", got)
	}
	if got := sbNoDefault.ResolveImageForRepo(filepath.Join(tmp, "unmatched")); got != "cart-sandbox:local" {
		t.Fatalf("expected built-in fallback cart-sandbox:local, got %q", got)
	}
}
