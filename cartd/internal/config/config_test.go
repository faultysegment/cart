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
	}
	<-done
}
