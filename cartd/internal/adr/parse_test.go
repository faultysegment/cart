package adr

import (
	"errors"
	"strings"
	"testing"
)

func TestParseAllStatusesCaseInsensitiveAndOptionalFields(t *testing.T) {
	tests := []struct {
		name           string
		path           string
		content        string
		wantID         string
		wantTitle      string
		wantStatus     Status
		wantDate       string
		wantApprovedAt string
		wantImplAt     string
	}{
		{
			name: "proposed lowercase",
			path: "docs/adr/2026-12-17-use-nats.md",
			content: "---\n" +
				"title: Use Embedded NATS JetStream\n" +
				"status: proposed\n" +
				"date: 2026-12-17\n" +
				"---\n\n" +
				"# Use Embedded NATS JetStream\n\n## Context\nWe need an event log.\n",
			wantID:     "2026-12-17-use-nats",
			wantTitle:  "Use Embedded NATS JetStream",
			wantStatus: StatusProposed,
			wantDate:   "2026-12-17",
		},
		{
			name: "approved mixed case with id and approved_at",
			path: "docs/adr/2026-12-17-adr-support.md",
			content: "---\n" +
				"id: 2026-12-17-adr-support\n" +
				"title: \"ADR: Support & Enforcement\"\n" +
				"status: Approved\n" +
				"date: '2026-12-17'\n" +
				"approved_at: 2026-12-17T10:00:00Z\n" +
				"author: alice\n" +
				"---\n\n" +
				"Body with horizontal rule:\n\n---\n\nMore text.\n",
			wantID:         "2026-12-17-adr-support",
			wantTitle:      "ADR: Support & Enforcement",
			wantStatus:     StatusApproved,
			wantDate:       "2026-12-17",
			wantApprovedAt: "2026-12-17T10:00:00Z",
		},
		{
			name: "implemented uppercase with CRLF and blank lines inside frontmatter",
			path: "docs/adr/2026-12-17-pure-go.md",
			content: "---\r\n" +
				"title: 'Pure Go ''CGO_ENABLED=0'' Binary'\r\n" +
				"\r\n" +
				"status: IMPLEMENTED\r\n" +
				"date: 2026-12-17\r\n" +
				"approved_at: 2026-12-17T08:00:00Z\r\n" +
				"implemented_at: 2026-12-17T12:30:00Z\r\n" +
				"---\r\n\r\n" +
				"# Pure Go\r\nDecision body.\r\n",
			wantID:         "2026-12-17-pure-go",
			wantTitle:      "Pure Go 'CGO_ENABLED=0' Binary",
			wantStatus:     StatusImplemented,
			wantDate:       "2026-12-17",
			wantApprovedAt: "2026-12-17T08:00:00Z",
			wantImplAt:     "2026-12-17T12:30:00Z",
		},
		{
			name: "double quotes inside unquoted title preserved",
			path: "docs/adr/2026-12-17-quotes.md",
			content: "---\n" +
				"title: \"A\" versus \"B\"\n" +
				"status: proposed\n" +
				"date: 2026-12-17\n" +
				"---\n\nBody.\n",
			wantID:     "2026-12-17-quotes",
			wantTitle:  "\"A\" versus \"B\"",
			wantStatus: StatusProposed,
			wantDate:   "2026-12-17",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse(tc.path, []byte(tc.content))
			if err != nil {
				t.Fatalf("Parse unexpected error: %v", err)
			}
			if got.ID != tc.wantID {
				t.Errorf("ID = %q, want %q", got.ID, tc.wantID)
			}
			if got.Path != tc.path {
				t.Errorf("Path = %q, want %q", got.Path, tc.path)
			}
			if got.Title != tc.wantTitle {
				t.Errorf("Title = %q, want %q", got.Title, tc.wantTitle)
			}
			if got.Status != tc.wantStatus {
				t.Errorf("Status = %q, want %q", got.Status, tc.wantStatus)
			}
			if got.Date != tc.wantDate {
				t.Errorf("Date = %q, want %q", got.Date, tc.wantDate)
			}
			if got.ApprovedAt != tc.wantApprovedAt {
				t.Errorf("ApprovedAt = %q, want %q", got.ApprovedAt, tc.wantApprovedAt)
			}
			if got.ImplementedAt != tc.wantImplAt {
				t.Errorf("ImplementedAt = %q, want %q", got.ImplementedAt, tc.wantImplAt)
			}
			if got.RawContent != tc.content {
				t.Errorf("RawContent did not match input bytes")
			}
			if strings.TrimSpace(got.Body) == "" {
				t.Errorf("Body unexpectedly empty")
			}
		})
	}
}

func TestParseRejectsInvalidInputs(t *testing.T) {
	validPath := "docs/adr/2026-12-17-valid-adr.md"

	tests := []struct {
		name    string
		path    string
		content string
		wantSub string
	}{
		{
			name:    "invalid filename",
			path:    "docs/adr/not-a-date.md",
			content: "---\ntitle: T\nstatus: proposed\ndate: 2026-12-17\n---\nBody\n",
			wantSub: "invalid",
		},
		{
			name:    "README.md cannot be parsed as ADR",
			path:    "docs/adr/README.md",
			content: "---\ntitle: T\nstatus: proposed\ndate: 2026-12-17\n---\nBody\n",
			wantSub: "invalid",
		},
		{
			name:    "nested path",
			path:    "docs/adr/sub/2026-12-17-valid-adr.md",
			content: "---\ntitle: T\nstatus: proposed\ndate: 2026-12-17\n---\nBody\n",
			wantSub: "nested",
		},
		{
			name:    "empty file",
			path:    validPath,
			content: "",
			wantSub: "empty",
		},
		{
			name:    "leading blank line before frontmatter",
			path:    validPath,
			content: "\n---\ntitle: T\nstatus: proposed\ndate: 2026-12-17\n---\nBody\n",
			wantSub: "byte 0",
		},
		{
			name:    "UTF-8 BOM before frontmatter",
			path:    validPath,
			content: "\xef\xbb\xbf---\ntitle: T\nstatus: proposed\ndate: 2026-12-17\n---\nBody\n",
			wantSub: "byte 0",
		},
		{
			name:    "missing closing delimiter",
			path:    validPath,
			content: "---\ntitle: T\nstatus: proposed\ndate: 2026-12-17\nBody\n",
			wantSub: "closing",
		},
		{
			name:    "malformed frontmatter line without colon",
			path:    validPath,
			content: "---\ntitle: T\nnot a key value line\nstatus: proposed\ndate: 2026-12-17\n---\nBody\n",
			wantSub: "malformed",
		},
		{
			name:    "uppercase frontmatter key rejected",
			path:    validPath,
			content: "---\nTitle: T\nstatus: proposed\ndate: 2026-12-17\n---\nBody\n",
			wantSub: "invalid frontmatter key",
		},
		{
			name:    "indented YAML line rejected",
			path:    validPath,
			content: "---\ntitle: T\n  nested: val\nstatus: proposed\ndate: 2026-12-17\n---\nBody\n",
			wantSub: "invalid frontmatter key",
		},
		{
			name:    "hyphenated key rejected",
			path:    validPath,
			content: "---\ntitle: T\nstatus: proposed\ndate: 2026-12-17\napproved-at: 2026-12-17T00:00:00Z\n---\nBody\n",
			wantSub: "invalid frontmatter key",
		},
		{
			name:    "duplicate key",
			path:    validPath,
			content: "---\ntitle: A\ntitle: B\nstatus: proposed\ndate: 2026-12-17\n---\nBody\n",
			wantSub: "duplicate",
		},
		{
			name:    "missing title",
			path:    validPath,
			content: "---\nstatus: proposed\ndate: 2026-12-17\n---\nBody\n",
			wantSub: "title",
		},
		{
			name:    "empty quoted title",
			path:    validPath,
			content: "---\ntitle: \"   \"\nstatus: proposed\ndate: 2026-12-17\n---\nBody\n",
			wantSub: "title",
		},
		{
			name:    "escaped multiline title rejected",
			path:    validPath,
			content: "---\ntitle: \"line1\\nline2\"\nstatus: proposed\ndate: 2026-12-17\n---\nBody\n",
			wantSub: "single-line",
		},
		{
			name:    "missing status",
			path:    validPath,
			content: "---\ntitle: T\ndate: 2026-12-17\n---\nBody\n",
			wantSub: "status",
		},
		{
			name:    "unknown status",
			path:    validPath,
			content: "---\ntitle: T\nstatus: deprecated\ndate: 2026-12-17\n---\nBody\n",
			wantSub: "unknown ADR status",
		},
		{
			name:    "missing date",
			path:    validPath,
			content: "---\ntitle: T\nstatus: proposed\n---\nBody\n",
			wantSub: "date",
		},
		{
			name:    "invalid calendar date in frontmatter",
			path:    validPath,
			content: "---\ntitle: T\nstatus: proposed\ndate: 2026-02-29\n---\nBody\n",
			wantSub: "invalid frontmatter \"date\"",
		},
		{
			name:    "mismatched optional id",
			path:    validPath,
			content: "---\nid: 2026-12-17-other-adr\ntitle: T\nstatus: proposed\ndate: 2026-12-17\n---\nBody\n",
			wantSub: "does not match filename stem",
		},
		{
			name:    "empty optional id",
			path:    validPath,
			content: "---\nid:\ntitle: T\nstatus: proposed\ndate: 2026-12-17\n---\nBody\n",
			wantSub: "does not match filename stem",
		},
		{
			name:    "invalid approved_at",
			path:    validPath,
			content: "---\ntitle: T\nstatus: approved\ndate: 2026-12-17\napproved_at: yesterday\n---\nBody\n",
			wantSub: "approved_at",
		},
		{
			name:    "invalid implemented_at",
			path:    validPath,
			content: "---\ntitle: T\nstatus: implemented\ndate: 2026-12-17\nimplemented_at: 2026-12-17\n---\nBody\n",
			wantSub: "implemented_at",
		},
		{
			name:    "empty body",
			path:    validPath,
			content: "---\ntitle: T\nstatus: proposed\ndate: 2026-12-17\n---",
			wantSub: "body",
		},
		{
			name:    "whitespace only body",
			path:    validPath,
			content: "---\ntitle: T\nstatus: proposed\ndate: 2026-12-17\n---\n\n   \t\r\n",
			wantSub: "body",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse(tc.path, []byte(tc.content))
			if err == nil {
				t.Fatalf("Parse unexpectedly succeeded: %+v", got)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantSub)) {
				t.Fatalf("Parse error = %q, want substring %q", err.Error(), tc.wantSub)
			}
			if tc.path == validPath && !errors.Is(err, ErrInvalidADR) {
				t.Fatalf("Parse error = %v, want ErrInvalidADR", err)
			}
		})
	}
}
