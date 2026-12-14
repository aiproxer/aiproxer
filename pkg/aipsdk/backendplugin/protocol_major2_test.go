package backendplugin_test

import (
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func major2HostOffer() backendplugin.ProtocolOffer {
	return backendplugin.ProtocolOffer{
		Major: backendplugin.ProtocolMajorV2, Minor: backendplugin.ProtocolMinorStreamingBlobs,
		DisableTransportRetries: true,
		Features: []backendplugin.Feature{
			{Name: backendplugin.FeatureOrderedItems},
			{Name: backendplugin.FeatureStreamingBlobs},
			{Name: backendplugin.FeatureCancellationHandshake},
		},
	}
}

func major2PluginOffer() backendplugin.ProtocolOffer {
	return backendplugin.ProtocolOffer{
		Major: backendplugin.ProtocolMajorV2, Minor: backendplugin.ProtocolMinorCancellationHandshake,
		DisableTransportRetries: true,
		Features: []backendplugin.Feature{
			{Name: backendplugin.FeatureOrderedItems},
			{Name: backendplugin.FeatureCancellationHandshake},
		},
	}
}

func major1Offer() backendplugin.ProtocolOffer {
	return backendplugin.ProtocolOffer{
		Major: 1, Minor: backendplugin.ProtocolMinorCancellationHandshake,
		DisableTransportRetries: true,
		Features: []backendplugin.Feature{
			{Name: backendplugin.FeatureOrderedItems},
			{Name: backendplugin.FeatureCancellationHandshake},
		},
	}
}

func itemsLessInvocation() backendplugin.Invocation {
	text := "hello"
	return backendplugin.Invocation{
		RequestID: "r1", AttemptID: "a1", ALegID: "aleg", BLegID: "bleg",
		CanonicalModelID: "model-1",
		Instructions: []backendplugin.Message{{
			Role:  backendplugin.RoleSystem,
			Parts: []backendplugin.Part{{Kind: backendplugin.PartKindText, Text: &text}},
		}},
		Options: backendplugin.GenerationOptions{ResponseSchemaJSON: backendplugin.RawJSONAbsentValue()},
	}
}

func orderedMajorTestInvocation() backendplugin.Invocation {
	text := "hello"
	return backendplugin.Invocation{
		RequestID: "r1", AttemptID: "a1", ALegID: "aleg", BLegID: "bleg",
		CanonicalModelID: "model-1",
		Items: []backendplugin.InvocationItem{{
			Kind: "message", ID: "m1", Status: "completed", Role: backendplugin.RoleUser,
			Content: []backendplugin.InvocationContentPart{{Kind: backendplugin.PartKindText, Text: &text}},
		}},
		Options: backendplugin.GenerationOptions{ResponseSchemaJSON: backendplugin.RawJSONAbsentValue()},
	}
}

func TestNegotiate_Major2OrderedAccepted(t *testing.T) {
	t.Parallel()
	host, plugin := major2HostOffer(), major2PluginOffer()
	neg, err := backendplugin.Negotiate(host, plugin)
	if err != nil {
		t.Fatalf("negotiate v2+ordered: %v", err)
	}
	if !neg.Compatible || neg.Major() != backendplugin.ProtocolMajorV2 || neg.NegotiatedMajor != backendplugin.ProtocolMajorV2 {
		t.Fatalf("negotiation=%+v", neg)
	}
	if err := backendplugin.ValidateNegotiationResult(host, neg); err != nil {
		t.Fatalf("validate result v2: %v", err)
	}
	req := backendplugin.ConfigureRequest{
		InstanceID: "i1", FactoryKind: "fake", Negotiation: neg,
		RuntimePolicy: backendplugin.RuntimePolicy{DisableTransportRetries: true},
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("configure validate v2+ordered: %v", err)
	}
	inv := orderedMajorTestInvocation()
	if err := inv.Validate(); err != nil {
		t.Fatalf("validate v2 ordered invocation: %v", err)
	}
	call, err := backendplugin.CallFromInvocation(inv)
	if err != nil {
		t.Fatalf("call from v2 ordered invocation: %v", err)
	}
	if len(call.Items) != 1 || call.Items[0].ID != "m1" {
		t.Fatalf("call items=%#v", call.Items)
	}
}

func TestNegotiate_Major2LegacyOnlyRejectedPreConfigure(t *testing.T) {
	t.Parallel()
	host := major2HostOffer()
	legacyPlugin := backendplugin.ProtocolOffer{
		Major: backendplugin.ProtocolMajorV2, Minor: backendplugin.ProtocolMinorCancellationHandshake,
		DisableTransportRetries: true,
		Features:                []backendplugin.Feature{{Name: backendplugin.FeatureCancellationHandshake}},
	}
	neg, err := backendplugin.Negotiate(host, legacyPlugin)
	if !errors.Is(err, backendplugin.ErrMajor2OrderedItemsRequired) {
		t.Fatalf("negotiate v2 legacy-only plugin: err=%v neg=%+v", err, neg)
	}
	if neg.Compatible {
		t.Fatalf("v2 legacy-only negotiation must be incompatible: %+v", neg)
	}
	// A hand-built compatible v2 negotiation without ordered_items enabled is
	// rejected at the Configure gate, before any service Configure side effect.
	bad := backendplugin.Negotiation{
		Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2,
		PluginMajor:     backendplugin.ProtocolMajorV2,
		NegotiatedMinor: backendplugin.ProtocolMinorStreamingBlobs,
		EnabledFeatures: []string{backendplugin.FeatureStreamingBlobs},
	}
	req := backendplugin.ConfigureRequest{
		InstanceID: "i1", FactoryKind: "fake", Negotiation: bad,
		RuntimePolicy: backendplugin.RuntimePolicy{DisableTransportRetries: true},
	}
	if err := req.Validate(); !errors.Is(err, backendplugin.ErrMajor2OrderedItemsRequired) {
		t.Fatalf("configure validate v2 legacy-only: err=%v", err)
	}
	if err := backendplugin.ValidateNegotiationResult(host, bad); !errors.Is(err, backendplugin.ErrMajor2OrderedItemsRequired) {
		t.Fatalf("validate result v2 legacy-only: err=%v", err)
	}
	if err := itemsLessInvocation().Validate(); err == nil {
		t.Fatal("items-less invocation must be rejected")
	}
}

func TestNegotiate_Major1Rejected(t *testing.T) {
	t.Parallel()
	neg, err := backendplugin.Negotiate(major1Offer(), major1Offer())
	if !errors.Is(err, backendplugin.ErrIncompatibleMajor) {
		t.Fatalf("negotiate v1: err=%v neg=%+v", err, neg)
	}
	if neg.Compatible {
		t.Fatalf("major-1 negotiation must be incompatible: %+v", neg)
	}
	// Even an ordered-shaped invocation cannot rescue a major-1 negotiation:
	// the Configure gate rejects the unsupported major before any I/O.
	bad := backendplugin.Negotiation{
		Compatible: true, NegotiatedMajor: 1, PluginMajor: 1,
		NegotiatedMinor:  backendplugin.ProtocolMinorCancellationHandshake,
		EnabledFeatures:  []string{backendplugin.FeatureOrderedItems},
		TransportPolicy:  backendplugin.DefaultTransportPolicy(),
		PluginFeatures:   major1Offer().Features,
		NegotiationToken: "tok",
	}
	if err := backendplugin.MustNegotiateBeforeConfigure(bad); !errors.Is(err, backendplugin.ErrIncompatibleMajor) {
		t.Fatalf("configure gate v1: err=%v", err)
	}
}

func TestNegotiate_UnsupportedMajorRejected(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		host, plugin backendplugin.ProtocolOffer
	}{
		{"major3 both", backendplugin.ProtocolOffer{Major: 3, Minor: 12, DisableTransportRetries: true}, backendplugin.ProtocolOffer{Major: 3, Minor: 12, DisableTransportRetries: true}},
		{"host2 plugin1", major2HostOffer(), major1Offer()},
		{"host1 plugin2", major1Offer(), major2PluginOffer()},
		{"major0 both", backendplugin.ProtocolOffer{Major: 0, Minor: 12, DisableTransportRetries: true}, backendplugin.ProtocolOffer{Major: 0, Minor: 12, DisableTransportRetries: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			neg, err := backendplugin.Negotiate(tc.host, tc.plugin)
			if !errors.Is(err, backendplugin.ErrIncompatibleMajor) {
				t.Fatalf("err=%v neg=%+v", err, neg)
			}
			if neg.Compatible {
				t.Fatalf("must be incompatible: %+v", neg)
			}
		})
	}
	// Major 2 below the ordered-items minor floor cannot carry ordered wire.
	lowHost := major2HostOffer()
	lowHost.Minor = 1
	lowPlugin := major2PluginOffer()
	lowPlugin.Minor = 1
	if _, err := backendplugin.Negotiate(lowHost, lowPlugin); !errors.Is(err, backendplugin.ErrMajor2OrderedItemsRequired) {
		t.Fatalf("v2 minor1: err=%v", err)
	}
	unsupported := backendplugin.Negotiation{
		Compatible: true, NegotiatedMajor: 3, PluginMajor: 3, NegotiatedMinor: 12,
		EnabledFeatures: []string{backendplugin.FeatureOrderedItems},
	}
	if err := backendplugin.MustNegotiateBeforeConfigure(unsupported); !errors.Is(err, backendplugin.ErrIncompatibleMajor) {
		t.Fatalf("configure gate unsupported major: err=%v", err)
	}
}

func TestDescriptor_Major2RequiresOrderedDeclaration(t *testing.T) {
	t.Parallel()
	factory := []backendplugin.FactoryDescriptor{{
		Kind: "fake", CredentialMode: backendplugin.CredentialModeNone,
		AccessScope:    backendplugin.AccessScopeLocalOnly,
		ProcessSharing: backendplugin.ProcessSharingPerInstance,
	}}
	v2Good := backendplugin.PluginDescriptor{
		ProtocolMajor: backendplugin.ProtocolMajorV2, ProtocolMinor: backendplugin.ProtocolMinorStreamingBlobs,
		PluginID: "p", Version: "v", Factories: factory,
		Features: []backendplugin.Feature{{Name: backendplugin.FeatureOrderedItems}},
	}
	if err := v2Good.Validate(); err != nil {
		t.Fatalf("v2 descriptor with ordered: %v", err)
	}
	v2Bad := v2Good
	v2Bad.Features = nil
	err := v2Bad.Validate()
	if !errors.Is(err, backendplugin.ErrInvalidDescriptor) || !errors.Is(err, backendplugin.ErrMajor2OrderedItemsRequired) {
		t.Fatalf("v2 descriptor without ordered: err=%v", err)
	}
	v3 := v2Good
	v3.ProtocolMajor = 3
	if err := v3.Validate(); !errors.Is(err, backendplugin.ErrInvalidDescriptor) {
		t.Fatalf("v3 descriptor: err=%v", err)
	}
	v1 := v2Good
	v1.ProtocolMajor = 1
	v1.Features = nil
	if err := v1.Validate(); !errors.Is(err, backendplugin.ErrInvalidDescriptor) {
		t.Fatalf("v1 descriptor must be invalid after the wire break: err=%v", err)
	}
}
