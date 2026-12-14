package backendplugin

import (
	"fmt"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// validateExactReasoningRawFields mirrors the canonical OpenResponses shape:
// summary and content are arrays when present, while encrypted_content may be
// absent, null, or any valid JSON value. The field path renders only on error.
func validateExactReasoningRawFields(summary, content, encrypted RawJSON, field invocationItemPath) error {
	for _, item := range []struct {
		name string
		raw  RawJSON
	}{{"summary", summary}, {"content", content}} {
		switch item.raw.State() {
		case RawJSONAbsent:
			continue
		case RawJSONNull:
			return fmt.Errorf("%w: %s.%s must be a JSON array, not null", ErrInvalidInvocation, field.String(), item.name)
		case RawJSONValue:
			if err := item.raw.Validate(DefaultMaxRawJSONBytes); err != nil {
				return err
			}
			var array []jsoncodec.RawMessage
			if err := jsoncodec.Unmarshal(item.raw.view(), &array); err != nil {
				return fmt.Errorf("%w: %s.%s must be a JSON array", ErrInvalidInvocation, field.String(), item.name)
			}
		}
	}
	return encrypted.Validate(DefaultMaxRawJSONBytes)
}
