package backendplugin_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/stretchr/testify/require"
)

func TestRawResultPresence_ABIRejectsBeforeMapping(t *testing.T) {
	for _, raw := range []string{"", "null", "\"contents\"", "{}", "[]", "true"} {
		for _, spilled := range []bool{false, true} {
			result := &aipapi.ToolResultItem{CallID: "c", Output: raw, RawOutput: true}
			if spilled {
				result.OutputBlob, _ = blobfixture.New(t, raw)
				result.Output = ""
			}
			call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: result}}}
			for _, negotiated := range []bool{false, true} {
				inv := invocationFor(call)
				before := inv
				var err error
				if negotiated {
					err = backendplugin.ApplyCallWireMetadataWithNegotiation(&inv, call, nil, orderedItemNegotiation())
				} else {
					err = backendplugin.ApplyCallWireMetadata(&inv, call, nil)
				}
				require.ErrorIs(t, err, backendplugin.ErrUnsupportedPartKind)
				require.Equal(t, before, inv, "unsupported type must not partially map")
			}
			result.RawOutput = false
			inv := invocationFor(call)
			require.NoError(t, backendplugin.ApplyCallWireMetadata(&inv, call, nil), "existing ordinary text materialization remains supported")
			require.Equal(t, raw, *inv.Items[0].ToolResult.Output)
		}
	}
}
