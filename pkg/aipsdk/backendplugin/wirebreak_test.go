// RawOutput carrier contract: negotiated raw tool results round-trip and
// unnegotiated use is refused (2601-10 wire break).

package backendplugin_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/stretchr/testify/require"
)

const (
	wireMinorRawToolResult    = uint32(13)                       // post-10D: backendplugin.ProtocolMinorRawToolResult
	wireFeatureRawToolResult  = "raw_tool_result_v1"             // post-10D: backendplugin.FeatureRawToolResult
	wireErrCarrierUnsupported = "ErrRawOutputCarrierUnsupported" // post-10D typed sentinel name
)

func wireRawNegotiation(minor uint32, features []string) backendplugin.Negotiation {
	return backendplugin.Negotiation{
		Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2,
		NegotiatedMinor: minor, EnabledFeatures: features,
	}
}

func wireBaseInvocation() backendplugin.Invocation {
	return backendplugin.Invocation{
		RequestID: "req10a", AttemptID: "att10a", ALegID: "a", BLegID: "b", CanonicalModelID: "m",
	}
}

func wireRawCall(t *testing.T, raw string, spilled bool) aipapi.Call {
	t.Helper()
	result := &aipapi.ToolResultItem{CallID: "c", Name: "lookup", Output: raw, RawOutput: true}
	if spilled {
		blob, cleanup := blobfixture.New(t, raw)
		t.Cleanup(cleanup)
		result.OutputBlob = blob
		result.Output = ""
	}
	call := aipapi.Call{Items: []aipapi.Item{
		{
			Kind: aipapi.ItemKindToolCall, ID: "call-1", Status: aipapi.ItemStatusCompleted,
			ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "lookup", Arguments: `{"q":"x"}`},
		},
		{Kind: aipapi.ItemKindToolResult, ID: "result-1", Status: aipapi.ItemStatusCompleted, ToolResult: result},
	}}
	require.NoError(t, call.Validate(), "fixture call must be canonically valid at HEAD and post-break")
	return call
}

func TestWireBreak_RawOutputUnnegotiatedTypedRefusal(t *testing.T) {
	t.Parallel()
	neg := wireRawNegotiation(backendplugin.ProtocolMinorStreamingBlobs,
		[]string{backendplugin.FeatureOrderedItems, backendplugin.FeatureStreamingBlobs})
	for _, raw := range []string{"", "null", "\"contents\"", "{}", "[]", "true"} {
		for _, spilled := range []bool{false, true} {
			call := wireRawCall(t, raw, spilled)
			inv := wireBaseInvocation()
			before := inv
			err := backendplugin.ApplyCallWireMetadataWithNegotiation(&inv, call, nil, neg)
			require.Error(t, err, "raw=%q spilled=%v", raw, spilled)
			require.ErrorIs(t, err, backendplugin.ErrRawOutputCarrierUnsupported,
				"unnegotiated raw output must fail with typed carrier error: %v", err)
			require.False(t, errors.Is(err, backendplugin.ErrUnsupportedPartKind),
				"unnegotiated raw output must not fail with ErrUnsupportedPartKind chain: %v", err)
			require.Contains(t, strings.ToLower(err.Error()), "raw", "raw=%q spilled=%v", raw, spilled)
			require.Equal(t, before, inv, "no partial mapping on refusal, raw=%q spilled=%v", raw, spilled)
		}
	}
}

func TestWireBreak_RawOutputNegotiatedRoundTrip(t *testing.T) {
	t.Parallel()
	// Fixture sanity (green at HEAD): a correlated toolcall+result call validates.
	_ = wireRawCall(t, "{}", false)

	dtoField, ok := reflect.TypeFor[backendplugin.InvocationToolResult]().FieldByName("RawOutput")
	if !ok {
		t.Fatalf("InvocationToolResult.RawOutput carrier field missing at HEAD (proto field 5 + DTO field land in 10D)")
	}
	_ = dtoField
	neg := wireRawNegotiation(wireMinorRawToolResult,
		[]string{backendplugin.FeatureOrderedItems, backendplugin.FeatureStreamingBlobs, wireFeatureRawToolResult})
	for _, raw := range []string{"", "null", "\"contents\"", "{}", "[]", "true"} {
		for _, spilled := range []bool{false, true} {
			call := wireRawCall(t, raw, spilled)
			inv := wireBaseInvocation()
			require.NoError(t, backendplugin.ApplyCallWireMetadataWithNegotiation(&inv, call, nil, neg),
				"negotiated raw output must map, raw=%q spilled=%v", raw, spilled)
			var dtoResult *backendplugin.InvocationToolResult
			for i := range inv.Items {
				if inv.Items[i].ToolResult != nil {
					dtoResult = inv.Items[i].ToolResult
				}
			}
			require.NotNil(t, dtoResult, "raw=%q spilled=%v", raw, spilled)
			fv := reflect.ValueOf(dtoResult).Elem().FieldByName("RawOutput")
			require.True(t, fv.IsValid() && fv.Bool(), "DTO RawOutput must be set when negotiated, raw=%q spilled=%v", raw, spilled)
			require.NotNil(t, dtoResult.Output, "raw=%q spilled=%v", raw, spilled)
			require.Equal(t, raw, *dtoResult.Output, "exact bytes preserved, raw=%q spilled=%v", raw, spilled)

			restored, err := backendplugin.CallFromInvocation(inv)
			require.NoError(t, err, "carrier DTO must map back, raw=%q spilled=%v", raw, spilled)
			var restoredResult *aipapi.ToolResultItem
			for i := range restored.Items {
				if restored.Items[i].ToolResult != nil {
					restoredResult = restored.Items[i].ToolResult
				}
			}
			require.NotNil(t, restoredResult, "raw=%q spilled=%v", raw, spilled)
			require.True(t, restoredResult.RawOutput, "aipapi RawOutput restored, raw=%q spilled=%v", raw, spilled)
			require.Equal(t, raw, restoredResult.Output, "exact bytes round-tripped, raw=%q spilled=%v", raw, spilled)
		}
	}
}

func TestWireBreak_RawOutputProtoCarrierField(t *testing.T) {
	t.Parallel()
	if _, ok := reflect.TypeFor[backendpluginv1.InvocationToolResult]().FieldByName("RawOutput"); !ok {
		t.Fatalf("proto InvocationToolResult.raw_output (field 5) missing at HEAD")
	}
}
