package adr

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestResolveAccessRules(t *testing.T) {
	idx := NewIndex([]ADR{
		{ID: "2026-12-17-impl-b", Path: "docs/adr/2026-12-17-impl-b.md", Title: "Impl B", Status: StatusImplemented},
		{ID: "2026-12-17-impl-a", Path: "docs/adr/2026-12-17-impl-a.md", Title: "Impl A", Status: StatusImplemented},
		{ID: "2026-12-17-appr-sel", Path: "docs/adr/2026-12-17-appr-sel.md", Title: "Approved Selected", Status: StatusApproved},
		{ID: "2026-12-17-appr-unsel", Path: "docs/adr/2026-12-17-appr-unsel.md", Title: "Approved Unselected", Status: StatusApproved},
		{ID: "2026-12-17-prop", Path: "docs/adr/2026-12-17-prop.md", Title: "Proposed", Status: StatusProposed},
		{ID: "2026-12-17-prop-extra", Path: "docs/adr/2026-12-17-prop-extra.md", Title: "Proposed Extra", Status: StatusProposed},
	})

	// Select an approved ADR twice (as ID and as path) plus an already-implemented ADR idempotently.
	impl, selAppr, hidden, err := ResolveAccess(idx, []string{
		"docs/adr/2026-12-17-appr-sel.md",
		"2026-12-17-appr-sel",
		"2026-12-17-impl-a",
	})
	if err != nil {
		t.Fatalf("ResolveAccess unexpected error: %v", err)
	}

	wantImpl := []string{"2026-12-17-impl-a", "2026-12-17-impl-b"}
	if got := adrIDs(impl); !reflect.DeepEqual(got, wantImpl) {
		t.Fatalf("implemented = %v, want %v", got, wantImpl)
	}

	wantSelAppr := []string{"2026-12-17-appr-sel"}
	if got := adrIDs(selAppr); !reflect.DeepEqual(got, wantSelAppr) {
		t.Fatalf("selectedApproved = %v, want %v", got, wantSelAppr)
	}

	// Note: "docs/adr/2026-12-17-prop-extra.md" sorts before "docs/adr/2026-12-17-prop.md"
	// because '-' (45) < '.' (46); hiddenPaths must be strictly sorted ascending.
	wantHidden := []string{
		"docs/adr/2026-12-17-appr-unsel.md",
		"docs/adr/2026-12-17-prop-extra.md",
		"docs/adr/2026-12-17-prop.md",
	}
	if !reflect.DeepEqual(hidden, wantHidden) {
		t.Fatalf("hiddenPaths = %v, want %v", hidden, wantHidden)
	}
}

func TestResolveAccessRejectsProposedUnknownAndInvalid(t *testing.T) {
	idx := NewIndex([]ADR{
		{ID: "2026-12-17-prop", Path: "docs/adr/2026-12-17-prop.md", Title: "Proposed", Status: StatusProposed},
	})

	// Proposed ADR rejected with clear human-approval message.
	_, _, _, err := ResolveAccess(idx, []string{"2026-12-17-prop"})
	if err == nil {
		t.Fatalf("expected error selecting proposed ADR")
	}
	if !errors.Is(err, ErrProposedNotAllowed) {
		t.Fatalf("error = %v, want ErrProposedNotAllowed", err)
	}
	if !strings.Contains(err.Error(), "ADR 2026-12-17-prop is still proposed and must be approved by a human before use") {
		t.Fatalf("error message = %q, want clear proposed guidance", err.Error())
	}

	// Unknown ADR rejected.
	_, _, _, err = ResolveAccess(idx, []string{"2026-12-17-missing"})
	if err == nil || !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown ADR error = %v, want ErrNotFound", err)
	}

	// Invalid ref rejected.
	_, _, _, err = ResolveAccess(idx, []string{"../escape"})
	if err == nil || !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("invalid ref error = %v, want ErrInvalidRef", err)
	}

	// Nil index with no selections succeeds cleanly.
	impl, sel, hidden, err := ResolveAccess(nil, nil)
	if err != nil || len(impl) != 0 || len(sel) != 0 || len(hidden) != 0 {
		t.Fatalf("nil index returned impl=%v sel=%v hidden=%v err=%v", impl, sel, hidden, err)
	}
}

func TestFormatPromptSectionVerbatim(t *testing.T) {
	if got := FormatPromptSection(nil, nil); got != "" {
		t.Fatalf("empty FormatPromptSection = %q, want empty", got)
	}

	impl := []ADR{
		{
			ID:     "2026-12-17-use-embedded-nats",
			Path:   "docs/adr/2026-12-17-use-embedded-nats.md",
			Title:  "Use Embedded NATS JetStream",
			Status: StatusImplemented,
		},
	}
	appr := []ADR{
		{
			ID:     "2026-12-17-adr-support",
			Path:   "docs/adr/2026-12-17-adr-support.md",
			Title:  "ADR Support & Enforcement",
			Status: StatusApproved,
		},
	}

	wantBoth := strings.Join([]string{
		"Implemented ADRs (binding architecture — read before making changes):",
		"- 2026-12-17-use-embedded-nats [implemented] — Use Embedded NATS JetStream (docs/adr/2026-12-17-use-embedded-nats.md)",
		"",
		"Selected Approved ADRs (approved, not yet implemented — relevant to this task):",
		"- 2026-12-17-adr-support [approved] — ADR Support & Enforcement (docs/adr/2026-12-17-adr-support.md)",
	}, "\n")
	if got := FormatPromptSection(impl, appr); got != wantBoth {
		t.Fatalf("FormatPromptSection(both) mismatch:\ngot:\n%s\n\nwant:\n%s", got, wantBoth)
	}

	wantImplOnly := strings.Join([]string{
		"Implemented ADRs (binding architecture — read before making changes):",
		"- 2026-12-17-use-embedded-nats [implemented] — Use Embedded NATS JetStream (docs/adr/2026-12-17-use-embedded-nats.md)",
	}, "\n")
	if got := FormatPromptSection(impl, nil); got != wantImplOnly {
		t.Fatalf("FormatPromptSection(impl only) mismatch:\ngot:\n%s\n\nwant:\n%s", got, wantImplOnly)
	}

	wantApprOnly := strings.Join([]string{
		"Selected Approved ADRs (approved, not yet implemented — relevant to this task):",
		"- 2026-12-17-adr-support [approved] — ADR Support & Enforcement (docs/adr/2026-12-17-adr-support.md)",
	}, "\n")
	if got := FormatPromptSection(nil, appr); got != wantApprOnly {
		t.Fatalf("FormatPromptSection(appr only) mismatch:\ngot:\n%s\n\nwant:\n%s", got, wantApprOnly)
	}

	// Deterministic sorting even when caller passes unsorted slices.
	unsorted := []ADR{
		{ID: "2026-12-18-z", Path: "docs/adr/2026-12-18-z.md", Title: "Z", Status: StatusImplemented},
		{ID: "2026-12-17-a", Path: "docs/adr/2026-12-17-a.md", Title: "A", Status: StatusImplemented},
	}
	gotSorted := FormatPromptSection(unsorted, nil)
	posA := strings.Index(gotSorted, "2026-12-17-a")
	posZ := strings.Index(gotSorted, "2026-12-18-z")
	if posA == -1 || posZ == -1 || posA > posZ {
		t.Fatalf("FormatPromptSection did not sort ascending:\n%s", gotSorted)
	}
}

func adrIDs(adrs []ADR) []string {
	out := make([]string, len(adrs))
	for i, a := range adrs {
		out[i] = a.ID
	}
	return out
}
