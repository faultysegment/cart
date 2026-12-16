package plan

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	// DefaultSpecDir is the repository-relative directory where generated specification files live.
	DefaultSpecDir = "docs/cart"
	// DefaultSpecFallback is the fallback specification path used when no explicit spec path is given.
	DefaultSpecFallback = "docs/cart/spec.md"
	maxSpecSlugLen      = 48
)

// SlugifyTopic normalizes an arbitrary topic string into a deterministic ASCII
// filename slug capped at 48 characters without mid-word splits when a word
// boundary is available.
func SlugifyTopic(topic string) string {
	lower := strings.ToLower(topic)

	var b strings.Builder
	b.Grow(len(lower))
	pendingSep := false
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if pendingSep && b.Len() > 0 {
				b.WriteByte('-')
			}
			pendingSep = false
			b.WriteByte(byte(r))
		} else if b.Len() > 0 {
			pendingSep = true
		}
	}

	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return ""
	}
	if len(slug) > maxSpecSlugLen {
		truncated := slug[:maxSpecSlugLen]
		if slug[maxSpecSlugLen] != '-' {
			if idx := strings.LastIndexByte(truncated, '-'); idx > 0 {
				truncated = truncated[:idx]
			}
		}
		slug = strings.TrimRight(truncated, "-")
	}
	return slug
}

// GenerateSpecPath returns a deterministic, collision-free repository-relative
// POSIX path under DefaultSpecDir for a specification file.
//
// If now is zero, time.Now() is used. Otherwise now's Location is respected when
// formatting the YYYY-MM-DD date prefix. If repoDir is blank or whitespace-only,
// filesystem probing is skipped and the base (n == 1) path is returned.
func GenerateSpecPath(repoDir string, topic string, now time.Time) string {
	if now.IsZero() {
		now = time.Now()
	}
	dateStr := now.Format("2006-01-02")
	slug := SlugifyTopic(topic)

	if strings.TrimSpace(repoDir) == "" {
		return specCandidatePath(dateStr, slug, 1)
	}

	for n := 1; ; n++ {
		candidate := specCandidatePath(dateStr, slug, n)
		fullPath := filepath.Join(repoDir, filepath.FromSlash(candidate))
		_, err := os.Lstat(fullPath)
		if err != nil {
			if os.IsNotExist(err) {
				return candidate
			}
			// Unexpected non-NotExist error (e.g., permission denied or ENOTDIR):
			// stop probing rather than looping indefinitely.
			return candidate
		}
	}
}

func specCandidatePath(dateStr, slug string, n int) string {
	var filename string
	switch {
	case slug == "" && n <= 1:
		filename = fmt.Sprintf("%s-spec.md", dateStr)
	case slug == "":
		filename = fmt.Sprintf("%s-%d-spec.md", dateStr, n)
	case n <= 1:
		filename = fmt.Sprintf("%s-%s-spec.md", dateStr, slug)
	default:
		filename = fmt.Sprintf("%s-%s-%d-spec.md", dateStr, slug, n)
	}
	return path.Join(DefaultSpecDir, filename)
}
