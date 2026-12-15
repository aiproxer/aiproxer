package adapter_test

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/adapter"
	testkit "github.com/aiproxer/aiproxer/internal/testkit/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
)

// toolHistoryItemCall is the two-turn assistant-call/tool-result trajectory that a
// coding harness replays on its second turn, on the ordered item plane.
func toolHistoryItemCall() aipapi.Call {
	return aipapi.Call{
		ID: "req-1", Session: aipapi.SessionRef{ALegID: "aleg-1"},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIResponses},
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "msg-1", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "find the widget"}}},
			{Kind: aipapi.ItemKindToolCall, ID: "tc-1", ToolCall: &aipapi.ToolCallItem{CallID: "call_widget_1", Name: "widget_lookup", Arguments: `{"id":"w1"}`}},
			{Kind: aipapi.ItemKindToolResult, ID: "tr-1", ToolResult: &aipapi.ToolResultItem{CallID: "call_widget_1", Name: "widget_lookup", Output: "the widget is available"}},
			{Kind: aipapi.ItemKindMessage, ID: "msg-2", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "summarize it"}}},
		},
	}
}

// TestToolHistoryBridge_PreservesCallIdentityAndResultText proves the shared
// host/SDK bridge delivers both canonical tool-history carriers unchanged.
//
// The assertion runs on the reconstructed canonical call, so a mapper that
// acknowledges the request while dropping either carrier cannot pass.
func TestToolHistoryBridge_PreservesCallIdentityAndResultText(t *testing.T) {
	t.Parallel()
	inv, err := adapter.InvocationFromCall(toolHistoryItemCall(), testCand(), orderedNegotiation())
	if err != nil {
		t.Fatalf("canonical->ABI: %v", err)
	}
	wire, err := backendplugin.InvocationToProto(inv)
	if err != nil {
		t.Fatalf("ABI->proto: %v", err)
	}
	back, err := backendplugin.InvocationFromProto(wire)
	if err != nil {
		t.Fatalf("proto->ABI: %v", err)
	}
	out, err := backendplugin.CallFromInvocation(back)
	if err != nil {
		t.Fatalf("ABI->canonical: %v", err)
	}
	// The ordered ingress reconstructs the item authority directly; call
	// identity, arguments, correlation, and result text survive unchanged.
	if !out.HasItemAuthority() || len(out.Items) != 4 {
		t.Fatalf("round-trip items=%d, want 4 items under item authority", len(out.Items))
	}
	callItem := out.Items[1]
	if callItem.Kind != aipapi.ItemKindToolCall || callItem.ToolCall == nil || callItem.ToolCall.CallID != "call_widget_1" || callItem.ToolCall.Name != "widget_lookup" {
		t.Errorf("tool-call identity lost: %+v", callItem.ToolCall)
	}
	if callItem.ToolCall != nil && callItem.ToolCall.Arguments != `{"id":"w1"}` {
		t.Errorf("tool-call arguments changed: %s", callItem.ToolCall.Arguments)
	}
	resultItem := out.Items[2]
	if resultItem.Kind != aipapi.ItemKindToolResult || resultItem.ToolResult == nil || resultItem.ToolResult.CallID != "call_widget_1" || resultItem.ToolResult.Name != "widget_lookup" {
		t.Errorf("tool-result identity lost: %+v", resultItem.ToolResult)
	}
	if resultItem.ToolResult != nil && resultItem.ToolResult.Output != "the widget is available" {
		t.Errorf("tool-result text lost: %q", resultItem.ToolResult.Output)
	}
}

// TestToolHistoryBridge_PreservesCanonicalPartMatrix is the #1393 acceptance
// matrix. Each case asserts the complete reconstructed item list, so a
// carrier cannot disappear and a position or identity cannot drift while the
// targeted single-fixture proof still passes.
func TestToolHistoryBridge_PreservesCanonicalPartMatrix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		items []aipapi.Item
	}{
		{
			name: "text-only tool result",
			items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, ID: "msg-1", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "find the widget"}}},
				{Kind: aipapi.ItemKindToolCall, ID: "tc-1", ToolCall: &aipapi.ToolCallItem{CallID: "call_text", Name: "lookup", Arguments: `{"q":"widget"}`}},
				{Kind: aipapi.ItemKindToolResult, ID: "tr-1", ToolResult: &aipapi.ToolResultItem{CallID: "call_text", Name: "lookup", Output: "the widget is available"}},
			},
		},
		{
			name: "ordinary JSON without call identity",
			items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, ID: "msg-1", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "what is this"}}},
				{Kind: aipapi.ItemKindMessage, ID: "msg-2", Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, Text: `{"note":"not a tool call"}`}}},
			},
		},
		{
			name: "multiple calls with reverse-order interleaved results",
			items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, ID: "msg-1", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "inspect both widgets"}}},
				{Kind: aipapi.ItemKindToolCall, ID: "tc-1", ToolCall: &aipapi.ToolCallItem{CallID: "call_a", Name: "lookup", Arguments: `{"q":"a"}`}},
				{Kind: aipapi.ItemKindToolCall, ID: "tc-2", ToolCall: &aipapi.ToolCallItem{CallID: "call_b", Name: "lookup", Arguments: `{"q":"b"}`}},
				{Kind: aipapi.ItemKindToolResult, ID: "tr-1", ToolResult: &aipapi.ToolResultItem{CallID: "call_b", Name: "lookup", Output: "result b"}},
				{Kind: aipapi.ItemKindToolResult, ID: "tr-2", ToolResult: &aipapi.ToolResultItem{CallID: "call_a", Name: "lookup", Output: "result a"}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := toolHistoryItemCall()
			call.Items = tc.items
			if err := call.Validate(); err != nil {
				t.Fatalf("fixture is not canonical-valid: %v", err)
			}
			expected := aipapi.CloneCall(call)
			inv, err := adapter.InvocationFromCall(call, testCand(), orderedNegotiation())
			if err != nil {
				t.Fatalf("canonical->ABI: %v", err)
			}
			wire, err := backendplugin.InvocationToProto(inv)
			if err != nil {
				t.Fatalf("ABI->proto: %v", err)
			}
			back, err := backendplugin.InvocationFromProto(wire)
			if err != nil {
				t.Fatalf("proto->ABI: %v", err)
			}
			out, err := backendplugin.CallFromInvocation(back)
			if err != nil {
				t.Fatalf("ABI->canonical: %v", err)
			}
			if !out.HasItemAuthority() || !reflect.DeepEqual(out.Items, expected.Items) {
				t.Fatalf("reconstructed items drifted:\n got: %#v\nwant: %#v", out.Items, expected.Items)
			}
			gotInstructions := out.Instructions
			if gotInstructions == nil {
				gotInstructions = []aipapi.Message{}
			}
			wantInstructions := expected.Instructions
			if wantInstructions == nil {
				wantInstructions = []aipapi.Message{}
			}
			if !reflect.DeepEqual(gotInstructions, wantInstructions) {
				t.Fatalf("reconstructed instructions drifted:\n got: %#v\nwant: %#v", out.Instructions, expected.Instructions)
			}
		})
	}
}

// TestToolHistoryBridge_ReachesARealGRPCSession drives the same trajectory
// through a real gRPC plugin session and inspects the call the plugin
// reconstructed, so the proof covers the wire encoding too.
func TestToolHistoryBridge_ReachesARealGRPCSession(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	fake := &testkit.FakeService{Mode: testkit.ModeValid}
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	backendpluginv1.RegisterBackendPluginServer(gs, backendplugin.NewGRPCServer(backendplugin.ProtocolOffer{
		Major: backendplugin.ProtocolMajorV2, Minor: backendplugin.ProtocolMinorOrderedItems, DisableTransportRetries: true,
		Features: []backendplugin.Feature{{Name: backendplugin.FeatureOrderedItems}},
	}, fake))
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	conn, err := lis.Dial()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	sess, profile, err := adapter.DialConfiguredSession(
		ctx, conn, "tool-history", "fake", []byte("k: v\n"),
		backendplugin.SecretBundle{}, backendplugin.RuntimePolicy{DisableTransportRetries: true},
	)
	if err != nil {
		t.Fatalf("DialConfiguredSession: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = sess.Close(closeCtx)
	})
	br := adapter.Build(sess, profile, adapter.Options{InstanceID: "tool-history"})
	stream, err := br.Backend.Open(ctx, toolHistoryItemCall(), testCand())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	for {
		_, err := stream.Recv(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if fake.LastStartCall == nil {
		t.Fatal("the plugin reconstructed no call")
	}
	got := fake.LastStartCall
	if len(got.Items) != 4 {
		t.Fatalf("delivered items=%d, want 4", len(got.Items))
	}
	callItem := got.Items[1]
	if callItem.Kind != aipapi.ItemKindToolCall || callItem.ToolCall == nil || callItem.ToolCall.CallID != "call_widget_1" || callItem.ToolCall.Name != "widget_lookup" {
		t.Errorf("delivered tool-call identity lost: %+v", callItem.ToolCall)
	}
	if callItem.ToolCall != nil && callItem.ToolCall.Arguments != `{"id":"w1"}` {
		t.Errorf("delivered tool-call arguments changed: %s", callItem.ToolCall.Arguments)
	}
	resultItem := got.Items[2]
	if resultItem.Kind != aipapi.ItemKindToolResult || resultItem.ToolResult == nil || resultItem.ToolResult.CallID != "call_widget_1" || resultItem.ToolResult.Name != "widget_lookup" {
		t.Errorf("delivered tool-result identity lost: %+v", resultItem.ToolResult)
	}
	if resultItem.ToolResult != nil && resultItem.ToolResult.Output != "the widget is available" {
		t.Errorf("delivered tool-result text lost: %q", resultItem.ToolResult.Output)
	}
}

// TestToolHistoryBridge_OversizedToolResultRejectedBeforeExecute proves the
// preserved text is checked against the executable transport bound before the
// plugin sees an Execute call. Canonical admission and the ABI ceiling are
// distinct, so this rejection must be deterministic and upstream-free.
func TestToolHistoryBridge_OversizedToolResultRejectedBeforeExecute(t *testing.T) {
	t.Parallel()
	fake := &testkit.FakeService{Mode: testkit.ModeValid}
	inst, err := fake.Configure(context.Background(), backendplugin.ConfigureRequest{
		InstanceID: "tool-history-oversized", FactoryKind: "fake",
		Negotiation:   backendplugin.Negotiation{Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2, NegotiatedMinor: backendplugin.ProtocolMinorOrderedItems, EnabledFeatures: []string{backendplugin.FeatureOrderedItems}},
		RuntimePolicy: backendplugin.RuntimePolicy{DisableTransportRetries: true, MaxPendingEvents: 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	profile, err := inst.Resolve(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	br := adapter.Build(inst, profile, adapter.Options{InstanceID: "tool-history-oversized"})
	t.Cleanup(func() { _ = br.Cleanup() })
	call := aipapi.Call{
		ID: "req-1", Session: aipapi.SessionRef{ALegID: "aleg-1"},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIResponses},
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "msg-1", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindToolCall, ID: "tc-1", ToolCall: &aipapi.ToolCallItem{CallID: "call_oversized", Name: "lookup", Arguments: `{"id":"w1"}`}},
			{Kind: aipapi.ItemKindToolResult, ID: "tr-1", ToolResult: &aipapi.ToolResultItem{CallID: "call_oversized", Name: "lookup", Output: strings.Repeat("x", int(backendplugin.DefaultMaxMessageBytes)+1)}},
		},
	}
	stream, err := br.Backend.Open(context.Background(), call, testCand())
	if err == nil {
		_ = stream.Close()
		t.Fatal("an over-ceiling tool-result text must be refused before Execute")
	}
	if fake.ExecuteCount.Load() != 0 {
		t.Fatalf("ExecuteCount=%d, want zero upstream visibility", fake.ExecuteCount.Load())
	}
}
