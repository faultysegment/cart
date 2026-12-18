package adr

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// LoadDir scans <repoDir>/docs/adr/ and returns a deterministic Index of all valid ADRs
// plus any structural or schema ValidationErrors encountered.
//
// A missing docs/adr/ directory is valid and returns an empty Index with zero validation
// errors and nil error. An exact regular file docs/adr/README.md is allowed and omitted
// from the returned Index. Symlinks, subdirectories, and non-matching files are reported
// as ValidationErrors.
func LoadDir(repoDir string) (*Index, []ValidationError, error) {
	if strings.TrimSpace(repoDir) == "" {
		return nil, nil, fmt.Errorf("repoDir is required")
	}

	adrDir := filepath.Join(repoDir, filepath.FromSlash(DefaultDir))
	info, err := os.Lstat(adrDir)
	if err != nil {
		if os.IsNotExist(err) {
			return NewIndex(nil), nil, nil
		}
		return nil, nil, fmt.Errorf("stat %s: %w", DefaultDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return NewIndex(nil), []ValidationError{{
			Path:    DefaultDir,
			Message: "docs/adr must not be a symlink",
		}}, nil
	}
	if !info.IsDir() {
		return NewIndex(nil), []ValidationError{{
			Path:    DefaultDir,
			Message: "docs/adr must be a directory",
		}}, nil
	}

	dirEntries, err := os.ReadDir(adrDir)
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", DefaultDir, err)
	}

	var (
		adrs    []ADR
		valErrs []ValidationError
	)

	for _, de := range dirEntries {
		name := de.Name()
		relPath := path.Join(DefaultDir, name)
		fullPath := filepath.Join(adrDir, name)

		linfo, err := os.Lstat(fullPath)
		if err != nil {
			return nil, nil, fmt.Errorf("lstat %s: %w", relPath, err)
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			valErrs = append(valErrs, ValidationError{
				Path:    relPath,
				Message: "symlinks are not allowed under docs/adr/",
			})
			continue
		}
		if linfo.IsDir() {
			valErrs = append(valErrs, ValidationError{
				Path:    relPath,
				Message: "subdirectories are not allowed under docs/adr/",
			})
			continue
		}
		if !linfo.Mode().IsRegular() {
			valErrs = append(valErrs, ValidationError{
				Path:    relPath,
				Message: "non-regular files are not allowed under docs/adr/",
			})
			continue
		}

		if name == ReadmeFilename {
			continue
		}

		content, err := os.ReadFile(fullPath)
		if err != nil {
			return nil, nil, fmt.Errorf("read %s: %w", relPath, err)
		}
		parsed, err := Parse(relPath, content)
		if err != nil {
			valErrs = append(valErrs, ValidationError{
				Path:    relPath,
				Message: err.Error(),
			})
			continue
		}
		adrs = append(adrs, *parsed)
	}

	sortValidationErrors(valErrs)
	return NewIndex(adrs), valErrs, nil
}

// LoadFromEntries is a pure, filesystem-free loader that validates and indexes entries
// extracted from an immutable Git tree (e.g. via git ls-tree under docs/adr).
func LoadFromEntries(entries []TreeEntry) (*Index, []ValidationError) {
	if len(entries) == 0 {
		return NewIndex(nil), nil
	}

	sorted := make([]TreeEntry, len(entries))
	copy(sorted, entries)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Path != sorted[j].Path {
			return sorted[i].Path < sorted[j].Path
		}
		return sorted[i].Mode < sorted[j].Mode
	})

	var (
		adrs    []ADR
		valErrs []ValidationError
		seen    = make(map[string]bool, len(sorted))
	)

	prefix := DefaultDir + "/"
	for _, e := range sorted {
		if e.Path == DefaultDir {
			if e.Mode == "120000" {
				valErrs = append(valErrs, ValidationError{
					Path:    DefaultDir,
					Message: "docs/adr must not be a symlink",
				})
			} else if e.Mode != "040000" {
				valErrs = append(valErrs, ValidationError{
					Path:    DefaultDir,
					Message: "docs/adr must be a directory",
				})
			}
			continue
		}

		if !strings.HasPrefix(e.Path, prefix) {
			valErrs = append(valErrs, ValidationError{
				Path:    e.Path,
				Message: "path is outside docs/adr/",
			})
			continue
		}

		// Mode checks run before filename checks so a symlinked README.md or
		// non-regular entry is always rejected.
		switch e.Mode {
		case "120000":
			valErrs = append(valErrs, ValidationError{
				Path:    e.Path,
				Message: "symlinks are not allowed under docs/adr/",
			})
			continue
		case "040000":
			valErrs = append(valErrs, ValidationError{
				Path:    e.Path,
				Message: "subdirectories are not allowed under docs/adr/",
			})
			continue
		case "", "100644", "100755":
			// Regular file mode.
		default:
			valErrs = append(valErrs, ValidationError{
				Path:    e.Path,
				Message: fmt.Sprintf("unsupported non-regular entry mode %q under docs/adr/", e.Mode),
			})
			continue
		}

		rest := strings.TrimPrefix(e.Path, prefix)
		if strings.ContainsRune(rest, '/') {
			valErrs = append(valErrs, ValidationError{
				Path:    e.Path,
				Message: "subdirectories and nested paths are not allowed under docs/adr/",
			})
			continue
		}

		if e.Path == ReadmePath {
			continue
		}

		if seen[e.Path] {
			valErrs = append(valErrs, ValidationError{
				Path:    e.Path,
				Message: "duplicate entry under docs/adr/",
			})
			continue
		}
		seen[e.Path] = true

		parsed, err := Parse(e.Path, e.Content)
		if err != nil {
			valErrs = append(valErrs, ValidationError{
				Path:    e.Path,
				Message: err.Error(),
			})
			continue
		}
		adrs = append(adrs, *parsed)
	}

	sortValidationErrors(valErrs)
	return NewIndex(adrs), valErrs
}

func sortValidationErrors(errs []ValidationError) {
	sort.Slice(errs, func(i, j int) bool {
		if errs[i].Path != errs[j].Path {
			return errs[i].Path < errs[j].Path
		}
		return errs[i].Message < errs[j].Message
	})
}
