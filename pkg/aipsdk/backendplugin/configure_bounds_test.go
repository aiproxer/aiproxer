package backendplugin_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func TestConfigureRequest_ValidateStreamFrameFollowsSmallRequestCap(t *testing.T) {
	t.Parallel()

	req := backendplugin.ConfigureRequest{
		InstanceID:  "i1",
		FactoryKind: "stub",
		ConfigYAML:  []byte("k: v\n"),
		Negotiation: backendplugin.Negotiation{Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2, NegotiatedMinor: 0, EnabledFeatures: []string{backendplugin.FeatureOrderedItems}},
		RuntimePolicy: backendplugin.RuntimePolicy{
			DisableTransportRetries: true,
			// A request cap below the ABI stream-frame default must also lower
			// the frame ceiling instead of failing the transport-policy check.
			MaxRequestBytes: 128 << 10,
		},
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("small declared request cap rejected: %v", err)
	}
}

func TestConfigureRequestToProto_SmallRequestCapAcceptedByLegacyReceiver(t *testing.T) {
	t.Parallel()
	wire := backendplugin.ConfigureRequestToProto(backendplugin.ConfigureRequest{
		RuntimePolicy: backendplugin.RuntimePolicy{
			DisableTransportRetries: true,
			MaxRequestBytes:         128 << 10,
		},
	}).GetRuntimePolicy()
	if got := wire.GetMaxRequestBytes(); got != 128<<10 {
		t.Fatalf("wire message ceiling = %d, want 128 KiB", got)
	}
	legacyBounds := backendplugin.DefaultTransportPolicy()
	legacyBounds.MaxMessageBytes = wire.GetMaxRequestBytes()
	if explicit := wire.GetMaxStreamFrameBytes(); explicit != 0 {
		legacyBounds.MaxStreamFrameBytes = explicit
	}
	if err := legacyBounds.Validate(); err != nil {
		t.Fatalf("legacy receiver rejected wire bounds %+v: %v", legacyBounds, err)
	}
}
