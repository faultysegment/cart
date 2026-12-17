package plan

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSlugifyTopicNormalizationAndEdgeCases(t *testing.T) {
	tests := []struct {
		name  string
		topic string
		want  string
	}{
		{
			name:  "mixed case and spaces",
			topic: "Design OAuth2 Device Flow",
			want:  "design-oauth2-device-flow",
		},
		{
			name:  "punctuation slashes underscores collapsed",
			topic: "  API/v2: user_profile -- (read/write) & cache!  ",
			want:  "api-v2-user-profile-read-write-cache",
		},
		{
			name:  "unicode and non-ascii separators",
			topic: "Café — résumé 🚀 naïve/über_test",
			want:  "caf-r-sum-na-ve-ber-test",
		},
		{
			name:  "leading and trailing separators trimmed",
			topic: "---///___hello-world___///---",
			want:  "hello-world",
		},
		{
			name:  "backslashes and version dots collapsed",
			topic: `pkg\auth\v1.2.3-rc_1+build.4`,
			want:  "pkg-auth-v1-2-3-rc-1-build-4",
		},
		{
			name:  "digits only preserved",
			topic: "  2026  ",
			want:  "2026",
		},
		{
			name:  "empty string",
			topic: "",
			want:  "",
		},
		{
			name:  "whitespace only",
			topic: "   \t\n  ",
			want:  "",
		},
		{
			name:  "punctuation only",
			topic: "!!!---___///...",
			want:  "",
		},
		{
			name:  "non-ascii only",
			topic: "日本語の仕様 🚀✨",
			want:  "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SlugifyTopic(tc.topic)
			if got != tc.want {
				t.Fatalf("SlugifyTopic(%q) = %q, want %q", tc.topic, got, tc.want)
			}
			if strings.HasPrefix(got, "-") || strings.HasSuffix(got, "-") {
				t.Fatalf("SlugifyTopic(%q) = %q has leading or trailing hyphen", tc.topic, got)
			}
			if strings.Contains(got, "--") {
				t.Fatalf("SlugifyTopic(%q) = %q contains consecutive hyphens", tc.topic, got)
			}
			for i := 0; i < len(got); i++ {
				b := got[i]
				if !((b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-') {
					t.Fatalf("SlugifyTopic(%q) = %q contains non-ASCII-slug byte %q at index %d", tc.topic, got, b, i)
				}
			}
		})
	}
}

func TestSlugifyTopicMaxLengthCap(t *testing.T) {
	exact48 := strings.Repeat("a", 23) + "-" + strings.Repeat("b", 24)
	if len(exact48) != maxSpecSlugLen {
		t.Fatalf("test setup error: exact48 length = %d", len(exact48))
	}

	boundaryAt49 := strings.Repeat("a", 23) + "-" + strings.Repeat("b", 24) + "-extra"
	if len(boundaryAt49) <= maxSpecSlugLen || boundaryAt49[maxSpecSlugLen] != '-' {
		t.Fatalf("test setup error: boundaryAt49[48] = %q", boundaryAt49[maxSpecSlugLen])
	}

	hyphenAt48 := strings.Repeat("a", 47) + "-tail"
	if hyphenAt48[47] != '-' || hyphenAt48[48] != 't' {
		t.Fatalf("test setup error: hyphenAt48=%q", hyphenAt48)
	}

	singleWord60 := strings.Repeat("x", 60)

	tests := []struct {
		name  string
		topic string
		want  string
	}{
		{
			name:  "exact 48 characters kept verbatim",
			topic: exact48,
			want:  exact48,
		},
		{
			name:  "over 48 with mid-word split trims back to last hyphen",
			topic: "implement deterministic spec path generation feature",
			want:  "implement-deterministic-spec-path-generation",
		},
		{
			name:  "over 48 where 49th char is hyphen keeps full 48-char prefix",
			topic: boundaryAt49,
			want:  exact48,
		},
		{
			name:  "over 48 where 48th char is hyphen trims trailing hyphen",
			topic: hyphenAt48,
			want:  strings.Repeat("a", 47),
		},
		{
			name:  "single word over 48 chars with no hyphen keeps 48-char prefix",
			topic: singleWord60,
			want:  strings.Repeat("x", 48),
		},
		{
			name:  "over 48 with short first word and long second word trims to first word",
			topic: "go-" + strings.Repeat("z", 50),
			want:  "go",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SlugifyTopic(tc.topic)
			if got != tc.want {
				t.Fatalf("SlugifyTopic(%q) = %q (len %d), want %q (len %d)", tc.topic, got, len(got), tc.want, len(tc.want))
			}
			if len(got) > maxSpecSlugLen {
				t.Fatalf("SlugifyTopic(%q) length %d exceeds cap %d", tc.topic, len(got), maxSpecSlugLen)
			}
			if strings.HasPrefix(got, "-") || strings.HasSuffix(got, "-") {
				t.Fatalf("SlugifyTopic(%q) = %q has leading or trailing hyphen", tc.topic, got)
			}
			if strings.Contains(got, "--") {
				t.Fatalf("SlugifyTopic(%q) = %q contains consecutive hyphens", tc.topic, got)
			}
		})
	}
}

func TestGenerateSpecPathDateTimezoneAndZeroNow(t *testing.T) {
	// Instant that is 2026-04-12 in UTC, 2026-04-13 in UTC+09:00, and 2026-04-11 in UTC-05:00.
	utcTime := time.Date(2026, time.April, 12, 23, 30, 0, 0, time.UTC)
	plus9 := time.FixedZone("UTC+9", 9*3600)
	minus5 := time.FixedZone("UTC-5", -5*3600)

	if got, want := GenerateSpecPath("", "Cache Eviction", utcTime), "docs/cart/2026-04-12-cache-eviction-spec.md"; got != want {
		t.Fatalf("UTC date path = %q, want %q", got, want)
	}
	if got, want := GenerateSpecPath("", "Cache Eviction", utcTime.In(plus9)), "docs/cart/2026-04-13-cache-eviction-spec.md"; got != want {
		t.Fatalf("UTC+9 date path = %q, want %q", got, want)
	}
	if got, want := GenerateSpecPath("", "Cache Eviction", time.Date(2026, time.April, 12, 2, 0, 0, 0, time.UTC).In(minus5)), "docs/cart/2026-04-11-cache-eviction-spec.md"; got != want {
		t.Fatalf("UTC-5 date path = %q, want %q", got, want)
	}

	// Empty, whitespace, punctuation, and non-ASCII-only topics produce slugless path.
	for _, topic := range []string{"", "   ", "///---!!!", "日本語テスト"} {
		if got, want := GenerateSpecPath("", topic, utcTime), "docs/cart/2026-04-12-spec.md"; got != want {
			t.Fatalf("GenerateSpecPath(blank repo, %q) = %q, want %q", topic, got, want)
		}
	}

	// Zero time falls back to time.Now() in local time.
	before := time.Now().Format("2006-01-02")
	gotZero := GenerateSpecPath("", "Zero Now", time.Time{})
	after := time.Now().Format("2006-01-02")
	wantBefore := "docs/cart/" + before + "-zero-now-spec.md"
	wantAfter := "docs/cart/" + after + "-zero-now-spec.md"
	if gotZero != wantBefore && gotZero != wantAfter {
		t.Fatalf("GenerateSpecPath with zero now = %q, want %q or %q", gotZero, wantBefore, wantAfter)
	}
}

func TestGenerateSpecPathCollisionsSluggedAndSlugless(t *testing.T) {
	now := time.Date(2026, time.December, 17, 10, 0, 0, 0, time.UTC)
	repoDir := t.TempDir()
	specDir := filepath.Join(repoDir, filepath.FromSlash(DefaultSpecDir))

	// Probing a fresh repoDir without docs/cart/ returns base candidate without eagerly creating docs/cart/.
	if got, want := GenerateSpecPath(repoDir, "Auth Flow", now), "docs/cart/2026-12-17-auth-flow-spec.md"; got != want {
		t.Fatalf("first slugged path (missing docs/cart) = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "docs")); !os.IsNotExist(err) {
		t.Fatalf("expected GenerateSpecPath NOT to create docs/ eagerly, stat err=%v", err)
	}

	if err := os.MkdirAll(specDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1) Slugged collisions across regular file, directory, dangling symlink, and valid symlink.
	if got, want := GenerateSpecPath(repoDir, "Auth Flow", now), "docs/cart/2026-12-17-auth-flow-spec.md"; got != want {
		t.Fatalf("first slugged path = %q, want %q", got, want)
	}

	// Occupy base with a regular file -> should select -2.
	if err := os.WriteFile(filepath.Join(specDir, "2026-12-17-auth-flow-spec.md"), []byte("# spec\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, want := GenerateSpecPath(repoDir, "Auth Flow", now), "docs/cart/2026-12-17-auth-flow-2-spec.md"; got != want {
		t.Fatalf("after regular file collision = %q, want %q", got, want)
	}

	// Occupy -2 with a directory -> should select -3.
	if err := os.Mkdir(filepath.Join(specDir, "2026-12-17-auth-flow-2-spec.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, want := GenerateSpecPath(repoDir, "Auth Flow", now), "docs/cart/2026-12-17-auth-flow-3-spec.md"; got != want {
		t.Fatalf("after directory collision = %q, want %q", got, want)
	}

	// Occupy -3 with a dangling symlink -> should select -4.
	if err := os.Symlink("nonexistent-target.md", filepath.Join(specDir, "2026-12-17-auth-flow-3-spec.md")); err != nil {
		t.Fatal(err)
	}
	if got, want := GenerateSpecPath(repoDir, "Auth Flow", now), "docs/cart/2026-12-17-auth-flow-4-spec.md"; got != want {
		t.Fatalf("after dangling symlink collision = %q, want %q", got, want)
	}

	// Occupy -4 with a valid symlink -> should select -5.
	if err := os.Symlink("2026-12-17-auth-flow-spec.md", filepath.Join(specDir, "2026-12-17-auth-flow-4-spec.md")); err != nil {
		t.Fatal(err)
	}
	if got, want := GenerateSpecPath(repoDir, "Auth Flow", now), "docs/cart/2026-12-17-auth-flow-5-spec.md"; got != want {
		t.Fatalf("after valid symlink collision = %q, want %q", got, want)
	}

	// 2) Slugless collisions across regular file, directory, and dangling symlink.
	if got, want := GenerateSpecPath(repoDir, "!!!", now), "docs/cart/2026-12-17-spec.md"; got != want {
		t.Fatalf("first slugless path = %q, want %q", got, want)
	}
	if err := os.WriteFile(filepath.Join(specDir, "2026-12-17-spec.md"), []byte("# spec\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, want := GenerateSpecPath(repoDir, "", now), "docs/cart/2026-12-17-2-spec.md"; got != want {
		t.Fatalf("slugless after regular file = %q, want %q", got, want)
	}
	if err := os.Mkdir(filepath.Join(specDir, "2026-12-17-2-spec.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, want := GenerateSpecPath(repoDir, "   ", now), "docs/cart/2026-12-17-3-spec.md"; got != want {
		t.Fatalf("slugless after directory = %q, want %q", got, want)
	}
	if err := os.Symlink("missing-target.md", filepath.Join(specDir, "2026-12-17-3-spec.md")); err != nil {
		t.Fatal(err)
	}
	if got, want := GenerateSpecPath(repoDir, "日本語", now), "docs/cart/2026-12-17-4-spec.md"; got != want {
		t.Fatalf("slugless after dangling symlink = %q, want %q", got, want)
	}

	// 3) Gap filling and >48-char capped slug collision.
	longTopic := "implement deterministic spec path generation feature"
	const wantLongBase = "docs/cart/2026-12-17-implement-deterministic-spec-path-generation-spec.md"
	const wantLongSecond = "docs/cart/2026-12-17-implement-deterministic-spec-path-generation-2-spec.md"
	const wantLongFourth = "docs/cart/2026-12-17-implement-deterministic-spec-path-generation-4-spec.md"
	if got := GenerateSpecPath(repoDir, longTopic, now); got != wantLongBase {
		t.Fatalf("long topic base = %q, want %q", got, wantLongBase)
	}
	// Occupy base and -3 (leaving -2 open) -> picks -2; once -2 occupied -> skips -3 and picks -4.
	for _, name := range []string{
		"2026-12-17-implement-deterministic-spec-path-generation-spec.md",
		"2026-12-17-implement-deterministic-spec-path-generation-3-spec.md",
	} {
		if err := os.WriteFile(filepath.Join(specDir, name), []byte("# spec\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := GenerateSpecPath(repoDir, longTopic, now); got != wantLongSecond {
		t.Fatalf("long topic gap fill = %q, want %q", got, wantLongSecond)
	}
	if err := os.WriteFile(filepath.Join(specDir, "2026-12-17-implement-deterministic-spec-path-generation-2-spec.md"), []byte("# spec\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := GenerateSpecPath(repoDir, longTopic, now); got != wantLongFourth {
		t.Fatalf("long topic skip occupied -3 = %q, want %q", got, wantLongFourth)
	}
}

func TestGenerateSpecPathBlankRepoDirAndUnexpectedLstatError(t *testing.T) {
	now := time.Date(2026, time.December, 17, 10, 0, 0, 0, time.UTC)

	// Blank or whitespace-only repoDir skips filesystem probing even if CWD contains the base file.
	cwdRepo := t.TempDir()
	specDir := filepath.Join(cwdRepo, filepath.FromSlash(DefaultSpecDir))
	if err := os.MkdirAll(specDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(specDir, "2026-12-17-probe-skip-spec.md"), []byte("occupied\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwdRepo)

	for _, blank := range []string{"", "   \t  "} {
		if got, want := GenerateSpecPath(blank, "Probe Skip", now), "docs/cart/2026-12-17-probe-skip-spec.md"; got != want {
			t.Fatalf("GenerateSpecPath(%q) = %q, want %q (should skip probing)", blank, got, want)
		}
	}

	// Non-NotExist Lstat error (ENOTDIR when docs/cart is a regular file) stops probing immediately.
	notDirRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(notDirRepo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(notDirRepo, "docs", "cart"), []byte("not a dir\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Sanity-check that Lstat indeed returns a non-NotExist error here.
	_, lstatErr := os.Lstat(filepath.Join(notDirRepo, "docs", "cart", "2026-12-17-notdir-spec.md"))
	if lstatErr == nil || os.IsNotExist(lstatErr) {
		t.Fatalf("expected non-NotExist error for file-as-directory path, got %v", lstatErr)
	}
	if got, want := GenerateSpecPath(notDirRepo, "NotDir", now), "docs/cart/2026-12-17-notdir-spec.md"; got != want {
		t.Fatalf("GenerateSpecPath with ENOTDIR = %q, want %q", got, want)
	}

	// Also verify permission-denied error when not running as root.
	if os.Geteuid() != 0 {
		permRepo := t.TempDir()
		unreadableDir := filepath.Join(permRepo, "docs", "cart")
		if err := os.MkdirAll(unreadableDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(unreadableDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(unreadableDir, 0o755)
		})
		_, permErr := os.Lstat(filepath.Join(unreadableDir, "2026-12-17-perm-spec.md"))
		if permErr == nil || os.IsNotExist(permErr) {
			t.Fatalf("expected non-NotExist permission error, got %v", permErr)
		}
		if got, want := GenerateSpecPath(permRepo, "Perm", now), "docs/cart/2026-12-17-perm-spec.md"; got != want {
			t.Fatalf("GenerateSpecPath with permission error = %q, want %q", got, want)
		}
	}
}
