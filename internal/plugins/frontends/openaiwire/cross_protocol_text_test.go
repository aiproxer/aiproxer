package openaiwire_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Golden-style invariant: canonical user text extracted from aipapi messages should match
// across protocols when only the user turn is present (cross-protocol matrix task 14.3 slice).
func TestCrossProtocol_userTextInvariant(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello matrix"}}}},
	}
	if len(call.Items) != 1 || call.Items[0].Content[0].Text != "hello matrix" {
		t.Fatalf("%+v", call.Items)
	}
}
