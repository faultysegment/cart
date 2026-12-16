package runner

import (
	"fmt"
	"strings"
)

// DefaultSummaryMaxBytes caps retry failure summaries to prevent context bloat.
const DefaultSummaryMaxBytes = 4096

// FormatBoundaryFailure produces a deterministic fixed-budget summary of allow_write/symlink violations.
func FormatBoundaryFailure(violations []string, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = DefaultSummaryMaxBytes
	}
	var b strings.Builder
	b.WriteString("Formal boundary check failed:\n")
	for _, v := range violations {
		b.WriteString("- ")
		b.WriteString(v)
		b.WriteByte('\n')
	}
	return capString(b.String(), maxBytes)
}

// FormatOracleFailure produces a deterministic fixed-budget summary of an Oracle command failure.
func FormatOracleFailure(command string, exitCode int, output []byte, humanHint string, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = DefaultSummaryMaxBytes
	}
	var header strings.Builder
	fmt.Fprintf(&header, "Oracle failed (exit code: %d)\nCommand: %s\n", exitCode, command)
	if strings.TrimSpace(humanHint) != "" {
		fmt.Fprintf(&header, "Human hint: %s\n", strings.TrimSpace(humanHint))
	}
	header.WriteString("Output:\n")

	hdrStr := header.String()
	if len(hdrStr) >= maxBytes {
		return hdrStr[:maxBytes]
	}
	remain := maxBytes - len(hdrStr)
	body := capTail(string(output), remain)
	return hdrStr + body
}

func capString(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	marker := "\n[... truncated ...]\n"
	if maxBytes <= len(marker) {
		return s[:maxBytes]
	}
	return s[:maxBytes-len(marker)] + marker
}

func capTail(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	trimmed := len(s) - maxBytes
	marker := fmt.Sprintf("[... truncated %d bytes ...]\n", trimmed)
	if maxBytes <= len(marker) {
		return s[len(s)-maxBytes:]
	}
	keep := maxBytes - len(marker)
	marker = fmt.Sprintf("[... truncated %d bytes ...]\n", len(s)-keep)
	if len(marker)+keep > maxBytes {
		keep = maxBytes - len(marker)
		if keep < 0 {
			return s[len(s)-maxBytes:]
		}
	}
	return marker + s[len(s)-keep:]
}
