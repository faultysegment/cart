package adr

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNormalizeRefValid(t *testing.T) {
	tests := []struct {
		raw  string
		want string
	}{
		{"2026-12-17-use-embedded-nats", "2026-12-17-use-embedded-nats"},
		{"docs/adr/2026-12-17-use-embedded-nats.md", "2026-12-17-use-embedded-nats"},
		{"2024-02-29-leap-year-01", "2024-02-29-leap-year-01"},
		{"docs/adr/2024-02-29-a.md", "2024-02-29-a"},
		{"2026-01-01-123", "2026-01-01-123"},
	}

	for _, tc := range tests {
		got, err := NormalizeRef(tc.raw)
		if err != nil {
			t.Fatalf("NormalizeRef(%q) unexpected error: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("NormalizeRef(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		if !IsValidID(got) {
			t.Fatalf("IsValidID(%q) = false, want true", got)
		}
	}
}

func TestNormalizeRefRejectsInvalid(t *testing.T) {
	invalid := []string{
		"",
		"   ",
		"2026-12-17",
		"2026-12-17-",
		"2026-12-17--double",
		"2026-12-17-trailing-",
		"2026-12-17-UpperCase",
		"2026-12-17-with_underscore",
		"2026-12-17-with.dot",
		"2026-12-17-with space",
		"2026-02-29-not-leap-year",
		"2026-13-01-bad-month",
		"2026-00-10-zero-month",
		"2026-1-01-short-month",
		"2026-12-17-valid.md",
		"docs/adr/2026-12-17-valid",
		"docs/adr/README.md",
		"docs/adr/sub/2026-12-17-valid.md",
		"./docs/adr/2026-12-17-valid.md",
		"/docs/adr/2026-12-17-valid.md",
		"../docs/adr/2026-12-17-valid.md",
		"docs/adr/../adr/2026-12-17-valid.md",
		`docs\adr\2026-12-17-valid.md`,
		"docs/adr/2026-12-17-valid.md\x00",
		"other/dir/2026-12-17-valid.md",
	}

	for _, raw := range invalid {
		got, err := NormalizeRef(raw)
		if err == nil {
			t.Errorf("NormalizeRef(%q) = %q, want error", raw, got)
			continue
		}
		if !errors.Is(err, ErrInvalidRef) {
			t.Errorf("NormalizeRef(%q) error = %v, want ErrInvalidRef", raw, err)
		}
	}
}

func TestSlugifyTopicMatchesSpecPathRules(t *testing.T) {
	exact48 := strings.Repeat("a", 23) + "-" + strings.Repeat("b", 24)
	boundaryAt49 := exact48 + "-extra"
	hyphenAt48 := strings.Repeat("a", 47) + "-tail"

	tests := []struct {
		topic string
		want  string
	}{
		{"Use Embedded NATS JetStream", "use-embedded-nats-jetstream"},
		{"  API/v2: user_profile -- (read/write) & cache!  ", "api-v2-user-profile-read-write-cache"},
		{"---///___hello-world___///---", "hello-world"},
		{"", ""},
		{"   \t\n  ", ""},
		{"!!!---___", ""},
		{"日本語 🚀", ""},
		{exact48, exact48},
		{"implement deterministic spec path generation feature", "implement-deterministic-spec-path-generation"},
		{boundaryAt49, exact48},
		{hyphenAt48, strings.Repeat("a", 47)},
		{strings.Repeat("x", 60), strings.Repeat("x", 48)},
		{"go-" + strings.Repeat("z", 50), "go"},
	}

	for _, tc := range tests {
		got := SlugifyTopic(tc.topic)
		if got != tc.want {
			t.Errorf("SlugifyTopic(%q) = %q (len %d), want %q (len %d)", tc.topic, got, len(got), tc.want, len(tc.want))
		}
		if len(got) > maxADRSlugLen {
			t.Errorf("SlugifyTopic(%q) exceeded max len %d: %q", tc.topic, maxADRSlugLen, got)
		}
	}
}

func TestGeneratePathDefaultsAndCollisions(t *testing.T) {
	fixedTime := time.Date(2026, 12, 17, 15, 30, 0, 0, time.UTC)

	// Blank repoDir skips probing and returns base path.
	if got := GeneratePath("", "Use Embedded NATS", fixedTime); got != "docs/adr/2026-12-17-use-embedded-nats.md" {
		t.Fatalf("GeneratePath blank repoDir = %q", got)
	}
	if got := GeneratePath("   ", "", fixedTime); got != "docs/adr/2026-12-17-adr.md" {
		t.Fatalf("GeneratePath empty topic = %q, want default slug adr", got)
	}
	if got := GeneratePath("", "!!!", fixedTime); got != "docs/adr/2026-12-17-adr.md" {
		t.Fatalf("GeneratePath punctuation-only topic = %q, want default slug adr", got)
	}

	// Collision handling in a temp repo directory.
	repo := t.TempDir()
	adrDir := filepath.Join(repo, "docs", "adr")
	if err := os.MkdirAll(adrDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	p1 := GeneratePath(repo, "Use Embedded NATS", fixedTime)
	if p1 != "docs/adr/2026-12-17-use-embedded-nats.md" {
		t.Fatalf("first path = %q", p1)
	}
	if _, err := ValidatePath(p1); err != nil {
		t.Fatalf("generated path %q failed ValidatePath: %v", p1, err)
	}
	if err := os.WriteFile(filepath.Join(repo, filepath.FromSlash(p1)), []byte("x"), 0o644); err != nil {
		t.Fatalf("write p1: %v", err)
	}

	p2 := GeneratePath(repo, "Use Embedded NATS", fixedTime)
	if p2 != "docs/adr/2026-12-17-use-embedded-nats-2.md" {
		t.Fatalf("second path = %q", p2)
	}
	if _, err := ValidatePath(p2); err != nil {
		t.Fatalf("generated path %q failed ValidatePath: %v", p2, err)
	}
	if err := os.WriteFile(filepath.Join(repo, filepath.FromSlash(p2)), []byte("x"), 0o644); err != nil {
		t.Fatalf("write p2: %v", err)
	}

	p3 := GeneratePath(repo, "Use Embedded NATS", fixedTime)
	if p3 != "docs/adr/2026-12-17-use-embedded-nats-3.md" {
		t.Fatalf("third path = %q", p3)
	}

	// Empty topic collision also appends -2.
	e1 := GeneratePath(repo, "", fixedTime)
	if e1 != "docs/adr/2026-12-17-adr.md" {
		t.Fatalf("empty topic first path = %q", e1)
	}
	if err := os.WriteFile(filepath.Join(repo, filepath.FromSlash(e1)), []byte("x"), 0o644); err != nil {
		t.Fatalf("write e1: %v", err)
	}
	e2 := GeneratePath(repo, "", fixedTime)
	if e2 != "docs/adr/2026-12-17-adr-2.md" {
		t.Fatalf("empty topic second path = %q", e2)
	}

	// Timezone location is respected when formatting YYYY-MM-DD.
	loc := time.FixedZone("UTC+5", 5*3600)
	localTime := time.Date(2026, 12, 18, 1, 0, 0, 0, loc) // still Dec 17 in UTC, Dec 18 in loc
	if got := GeneratePath("", "tz test", localTime); got != "docs/adr/2026-12-18-tz-test.md" {
		t.Fatalf("timezone path = %q, want 2026-12-18", got)
	}
}
