package reasoningpreservation

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestItemLegacyPartsRetainsRefusalForm(t *testing.T) {
	var part aipapi.ContentPart
	if err := json.Unmarshal([]byte(`{"kind":"refusal","refusal":"","chat_refusal_content":"null"}`), &part); err != nil {
		t.Fatal(err)
	}
	parts, err := itemLegacyParts(aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{part}})
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 || parts[0].Kind != aipapi.PartRefusal || parts[0].Text != "" || parts[0].ChatRefusalContent != aipapi.ChatRefusalContentNull {
		t.Fatalf("derived legacy view lost refusal presence/form: %+v", parts)
	}
}
