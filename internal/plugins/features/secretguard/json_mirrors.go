package secretguard

import (
	"errors"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// validateJSONMirrors admits only mirrors of the authoritative Text payload.
// Ignore whitespace but preserve key order, duplicates and escapes: decoding to
// a map could hide a secret-bearing duplicate key in an inconsistent mirror.
// This is a guard-boundary check, not scanning unrelated annotation metadata.
func validateJSONMirrors(call *aipapi.Call) error {
	if !call.HasItemAuthority() {
		return nil
	}
	for _, item := range call.Items {
		var parts []aipapi.ContentPart
		switch item.Kind {
		case aipapi.ItemKindMessage:
			if item.Role != aipapi.RoleUser && item.Role != aipapi.RoleTool {
				continue
			}
			parts = item.Content
		case aipapi.ItemKindToolResult:
			if item.ToolResult != nil {
				parts = item.ToolResult.Parts
			}
		}
		for _, part := range parts {
			if part.Kind != aipapi.ContentPartJSON || part.Annotation == nil || part.Annotation.Type != "json_content" {
				continue
			}
			// Spilled text is validated only after scan-budget admission.
			if part.TextBlob == nil {
				if err := validateJSONMirror(part.Text, part.Annotation.Data); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func validateJSONMirror[T ~string | ~[]byte](raw T, annotation []byte) error {
	if !jsoncodec.Valid([]byte(raw)) || !jsoncodec.Valid(annotation) || !matchesJSONMirror(raw, annotation) {
		return errors.New("secretguard: inconsistent JSON content mirror")
	}
	return nil
}

// The inputs are validated JSON. Compare their literal spellings while
// skipping only whitespace outside strings.
func matchesJSONMirror[T ~string | ~[]byte](raw T, annotation []byte) bool {
	inString, escaped := false, false
	skipSpace := func(b byte) bool { return !inString && (b == ' ' || b == '\r' || b == '\n' || b == '\t') }
	j := 0
	for i := range len(raw) {
		b := raw[i]
		if skipSpace(b) {
			continue
		}
		for j < len(annotation) && skipSpace(annotation[j]) {
			j++
		}
		if j == len(annotation) || b != annotation[j] {
			return false
		}
		j++
		switch {
		case escaped:
			escaped = false
		case inString && b == '\\':
			escaped = true
		case b == '"':
			inString = !inString
		}
	}
	for j < len(annotation) && skipSpace(annotation[j]) {
		j++
	}
	return j == len(annotation)
}
