package host_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func TestHostOffersMajor2ToMajor2Peer(t *testing.T) {
	t.Parallel()
	capture := &hostOfferCapture{}
	pluginOffer := backendplugin.ProtocolOffer{
		Major: backendplugin.ProtocolMajorV2, Minor: backendplugin.ProtocolMinorHostBoundEconomicEvidenceV2,
		DisableTransportRetries: true,
		Features: []backendplugin.Feature{
			{Name: backendplugin.FeatureOrderedItems},
			{Name: backendplugin.FeatureAccountingEvidence},
			{Name: backendplugin.FeatureAccountingEvidenceV2},
			{Name: backendplugin.FeatureHostBoundEconomicEvidenceV2},
		},
	}
	sess, cleanup := dialNegotiationProbe(t, pluginOffer, capture)
	defer cleanup()

	major, _, _, _ := capture.snapshot()
	if major != backendplugin.ProtocolMajorV2 {
		t.Fatalf("host first offered major %d, want %d", major, backendplugin.ProtocolMajorV2)
	}
	neg := sess.Negotiation()
	if neg.Major() != backendplugin.ProtocolMajorV2 || neg.NegotiatedMajor != backendplugin.ProtocolMajorV2 {
		t.Fatalf("session negotiation major=%d negotiated=%d want %d", neg.Major(), neg.NegotiatedMajor, backendplugin.ProtocolMajorV2)
	}
}
