package plan

import "testing"

func TestNormalizePatternRejectsEscapes(t *testing.T) {
	bad := []string{"", "/etc/passwd", "../secret.txt", "pkg/../../outside", "./../x", ".."}
	for _, p := range bad {
		if _, err := NormalizePattern(p); err == nil {
			t.Fatalf("expected error for pattern %q", p)
		}
	}
	good := map[string]string{
		"./pkg/auth/**": "pkg/auth/**",
		"pkg/auth/":     "pkg/auth",
		"cmd/a.go":      "cmd/a.go",
	}
	for in, want := range good {
		got, err := NormalizePattern(in)
		if err != nil {
			t.Fatalf("unexpected error for %q: %v", in, err)
		}
		if got != want {
			t.Fatalf("NormalizePattern(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPatternsMayOverlapConservative(t *testing.T) {
	if PatternsMayOverlap("pkg/auth/**", "pkg/billing/**") {
		t.Fatal("disjoint directory prefixes must not overlap")
	}
	if !PatternsMayOverlap("pkg/**/*.go", "pkg/auth/**") {
		t.Fatal("overlapping wildcard and subtree must be conservatively flagged")
	}
	if !PatternsMayOverlap("pkg/auth/token.go", "pkg/auth/**") {
		t.Fatal("file inside subtree must overlap")
	}
	if PatternsMayOverlap("cmd/a.go", "cmd/b.go") {
		t.Fatal("distinct literal files must not overlap")
	}
	if !PatternsMayOverlap("**", "cmd/a.go") {
		t.Fatal("root wildcard must overlap everything")
	}
	if PatternsMayOverlap("pkg/auth/*.go", "pkg/auth/*.md") {
		t.Fatal("distinct file extensions in same dir must not overlap")
	}
}

func TestMatchAny(t *testing.T) {
	if !MatchAny([]string{"pkg/auth/**"}, "pkg/auth/sub/token.go") {
		t.Fatal("expected ** to match nested path")
	}
	if !MatchAny([]string{"pkg/auth/**"}, "pkg/auth/token.go") {
		t.Fatal("expected ** to match direct child")
	}
	if MatchAny([]string{"pkg/auth/**"}, "pkg/billing/token.go") {
		t.Fatal("expected disjoint path not to match")
	}
	if !MatchAny([]string{"pkg/**/*.go"}, "pkg/a/b/c.go") {
		t.Fatal("expected middle ** to match nested go file")
	}
	if MatchAny([]string{"pkg/**/*.go"}, "pkg/a/b/c.txt") {
		t.Fatal("expected middle ** with .go suffix not to match .txt")
	}
}
