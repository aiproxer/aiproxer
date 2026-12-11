package secretguard

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOrderedOnlyConsumer(t *testing.T) {
	call := &aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("legacy")}}}}
	if got := walkLogicalFragments(call, newScanBudget(1024)); len(got) != 0 {
		t.Fatalf("legacy fragments consumed: %+v", got)
	}
	call.Items = []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ordered"}}}}
	got := walkLogicalFragments(call, newScanBudget(1024))
	if len(got) != 1 || got[0].Text != "ordered" {
		t.Fatalf("ordered fragment missed: %+v", got)
	}
	got[0].setText("redacted")
	if call.Items[0].Content[0].Text != "redacted" || call.Messages[0].Parts[0].Text != "legacy" {
		t.Fatal("wrong mutation owner")
	}
}
