package openairesponses

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func TestCanonicalArgumentsTextPreservesBareNull(t *testing.T) {
	if got := canonicalArgumentsText(jsoncodec.RawMessage("null")); got != "null" {
		t.Fatalf("bare null document must be preserved, got %q", got)
	}
	if got := canonicalArgumentsText(nil); got != "{}" {
		t.Fatalf("absent arguments keep the empty object, got %q", got)
	}
}
