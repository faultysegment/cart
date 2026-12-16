package plan

import (
	"fmt"
	"path"
	"strings"
)

// NormalizePattern validates and cleans a repository-relative path or glob pattern.
// Absolute paths, empty strings, backslashes, NUL bytes, and ".." traversal segments are rejected.
func NormalizePattern(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("empty path pattern")
	}
	if strings.ContainsRune(p, '\x00') || strings.ContainsRune(p, '\\') {
		return "", fmt.Errorf("invalid characters in pattern %q", p)
	}
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("absolute path pattern %q is forbidden", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", fmt.Errorf("parent traversal in pattern %q is forbidden", p)
		}
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("invalid normalized pattern %q from %q", cleaned, p)
	}
	return cleaned, nil
}

// MatchAny reports whether relPath matches any of the normalized glob patterns.
func MatchAny(patterns []string, relPath string) bool {
	cleanPath := path.Clean(relPath)
	if cleanPath == "." || strings.HasPrefix(cleanPath, "/") || strings.HasPrefix(cleanPath, "..") {
		return false
	}
	pathSegs := strings.Split(cleanPath, "/")
	for _, pat := range patterns {
		norm, err := NormalizePattern(pat)
		if err != nil {
			continue
		}
		if matchSegments(strings.Split(norm, "/"), pathSegs) {
			return true
		}
	}
	return false
}

func matchSegments(patSegs, pathSegs []string) bool {
	m, n := len(patSegs), len(pathSegs)
	dp := make([][]bool, m+1)
	for i := range dp {
		dp[i] = make([]bool, n+1)
	}
	dp[0][0] = true
	for i := 1; i <= m; i++ {
		if patSegs[i-1] == "**" {
			dp[i][0] = dp[i-1][0]
		}
	}
	for i := 1; i <= m; i++ {
		for j := 1; j <= n; j++ {
			if patSegs[i-1] == "**" {
				dp[i][j] = dp[i-1][j] || dp[i][j-1]
			} else if ok, _ := path.Match(patSegs[i-1], pathSegs[j-1]); ok {
				dp[i][j] = dp[i-1][j-1]
			}
		}
	}
	return dp[m][n]
}

// PatternsMayOverlap conservatively checks whether two normalized path/glob patterns
// could match a common relative file path. It never returns a false negative.
func PatternsMayOverlap(a, b string) bool {
	na, errA := NormalizePattern(a)
	nb, errB := NormalizePattern(b)
	if errA != nil || errB != nil {
		return true
	}
	return segsMayOverlap(strings.Split(na, "/"), strings.Split(nb, "/"))
}

func segsMayOverlap(as, bs []string) bool {
	m, n := len(as), len(bs)
	dp := make([][]bool, m+1)
	for i := range dp {
		dp[i] = make([]bool, n+1)
	}
	dp[0][0] = true
	for i := 1; i <= m; i++ {
		if as[i-1] == "**" {
			dp[i][0] = dp[i-1][0]
		}
	}
	for j := 1; j <= n; j++ {
		if bs[j-1] == "**" {
			dp[0][j] = dp[0][j-1]
		}
	}
	for i := 1; i <= m; i++ {
		for j := 1; j <= n; j++ {
			aSeg, bSeg := as[i-1], bs[j-1]
			switch {
			case aSeg == "**" && bSeg == "**":
				dp[i][j] = dp[i-1][j] || dp[i][j-1] || dp[i-1][j-1]
			case aSeg == "**":
				dp[i][j] = dp[i-1][j] || dp[i][j-1]
			case bSeg == "**":
				dp[i][j] = dp[i][j-1] || dp[i-1][j]
			default:
				if singleSegMayOverlap(aSeg, bSeg) {
					dp[i][j] = dp[i-1][j-1]
				}
			}
		}
	}
	return dp[m][n]
}

// singleSegMayOverlap conservatively determines if two single-segment globs can match a common name.
func singleSegMayOverlap(a, b string) bool {
	aHasWild := strings.ContainsAny(a, "*?[")
	bHasWild := strings.ContainsAny(b, "*?[")
	if !aHasWild && !bHasWild {
		return a == b
	}
	if !aHasWild {
		ok, err := path.Match(b, a)
		return err != nil || ok
	}
	if !bHasWild {
		ok, err := path.Match(a, b)
		return err != nil || ok
	}
	// Check simple literal prefixes/suffixes before any wildcard to prove common disjoint cases (e.g. *.go vs *.md).
	aPre, aSuf := literalEdge(a)
	bPre, bSuf := literalEdge(b)
	minPre := len(aPre)
	if len(bPre) < minPre {
		minPre = len(bPre)
	}
	if aPre[:minPre] != bPre[:minPre] {
		return false
	}
	minSuf := len(aSuf)
	if len(bSuf) < minSuf {
		minSuf = len(bSuf)
	}
	if aSuf[len(aSuf)-minSuf:] != bSuf[len(bSuf)-minSuf:] {
		return false
	}
	return true
}

func literalEdge(pat string) (prefix, suffix string) {
	firstWild := strings.IndexAny(pat, "*?[")
	if firstWild == -1 {
		return pat, pat
	}
	prefix = pat[:firstWild]
	lastWild := strings.LastIndexAny(pat, "*?]")
	if lastWild >= 0 && lastWild+1 < len(pat) {
		suffix = pat[lastWild+1:]
	}
	return prefix, suffix
}
