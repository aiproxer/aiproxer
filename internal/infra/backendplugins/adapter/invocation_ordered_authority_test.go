package adapter_test

import (
	"context"
	"testing"

	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/adapter"
	testkit "github.com/aiproxer/aiproxer/internal/testkit/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func orderedNegotiation() backendplugin.Negotiation {
	return backendplugin.Negotiation{
		Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2,
		NegotiatedMinor: backendplugin.ProtocolMinorOrderedItems,
		EnabledFeatures: []string{backendplugin.FeatureOrderedItems},
	}
}

func orderedAuthorityCall() aipapi.Call {
	return aipapi.Call{
		ID:         "req-ordered",
		Session:    aipapi.SessionRef{ALegID: "aleg-1"},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIResponses},
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindMessage, ID: "msg-2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "again"}}},
		},
	}
}

// Characterization: an item-authority call maps to the ordered ABI fields.
func TestInvocationFromCall_OrderedAuthorityMapsItems(t *testing.T) {
	t.Parallel()
	inv, err := adapter.InvocationFromCall(orderedAuthorityCall(), testCand(), orderedNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.Items) != 2 {
		t.Fatalf("ordered wire lost: items=%d", len(inv.Items))
	}
}

// Characterization: the testkit fake counts ordered invocation items.
func TestProviderCounterCountCall_OrderedAuthorityCountsItems(t *testing.T) {
	t.Parallel()
	fake := &testkit.FakeService{Mode: testkit.ModeValid}
	neg := orderedNegotiation()
	inst, err := fake.Configure(context.Background(), backendplugin.ConfigureRequest{
		InstanceID: "count-ordered", FactoryKind: "fake",
		Negotiation:   neg,
		RuntimePolicy: backendplugin.RuntimePolicy{DisableTransportRetries: true, MaxPendingEvents: 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	profile, err := inst.Resolve(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	br := adapter.Build(inst, profile, adapter.Options{InstanceID: "count-ordered", Negotiation: neg})
	t.Cleanup(func() { _ = br.Cleanup() })

	res, err := br.Backend.ProviderCounter.CountCall(context.Background(), accountingapp.CountCallInput{
		Backend: "fake", Model: "fake-model", CallID: "req-ordered", Call: orderedAuthorityCall(),
	})
	if err != nil {
		t.Fatalf("CountCall: %v", err)
	}
	if res.InputTokens != 2 {
		t.Fatalf("InputTokens=%d want 2 (ordered items)", res.InputTokens)
	}
}
