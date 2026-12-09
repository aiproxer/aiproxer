package codex

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestNativeHistoryBuilder_PreservesExactReasoningActionTrajectories(t *testing.T) {
	t.Parallel()
	call := nativeHistoryTrajectoryCall(nil)

	history, err := buildNativeHistory(call)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(history.Items), 6; got != want {
		t.Fatalf("history items = %d, want %d", got, want)
	}
	if got := nativeHistoryItemJSON(history.Items[1]); got != `{"id":"r1","type":"reasoning","summary":[],"encrypted_content":"opaque-r1","status":"completed"}` {
		t.Fatalf("reasoning envelope = %s", got)
	}
	if got := nativeHistoryItemJSON(history.Items[2]); !strings.Contains(got, `"call_id":"call-1"`) || !strings.Contains(got, `"name":"lookup"`) {
		t.Fatalf("function call identity/content = %s", got)
	}
	if got := nativeHistoryItemJSON(history.Items[3]); !strings.Contains(got, `"call_id":"call-1"`) {
		t.Fatalf("function output identity = %s", got)
	}
	wantTypes := []string{"message", "reasoning", "function_call", "function_call_output", "reasoning", "message"}
	for i, want := range wantTypes {
		body, err := json.Marshal(history.Items[i])
		if err != nil {
			t.Fatal(err)
		}
		var header struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(body, &header); err != nil {
			t.Fatal(err)
		}
		if header.Type != want {
			t.Fatalf("history item[%d] type = %q, want %q", i, header.Type, want)
		}
	}
	if got := history.Boundaries[1]; !got.AssistantStart || !got.PairSafe {
		t.Fatalf("assistant boundary = %+v", got)
	}
	if got := history.Boundaries[3]; got.PairSafe {
		t.Fatalf("call/output split must not be pair-safe: %+v", got)
	}
	if got := history.Boundaries[4]; !got.AssistantStart || !got.PairSafe {
		t.Fatalf("post-output assistant boundary = %+v", got)
	}
	if got, want := history.SafeSplitIndices(), []int{0, 1, 4, 6}; !equalInts(got, want) {
		t.Fatalf("safe split indices = %v, want %v", got, want)
	}
}

func TestNativeHistoryBuilder_IsIndependentOfNoToolsProjection(t *testing.T) {
	t.Parallel()
	withoutTools := nativeHistoryTrajectoryCall(nil)
	withTools := nativeHistoryTrajectoryCall([]aipapi.ToolDef{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}})

	without, err := buildNativeHistory(withoutTools)
	if err != nil {
		t.Fatal(err)
	}
	with, err := buildNativeHistory(withTools)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := nativeHistoryJSON(without), nativeHistoryJSON(with); got != want {
		t.Fatalf("native history changed with normal tools projection:\n%s\n%s", got, want)
	}
	if got, err := buildInputItems(withoutTools); err != nil {
		t.Fatal(err)
	} else if len(got) == 0 || inputItemType(got[2]) != "message" {
		t.Fatalf("normal no-tools projection did not remain text-safe: %v", got)
	}
}

func TestNativeHistoryBuilder_PreservesCompactionAndDefensivelyCopiesOpaqueData(t *testing.T) {
	t.Parallel()
	raw := json.RawMessage(`{"type":"compaction","id":"cmp-1","encrypted_content":"opaque"}`)
	call := &aipapi.Call{Items: []aipapi.Item{{
		Kind:       aipapi.ItemKindCompaction,
		Status:     aipapi.ItemStatusCompleted,
		Compaction: &aipapi.CompactionItem{Opaque: raw},
	}}}

	history, err := buildNativeHistory(call)
	if err != nil {
		t.Fatal(err)
	}
	raw[0] = 'x'
	item, ok := history.Items[0].(opaqueResponseItem)
	if !ok {
		t.Fatalf("history item type = %T, want opaqueResponseItem", history.Items[0])
	}
	if string(item.raw) != `{"type":"compaction","id":"cmp-1","encrypted_content":"opaque"}` {
		t.Fatalf("opaque item was not copied: %s", item.raw)
	}
	if len(history.Fingerprints) != 1 || history.Fingerprints[0] == "" {
		t.Fatalf("fingerprints = %v", history.Fingerprints)
	}
}

func TestNativeHistoryBuilder_DefensivelyCopiesStructuredAndRichInput(t *testing.T) {
	t.Parallel()
	argument := json.RawMessage(`{"query":"original"}`)
	call := &aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartText, Text: "original text"},
			{Kind: aipapi.ContentPartImageRef, ImageRef: "image-original"},
		}},
		{Kind: aipapi.ItemKindToolCall, ToolCall: toolCallItem("call-1", "lookup", argument)},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "call-1", Output: "original output"}},
	}}
	history, err := buildNativeHistory(call)
	if err != nil {
		t.Fatal(err)
	}
	call.Items[0].Content[0].Text = "mutated text"
	call.Items[0].Content[1].ImageRef = "image-mutated"
	argument[2] = 'X'
	call.Items[2].ToolResult.Output = "mutated output"

	message, ok := history.Items[0].(richMessageItem)
	if !ok {
		t.Fatalf("history item[0] type = %T, want richMessageItem", history.Items[0])
	}
	textPart, ok1 := message.Content[0].(inputTextPart)
	if !ok1 || textPart.Text != "original text" {
		t.Fatalf("copied rich text = %#v", message.Content[0])
	}
	imgPart, ok2 := message.Content[1].(inputImagePart)
	if !ok2 || imgPart.ImageURL != "image-original" {
		t.Fatalf("copied image ref = %#v", message.Content[1])
	}
	fnCall, ok3 := history.Items[1].(functionCallItem)
	if !ok3 || fnCall.Arguments != `{"query":"original"}` {
		t.Fatalf("copied function arguments = %#v", history.Items[1])
	}
	fnOutput, ok4 := history.Items[2].(functionCallOutputItem)
	if !ok4 || fnOutput.Output != "original output" {
		t.Fatalf("copied function output = %#v", history.Items[2])
	}
}

func TestNativeHistoryBuilder_FingerprintsAreStableAndTrackHistoryEdits(t *testing.T) {
	t.Parallel()
	base := nativeHistoryTrajectoryCall(nil)
	first, err := buildNativeHistory(base)
	if err != nil {
		t.Fatal(err)
	}
	second, err := buildNativeHistory(nativeHistoryTrajectoryCall(nil))
	if err != nil {
		t.Fatal(err)
	}
	if !equalStrings(first.Fingerprints, second.Fingerprints) {
		t.Fatalf("same history fingerprints differ: %v != %v", first.Fingerprints, second.Fingerprints)
	}

	edited := nativeHistoryTrajectoryCall(nil)
	edited.Messages[0].Parts[0].Text = "edited"
	changed, err := buildNativeHistory(edited)
	if err != nil {
		t.Fatal(err)
	}
	if first.Fingerprints[0] == changed.Fingerprints[0] {
		t.Fatal("editing a message did not change its fingerprint")
	}

	reordered := nativeHistoryTrajectoryCall(nil)
	reordered.Messages[1], reordered.Messages[2] = reordered.Messages[2], reordered.Messages[1]
	if _, err := buildNativeHistory(reordered); err == nil {
		t.Fatal("reordering a call/output trajectory must be rejected")
	}
}

func TestNativeHistoryBuilder_RejectsUnsafeAndUnsupportedHistory(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		call *aipapi.Call
		cat  string
	}{
		{
			name: "orphan output",
			call: &aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "missing", Output: "secret-output"}}}},
			cat:  "orphan_output",
		},
		{
			name: "missing call id",
			call: &aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolCall, Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{Name: "lookup", Arguments: string(`{}`)}}}},
			cat:  "missing_call_id",
		},
		{
			name: "duplicate call id",
			call: &aipapi.Call{Items: []aipapi.Item{
				{Kind: aipapi.ItemKindToolCall, Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "same", Name: "one", Arguments: string(`{}`)}},
				{Kind: aipapi.ItemKindToolCall, Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "same", Name: "two", Arguments: string(`{}`)}},
			}},
			cat: "duplicate_call_id",
		},
		{
			name: "incomplete item",
			call: &aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Status: aipapi.ItemStatusIncomplete, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "unfinished"}}}}},
			cat:  "incomplete_item",
		},
		{
			name: "illegal role",
			call: &aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "system"}}}}},
			cat:  "illegal_role",
		},
		{
			name: "illegal status",
			call: &aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Status: "future", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "status"}}}}},
			cat:  "illegal_status",
		},
		{
			name: "unsupported reasoning dialect",
			call: &aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "do not expose"}}}}}},
			cat:  "unsupported_dialect",
		},
		{
			name: "malformed exact reasoning",
			call: &aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Opaque: json.RawMessage(`{"type":"reasoning","encrypted_content":"private"`)}}}}}},
			cat:  "invalid_opaque",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := buildNativeHistoryExpectError(tt.call)
			if err == nil || !strings.Contains(err.Error(), tt.cat) {
				t.Fatalf("error = %v, want category %q", err, tt.cat)
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "unfinished") {
				t.Fatalf("content leaked in error: %v", err)
			}
		})
	}
}

func TestNativeHistoryBuilder_RejectsOversizedOpaqueJSON(t *testing.T) {
	t.Parallel()
	oversized := strings.Repeat("x", aipapi.MaxReasoningOpaqueBytes+1)
	call := &aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{
		Kind:      aipapi.PartReasoning,
		Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Opaque: json.RawMessage(`{"id":"r","summary":[],"encrypted_content":"` + oversized + `"}`)},
	}}}}}
	err := buildNativeHistoryExpectError(call)
	if err == nil || !strings.Contains(err.Error(), "oversized") {
		t.Fatalf("error = %v, want oversized category", err)
	}
	if strings.Contains(err.Error(), oversized[:32]) {
		t.Fatalf("opaque payload leaked in error: %v", err)
	}
}

func TestNativeHistoryBuilder_FingerprintScopeCoversTruncationAndForks(t *testing.T) {
	t.Parallel()
	base := nativeHistoryTrajectoryCall(nil)
	history, err := buildNativeHistory(base)
	if err != nil {
		t.Fatal(err)
	}

	truncated := nativeHistoryTrajectoryCall(nil)
	truncated.Messages = truncated.Messages[:1]
	truncatedHistory, err := buildNativeHistory(truncated)
	if err != nil {
		t.Fatal(err)
	}
	if len(history.Fingerprints) == len(truncatedHistory.Fingerprints) {
		t.Fatal("truncation did not change fingerprint scope")
	}

	fork := nativeHistoryTrajectoryCall(nil)
	fork.Messages[3].Parts[1].Text = "forked"
	forkHistory, err := buildNativeHistory(fork)
	if err != nil {
		t.Fatal(err)
	}
	if history.Fingerprints[5] == forkHistory.Fingerprints[5] {
		t.Fatal("forked assistant content did not change its fingerprint")
	}
}

func TestNativeHistoryBuilder_LegacyAssistantPartsKeepTextReasoningAndMultipleCalls(t *testing.T) {
	t.Parallel()
	reasoning := func(id string) aipapi.Part {
		return aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Opaque:  json.RawMessage(`{"id":"` + id + `","type":"reasoning","summary":[],"encrypted_content":"` + id + `"}`),
		}}
	}
	call := &aipapi.Call{
		Messages: []aipapi.Message{
			{Role: aipapi.RoleDeveloper, Parts: []aipapi.Part{aipapi.TextPart("developer context")}},
			{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("system instructions")}},
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("do both")}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
				reasoning("r1"),
				aipapi.TextPart("before calls"),
				{Kind: aipapi.PartJSON, Content: json.RawMessage(`{"type":"function_call","call_id":"call-1","name":"one","arguments":"{}"}`)},
				aipapi.TextPart("between calls"),
				{Kind: aipapi.PartJSON, Content: json.RawMessage(`{"type":"function_call","call_id":"call-2","name":"two","arguments":"{\"x\":1}"}`)},
				aipapi.TextPart("after calls"),
			}},
			{Role: aipapi.RoleTool, Parts: []aipapi.Part{
				{Kind: aipapi.PartToolResult, ToolCallID: "call-2", Content: json.RawMessage(`{"result":"two"}`)},
				{Kind: aipapi.PartToolResult, ToolCallID: "call-1", Content: json.RawMessage(`{"result":"one"}`)},
			}},
		},
	}

	history, err := buildNativeHistory(call)
	if err != nil {
		t.Fatal(err)
	}
	wantTypes := []string{"message", "message", "reasoning", "message", "function_call", "message", "function_call", "message", "function_call_output", "function_call_output"}
	if len(history.Items) != len(wantTypes) {
		t.Fatalf("history items = %d, want %d", len(history.Items), len(wantTypes))
	}
	for i, want := range wantTypes {
		if got := inputItemType(history.Items[i]); got != want {
			t.Fatalf("history item[%d] type = %q, want %q", i, got, want)
		}
	}
	if msg, ok := history.Items[3].(textMessageItem); !ok || msg.Content != "before calls" {
		t.Fatalf("text before calls = %#v", history.Items[3])
	}
	if msg, ok := history.Items[5].(textMessageItem); !ok || msg.Content != "between calls" {
		t.Fatalf("text between calls = %#v", history.Items[5])
	}
	if msg, ok := history.Items[7].(textMessageItem); !ok || msg.Content != "after calls" {
		t.Fatalf("text after calls = %#v", history.Items[7])
	}
	if out, ok := history.Items[8].(functionCallOutputItem); !ok || out.CallID != "call-2" {
		t.Fatalf("first output call id = %#v", history.Items[8])
	}
	if out, ok := history.Items[9].(functionCallOutputItem); !ok || out.CallID != "call-1" {
		t.Fatalf("second output call id = %#v", history.Items[9])
	}
}

func TestNativeTrajectoryBoundariesTrackOutstandingCallsAndAssistantTrajectories(t *testing.T) {
	t.Parallel()
	items := []inputItem{
		textMessageItem{Type: "message", Role: "user", Content: "prompt"},
		opaqueResponseItem{raw: json.RawMessage(`{"type":"reasoning","id":"r1"}`)},
		functionCallItem{Type: "function_call", CallID: "call-1", Name: "one", Arguments: "{}"},
		functionCallItem{Type: "function_call", CallID: "call-2", Name: "two", Arguments: "{}"},
		functionCallOutputItem{Type: "function_call_output", CallID: "call-2", Output: "{}"},
		opaqueResponseItem{raw: json.RawMessage(`{"type":"reasoning","id":"r2"}`)},
		functionCallOutputItem{Type: "function_call_output", CallID: "call-1", Output: "{}"},
		textMessageItem{Type: "message", Role: "assistant", Content: "done"},
	}
	boundaries := nativeTrajectoryBoundaries(items)
	wantSafe := []bool{true, true, false, false, false, false, false, true, true}
	for i, want := range wantSafe {
		if boundaries[i].PairSafe != want {
			t.Fatalf("boundary[%d].PairSafe = %v, want %v; boundaries=%+v", i, boundaries[i].PairSafe, want, boundaries)
		}
	}
}

func TestNativeTrajectoryBoundariesKeepLiveCallOutOfCompactablePrefix(t *testing.T) {
	t.Parallel()
	items := []inputItem{
		textMessageItem{Type: "message", Role: "user", Content: "prompt"},
		functionCallItem{Type: "function_call", CallID: "live", Name: "lookup", Arguments: "{}"},
	}
	boundaries := nativeTrajectoryBoundaries(items)
	if boundaries[len(boundaries)-1].PairSafe {
		t.Fatalf("final boundary after unmatched call must be unsafe: %+v", boundaries)
	}
}

func TestNativeHistoryBuilder_EnforcesAggregateHistoryBytes(t *testing.T) {
	t.Parallel()
	const itemText = 8192
	messages := make([]aipapi.Message, 0, maxNativeHistoryItems)
	for range maxNativeHistoryItems {
		messages = append(messages, aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: strings.Repeat("x", itemText)}}})
	}
	_, err := buildNativeHistory(&aipapi.Call{Messages: messages})
	if err == nil || !strings.Contains(err.Error(), "history_bounds") {
		t.Fatalf("error = %v, want aggregate history_bounds", err)
	}
}

func TestNativeHistoryBuilder_FingerprintUsesSemanticOpaqueJSON(t *testing.T) {
	t.Parallel()
	makeCall := func(raw string) *aipapi.Call {
		return &aipapi.Call{Items: []aipapi.Item{{
			Kind: aipapi.ItemKindCompaction, Status: aipapi.ItemStatusCompleted,
			Compaction: &aipapi.CompactionItem{Opaque: json.RawMessage(raw)},
		}}}
	}
	first, err := buildNativeHistory(makeCall(`{"type":"compaction","id":"c1","encrypted_content":"opaque"}`))
	if err != nil {
		t.Fatal(err)
	}
	second, err := buildNativeHistory(makeCall(`{ "encrypted_content" : "opaque", "id" : "c1", "type" : "compaction" }`))
	if err != nil {
		t.Fatal(err)
	}
	if !equalStrings(first.Fingerprints, second.Fingerprints) {
		t.Fatalf("semantic opaque JSON fingerprints differ: %v != %v", first.Fingerprints, second.Fingerprints)
	}
}

func nativeHistoryTrajectoryCall(tools []aipapi.ToolDef) *aipapi.Call {
	reasoning := func(id string) aipapi.Part {
		return aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Opaque:  json.RawMessage(`{"id":"` + id + `","type":"reasoning","summary":[],"encrypted_content":"opaque-` + id + `","status":"completed"}`),
		}}
	}
	return &aipapi.Call{
		Tools: tools,
		Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("use lookup")}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
				reasoning("r1"),
				{Kind: aipapi.PartJSON, ToolCallID: "call-1", ToolName: "lookup", Content: json.RawMessage(`{"type":"function_call","call_id":"call-1","name":"lookup","arguments":"{\"q\":\"x\"}"}`)},
			}},
			{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "call-1", Content: json.RawMessage(`{"answer":"y"}`)}}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{reasoning("r2"), aipapi.TextPart("done")}},
		},
	}
}

func buildNativeHistoryExpectError(call *aipapi.Call) error {
	_, err := buildNativeHistory(call)
	return err
}

func nativeHistoryJSON(history NativeHistory) string {
	items := make([]json.RawMessage, 0, len(history.Items))
	for _, item := range history.Items {
		body, err := json.Marshal(item)
		if err != nil {
			return "marshal-error"
		}
		items = append(items, body)
	}
	body, _ := json.Marshal(items)
	return string(body)
}

func nativeHistoryItemJSON(item inputItem) string {
	body, _ := json.Marshal(item)
	return string(body)
}

func inputItemType(item inputItem) string {
	body, _ := json.Marshal(item)
	var header struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(body, &header)
	return header.Type
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestNativeHistory_ReusesOnlyByteIdenticalItems(t *testing.T) {
	original := []inputItem{
		textMessageItem{Type: "message", Role: "user", Content: "original"},
		opaqueResponseItem{raw: []byte(`{"type":"reasoning","encrypted_content":"a"}`)},
		textMessageItem{Type: "message", Role: "assistant", Content: "answer"},
	}
	count := 0
	hash := func(discriminator string, body []byte) string { count++; return hashNativeItem(discriminator, body) }
	prior, _, err := fingerprintNativeItems(original, nil, hash)
	if err != nil || count != 3 {
		t.Fatalf("initial count=%d err=%v", count, err)
	}
	for _, tc := range []struct {
		name  string
		items []inputItem
		want  int
	}{
		{"append", append(cloneInputItems(original), textMessageItem{Type: "message", Role: "user", Content: "new"}), 1},
		{"edited", []inputItem{textMessageItem{Type: "message", Role: "user", Content: "changed"}, original[1], original[2]}, 1},
		{"opaque-edit", []inputItem{original[0], opaqueResponseItem{raw: []byte(`{"type":"reasoning","encrypted_content":"b"}`)}, original[2]}, 1},
		{"opaque-equivalent", []inputItem{original[0], opaqueResponseItem{raw: []byte(`{ "encrypted_content": "a", "type": "reasoning" }`)}, original[2]}, 0},
		{"reorder", []inputItem{original[2], original[1], original[0]}, 2},
		{"shrink", original[:1], 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count = 0
			current, _, err := fingerprintNativeItems(tc.items, prior, hash)
			if err != nil || count != tc.want {
				t.Fatalf("hash count=%d want=%d err=%v", count, tc.want, err)
			}
			for i, item := range tc.items {
				want, err := fingerprintNativeItem(item)
				if err != nil || current[i].fingerprint != want {
					t.Fatalf("item %d fp=%s want=%s err=%v", i, current[i].fingerprint, want, err)
				}
			}
		})
	}
}

func nativeHistoryBenchmarkItems(size int, content string) []inputItem {
	items := make([]inputItem, 200)
	for i := range items {
		items[i] = textMessageItem{Type: "message", Role: "user", Content: strings.Repeat(content, size/len(items))}
	}
	return items
}

func BenchmarkNativeHistoryFingerprintAppend(b *testing.B) {
	for _, size := range []int{64 << 10, 1 << 20} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			for _, mode := range []string{"cold", "append"} {
				b.Run(mode, func(b *testing.B) {
					items := nativeHistoryBenchmarkItems(size, "x")
					store := newNativeCheckpointStore(0, 0, 0)
					defer store.Close()
					key := testCheckpointKey("benchmark")
					history, err := buildNativeHistoryFromItems(items[:199])
					if err != nil {
						b.Fatal(err)
					}
					store.rememberHistory(key, history)
					tails := []inputItem{
						textMessageItem{Type: "message", Role: "user", Content: strings.Repeat("a", size/len(items))},
						textMessageItem{Type: "message", Role: "user", Content: strings.Repeat("b", size/len(items))},
					}
					hashes := 0
					hash := func(discriminator string, body []byte) string {
						hashes++
						return hashNativeItem(discriminator, body)
					}
					i := 0
					b.ReportAllocs()
					for b.Loop() {
						items[199] = tails[i%2]
						i++
						if mode == "cold" {
							store.Invalidate(key)
						}
						digests, total, err := fingerprintNativeItems(items, store.previousHistory(key), hash)
						if err != nil {
							b.Fatal(err)
						}
						store.rememberHistory(key, NativeHistory{itemDigests: digests, TotalBytes: int64(total)})
					}
					b.ReportMetric(float64(hashes)/float64(b.N), "hashes/op")
				})
			}
		})
	}
}

func fingerprintNativeItem(item inputItem) (string, error) {
	body, err := nativeItemJSON(item)
	if err != nil {
		return "", err
	}
	if len(body) > aipapi.MaxPartJSONBytes+aipapi.MaxReasoningOpaqueBytes {
		return "", fmt.Errorf("item too large")
	}
	h := sha256.New()
	_, _ = h.Write([]byte("aip.codex.native-history.item.v1\x00" + itemDiscriminator(item) + "\x00"))
	_, _ = h.Write(body)
	return hex.EncodeToString(h.Sum(nil)), nil
}

func toolCallItem(callID, name string, args []byte) *aipapi.ToolCallItem {
	return &aipapi.ToolCallItem{CallID: callID, Name: name, Arguments: string(args)}
}
