package app

import (
	"math"
	"strconv"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// RawAuditAllowed reports whether session policy permits embedding raw payloads in audit records.
func RawAuditAllowed(pol domain.PolicyMetadata) bool {
	return strings.EqualFold(strings.TrimSpace(pol.AuditMode), "full")
}

// RedactCorrelationJSON applies correlation redaction for operator-visible JSON strings.
func RedactCorrelationJSON(raw string, pol domain.PolicyMetadata) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.EqualFold(strings.TrimSpace(pol.RedactionProfile), "strict") {
		return `{"redacted":true}`
	}
	if !jsoncodec.Valid([]byte(raw)) {
		return `{"invalid_json":true}`
	}
	return raw
}

// DigestJSONFields returns a structural digest of JSON without echoing full payloads.
func DigestJSONFields(raw string, pol domain.PolicyMetadata) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	strict := strings.EqualFold(strings.TrimSpace(pol.RedactionProfile), "strict")
	if keys, ok := scanDigestKeys(raw); ok {
		return buildDigest(raw, keys, strict)
	}
	// Preserve structure hints without echoing full payloads (default non-raw audit).
	var top map[string]any
	if err := jsoncodec.Unmarshal([]byte(raw), &top); err != nil {
		return `{"digest":"invalid_json"}`
	}
	keys := make([]string, 0, len(top))
	for k := range top {
		keys = append(keys, k)
	}
	out := map[string]any{
		"field_keys": keys,
		"byte_len":   len(raw),
	}
	if strict {
		out["strict"] = true
	}
	b, err := jsoncodec.Marshal(out)
	if err != nil {
		return `{"digest":"marshal_error"}`
	}
	return string(b)
}

func buildDigest(raw string, keys []string, strict bool) string {
	var b strings.Builder
	b.Grow(len(raw) + 48)
	b.WriteString(`{"byte_len":`)
	b.WriteString(strconv.Itoa(len(raw)))
	b.WriteString(`,"field_keys":[`)
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		writeDigestKey(&b, k)
	}
	b.WriteByte(']')
	if strict {
		b.WriteString(`,"strict":true`)
	}
	b.WriteByte('}')
	return b.String()
}

// writeDigestKey writes a scanned key as a JSON string. Scanned keys contain
// no escapes, quotes, control bytes, or non-ASCII, so only the HTML escapes
// encoding/json applies (<, >, &) need reproducing.
func writeDigestKey(b *strings.Builder, k string) {
	b.WriteByte('"')
	for i := 0; i < len(k); i++ {
		switch k[i] {
		case '<':
			b.WriteString(`\u003c`)
		case '>':
			b.WriteString(`\u003e`)
		case '&':
			b.WriteString(`\u0026`)
		default:
			b.WriteByte(k[i])
		}
	}
	b.WriteByte('"')
}

const maxScanDigestKeys = 128

// scanDigestKeys extracts the deduplicated top-level keys of a JSON object
// without decoding values. It reports false for anything outside the plain
// subset it can validate exactly (escaped or non-ASCII keys, malformed
// structure, non-object top level, too many keys); the caller then takes the
// generic unmarshal path, whose verdicts (including invalid_json) are
// preserved for every such input.
func scanDigestKeys(s string) ([]string, bool) {
	i := skipJSONSpace(s, 0)
	if i >= len(s) || s[i] != '{' {
		return nil, false
	}
	i++
	keys := make([]string, 0, 8)
	i = skipJSONSpace(s, i)
	if i < len(s) && s[i] == '}' {
		if skipJSONSpace(s, i+1) == len(s) {
			return keys, true
		}
		return nil, false
	}
	for {
		i = skipJSONSpace(s, i)
		key, next, ok := scanPlainKey(s, i)
		if !ok {
			return nil, false
		}
		i = skipJSONSpace(s, next)
		if i >= len(s) || s[i] != ':' {
			return nil, false
		}
		i++
		next, ok = skipJSONValue(s, i)
		if !ok {
			return nil, false
		}
		i = next
		seen := false
		for _, k := range keys {
			if k == key {
				seen = true
				break
			}
		}
		if !seen {
			keys = append(keys, key)
			if len(keys) > maxScanDigestKeys {
				return nil, false
			}
		}
		i = skipJSONSpace(s, i)
		if i >= len(s) {
			return nil, false
		}
		switch s[i] {
		case ',':
			i++
		case '}':
			if skipJSONSpace(s, i+1) == len(s) {
				return keys, true
			}
			return nil, false
		default:
			return nil, false
		}
	}
}

func skipJSONSpace(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// scanPlainKey scans an object key string with no escapes and no non-ASCII or
// control bytes. Any other shape declines to the generic path.
func scanPlainKey(s string, i int) (string, int, bool) {
	if i >= len(s) || s[i] != '"' {
		return "", i, false
	}
	start := i + 1
	for j := start; j < len(s); j++ {
		c := s[j]
		switch {
		case c == '"':
			return s[start:j], j + 1, true
		case c == '\\' || c < 0x20 || c >= 0x80:
			return "", i, false
		}
	}
	return "", i, false
}

// scanJSONStringEnd validates and skips a JSON string starting at s[i]=='"'.
// Escapes are validated (including \\uXXXX hex) so malformed strings decline
// to the generic path instead of being accepted.
func scanJSONStringEnd(s string, i int) (int, bool) {
	i++
	for i < len(s) {
		c := s[i]
		switch {
		case c == '"':
			return i + 1, true
		case c == '\\':
			if i+1 >= len(s) {
				return i, false
			}
			switch s[i+1] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i += 2
			case 'u':
				if i+5 >= len(s) {
					return i, false
				}
				for j := i + 2; j < i+6; j++ {
					if !isHexDigit(s[j]) {
						return i, false
					}
				}
				i += 6
			default:
				return i, false
			}
		case c < 0x20:
			return i, false
		default:
			i++
		}
	}
	return i, false
}

func isHexDigit(c byte) bool {
	return ('0' <= c && c <= '9') || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F')
}

// skipJSONValue validates and skips one JSON value starting at or after i
// (leading space is skipped). Containers are validated recursively against
// the JSON grammar; nesting beyond maxScanDigestDepth declines to the
// generic path. The enclosing top-level object counts as the first
// container (depth 1), matching the generic decoder's nesting limit.
func skipJSONValue(s string, i int) (int, bool) {
	return skipJSONValueDepth(s, i, 1)
}

const maxScanDigestDepth = 10000

// skipJSONValueDepth skips a value enclosed by depth containers. A nested
// container would make depth+1 enclosing containers, which must not exceed
// maxScanDigestDepth; scalars add no nesting.
func skipJSONValueDepth(s string, i int, depth int) (int, bool) {
	i = skipJSONSpace(s, i)
	if i >= len(s) {
		return i, false
	}
	switch c := s[i]; {
	case c == '"':
		return scanJSONStringEnd(s, i)
	case c == '{':
		if depth+1 > maxScanDigestDepth {
			return i, false
		}
		return skipJSONObject(s, i, depth+1)
	case c == '[':
		if depth+1 > maxScanDigestDepth {
			return i, false
		}
		return skipJSONArray(s, i, depth+1)
	case c == 't':
		return matchJSONLiteral(s, i, "true")
	case c == 'f':
		return matchJSONLiteral(s, i, "false")
	case c == 'n':
		return matchJSONLiteral(s, i, "null")
	case c == '-' || ('0' <= c && c <= '9'):
		return scanJSONNumberEnd(s, i)
	default:
		return i, false
	}
}

func skipJSONObject(s string, i int, depth int) (int, bool) {
	i++
	i = skipJSONSpace(s, i)
	if i < len(s) && s[i] == '}' {
		return i + 1, true
	}
	for {
		i = skipJSONSpace(s, i)
		if i >= len(s) || s[i] != '"' {
			return i, false
		}
		next, ok := scanJSONStringEnd(s, i)
		if !ok {
			return i, false
		}
		i = skipJSONSpace(s, next)
		if i >= len(s) || s[i] != ':' {
			return i, false
		}
		next, ok = skipJSONValueDepth(s, i+1, depth)
		if !ok {
			return i, false
		}
		i = skipJSONSpace(s, next)
		if i >= len(s) {
			return i, false
		}
		if s[i] == ',' {
			i++
			continue
		}
		if s[i] == '}' {
			return i + 1, true
		}
		return i, false
	}
}

func skipJSONArray(s string, i int, depth int) (int, bool) {
	i++
	i = skipJSONSpace(s, i)
	if i < len(s) && s[i] == ']' {
		return i + 1, true
	}
	for {
		next, ok := skipJSONValueDepth(s, i, depth)
		if !ok {
			return i, false
		}
		i = skipJSONSpace(s, next)
		if i >= len(s) {
			return i, false
		}
		if s[i] == ',' {
			i++
			continue
		}
		if s[i] == ']' {
			return i + 1, true
		}
		return i, false
	}
}

func matchJSONLiteral(s string, i int, lit string) (int, bool) {
	if i+len(lit) > len(s) || s[i:i+len(lit)] != lit {
		return i, false
	}
	return i + len(lit), true
}

func scanJSONNumberEnd(s string, i int) (int, bool) {
	start := i
	if s[i] == '-' {
		i++
		if i >= len(s) {
			return i, false
		}
	}
	if s[i] == '0' {
		i++
	} else if '1' <= s[i] && s[i] <= '9' {
		for i < len(s) && '0' <= s[i] && s[i] <= '9' {
			i++
		}
	} else {
		return i, false
	}
	if i < len(s) && s[i] == '.' {
		i++
		if i >= len(s) || s[i] < '0' || s[i] > '9' {
			return i, false
		}
		for i < len(s) && '0' <= s[i] && s[i] <= '9' {
			i++
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if i >= len(s) || s[i] < '0' || s[i] > '9' {
			return i, false
		}
		for i < len(s) && '0' <= s[i] && s[i] <= '9' {
			i++
		}
	}
	// The generic decoder rejects numbers whose magnitude overflows float64
	// (e.g. 1e309), while underflow to zero is accepted. Decline to the
	// generic path on overflow so its verdict is preserved exactly.
	if tok := s[start:i]; numberMayOverflowFloat64(tok) {
		if f, _ := strconv.ParseFloat(tok, 64); math.IsInf(f, 0) {
			return i, false
		}
	}
	return i, true
}

// numberMayOverflowFloat64 reports whether tok (already grammar-validated)
// could exceed the finite float64 range. Magnitudes below 10^308 cannot
// overflow (max finite is ~1.79e308), so only tokens whose integer-digit
// count plus positive exponent bound exceeds that need an exact check;
// negative exponents only shrink the magnitude.
func numberMayOverflowFloat64(tok string) bool {
	i := 0
	if i < len(tok) && tok[i] == '-' {
		i++
	}
	intDigits := 0
	for i < len(tok) && '0' <= tok[i] && tok[i] <= '9' {
		i++
		intDigits++
	}
	if i < len(tok) && tok[i] == '.' {
		i++
		for i < len(tok) && '0' <= tok[i] && tok[i] <= '9' {
			i++
		}
	}
	exp := 0
	if i < len(tok) && (tok[i] == 'e' || tok[i] == 'E') {
		i++
		neg := false
		if i < len(tok) && (tok[i] == '+' || tok[i] == '-') {
			neg = tok[i] == '-'
			i++
		}
		for i < len(tok) && '0' <= tok[i] && tok[i] <= '9' {
			if exp <= 100000 {
				exp = exp*10 + int(tok[i]-'0')
			}
			i++
		}
		if neg {
			exp = 0
		}
	}
	return intDigits+exp > 308
}
