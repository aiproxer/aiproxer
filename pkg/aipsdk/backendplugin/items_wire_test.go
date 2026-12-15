package backendplugin_test

import (
	"strings"
	"testing"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func TestInvocation_ArgumentTextBoundaries(t *testing.T) {
	for _, text := range []string{"", " \t\r\n", "not JSON {", `"{\"path\":\"secret\"}"`, " null ", `{"x":"` + strings.Repeat("x", 262136) + `"}`} {
		call := aipapi.Call{Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("active")}}}, Items: []aipapi.Item{
			{ID: "call", Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "work", Arguments: text}},
			{ID: "result", Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c"}},
		}}
		inv := backendplugin.Invocation{RequestID: "req", AttemptID: "att", ALegID: "a", BLegID: "b", CanonicalModelID: "m"}
		require.NoError(t, backendplugin.ApplyCallWireMetadata(&inv, call, nil))
		wire, err := backendplugin.InvocationToProto(inv)
		require.NoError(t, err)
		data, err := proto.Marshal(wire)
		require.NoError(t, err)
		decoded := new(backendpluginv1.Invocation)
		require.NoError(t, proto.Unmarshal(data, decoded))
		restored, err := backendplugin.InvocationFromProto(decoded)
		require.NoError(t, err)
		got, err := backendplugin.CallFromInvocation(restored)
		require.NoError(t, err)
		require.Equal(t, text, got.Items[0].ToolCall.Arguments)
		require.Empty(t, got.Items[1].ToolResult.Name)
		require.NotNil(t, restored.Items[1].ToolResult.Output)
		require.Equal(t, "", *restored.Items[1].ToolResult.Output)

		inv.Items[0].ToolCall.Arguments = string([]byte{0xff})
		_, err = backendplugin.CallFromInvocation(inv)
		require.ErrorIs(t, err, backendplugin.ErrInvalidInvocation)
		rejected, err := backendplugin.InvocationToProto(inv)
		require.ErrorIs(t, err, backendplugin.ErrInvalidInvocation)
		require.Nil(t, rejected)
		decoded.Items[0].ToolCall.Arguments = string([]byte{0xff})
		_, err = backendplugin.InvocationFromProto(decoded)
		require.ErrorIs(t, err, backendplugin.ErrInvalidInvocation)
	}
}

func TestApplyOrderedItemWire_preservesJSONAndToolResultContentKinds(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind:   aipapi.ItemKindMessage,
			ID:     "msg-1",
			Status: aipapi.ItemStatusCompleted,
			Role:   aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartJSON, Text: `{"a":1}`},
				{Kind: aipapi.ContentPartToolResult, Text: "72F"},
			},
		}},
	}
	inv := backendplugin.Invocation{
		RequestID: "req", AttemptID: "att", ALegID: "a", BLegID: "b", CanonicalModelID: "m",
		Items: []backendplugin.InvocationItem{{Kind: string(aipapi.ItemKindMessage), ID: "m1", Status: string(aipapi.ItemStatusCompleted), Role: backendplugin.RoleUser, Content: []backendplugin.InvocationContentPart{{Kind: backendplugin.PartKindText, Text: new("x")}}}},
	}
	backendplugin.ApplyOrderedItemWire(&inv, call)
	if len(inv.Items) != 1 || len(inv.Items[0].Content) != 2 {
		t.Fatalf("items=%#v", inv.Items)
	}
	if inv.Items[0].Content[0].Kind != backendplugin.PartKindJSON {
		t.Fatalf("json kind=%q", inv.Items[0].Content[0].Kind)
	}
	if inv.Items[0].Content[1].Kind != backendplugin.PartKindToolResult {
		t.Fatalf("tool_result kind=%q", inv.Items[0].Content[1].Kind)
	}
}

func TestApplyOrderedItemWire_ExplicitEmptyFunctionOutput(t *testing.T) {
	call := aipapi.Call{Items: []aipapi.Item{
		{ID: "call", Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "read"}},
		{ID: "result", Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c", Name: "read"}},
	}}
	inv := backendplugin.Invocation{
		RequestID: "req", AttemptID: "att", ALegID: "a", BLegID: "b", CanonicalModelID: "m",
	}
	if err := backendplugin.ApplyCallWireMetadata(&inv, call, nil); err != nil {
		t.Fatal(err)
	}
	if len(inv.Items) != 2 || inv.Items[1].ToolResult == nil {
		t.Fatalf("call/result history changed: %+v", inv.Items)
	}
	result := inv.Items[1].ToolResult
	if result.Output == nil || *result.Output != "" || len(result.StructuredParts) != 0 {
		t.Fatalf("explicit empty result must remain a present empty string: %+v", result)
	}
	if _, err := backendplugin.InvocationToProto(inv); err != nil {
		t.Fatalf("empty result must survive connector serialization: %v", err)
	}
}

func TestApplyOrderedItemWire_ResultOutputUnion(t *testing.T) {
	for _, tc := range []struct {
		name       string
		result     aipapi.ToolResultItem
		wantOutput bool
	}{
		{"parts", aipapi.ToolResultItem{CallID: "c", Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}}}, false},
		{"custom", aipapi.ToolResultItem{CallID: "c", ProviderItemID: "custom"}, false},
		{"invalid mixed", aipapi.ToolResultItem{CallID: "c", Output: "x", Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "y"}}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var inv backendplugin.Invocation
			backendplugin.ApplyOrderedItemWire(&inv, aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &tc.result}}})
			if len(inv.Items) != 1 || inv.Items[0].ToolResult == nil {
				t.Fatal("missing result")
			}
			if (inv.Items[0].ToolResult.Output != nil) != tc.wantOutput {
				t.Fatalf("output union changed: %+v", inv.Items[0].ToolResult)
			}
		})
	}
}

func TestApplyOrderedItemWire_firstClassFields(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Invocation: aipapi.Invocation{
			Operation:    aipapi.OperationOpenResponsesCreate,
			DeliveryMode: aipapi.DeliveryModeStreaming,
		},
		Items: []aipapi.Item{{
			Kind:   aipapi.ItemKindMessage,
			ID:     "msg-1",
			Status: aipapi.ItemStatusCompleted,
			Role:   aipapi.RoleUser,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, Text: "hello"},
			},
		}},
	}
	inv := backendplugin.Invocation{
		RequestID: "req", AttemptID: "att", ALegID: "a", BLegID: "b", CanonicalModelID: "m",
		Items: []backendplugin.InvocationItem{{Kind: string(aipapi.ItemKindMessage), ID: "m1", Status: string(aipapi.ItemStatusCompleted), Role: backendplugin.RoleUser, Content: []backendplugin.InvocationContentPart{{Kind: backendplugin.PartKindText, Text: new("hello")}}}},
	}
	if err := backendplugin.ApplyCallWireMetadata(&inv, call, nil); err != nil {
		t.Fatal(err)
	}
	if len(inv.Items) == 0 {
		t.Fatal("expected item authority on invocation")
	}
	req, ok := backendplugin.ProtocolRequirementsFromInvocation(inv)
	if !ok || !containsCap(req.Capabilities, aipapi.CapabilityOrderedItems) {
		t.Fatalf("requirements=%#v ok=%v", req, ok)
	}
	if inv.Operation != string(aipapi.OperationOpenResponsesCreate) {
		t.Fatalf("operation=%q", inv.Operation)
	}
}

func TestInvocationToProto_roundTripsOrderedItems(t *testing.T) {
	t.Parallel()

	out := "72F"
	inv := backendplugin.Invocation{
		RequestID: "req", AttemptID: "att", ALegID: "a", BLegID: "b", CanonicalModelID: "m",
		Operation:    string(aipapi.OperationOpenResponsesCreate),
		DeliveryMode: string(aipapi.DeliveryModeStreaming),
		Items: []backendplugin.InvocationItem{
			{
				Kind: "tool_call", ID: "tc-1", Status: "completed",
				ToolCall: &backendplugin.InvocationToolCall{
					CallID: "c1", Name: "fn", Arguments: `{}`,
				},
			},
			{
				Kind: "tool_result", ID: "tr-1", Status: "completed",
				ToolResult: &backendplugin.InvocationToolResult{CallID: "c1", Name: "fn", Output: &out},
			},
		},
		ProtocolRequirements: backendplugin.ProtocolRequirements{
			Capabilities: []string{string(aipapi.CapabilityOrderedItems)},
		},
	}
	p, err := backendplugin.InvocationToProto(inv)
	if err != nil {
		t.Fatal(err)
	}
	back, err := backendplugin.InvocationFromProto(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(back.Items) != 2 || back.Items[1].ToolResult == nil {
		t.Fatalf("back=%#v", back)
	}
}
