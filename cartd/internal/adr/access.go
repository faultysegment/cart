package adr

import (
	"fmt"
	"sort"
	"strings"
)

// ResolveAccess computes the deterministic ADR visibility sets for a task given an
// ADR Index and optional explicitly selected ADR references.
//
// Rules:
//   - All implemented ADRs are auto-included in implemented (sorted by ID ascending).
//   - Each entry in selectedIDs is normalized via NormalizeRef and validated:
//   - Unknown ID -> ErrNotFound.
//   - StatusProposed -> ErrProposedNotAllowed.
//   - StatusApproved -> included in selectedApproved (deduplicated, sorted by ID ascending).
//   - StatusImplemented -> accepted idempotently (present once in implemented, never duplicated in selectedApproved).
//   - hiddenPaths contains the repository-relative paths of all proposed ADRs and all
//     unselected approved ADRs, sorted ascending.
func ResolveAccess(idx *Index, selectedIDs []string) (implemented []ADR, selectedApproved []ADR, hiddenPaths []string, err error) {
	if idx == nil {
		idx = NewIndex(nil)
	}

	selectedApprovedSet := make(map[string]bool, len(selectedIDs))
	for _, raw := range selectedIDs {
		id, normErr := NormalizeRef(raw)
		if normErr != nil {
			return nil, nil, nil, normErr
		}
		a, ok := idx.ByID(id)
		if !ok {
			return nil, nil, nil, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		switch a.Status {
		case StatusProposed:
			return nil, nil, nil, fmt.Errorf("%w: ADR %s is still proposed and must be approved by a human before use", ErrProposedNotAllowed, id)
		case StatusApproved:
			selectedApprovedSet[id] = true
		case StatusImplemented:
			// Accepted idempotently; already auto-included in implemented.
		default:
			return nil, nil, nil, fmt.Errorf("%w: ADR %s has invalid status %q", ErrInvalidADR, id, a.Status)
		}
	}

	for _, a := range idx.ADRs {
		switch a.Status {
		case StatusImplemented:
			implemented = append(implemented, a)
		case StatusApproved:
			if selectedApprovedSet[a.ID] {
				selectedApproved = append(selectedApproved, a)
			} else {
				hiddenPaths = append(hiddenPaths, a.Path)
			}
		case StatusProposed:
			hiddenPaths = append(hiddenPaths, a.Path)
		}
	}

	sort.Strings(hiddenPaths)
	return implemented, selectedApproved, hiddenPaths, nil
}

// FormatPromptSection renders the deterministic structured ADR index block defined in
// Specification Section 5.4. Both slices are sorted by ID ascending before rendering.
// If both slices are empty, FormatPromptSection returns "".
func FormatPromptSection(implemented []ADR, selectedApproved []ADR) string {
	if len(implemented) == 0 && len(selectedApproved) == 0 {
		return ""
	}

	var sections []string
	if len(implemented) > 0 {
		sorted := make([]ADR, len(implemented))
		copy(sorted, implemented)
		sort.Slice(sorted, func(i, j int) bool {
			return sorted[i].ID < sorted[j].ID
		})

		var b strings.Builder
		b.WriteString("Implemented ADRs (binding architecture — read before making changes):")
		for _, a := range sorted {
			status := a.Status
			if status == "" {
				status = StatusImplemented
			}
			relPath := a.Path
			if relPath == "" && a.ID != "" {
				relPath = PathForID(a.ID)
			}
			fmt.Fprintf(&b, "\n- %s [%s] — %s (%s)", a.ID, status, a.Title, relPath)
		}
		sections = append(sections, b.String())
	}

	if len(selectedApproved) > 0 {
		sorted := make([]ADR, len(selectedApproved))
		copy(sorted, selectedApproved)
		sort.Slice(sorted, func(i, j int) bool {
			return sorted[i].ID < sorted[j].ID
		})

		var b strings.Builder
		b.WriteString("Selected Approved ADRs (approved, not yet implemented — relevant to this task):")
		for _, a := range sorted {
			status := a.Status
			if status == "" {
				status = StatusApproved
			}
			relPath := a.Path
			if relPath == "" && a.ID != "" {
				relPath = PathForID(a.ID)
			}
			fmt.Fprintf(&b, "\n- %s [%s] — %s (%s)", a.ID, status, a.Title, relPath)
		}
		sections = append(sections, b.String())
	}

	return strings.Join(sections, "\n\n")
}
