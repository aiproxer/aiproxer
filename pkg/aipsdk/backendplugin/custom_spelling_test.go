package backendplugin_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/stretchr/testify/require"
)

func TestCustomSpelling_UnsupportedABIIsExplicit(t *testing.T) {
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "work", CustomTool: true, Arguments: "a", CustomArgumentJSON: `"\u0061"`}}}}
	for _, negotiated := range []bool{false, true} {
		inv := backendplugin.Invocation{RequestID: "r", AttemptID: "att", ALegID: "a", BLegID: "b", CanonicalModelID: "m"}
		var err error
		if negotiated {
			err = backendplugin.ApplyCallWireMetadataWithNegotiation(&inv, call, nil, orderedItemNegotiation())
		} else {
			err = backendplugin.ApplyCallWireMetadata(&inv, call, nil)
		}
		require.ErrorIs(t, err, backendplugin.ErrUnsupportedPartKind)
		require.Empty(t, inv.Items, "no partially translated payload may escape")
	}
}
