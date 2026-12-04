// Package credentialshape recognizes credential shapes without choosing how
// a boundary should handle them. Shape matching is not a secret detector for
// arbitrary opaque values.
package credentialshape

import "regexp"

// Match stateless installations first so the entire JWT is consumed.
const githubShape = `(?i:ghs_[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+|github_pat_[A-Za-z0-9_]{20,}|gh[pousr]_[A-Za-z0-9]{20,})`

const inlineShape = githubShape +
	`|(?i:sk-(?:or|ant|live|proj|test)-[A-Za-z0-9_-]{8,}|sk-[A-Za-z0-9]{20,}[A-Za-z0-9_-]*)` +
	`|\b(?:AKIA|ASIA)[0-9A-Z]{16}\b` +
	`|eyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`

var (
	githubToken  = regexp.MustCompile(githubShape)
	inlineTokens = regexp.MustCompile(inlineShape)
	bareTokens   = regexp.MustCompile(
		`(?i:-----BEGIN (?:RSA |EC |OPENSSH )?PRIVATE KEY-----[\s\S]*?-----END (?:RSA |EC |OPENSSH )?PRIVATE KEY-----)|` +
			inlineShape)
)

// ContainsGitHub reports whether text contains a GitHub token shape.
func ContainsGitHub(text string) bool {
	return githubToken.MatchString(text)
}

// RedactGitHub replaces GitHub token shapes in text with marker.
func RedactGitHub(text, marker string) string {
	return githubToken.ReplaceAllLiteralString(text, marker)
}

// Redact replaces recognized bare credential shapes in text with marker.
// Header, assignment, and structured field handling are left to the caller.
func Redact(text, marker string) string {
	return bareTokens.ReplaceAllLiteralString(text, marker)
}

// RedactInline replaces bare token shapes, excluding PEM blocks.
func RedactInline(text, marker string) string {
	return inlineTokens.ReplaceAllLiteralString(text, marker)
}
