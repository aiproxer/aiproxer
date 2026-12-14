// 2601-10 stage 10A RED pins (test-only): negotiation intersection against
// the testkit fake (requirement 4.2). At HEAD both the fake descriptor
// (minor 8-class) and its hand-built Negotiation() lack minor 13 /
// raw_tool_result_v1, so RawToolResultNegotiated is false for the fake;
// both flip green in 10D with the fake.go rollout.

package backendplugin

import (
	"context"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func red10AHostOffer() backendplugin.ProtocolOffer {
	return backendplugin.ProtocolOffer{
		Major: backendplugin.ProtocolMajorV2, Minor: 13, DisableTransportRetries: true, // 13 = ProtocolMinorRawToolResult post-10D
		Features: []backendplugin.Feature{
			{Name: backendplugin.FeatureOrderedItems},
			{Name: backendplugin.FeatureStreamingBlobs},
			{Name: "raw_tool_result_v1"}, // post-10D: backendplugin.FeatureRawToolResult
		},
	}
}

func TestWireBreak_FakeHandBuiltNegotiationOffersRawToolResult(t *testing.T) {
	t.Parallel()
	neg := (&fakeInstance{}).Negotiation()
	if !neg.Compatible || neg.NegotiatedMinor != 13 || !slices.Contains(neg.EnabledFeatures, "raw_tool_result_v1") {
		t.Fatalf("RED 10A/10D: fake Negotiation() = compatible=%v minor=%d features=%v, want compatible minor 13 with raw_tool_result_v1",
			neg.Compatible, neg.NegotiatedMinor, neg.EnabledFeatures)
	}
}

func TestWireBreak_FakeDescriptorIntersectionNegotiatesRawToolResult(t *testing.T) {
	t.Parallel()
	desc, err := (&FakeService{Mode: ModeValid}).Describe(context.Background())
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	pluginOffer := backendplugin.ProtocolOffer{
		Major: desc.ProtocolMajor, Minor: desc.ProtocolMinor, Features: desc.Features,
		DisableTransportRetries: true,
	}
	neg, err := backendplugin.Negotiate(red10AHostOffer(), pluginOffer)
	if err != nil {
		t.Fatalf("RED 10A/10D: negotiate host x fake descriptor: %v (neg=%+v)", err, neg)
	}
	if neg.NegotiatedMinor != 13 || !slices.Contains(neg.EnabledFeatures, "raw_tool_result_v1") {
		t.Fatalf("RED 10A/10D: host x fake descriptor negotiated minor=%d features=%v descriptorMinor=%d, want minor 13 with raw_tool_result_v1 enabled",
			neg.NegotiatedMinor, neg.EnabledFeatures, desc.ProtocolMinor)
	}
}
