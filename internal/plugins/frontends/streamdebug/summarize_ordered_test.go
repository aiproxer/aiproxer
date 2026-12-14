package streamdebug

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestSummarizeCall_OrderedAuthority(t *testing.T) {
	t.Parallel()
	call := &aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("be brief")}}},
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, Text: "hi"},
				{Kind: aipapi.ContentPartImageRef, ImageRef: "https://example.com/a.png"},
			}},
			{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: "weather"}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "call_1", Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "72F"}}}},
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartJSON, Text: `{"id":"call_9"}`},
			}},
		},
	}
	got := summarizeCall(call)
	wantRoles := map[string]bool{"system=1": true, "user=1": true, "assistant=1": true}
	if len(got.roleCounts) != len(wantRoles) {
		t.Fatalf("roleCounts=%v, want %v", got.roleCounts, wantRoles)
	}
	for _, entry := range got.roleCounts {
		if !wantRoles[entry] {
			t.Fatalf("roleCounts=%v, want %v", got.roleCounts, wantRoles)
		}
	}
	wantParts := map[string]bool{"text=3": true, "image_ref=1": true, "tool_result=1": true, "json=1": true}
	if len(got.partCounts) != len(wantParts) {
		t.Fatalf("partCounts=%v, want %v", got.partCounts, wantParts)
	}
	for _, entry := range got.partCounts {
		if !wantParts[entry] {
			t.Fatalf("partCounts=%v, want %v", got.partCounts, wantParts)
		}
	}
	if len(got.toolResultIDs) != 1 || got.toolResultIDs[0] != "call_1" {
		t.Fatalf("toolResultIDs=%v, want [call_1]", got.toolResultIDs)
	}
	if len(got.assistantToolCallIDs) != 2 || got.assistantToolCallIDs[0] != "call_1" || got.assistantToolCallIDs[1] != "call_9" {
		t.Fatalf("assistantToolCallIDs=%v, want [call_1 call_9]", got.assistantToolCallIDs)
	}
}
