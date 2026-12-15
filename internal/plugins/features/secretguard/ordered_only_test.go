package secretguard

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOrderedOnlyConsumer(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ordered"}}}}}
	got := walkLogicalFragments(call, newScanBudget(1024))
	if len(got) != 1 || got[0].Text != "ordered" {
		t.Fatalf("ordered fragment missed: %+v", got)
	}
	got[0].setText("redacted")
	if call.Items[0].Content[0].Text != "redacted" {
		t.Fatal("wrong mutation owner")
	}
}
