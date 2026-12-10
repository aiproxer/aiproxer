package proxymemory

import (
	"regexp"

	"github.com/aiproxer/aiproxer/internal/credentialshape"
)

// redactedSecret is the Codex replacement marker for every redacted value.
const redactedSecret = "[REDACTED_SECRET]"

var (
	bearerTokenPattern      = regexp.MustCompile(`(?i:\bBearer)[ \t]+[A-Za-z0-9._~+/-]{16,}=*`)
	secretAssignmentPattern = regexp.MustCompile(`(?i)\b(api[_-]?key|token|secret|password)\b(\s*[:=]\s*)(["']?)[^\s"']{8,}`)
)

// Redact replaces secret-like values in s with [REDACTED_SECRET] using the
// shared credential shapes and the memory-specific Bearer and assignment rules.
func Redact(s string) string {
	return redact(s, credentialshape.Redact)
}

func redact(s string, redactBare func(string, string) string) string {
	s = bearerTokenPattern.ReplaceAllString(s, "Bearer "+redactedSecret)
	s = redactBare(s, redactedSecret)
	s = secretAssignmentPattern.ReplaceAllString(s, "${1}${2}${3}"+redactedSecret)
	return s
}
