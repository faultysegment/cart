package adr

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Status represents the lifecycle state of an Architecture Decision Record.
type Status string

const (
	// StatusProposed indicates an ADR drafted by an agent or human that has not yet been approved.
	StatusProposed Status = "proposed"
	// StatusApproved indicates an ADR explicitly approved by a human, not yet implemented.
	StatusApproved Status = "approved"
	// StatusImplemented indicates an ADR implemented in the codebase and confirmed by a human.
	StatusImplemented Status = "implemented"
)

const (
	// DefaultDir is the repository-relative POSIX directory containing ADRs.
	DefaultDir = "docs/adr"
	// ReadmeFilename is the exact filename of the only permitted non-ADR file under docs/adr/.
	ReadmeFilename = "README.md"
	// ReadmePath is the repository-relative POSIX path to the optional docs/adr/README.md file.
	ReadmePath = "docs/adr/README.md"
)

// Sentinel errors returned by package adr so callers (e.g. gRPC handlers and engine checks)
// can map failures cleanly to protocol status codes.
var (
	ErrInvalidRef         = errors.New("invalid ADR reference")
	ErrNotFound           = errors.New("ADR not found")
	ErrInvalidTransition  = errors.New("invalid ADR status transition")
	ErrProposedNotAllowed = errors.New("proposed ADR cannot be used before human approval")
	ErrInvalidADR         = errors.New("invalid ADR")
	ErrNotGitRepo         = errors.New("not inside a git work tree")
	ErrCommitFailed       = errors.New("git commit failed after updating ADR file on disk")
)

// Valid reports whether s is one of the three supported ADR statuses.
func (s Status) Valid() bool {
	switch s {
	case StatusProposed, StatusApproved, StatusImplemented:
		return true
	default:
		return false
	}
}

// String returns the canonical lowercase status string.
func (s Status) String() string {
	return string(s)
}

// ParseStatus parses a status string case-insensitively and returns the canonical lowercase Status.
func ParseStatus(raw string) (Status, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(StatusProposed):
		return StatusProposed, nil
	case string(StatusApproved):
		return StatusApproved, nil
	case string(StatusImplemented):
		return StatusImplemented, nil
	default:
		return "", fmt.Errorf("unknown ADR status %q (must be %q, %q, or %q)", raw, StatusProposed, StatusApproved, StatusImplemented)
	}
}

// CanTransition reports whether transitioning from status `from` to status `to` is allowed.
// Only proposed -> approved and approved -> implemented are valid transitions.
func CanTransition(from, to Status) bool {
	return (from == StatusProposed && to == StatusApproved) ||
		(from == StatusApproved && to == StatusImplemented)
}

// ADR represents a validated Architecture Decision Record.
type ADR struct {
	ID            string
	Path          string
	Title         string
	Status        Status
	Date          string
	ApprovedAt    string
	ImplementedAt string
	RawContent    string
	Body          string
}

// TreeEntry represents a single entry read from a Git tree or synthetic snapshot.
type TreeEntry struct {
	Path    string
	Mode    string
	Content []byte
}

// ValidationError records a single structural or metadata violation under docs/adr/.
type ValidationError struct {
	Path    string
	Message string
}

// Error formats the validation error as "<path>: <message>".
func (e ValidationError) Error() string {
	if e.Path == "" {
		return e.Message
	}
	return fmt.Sprintf("%s: %s", e.Path, e.Message)
}

// TransitionResult summarizes the outcome of TransitionFile.
type TransitionResult struct {
	ADR       ADR
	Committed bool
	CommitSHA string
	Detail    string
}

// Index holds a deterministic collection of validated ADRs sorted by ID ascending,
// with O(1) lookup maps by canonical ID and repository-relative path.
type Index struct {
	ADRs   []ADR
	byID   map[string]int
	byPath map[string]int
}

// NewIndex constructs an Index from adrs, sorting them deterministically by ID ascending.
func NewIndex(adrs []ADR) *Index {
	sorted := make([]ADR, len(adrs))
	copy(sorted, adrs)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].ID < sorted[j].ID
	})

	byID := make(map[string]int, len(sorted))
	byPath := make(map[string]int, len(sorted))
	for i, a := range sorted {
		byID[a.ID] = i
		byPath[a.Path] = i
	}
	return &Index{
		ADRs:   sorted,
		byID:   byID,
		byPath: byPath,
	}
}

// Len returns the number of ADRs in the index.
func (idx *Index) Len() int {
	if idx == nil {
		return 0
	}
	return len(idx.ADRs)
}

// ByID looks up an ADR by its canonical ID.
func (idx *Index) ByID(id string) (ADR, bool) {
	if idx == nil {
		return ADR{}, false
	}
	pos, ok := idx.byID[id]
	if !ok {
		return ADR{}, false
	}
	return idx.ADRs[pos], true
}

// ByPath looks up an ADR by its repository-relative POSIX path (e.g., docs/adr/<id>.md).
func (idx *Index) ByPath(relPath string) (ADR, bool) {
	if idx == nil {
		return ADR{}, false
	}
	pos, ok := idx.byPath[relPath]
	if !ok {
		return ADR{}, false
	}
	return idx.ADRs[pos], true
}

// ByStatus returns all ADRs in the index matching status, sorted by ID ascending.
func (idx *Index) ByStatus(status Status) []ADR {
	if idx == nil {
		return nil
	}
	var out []ADR
	for _, a := range idx.ADRs {
		if a.Status == status {
			out = append(out, a)
		}
	}
	return out
}
