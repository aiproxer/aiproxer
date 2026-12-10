package backendplugin_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/stretchr/testify/require"
)

func TestInvocationRejectsTopLevelChatRefusalForm(t *testing.T) {
	for _, form := range []string{"omitted", "null", "text", "array"} {
		t.Run(form, func(t *testing.T) {
			var part aipapi.ContentPart
			require.NoError(t, json.Unmarshal([]byte(`{"kind":"refusal","refusal":"no","chat_refusal_content":"`+form+`"}`), &part))
			call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{part}}}}
			var inv backendplugin.Invocation
			err := backendplugin.ApplyCallWireMetadataWithNegotiation(&inv, call, nil, orderedItemNegotiation())
			require.ErrorIs(t, err, backendplugin.ErrUnsupportedPartKind)
			require.Empty(t, inv.Items, "must fail before lossy DTO mapping")
			require.ErrorIs(t, backendplugin.ApplyCallWireMetadata(&inv, call, nil), backendplugin.ErrUnsupportedPartKind)
			require.Empty(t, inv.Items)
		})
	}
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartRefusal, Refusal: "no"}}}}}
	var inv backendplugin.Invocation
	require.NoError(t, backendplugin.ApplyCallWireMetadataWithNegotiation(&inv, call, nil, orderedItemNegotiation()))
	require.Equal(t, "no", *inv.Items[0].Content[0].Refusal)
}
