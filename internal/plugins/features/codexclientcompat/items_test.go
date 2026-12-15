package codexclientcompat

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	corehooks "github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

const itemsHarnessText = "You are OpenCode, a tool-using harness. Use the tool execute carefully."

func itemsTextItem(role aipapi.Role, text string) aipapi.Item {
	return aipapi.Item{
		Kind: aipapi.ItemKindMessage, Role: role, Status: aipapi.ItemStatusCompleted,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
	}
}

func itemsFixture() []aipapi.Item {
	return []aipapi.Item{
		itemsTextItem(aipapi.RoleSystem, itemsHarnessText),
		itemsTextItem(aipapi.RoleUser, "run ls"),
		{Kind: aipapi.ItemKindToolCall, Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "bash", Arguments: `{"command":"ls"}`}},
		{Kind: aipapi.ItemKindToolResult, Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "c1", Name: "bash", Output: "file.txt"}},
		{Kind: aipapi.ItemKindToolResult, Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "orphan1", Name: "bash", Output: "stale output"}},
		itemsTextItem(aipapi.RoleUser, "thanks"),
	}
}

func itemText(item aipapi.Item) string {
	var parts []string
	for _, p := range item.Content {
		if p.Kind == aipapi.ContentPartText {
			parts = append(parts, p.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func runCompatHook(t *testing.T, call *aipapi.Call) {
	t.Helper()
	hook := NewRequestPartHook(Config{})
	if err := hook.HandleRequestParts(context.Background(), call, sdk.PartMeta{BackendID: targetBackendID}); err != nil {
		t.Fatalf("hook: %v", err)
	}
}

func TestApplyCompatItems_chatOriginAgentBridgeFilterAndOrphanRepair(t *testing.T) {
	t.Parallel()

	call := &aipapi.Call{
		Items: itemsFixture(), Tools: []aipapi.ToolDef{{Name: "bash"}},
		Extensions: map[string]json.RawMessage{extAgentKey: json.RawMessage(`"opencode/1.2.26"`)},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions},
	}
	runCompatHook(t, call)

	if err := call.Validate(); err != nil {
		t.Fatalf("converted call must validate: %v", err)
	}
	if len(call.Items) != 6 {
		t.Fatalf("items = %d, want 6 (harness dropped, bridge prepended, orphan converted in place): %#v", len(call.Items), call.Items)
	}
	if call.Items[0].Kind != aipapi.ItemKindMessage || call.Items[0].Role != aipapi.RoleSystem || !strings.Contains(itemText(call.Items[0]), openCodeBridgeMarker) {
		t.Fatalf("bridge item not leading: %#v", call.Items[0])
	}
	for i, item := range call.Items {
		if strings.Contains(itemText(item), itemsHarnessText) {
			t.Fatalf("harness text survived at items[%d]", i)
		}
	}
	converted := call.Items[4]
	if converted.Kind != aipapi.ItemKindMessage || converted.Role != aipapi.RoleSystem {
		t.Fatalf("orphan not converted in place at [4]: %#v", converted)
	}
	if got, want := itemText(converted), "Prior tool output (original tool call reference unavailable). call_id=orphan1.\nstale output"; got != want {
		t.Fatalf("converted text = %q, want %q", got, want)
	}
	if call.Items[3].Kind != aipapi.ItemKindToolResult || call.Items[3].ToolResult.CallID != "c1" {
		t.Fatalf("known result must be kept: %#v", call.Items[3])
	}
	instructions := joinInstructionText(call.Instructions)
	if !strings.HasPrefix(instructions, codexDefaultInstruction) || !strings.Contains(instructions, openCodeBridgeMarker) {
		t.Fatalf("instructions bridge missing: %q", instructions)
	}
}

func TestApplyCompatItems_chatOriginPromptAndFallbackSelection(t *testing.T) {
	t.Parallel()

	t.Run("prompt only", func(t *testing.T) {
		t.Parallel()
		call := &aipapi.Call{
			Items: itemsFixture(), Tools: []aipapi.ToolDef{{Name: "bash"}},
			Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions},
		}
		runCompatHook(t, call)
		if len(call.Items) == 0 || !strings.Contains(itemText(call.Items[0]), openCodeBridgeMarker) {
			t.Fatalf("prompt-matched bridge item missing: %#v", call.Items)
		}
		if err := call.Validate(); err != nil {
			t.Fatalf("validate: %v", err)
		}
	})

	t.Run("fallback structured transcript without tools", func(t *testing.T) {
		t.Parallel()
		call := &aipapi.Call{
			Items: []aipapi.Item{
				itemsTextItem(aipapi.RoleUser, "run ls"),
				{Kind: aipapi.ItemKindToolCall, Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "bash", Arguments: `{"command":"ls"}`}},
				{Kind: aipapi.ItemKindToolResult, Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "c1", Name: "bash", Output: "file.txt"}},
			},
			Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions},
		}
		runCompatHook(t, call)
		if len(call.Items) == 0 || !strings.Contains(itemText(call.Items[0]), openCodeBridgeMarker) {
			t.Fatalf("fallback bridge item missing: %#v", call.Items)
		}
		if err := call.Validate(); err != nil {
			t.Fatalf("validate: %v", err)
		}
	})
}

func TestApplyCompatItems_nonChatOriginsUnchanged(t *testing.T) {
	t.Parallel()

	for _, op := range []aipapi.Operation{aipapi.OperationOpenAIResponses, aipapi.OperationGeminiGenerateContent, ""} {
		t.Run(string(op), func(t *testing.T) {
			t.Parallel()
			call := &aipapi.Call{
				Items: itemsFixture(), Tools: []aipapi.ToolDef{{Name: "bash"}},
				Extensions: map[string]json.RawMessage{extAgentKey: json.RawMessage(`"opencode/1.2.26"`)},
				Invocation: aipapi.Invocation{Operation: op},
			}
			before := aipapi.CloneCall(*call)
			runCompatHook(t, call)

			if !reflect.DeepEqual(call.Items, before.Items) {
				t.Fatalf("items mutated for operation %q (gate must keep today's behavior): %#v", op, call.Items)
			}
			if len(call.Instructions) != 0 {
				t.Fatalf("instructions mutated for operation %q: %#v", op, call.Instructions)
			}
			if call.Items[4].Kind != aipapi.ItemKindToolResult {
				t.Fatalf("orphan repair must stay inert outside the gate: %#v", call.Items[4])
			}
		})
	}
}

func legacyRender(msgs []aipapi.Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		var b strings.Builder
		b.WriteString(string(m.Role))
		for _, p := range m.Parts {
			b.WriteString("|")
			b.WriteString(string(p.Kind))
			b.WriteString(":")
			b.WriteString(p.ToolCallID)
			b.WriteString("/")
			b.WriteString(p.ToolName)
			b.WriteString(":")
			b.WriteString(messageText(aipapi.Message{Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: p.Text}}}))
			if p.Kind == aipapi.PartToolResult {
				b.WriteString(p.Text)
			}
			if p.Kind == aipapi.PartJSON {
				b.WriteString(string(p.Content))
			}
		}
		out = append(out, b.String())
	}
	return out
}

func TestApplyCompatItems_chatOriginMatchesGroupedFixtureAfterAdaptation(t *testing.T) {
	t.Parallel()

	legacy := &aipapi.Call{
		Items: orderedFixtureItems([]aipapi.Message{
			{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart(itemsHarnessText)}},
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("run ls")}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, ToolCallID: "c1", ToolName: "bash", Content: json.RawMessage(`{"command":"ls"}`)}}},
			{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "c1", ToolName: "bash", Text: "file.txt"}}},
			{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "orphan1", ToolName: "bash", Text: "stale output"}}},
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("thanks")}},
		}),
		Tools: []aipapi.ToolDef{{Name: "bash"}},
		Extensions: map[string]json.RawMessage{
			extAgentKey: json.RawMessage(`"opencode/1.2.26"`),
		},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions},
	}
	runCompatHook(t, legacy)

	items := &aipapi.Call{
		Items: itemsFixture(), Tools: []aipapi.ToolDef{{Name: "bash"}},
		Extensions: map[string]json.RawMessage{
			extAgentKey: json.RawMessage(`"opencode/1.2.26"`),
		},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions},
	}
	runCompatHook(t, items)

	target := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityTools, aipapi.CapabilityStreaming), aipapi.ReasoningReplaySupport{})
	adapted, err := aipapi.AdaptCallForCandidate(*items, target)
	if err != nil {
		t.Fatalf("adapt items call to legacy: %v", err)
	}
	if got, want := legacyRender(adapted.Instructions), legacyRender(legacy.Instructions); !reflect.DeepEqual(got, want) {
		t.Fatalf("instructions after adaptation differ from legacy path:\n got %q\nwant %q", got, want)
	}
	view, err := aipapi.ProjectItemsToLegacyView(*items, target)
	if err != nil {
		t.Fatalf("project items call to legacy view: %v", err)
	}
	if got, want := legacyRender(view.Messages), legacyRender(fixtureMessages(legacy)); !reflect.DeepEqual(got, want) {
		t.Fatalf("messages after adaptation differ from legacy path:\n got %q\nwant %q", got, want)
	}
}

func enveloped(item aipapi.Item, group string, index, count int, origin aipapi.MessageOrigin, role aipapi.Role) aipapi.Item {
	item.MessageEnvelope = &aipapi.MessageEnvelope{GroupID: group, Index: index, Count: count, Origin: origin, Role: role}
	return item
}

func TestApplyCompatItems_envelopedGroups(t *testing.T) {
	t.Parallel()

	agent := map[string]json.RawMessage{extAgentKey: json.RawMessage(`"opencode/1.2.26"`)}

	t.Run("harness group dropped whole and bridge after instructions group", func(t *testing.T) {
		t.Parallel()
		call := &aipapi.Call{
			Items: []aipapi.Item{
				enveloped(itemsTextItem(aipapi.RoleSystem, "Base instructions"), "message-v1:ins", 0, 1, aipapi.MessageOriginInstructions, aipapi.RoleSystem),
				enveloped(itemsTextItem(aipapi.RoleSystem, itemsHarnessText+" part one "), "message-v1:sys", 0, 2, aipapi.MessageOriginMessages, aipapi.RoleSystem),
				enveloped(itemsTextItem(aipapi.RoleSystem, "tool execute part two"), "message-v1:sys", 1, 2, aipapi.MessageOriginMessages, aipapi.RoleSystem),
				enveloped(itemsTextItem(aipapi.RoleUser, "hello"), "message-v1:user", 0, 1, aipapi.MessageOriginMessages, aipapi.RoleUser),
			},
			Tools:      []aipapi.ToolDef{{Name: "bash"}},
			Extensions: agent,
			Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions},
		}
		runCompatHook(t, call)
		if err := call.Validate(); err != nil {
			t.Fatalf("validate: %v", err)
		}
		for _, item := range call.Items {
			if strings.Contains(itemText(item), "OpenCode, a tool-using harness") {
				t.Fatalf("harness fragment survived: %#v", item)
			}
		}
		if len(call.Items) != 3 || itemText(call.Items[0]) != "Base instructions" || !strings.Contains(itemText(call.Items[1]), openCodeBridgeMarker) {
			t.Fatalf("bridge must follow the instructions group: %#v", call.Items)
		}
	})

	t.Run("orphan in multi-fragment group strips sibling envelopes", func(t *testing.T) {
		t.Parallel()
		call := &aipapi.Call{
			Items: []aipapi.Item{
				enveloped(itemsTextItem(aipapi.RoleUser, "continue"), "message-v1:u", 0, 2, aipapi.MessageOriginMessages, aipapi.RoleUser),
				enveloped(aipapi.Item{
					Kind: aipapi.ItemKindToolResult, Status: aipapi.ItemStatusCompleted,
					ToolResult: &aipapi.ToolResultItem{CallID: "orphan9", Name: "bash", Output: "stale"},
				}, "message-v1:u", 1, 2, aipapi.MessageOriginMessages, aipapi.RoleUser),
			},
			Tools:      []aipapi.ToolDef{{Name: "bash"}},
			Extensions: agent,
			Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions},
		}
		runCompatHook(t, call)
		if err := call.Validate(); err != nil {
			t.Fatalf("validate: %v", err)
		}
		if call.Items[0].MessageEnvelope != nil {
			t.Fatalf("sibling envelope must be stripped with its group: %#v", call.Items[0].MessageEnvelope)
		}
		found := false
		for _, item := range call.Items {
			if strings.Contains(itemText(item), "call_id=orphan9.\nstale") {
				found = true
			}
		}
		if !found {
			t.Fatalf("converted orphan text missing: %#v", call.Items)
		}
	})
}

func TestConvertOrphanedToolResultItem_rendering(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		tr   *aipapi.ToolResultItem
		want string
	}{
		{
			name: "parts",
			tr:   &aipapi.ToolResultItem{CallID: "x", Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "one"}, {Kind: aipapi.ContentPartText, Text: "two"}}},
			want: "Prior tool output (original tool call reference unavailable). call_id=x.\nonetwo",
		},
		{
			name: "custom output",
			tr:   &aipapi.ToolResultItem{CallID: "x", CustomOutput: json.RawMessage(`{"a":1}`)},
			want: "Prior tool output (original tool call reference unavailable). call_id=x.\n{\"a\":1}",
		},
		{
			name: "empty id omits call reference",
			tr:   &aipapi.ToolResultItem{Output: "bare"},
			want: "Prior tool output (original tool call reference unavailable).\nbare",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := convertOrphanedToolResultItem(aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: tc.tr})
			if err != nil {
				t.Fatal(err)
			}
			if itemText(got) != tc.want {
				t.Fatalf("text = %q, want %q", itemText(got), tc.want)
			}
		})
	}
}

func TestDirectiveOwnership_itemsCompatReportsItemsPositions(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("Base instructions")}}},
		Items:        []aipapi.Item{itemsTextItem(aipapi.RoleUser, "hello")},
		Tools:        []aipapi.ToolDef{{Name: "Read"}},
		Extensions:   map[string]json.RawMessage{extUserAgentKey: json.RawMessage(`"@mariozechner/pi-coding-agent/0.55.3"`)},
		Invocation:   aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions},
	}
	state := conversationprojection.NewDirectiveState(call, true)
	ctx := conversationprojection.WithDirectiveState(policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{})), state)
	bus := corehooks.New(corehooks.Config{RequestPartHooks: []sdk.RequestPartHook{NewRequestPartHook(Config{})}})
	run := func() {
		t.Helper()
		if err := bus.RunRequestPartHooks(ctx, &call, sdk.PartMeta{BackendID: targetBackendID}); err != nil {
			t.Fatal(err)
		}
	}
	run()
	facts := state.Facts(call)
	if !facts.Complete || !facts.SourceMappingComplete || len(facts.Owned) != 2 {
		t.Fatalf("facts=%+v items=%#v", facts, call.Items)
	}
	positions := map[policydecision.DirectivePosition]bool{}
	for _, owned := range facts.Owned {
		positions[owned.Position] = true
	}
	if !positions[policydecision.DirectivePosition{Region: policydecision.DirectiveRegionInstructions, Index: 1}] ||
		!positions[policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: 0}] {
		t.Fatalf("wrong occurrence positions: %+v", facts)
	}
	run()
	again := state.Facts(call)
	if len(again.Owned) != 2 || !again.Complete || !again.SourceMappingComplete {
		t.Fatalf("reapplication facts=%+v", again)
	}
	for i := range again.Owned {
		if again.Owned[i] != facts.Owned[i] {
			t.Fatal("existing marker created a new identity")
		}
	}
}
