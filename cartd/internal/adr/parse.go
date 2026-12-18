package adr

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

type frontmatterField struct {
	key      string
	rawValue string // trimmed scalar representation as written in the file
	value    string // unquoted scalar value
}

type parsedDocument struct {
	adr    ADR
	fields []frontmatterField
}

// isValidFrontmatterKey reports whether key matches ^[a-z][a-z0-9_]*$.
func isValidFrontmatterKey(key string) bool {
	if len(key) == 0 {
		return false
	}
	if key[0] < 'a' || key[0] > 'z' {
		return false
	}
	for i := 1; i < len(key); i++ {
		b := key[i]
		if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' {
			continue
		}
		return false
	}
	return true
}

// unquoteScalar unwraps optional matching single or double quotes around a simple scalar value.
func unquoteScalar(raw string) string {
	if len(raw) < 2 {
		return raw
	}
	if raw[0] == '"' && raw[len(raw)-1] == '"' {
		inner := raw[1 : len(raw)-1]
		if !strings.ContainsAny(inner, "\"\\") {
			return inner
		}
		if unquoted, err := strconv.Unquote(raw); err == nil {
			return unquoted
		}
		return raw
	}
	if raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		inner := raw[1 : len(raw)-1]
		// In single-quoted scalars, '' represents a literal single quote.
		// Only unwrap if no lone unescaped single quote appears inside.
		if isValidSingleQuotedInner(inner) {
			return strings.ReplaceAll(inner, "''", "'")
		}
		return raw
	}
	return raw
}

func isValidSingleQuotedInner(inner string) bool {
	for i := 0; i < len(inner); i++ {
		if inner[i] == '\'' {
			if i+1 < len(inner) && inner[i+1] == '\'' {
				i++ // skip escaped pair
				continue
			}
			return false
		}
	}
	return true
}

// Parse validates the repository-relative path, byte-0 frontmatter block, required and
// optional metadata fields, and non-whitespace Markdown body, returning a validated ADR.
func Parse(relPath string, content []byte) (*ADR, error) {
	doc, err := parseDocument(relPath, content)
	if err != nil {
		return nil, err
	}
	res := doc.adr
	return &res, nil
}

func parseDocument(relPath string, content []byte) (*parsedDocument, error) {
	id, err := ValidatePath(relPath)
	if err != nil {
		return nil, err
	}

	raw := string(content)
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: empty ADR file", ErrInvalidADR)
	}

	// File must begin at byte 0 with "---" followed by LF or CRLF.
	var rest string
	switch {
	case strings.HasPrefix(raw, "---\n"):
		rest = raw[4:]
	case strings.HasPrefix(raw, "---\r\n"):
		rest = raw[5:]
	default:
		return nil, fmt.Errorf("%w: file must start at byte 0 with '---' frontmatter delimiter", ErrInvalidADR)
	}

	// Locate the closing "---" delimiter line first so missing delimiters produce a
	// clear error instead of reporting a Markdown body line as malformed frontmatter.
	var (
		fmLines    []string
		foundClose bool
		body       string
	)
	offset := 0
	for offset < len(rest) {
		nl := strings.IndexByte(rest[offset:], '\n')
		var line string
		var nextOffset int
		if nl == -1 {
			line = rest[offset:]
			nextOffset = len(rest)
		} else {
			line = rest[offset : offset+nl]
			nextOffset = offset + nl + 1
		}
		line = strings.TrimSuffix(line, "\r")

		if line == "---" {
			foundClose = true
			body = rest[nextOffset:]
			break
		}
		fmLines = append(fmLines, line)
		offset = nextOffset
	}

	if !foundClose {
		return nil, fmt.Errorf("%w: missing closing '---' frontmatter delimiter", ErrInvalidADR)
	}

	var (
		fields   []frontmatterField
		seenKeys = make(map[string]bool, len(fmLines))
	)
	for i, line := range fmLines {
		lineNum := i + 2 // opening --- is line 1
		if strings.TrimSpace(line) == "" {
			continue
		}

		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			return nil, fmt.Errorf("%w: malformed frontmatter line %d: expected 'key: value'", ErrInvalidADR, lineNum)
		}
		key := line[:colon]
		if !isValidFrontmatterKey(key) {
			return nil, fmt.Errorf("%w: invalid frontmatter key %q on line %d (must match ^[a-z][a-z0-9_]*$)", ErrInvalidADR, key, lineNum)
		}
		if seenKeys[key] {
			return nil, fmt.Errorf("%w: duplicate frontmatter key %q on line %d", ErrInvalidADR, key, lineNum)
		}
		seenKeys[key] = true

		rawVal := strings.TrimSpace(line[colon+1:])
		val := unquoteScalar(rawVal)
		if strings.ContainsAny(val, "\r\n") {
			return nil, fmt.Errorf("%w: frontmatter key %q on line %d must be a single-line value", ErrInvalidADR, key, lineNum)
		}

		fields = append(fields, frontmatterField{
			key:      key,
			rawValue: rawVal,
			value:    val,
		})
	}

	fieldMap := make(map[string]string, len(fields))
	for _, f := range fields {
		fieldMap[f.key] = f.value
	}

	// Required: title
	title, hasTitle := fieldMap["title"]
	if !hasTitle || strings.TrimSpace(title) == "" {
		return nil, fmt.Errorf("%w: missing or empty required frontmatter key \"title\"", ErrInvalidADR)
	}

	// Required: status
	statusRaw, hasStatus := fieldMap["status"]
	if !hasStatus || strings.TrimSpace(statusRaw) == "" {
		return nil, fmt.Errorf("%w: missing or empty required frontmatter key \"status\"", ErrInvalidADR)
	}
	status, err := ParseStatus(statusRaw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidADR, err)
	}

	// Required: date
	dateVal, hasDate := fieldMap["date"]
	if !hasDate || strings.TrimSpace(dateVal) == "" {
		return nil, fmt.Errorf("%w: missing or empty required frontmatter key \"date\"", ErrInvalidADR)
	}
	if !IsValidDate(dateVal) {
		return nil, fmt.Errorf("%w: invalid frontmatter \"date\" %q (must be valid YYYY-MM-DD)", ErrInvalidADR, dateVal)
	}

	// Optional: id (if present, must equal canonical filename stem)
	if fmID, hasID := fieldMap["id"]; hasID {
		if fmID != id {
			return nil, fmt.Errorf("%w: frontmatter \"id\" %q does not match filename stem %q", ErrInvalidADR, fmID, id)
		}
	}

	// Optional: approved_at (RFC3339 if non-empty)
	approvedAt := fieldMap["approved_at"]
	if approvedAt != "" {
		if _, err := time.Parse(time.RFC3339, approvedAt); err != nil {
			return nil, fmt.Errorf("%w: invalid frontmatter \"approved_at\" %q (must be RFC3339 timestamp)", ErrInvalidADR, approvedAt)
		}
	}

	// Optional: implemented_at (RFC3339 if non-empty)
	implementedAt := fieldMap["implemented_at"]
	if implementedAt != "" {
		if _, err := time.Parse(time.RFC3339, implementedAt); err != nil {
			return nil, fmt.Errorf("%w: invalid frontmatter \"implemented_at\" %q (must be RFC3339 timestamp)", ErrInvalidADR, implementedAt)
		}
	}

	// Required: non-whitespace Markdown body
	if strings.TrimSpace(body) == "" {
		return nil, fmt.Errorf("%w: ADR body must contain at least one non-whitespace character", ErrInvalidADR)
	}

	return &parsedDocument{
		adr: ADR{
			ID:            id,
			Path:          relPath,
			Title:         title,
			Status:        status,
			Date:          dateVal,
			ApprovedAt:    approvedAt,
			ImplementedAt: implementedAt,
			RawContent:    raw,
			Body:          body,
		},
		fields: fields,
	}, nil
}

// renderWithUpdates rewrites a parsed ADR document using deterministic LF line endings,
// updating the specified frontmatter keys in place (or appending new keys in the given
// update order) while preserving all untouched/custom frontmatter keys in their original
// order and preserving the Markdown body verbatim (with CRLF normalized to LF).
func (d *parsedDocument) renderWithUpdates(updates []frontmatterField) []byte {
	outFields := make([]frontmatterField, len(d.fields))
	copy(outFields, d.fields)

	indexByKey := make(map[string]int, len(outFields))
	for i, f := range outFields {
		indexByKey[f.key] = i
	}

	for _, upd := range updates {
		if pos, exists := indexByKey[upd.key]; exists {
			outFields[pos].rawValue = upd.rawValue
			outFields[pos].value = upd.value
		} else {
			indexByKey[upd.key] = len(outFields)
			outFields = append(outFields, upd)
		}
	}

	var b strings.Builder
	b.WriteString("---\n")
	for _, f := range outFields {
		b.WriteString(f.key)
		if f.rawValue == "" {
			b.WriteString(":\n")
		} else {
			b.WriteString(": ")
			b.WriteString(f.rawValue)
			b.WriteByte('\n')
		}
	}
	b.WriteString("---\n")
	b.WriteString(strings.ReplaceAll(d.adr.Body, "\r\n", "\n"))
	return []byte(b.String())
}
