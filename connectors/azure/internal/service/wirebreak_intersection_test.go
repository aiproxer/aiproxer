// 2601-10 stage 10A RED pin (test-only): negotiation intersection against
// the real azure descriptor (requirement 4.2). At HEAD the descriptor
// offers minor 8 with no raw_tool_result_v1 feature, so the negotiated
// gate stays closed; the pin flips green in 10D when this descriptor
// rolls to minor 13 + FeatureRawToolResult.

package service

import (
	"context"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func TestWireBreak_DescriptorNegotiatesRawToolResult(t *testing.T) {
	t.Parallel()
	desc, err := New().Describe(context.Background())
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	pluginOffer := backendplugin.ProtocolOffer{
		Major: desc.ProtocolMajor, Minor: desc.ProtocolMinor, Features: desc.Features,
		DisableTransportRetries: true,
	}
	hostOffer := backendplugin.ProtocolOffer{
		Major: backendplugin.ProtocolMajorV2, Minor: 13, DisableTransportRetries: true, // 13 = ProtocolMinorRawToolResult post-10D
		Features: []backendplugin.Feature{
			{Name: backendplugin.FeatureOrderedItems},
			{Name: backendplugin.FeatureStreamingBlobs},
			{Name: backendplugin.FeatureCancellationHandshake},
			{Name: "raw_tool_result_v1"}, // post-10D: backendplugin.FeatureRawToolResult
		},
	}
	neg, err := backendplugin.Negotiate(hostOffer, pluginOffer)
	if err != nil {
		t.Fatalf("RED 10A/10D: negotiate host x azure descriptor: %v (neg=%+v)", err, neg)
	}
	if neg.NegotiatedMinor != 13 || !slices.Contains(neg.EnabledFeatures, "raw_tool_result_v1") {
		t.Fatalf("RED 10A/10D: host x azure descriptor negotiated minor=%d features=%v descriptorMinor=%d, want minor 13 with raw_tool_result_v1 enabled",
			neg.NegotiatedMinor, neg.EnabledFeatures, desc.ProtocolMinor)
	}
}
