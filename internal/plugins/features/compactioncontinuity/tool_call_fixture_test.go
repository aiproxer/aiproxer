package compactioncontinuity

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity/carriers"
	"github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity/source"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestCarrierRecognizer_ParsesActualArgumentDocument(t *testing.T) {
	const document = `{"plan":[{"step":"inspect","status":"in_progress"}]}`
	quoted, err := json.Marshal(document)
	require.NoError(t, err)
	for _, text := range []string{string(quoted), "opaque {", "", " \t\r\n"} {
		item := aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "update_plan", Arguments: text}}
		_, matched := (carrierRecognizer{}).Recognize(item)
		require.False(t, matched, "non-object argument text is not an update_plan document")
		_, matched, err := extractCarrierUpdate(source.StructuredCarrier{Type: carriers.CodexUpdatePlanV1, Version: 1, Payload: text})
		require.True(t, err != nil || !matched, "stored text must not be reinterpreted as an object")
	}
	item := aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "update_plan", Arguments: document}}
	carrier, matched := (carrierRecognizer{}).Recognize(item)
	require.True(t, matched)
	require.Equal(t, document, carrier.Payload)
	_, matched, err = extractCarrierUpdate(carrier)
	require.NoError(t, err)
	require.True(t, matched)
}

func toolCallFixture(callID, name string, arguments []byte) *aipapi.ToolCallItem {
	return &aipapi.ToolCallItem{CallID: callID, Name: name, Arguments: string(arguments)}
}
