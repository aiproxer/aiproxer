// Major-1 peers are rejected before Configure; the host offer negotiates
// raw tool results (2601-10 wire break).

package host_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin/host"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
)

const (
	wireMinorRawToolResult   = uint32(13)           // post-10D: backendplugin.ProtocolMinorRawToolResult
	wireFeatureRawToolResult = "raw_tool_result_v1" // post-10D: backendplugin.FeatureRawToolResult
)

type wireCountingService struct {
	configureCalls *atomic.Int32
}

func (s wireCountingService) Describe(context.Context) (backendplugin.PluginDescriptor, error) {
	return backendplugin.PluginDescriptor{
		ProtocolMajor: 1, ProtocolMinor: 8, // literals: major 1 is unsupported post-break
		PluginID: "red10a-major1-probe", Version: "v1",
		Features:  []backendplugin.Feature{{Name: backendplugin.FeatureOrderedItems}, {Name: backendplugin.FeatureCancellationHandshake}},
		Factories: []backendplugin.FactoryDescriptor{{Kind: "fake", StaticCapabilities: backendplugin.CapabilitySummary{Streaming: true}}},
	}, nil
}

func (s wireCountingService) Configure(context.Context, backendplugin.ConfigureRequest) (backendplugin.ConfiguredInstance, error) {
	s.configureCalls.Add(1)
	return negotiationProbeInstance{}, nil
}

func TestWireBreak_Major1PeerRejectedBeforeConfigure(t *testing.T) {
	t.Parallel()
	var configureCalls atomic.Int32
	pluginOffer := backendplugin.ProtocolOffer{
		Major: 1, Minor: 8, DisableTransportRetries: true, // major 1 / minor 8-class peer
		Features: []backendplugin.Feature{
			{Name: backendplugin.FeatureOrderedItems},
			{Name: backendplugin.FeatureCancellationHandshake},
		},
	}
	lis := bufconn.Listen(1 << 20)
	grpcServer := grpc.NewServer()
	backendpluginv1.RegisterBackendPluginServer(grpcServer,
		backendplugin.NewGRPCServer(pluginOffer, wireCountingService{configureCalls: &configureCalls}))
	go func() { _ = grpcServer.Serve(lis) }()
	defer grpcServer.Stop()
	defer func() { _ = lis.Close() }()

	conn, err := lis.Dial()
	if err != nil {
		t.Fatalf("dial red10a probe: %v", err)
	}
	defer func() { _ = conn.Close() }()

	sess, _, err := host.DialConfiguredSession(
		context.Background(), conn, "red10a-major1", "fake", nil,
		backendplugin.SecretBundle{}, backendplugin.RuntimePolicy{DisableTransportRetries: true},
	)
	if sess != nil {
		_ = sess.Close(context.Background())
	}
	if !errors.Is(err, backendplugin.ErrIncompatibleMajor) {
		t.Fatalf("major-1 peer must be rejected with ErrIncompatibleMajor before Configure, got err=%v configureCalls=%d",
			err, configureCalls.Load())
	}
	if got := configureCalls.Load(); got != 0 {
		t.Fatalf("Configure called %d times for rejected major-1 peer, want 0", got)
	}
}

func TestWireBreak_HostOfferNegotiatesRawToolResult(t *testing.T) {
	t.Parallel()
	capture := &hostOfferCapture{}
	pluginOffer := backendplugin.ProtocolOffer{
		Major: backendplugin.ProtocolMajorV2, Minor: wireMinorRawToolResult, DisableTransportRetries: true,
		Features: []backendplugin.Feature{
			{Name: backendplugin.FeatureOrderedItems},
			{Name: backendplugin.FeatureStreamingBlobs},
			{Name: wireFeatureRawToolResult},
		},
	}
	sess, cleanup := dialNegotiationProbe(t, pluginOffer, capture)
	defer cleanup()

	_, minor, features, _ := capture.snapshot()
	if minor != wireMinorRawToolResult {
		t.Fatalf("host offered minor %d, want %d (ProtocolMinorRawToolResult)", minor, wireMinorRawToolResult)
	}
	if !slices.Contains(features, wireFeatureRawToolResult) {
		t.Fatalf("host offer lacks feature %q: %v", wireFeatureRawToolResult, features)
	}
	neg := sess.Negotiation()
	if neg.NegotiatedMinor != wireMinorRawToolResult || !slices.Contains(neg.EnabledFeatures, wireFeatureRawToolResult) {
		t.Fatalf("negotiated minor=%d features=%v, want minor %d with %q enabled",
			neg.NegotiatedMinor, neg.EnabledFeatures, wireMinorRawToolResult, wireFeatureRawToolResult)
	}
}
