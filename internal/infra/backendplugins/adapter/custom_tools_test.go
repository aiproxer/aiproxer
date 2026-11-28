package adapter_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/adapter"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/stretchr/testify/require"
)

func TestInvocationFromCallRejectsCustomToolsWithoutABICarrier(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		call aipapi.Call
	}{
		{"declaration", aipapi.Call{Tools: []aipapi.ToolDef{{Name: "echo", Custom: &aipapi.CustomToolFormat{}}}}},
		{"history", aipapi.Call{Items: []aipapi.Item{{
			Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{
				CallID: "call_1", Name: "echo", CustomTool: true, Arguments: json.RawMessage(`"hello"`),
			},
		}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invocation, err := adapter.InvocationFromCall(tc.call, routing.AttemptCandidate{}, backendplugin.Negotiation{})
			var reject *aipapi.RejectError
			require.ErrorAs(t, err, &reject)
			require.Equal(t, []aipapi.Capability{aipapi.CapabilityCustomTools}, reject.Missing)
			require.Empty(t, invocation.CanonicalModelID)
		})
	}
}
