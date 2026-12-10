package openresponses

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestEncodeItemRejectsTopLevelChatRefusalForm(t *testing.T) {
	for _, form := range []string{"omitted", "null", "text", "array"} {
		t.Run(form, func(t *testing.T) {
			var part aipapi.ContentPart
			require.NoError(t, json.Unmarshal([]byte(`{"kind":"refusal","refusal":"no","chat_refusal_content":"`+form+`"}`), &part))
			_, err := EncodeItem(aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{part}})
			require.ErrorIs(t, err, ErrEncodeFailed)
		})
	}
	wire, err := EncodeItem(aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartRefusal}}})
	require.NoError(t, err)
	require.Contains(t, string(wire.Content), `"refusal":""`)
	wire, err = EncodeItem(aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartRefusal, Refusal: "no"}}})
	require.NoError(t, err)
	require.JSONEq(t, `[{"type":"refusal","refusal":"no","text":""}]`, string(wire.Content))
}
