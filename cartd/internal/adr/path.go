package adr

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	maxADRSlugLen = 48
	defaultSlug   = "adr"
)

// PathForID returns the canonical repository-relative POSIX path for an ADR ID.
func PathForID(id string) string {
	return path.Join(DefaultDir, id+".md")
}

// IsValidDate reports whether s is a valid calendar date formatted strictly as YYYY-MM-DD.
func IsValidDate(s string) bool {
	if len(s) != 10 {
		return false
	}
	for i := 0; i < 10; i++ {
		if i == 4 || i == 7 {
			if s[i] != '-' {
				return false
			}
			continue
		}
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return false
	}
	return t.Format("2006-01-02") == s
}

// isValidSlug reports whether s matches ^[a-z0-9]+(?:-[a-z0-9]+)*$.
func isValidSlug(s string) bool {
	if len(s) == 0 {
		return false
	}
	prevHyphen := true // disallow leading hyphen
	for i := 0; i < len(s); i++ {
		b := s[i]
		if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') {
			prevHyphen = false
			continue
		}
		if b == '-' {
			if prevHyphen {
				return false
			}
			prevHyphen = true
			continue
		}
		return false
	}
	return !prevHyphen // disallow trailing hyphen
}

// ValidateID validates that id matches YYYY-MM-DD-<slug> with a valid calendar date
// and lowercase ASCII alphanumeric hyphen-separated slug.
func ValidateID(id string) error {
	if id == "" {
		return fmt.Errorf("%w: empty ADR ID", ErrInvalidRef)
	}
	if len(id) < 12 || id[10] != '-' {
		return fmt.Errorf("%w: %q must match YYYY-MM-DD-<slug>", ErrInvalidRef, id)
	}
	datePart := id[:10]
	if !IsValidDate(datePart) {
		return fmt.Errorf("%w: %q has invalid calendar date %q", ErrInvalidRef, id, datePart)
	}
	slugPart := id[11:]
	if !isValidSlug(slugPart) {
		return fmt.Errorf("%w: %q has invalid slug %q (must match ^[a-z0-9]+(?:-[a-z0-9]+)*$)", ErrInvalidRef, id, slugPart)
	}
	return nil
}

// IsValidID reports whether id is a valid canonical ADR ID.
func IsValidID(id string) bool {
	return ValidateID(id) == nil
}

// ValidatePath validates that relPath strictly matches docs/adr/YYYY-MM-DD-<slug>.md
// (rejecting leading slashes, backslashes, NUL bytes, traversal segments, nested paths,
// and docs/adr/README.md) and returns the canonical ADR ID.
func ValidatePath(relPath string) (string, error) {
	if relPath == "" {
		return "", fmt.Errorf("%w: empty ADR path", ErrInvalidRef)
	}
	if strings.ContainsRune(relPath, '\x00') || strings.ContainsRune(relPath, '\\') {
		return "", fmt.Errorf("%w: path %q contains invalid characters", ErrInvalidRef, relPath)
	}
	if strings.HasPrefix(relPath, "/") {
		return "", fmt.Errorf("%w: absolute path %q is forbidden", ErrInvalidRef, relPath)
	}
	if strings.Contains(relPath, "..") {
		return "", fmt.Errorf("%w: path traversal in %q is forbidden", ErrInvalidRef, relPath)
	}
	prefix := DefaultDir + "/"
	if !strings.HasPrefix(relPath, prefix) {
		return "", fmt.Errorf("%w: path %q must be directly under %s/", ErrInvalidRef, relPath, DefaultDir)
	}
	base := strings.TrimPrefix(relPath, prefix)
	if strings.ContainsRune(base, '/') {
		return "", fmt.Errorf("%w: nested path %q is forbidden under %s/", ErrInvalidRef, relPath, DefaultDir)
	}
	if !strings.HasSuffix(base, ".md") {
		return "", fmt.Errorf("%w: path %q must end with .md", ErrInvalidRef, relPath)
	}
	id := strings.TrimSuffix(base, ".md")
	if err := ValidateID(id); err != nil {
		return "", fmt.Errorf("%w: path %q: %v", ErrInvalidRef, relPath, err)
	}
	return id, nil
}

// NormalizeRef normalizes either a canonical ADR ID ("YYYY-MM-DD-<slug>") or a
// repository-relative path ("docs/adr/YYYY-MM-DD-<slug>.md") to the canonical ID.
// Path traversal (".."), leading "/", backslashes, NUL bytes, and non-matching forms are rejected.
func NormalizeRef(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("%w: empty ADR reference", ErrInvalidRef)
	}
	if strings.ContainsRune(raw, '\x00') || strings.ContainsRune(raw, '\\') {
		return "", fmt.Errorf("%w: reference %q contains invalid characters", ErrInvalidRef, raw)
	}
	if strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("%w: absolute reference %q is forbidden", ErrInvalidRef, raw)
	}
	if strings.Contains(raw, "..") {
		return "", fmt.Errorf("%w: path traversal in reference %q is forbidden", ErrInvalidRef, raw)
	}
	if strings.HasPrefix(raw, DefaultDir+"/") {
		return ValidatePath(raw)
	}
	if strings.ContainsRune(raw, '/') {
		return "", fmt.Errorf("%w: reference %q must be a canonical ID or %s/<id>.md", ErrInvalidRef, raw, DefaultDir)
	}
	if err := ValidateID(raw); err != nil {
		return "", err
	}
	return raw, nil
}

// SlugifyTopic normalizes an arbitrary topic string into a deterministic ASCII
// filename slug capped at 48 characters without mid-word splits when a word
// boundary is available (matching cartd/internal/plan/spec_path.go).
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
	if len(slug) > maxADRSlugLen {
		truncated := slug[:maxADRSlugLen]
		if slug[maxADRSlugLen] != '-' {
			if idx := strings.LastIndexByte(truncated, '-'); idx > 0 {
				truncated = truncated[:idx]
			}
		}
		slug = strings.TrimRight(truncated, "-")
	}
	return slug
}

// GeneratePath returns a deterministic, collision-free repository-relative POSIX path
// under docs/adr/ formatted as docs/adr/YYYY-MM-DD-<slug>.md (with -2, -3, ... suffix
// before .md on collision).
//
// If topic normalizes to empty, the slug defaults to "adr". If now is zero, time.Now()
// is used; otherwise now's Location is respected when formatting YYYY-MM-DD. If repoDir
// is blank or whitespace-only, filesystem probing is skipped and the base (n == 1) path
// is returned.
func GeneratePath(repoDir, topic string, now time.Time) string {
	if now.IsZero() {
		now = time.Now()
	}
	dateStr := now.Format("2006-01-02")
	slug := SlugifyTopic(topic)
	if slug == "" {
		slug = defaultSlug
	}

	if strings.TrimSpace(repoDir) == "" {
		return adrCandidatePath(dateStr, slug, 1)
	}

	for n := 1; ; n++ {
		candidate := adrCandidatePath(dateStr, slug, n)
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

func adrCandidatePath(dateStr, slug string, n int) string {
	var filename string
	if n <= 1 {
		filename = fmt.Sprintf("%s-%s.md", dateStr, slug)
	} else {
		filename = fmt.Sprintf("%s-%s-%d.md", dateStr, slug, n)
	}
	return path.Join(DefaultDir, filename)
}
