package backendplugin_test

import (
	"context"
	"errors"
	"testing"

	fakebp "github.com/aiproxer/aiproxer/internal/testkit/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func major2FakeNegotiation() backendplugin.Negotiation {
	return backendplugin.Negotiation{
		Compatible:      true,
		NegotiatedMajor: backendplugin.ProtocolMajorV2,
		PluginMajor:     backendplugin.ProtocolMajorV2,
		NegotiatedMinor: backendplugin.ProtocolMinorStreamingBlobs,
		EnabledFeatures: []string{
			backendplugin.FeatureOrderedItems,
			backendplugin.FeatureCancellationHandshake,
			backendplugin.FeatureStreamingBlobs,
		},
	}
}

func itemsLessInvocation() backendplugin.Invocation {
	text := "hello"
	return backendplugin.Invocation{
		RequestID: "r1", AttemptID: "a1", ALegID: "aleg", BLegID: "bleg",
		CanonicalModelID: "fake-model",
		Instructions: []backendplugin.Message{{
			Role:  backendplugin.RoleUser,
			Parts: []backendplugin.Part{{Kind: backendplugin.PartKindText, Text: &text}},
		}},
		Options: backendplugin.GenerationOptions{ResponseSchemaJSON: backendplugin.RawJSONAbsentValue()},
	}
}

func TestFakeDescribe_Major2(t *testing.T) {
	t.Parallel()
	svc := &fakebp.FakeService{Mode: fakebp.ModeValid}
	desc, err := svc.Describe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if desc.ProtocolMajor != backendplugin.ProtocolMajorV2 {
		t.Fatalf("fake major=%d want %d", desc.ProtocolMajor, backendplugin.ProtocolMajorV2)
	}
	if err := desc.Validate(); err != nil {
		t.Fatalf("fake descriptor validate: %v", err)
	}
}

func TestFakeConfigure_Major2LegacyOnlyRejectedPreConfigure(t *testing.T) {
	t.Parallel()
	svc := &fakebp.FakeService{Mode: fakebp.ModeValid}
	bad := major2FakeNegotiation()
	bad.EnabledFeatures = []string{backendplugin.FeatureStreamingBlobs}
	inst, err := svc.Configure(context.Background(), backendplugin.ConfigureRequest{
		InstanceID: "inst", FactoryKind: "fake", Negotiation: bad,
		RuntimePolicy: backendplugin.RuntimePolicy{DisableTransportRetries: true},
	})
	if inst != nil {
		t.Fatalf("legacy-only v2 configure must create no instance: %#v", inst)
	}
	if !errors.Is(err, backendplugin.ErrMajor2OrderedItemsRequired) {
		t.Fatalf("configure err=%v", err)
	}
}

func TestFakeExecute_Major2ItemsLessRejectedBeforeAccepted(t *testing.T) {
	t.Parallel()
	svc := &fakebp.FakeService{Mode: fakebp.ModeValid}
	inst, err := svc.Configure(context.Background(), backendplugin.ConfigureRequest{
		InstanceID: "inst", FactoryKind: "fake", Negotiation: major2FakeNegotiation(),
		RuntimePolicy: backendplugin.RuntimePolicy{DisableTransportRetries: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	stream := &memExecuteStream{ctx: context.Background(), start: itemsLessInvocation()}
	if err := inst.Execute(stream); !errors.Is(err, backendplugin.ErrInvalidInvocation) {
		t.Fatalf("execute v2 items-less: err=%v", err)
	}
	if len(stream.frames) != 0 {
		t.Fatalf("no frame (not even ACCEPTED) may be sent before rejection: %#v", stream.frames)
	}
	if svc.ExecuteCount.Load() != 0 {
		t.Fatalf("upstream execute count=%d want 0", svc.ExecuteCount.Load())
	}
}

func TestFakeConfigure_Major1RejectedPreConfigure(t *testing.T) {
	t.Parallel()
	svc := &fakebp.FakeService{Mode: fakebp.ModeValid}
	neg := backendplugin.Negotiation{
		Compatible: true, NegotiatedMajor: 1,
		PluginMajor:     1,
		NegotiatedMinor: backendplugin.ProtocolMinorCancellationHandshake,
		EnabledFeatures: []string{backendplugin.FeatureOrderedItems},
	}
	inst, err := svc.Configure(context.Background(), backendplugin.ConfigureRequest{
		InstanceID: "inst", FactoryKind: "fake", Negotiation: neg,
		RuntimePolicy: backendplugin.RuntimePolicy{DisableTransportRetries: true},
	})
	if inst != nil {
		t.Fatalf("major-1 configure must create no instance: %#v", inst)
	}
	if !errors.Is(err, backendplugin.ErrIncompatibleMajor) {
		t.Fatalf("configure err=%v", err)
	}
	if svc.ExecuteCount.Load() != 0 {
		t.Fatalf("upstream execute count=%d want 0", svc.ExecuteCount.Load())
	}
}
