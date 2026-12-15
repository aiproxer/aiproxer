package backendplugin_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/stretchr/testify/require"
)

func rawNegotiation() backendplugin.Negotiation {
	return backendplugin.Negotiation{
		Compatible:      true,
		NegotiatedMajor: backendplugin.ProtocolMajorV2,
		PluginMajor:     backendplugin.ProtocolMajorV2,
		NegotiatedMinor: backendplugin.ProtocolMinorRawToolResult,
		EnabledFeatures: []string{
			backendplugin.FeatureOrderedItems,
			backendplugin.FeatureStreamingBlobs,
			backendplugin.FeatureRawToolResult,
		},
	}
}

func TestRawResultPresence_CarrierGatedByNegotiation(t *testing.T) {
	for _, raw := range []string{"", "null", "\"contents\"", "{}", "[]", "true"} {
		for _, spilled := range []bool{false, true} {
			result := &aipapi.ToolResultItem{CallID: "c", Output: raw, RawOutput: true}
			if spilled {
				result.OutputBlob, _ = blobfixture.New(t, raw)
				result.Output = ""
			}
			call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: result}}}

			// Negotiated: the raw_output carrier maps exact bytes and the flag.
			inv := invocationFor(call)
			require.NoError(t, backendplugin.ApplyCallWireMetadataWithNegotiation(&inv, call, nil, rawNegotiation()))
			require.True(t, inv.Items[0].ToolResult.RawOutput)
			require.NotNil(t, inv.Items[0].ToolResult.Output)
			require.Equal(t, raw, *inv.Items[0].ToolResult.Output)

			// Unnegotiated (no-negotiation helper and ordered-only negotiation):
			// typed refusal before any mapping, no partial map.
			for _, negotiated := range []bool{false, true} {
				inv := invocationFor(call)
				before := inv
				var err error
				if negotiated {
					err = backendplugin.ApplyCallWireMetadataWithNegotiation(&inv, call, nil, orderedItemNegotiation())
				} else {
					err = backendplugin.ApplyCallWireMetadata(&inv, call, nil)
				}
				require.ErrorIs(t, err, backendplugin.ErrRawOutputCarrierUnsupported)
				require.Equal(t, before, inv, "unsupported type must not partially map")
			}
			result.RawOutput = false
			inv = invocationFor(call)
			require.NoError(t, backendplugin.ApplyCallWireMetadata(&inv, call, nil), "existing ordinary text materialization remains supported")
			require.Equal(t, raw, *inv.Items[0].ToolResult.Output)
		}
	}
}
