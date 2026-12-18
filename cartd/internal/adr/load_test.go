package adr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeADRContent(title string, status Status, date string) []byte {
	return []byte("---\ntitle: " + title + "\nstatus: " + string(status) + "\ndate: " + date + "\n---\n\n# " + title + "\n\nDecision details.\n")
}

func TestLoadDirMissingDocsADRIsValid(t *testing.T) {
	repo := t.TempDir()
	idx, valErrs, err := LoadDir(repo)
	if err != nil {
		t.Fatalf("LoadDir unexpected error: %v", err)
	}
	if len(valErrs) != 0 {
		t.Fatalf("LoadDir unexpected validation errors: %v", valErrs)
	}
	if idx.Len() != 0 {
		t.Fatalf("LoadDir idx.Len() = %d, want 0", idx.Len())
	}
}

func TestLoadDirValidWithReadmeAndDeterministicSorting(t *testing.T) {
	repo := t.TempDir()
	adrDir := filepath.Join(repo, "docs", "adr")
	if err := os.MkdirAll(adrDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	files := map[string][]byte{
		"README.md":                   []byte("# Architecture Decision Records\n"),
		"2026-12-18-zeta.md":          makeADRContent("Zeta Decision", StatusProposed, "2026-12-18"),
		"2026-12-17-alpha.md":         makeADRContent("Alpha Decision", StatusImplemented, "2026-12-17"),
		"2026-12-17-beta-approved.md": makeADRContent("Beta Decision", StatusApproved, "2026-12-17"),
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(adrDir, name), content, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	idx, valErrs, err := LoadDir(repo)
	if err != nil {
		t.Fatalf("LoadDir unexpected error: %v", err)
	}
	if len(valErrs) != 0 {
		t.Fatalf("LoadDir unexpected validation errors: %v", valErrs)
	}
	if idx.Len() != 3 {
		t.Fatalf("idx.Len() = %d, want 3 (README.md must not be indexed)", idx.Len())
	}

	wantOrder := []string{"2026-12-17-alpha", "2026-12-17-beta-approved", "2026-12-18-zeta"}
	for i, wantID := range wantOrder {
		if idx.ADRs[i].ID != wantID {
			t.Fatalf("idx.ADRs[%d].ID = %q, want %q", i, idx.ADRs[i].ID, wantID)
		}
	}

	gotByID, ok := idx.ByID("2026-12-17-beta-approved")
	if !ok || gotByID.Title != "Beta Decision" || gotByID.Status != StatusApproved {
		t.Fatalf("ByID lookup failed: ok=%v adr=%+v", ok, gotByID)
	}
	gotByPath, ok := idx.ByPath("docs/adr/2026-12-17-alpha.md")
	if !ok || gotByPath.ID != "2026-12-17-alpha" || gotByPath.Status != StatusImplemented {
		t.Fatalf("ByPath lookup failed: ok=%v adr=%+v", ok, gotByPath)
	}
	if _, ok := idx.ByPath("docs/adr/README.md"); ok {
		t.Fatalf("README.md must not appear in ByPath")
	}
}

func TestLoadDirRejectsSubdirsSymlinksAndBadFiles(t *testing.T) {
	repo := t.TempDir()
	adrDir := filepath.Join(repo, "docs", "adr")
	if err := os.MkdirAll(filepath.Join(adrDir, "nested"), 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}

	// Valid ADR
	if err := os.WriteFile(filepath.Join(adrDir, "2026-12-17-valid.md"), makeADRContent("Valid", StatusApproved, "2026-12-17"), 0o644); err != nil {
		t.Fatalf("write valid: %v", err)
	}
	// Wrong-case readme.md
	if err := os.WriteFile(filepath.Join(adrDir, "readme.md"), []byte("# lower\n"), 0o644); err != nil {
		t.Fatalf("write readme.md: %v", err)
	}
	// Non-matching filename
	if err := os.WriteFile(filepath.Join(adrDir, "notes.txt"), []byte("notes"), 0o644); err != nil {
		t.Fatalf("write notes.txt: %v", err)
	}
	// Symlinked README.md
	target := filepath.Join(repo, "outside.md")
	if err := os.WriteFile(target, []byte("# outside\n"), 0o644); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(adrDir, "README.md")); err != nil {
		t.Fatalf("symlink README.md: %v", err)
	}
	// Symlinked ADR
	if err := os.Symlink(target, filepath.Join(adrDir, "2026-12-17-symlinked.md")); err != nil {
		t.Fatalf("symlink ADR: %v", err)
	}

	idx, valErrs, err := LoadDir(repo)
	if err != nil {
		t.Fatalf("LoadDir unexpected error: %v", err)
	}
	if idx.Len() != 1 || idx.ADRs[0].ID != "2026-12-17-valid" {
		t.Fatalf("expected 1 valid ADR, got %+v", idx.ADRs)
	}

	gotErrPaths := make(map[string]string, len(valErrs))
	for _, ve := range valErrs {
		gotErrPaths[ve.Path] = ve.Message
	}
	wantErrPaths := []string{
		"docs/adr/README.md",
		"docs/adr/2026-12-17-symlinked.md",
		"docs/adr/nested",
		"docs/adr/notes.txt",
		"docs/adr/readme.md",
	}
	for _, p := range wantErrPaths {
		if _, ok := gotErrPaths[p]; !ok {
			t.Errorf("missing expected ValidationError for %q; got %+v", p, valErrs)
		}
	}
	if !strings.Contains(gotErrPaths["docs/adr/README.md"], "symlink") {
		t.Errorf("README.md symlink error = %q, want symlink mention", gotErrPaths["docs/adr/README.md"])
	}
}

func TestLoadDirRejectsSymlinkedDocsADRDir(t *testing.T) {
	repo := t.TempDir()
	realDir := filepath.Join(repo, "real_adr")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatalf("mkdir docs: %v", err)
	}
	if err := os.Symlink(realDir, filepath.Join(repo, "docs", "adr")); err != nil {
		t.Fatalf("symlink docs/adr: %v", err)
	}

	idx, valErrs, err := LoadDir(repo)
	if err != nil {
		t.Fatalf("LoadDir unexpected error: %v", err)
	}
	if idx.Len() != 0 {
		t.Fatalf("idx.Len() = %d, want 0", idx.Len())
	}
	if len(valErrs) != 1 || valErrs[0].Path != DefaultDir {
		t.Fatalf("valErrs = %+v, want 1 error on %s", valErrs, DefaultDir)
	}
}

func TestLoadFromEntriesValidationAndDeterminism(t *testing.T) {
	entries := []TreeEntry{
		{Path: "docs/adr/2026-12-18-b.md", Mode: "100644", Content: makeADRContent("B", StatusApproved, "2026-12-18")},
		{Path: "docs/adr/2026-12-17-a.md", Mode: "100644", Content: makeADRContent("A", StatusImplemented, "2026-12-17")},
		{Path: "docs/adr/README.md", Mode: "100644", Content: []byte("# Index\n")},
		{Path: "docs/adr/sub/2026-12-17-nested.md", Mode: "100644", Content: makeADRContent("Nested", StatusProposed, "2026-12-17")},
		{Path: "docs/adr/2026-12-17-sym.md", Mode: "120000", Content: []byte("../secret")},
		{Path: "docs/adr/2026-12-17-gitlink.md", Mode: "160000", Content: nil},
		{Path: "docs/adr/2026-12-17-bad-fm.md", Mode: "100644", Content: []byte("no frontmatter\n")},
	}

	idx, valErrs := LoadFromEntries(entries)
	if idx.Len() != 2 {
		t.Fatalf("idx.Len() = %d, want 2", idx.Len())
	}
	if idx.ADRs[0].ID != "2026-12-17-a" || idx.ADRs[1].ID != "2026-12-18-b" {
		t.Fatalf("unexpected ADR order: %+v", idx.ADRs)
	}
	if len(valErrs) != 4 {
		t.Fatalf("len(valErrs) = %d, want 4: %+v", len(valErrs), valErrs)
	}

	// Symlinked README.md in tree must be rejected.
	_, symReadmeErrs := LoadFromEntries([]TreeEntry{
		{Path: "docs/adr/README.md", Mode: "120000", Content: []byte("../README.md")},
	})
	if len(symReadmeErrs) != 1 || symReadmeErrs[0].Path != "docs/adr/README.md" {
		t.Fatalf("expected symlink error for README.md, got %+v", symReadmeErrs)
	}

	// Empty entries -> empty valid Index.
	emptyIdx, emptyErrs := LoadFromEntries(nil)
	if emptyIdx.Len() != 0 || len(emptyErrs) != 0 {
		t.Fatalf("empty entries returned idx=%d errs=%v", emptyIdx.Len(), emptyErrs)
	}
}
