package diagredact

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/credentialshape"
)

// Marker replaces recognized secret material in diagnostics.
const Marker = "[redacted]"

var (
	bearerTokenPattern      = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9\-._~+/]+=*`)
	secretAssignmentPattern = regexp.MustCompile(`(?i)(?:api[_-]?key|client[_-]?secret|access[_-]?key|secret[_-]?access[_-]?key|password|token|authorization)\s*[=:]\s*\S+`)
)

// Sanitize redacts recognized credential material then bounds the result.
// Redaction runs before truncation so secrets past maxBytes still cannot leak.
func Sanitize(s string, maxBytes int) string {
	if maxBytes < 0 {
		maxBytes = 0
	}
	s = bearerTokenPattern.ReplaceAllString(stripUnsafeControls(s), Marker)
	s = credentialshape.Redact(s, Marker)
	s = secretAssignmentPattern.ReplaceAllString(s, Marker)
	return truncateBytes(s, maxBytes)
}

func stripUnsafeControls(s string) string {
	if s == "" {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t' || r == '\r':
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			// drop C0 controls and DEL (log/ANSI injection)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func truncateBytes(s string, maxBytes int) string {
	if maxBytes == 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	for i := maxBytes; i > 0; i-- {
		if utf8.RuneStart(s[i]) {
			return s[:i]
		}
	}
	return ""
}
