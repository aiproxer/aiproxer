package codexclientcompat

import (
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestStructuredToolTranscriptItems(t *testing.T) {
	for _, tc := range []struct {
		name string
		item aipapi.Item
		want bool
	}{
		{"call", aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "tool"}}, true},
		{"missing name", aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c"}}, false},
		{"missing id", aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{Name: "tool"}}, false},
		{"result", aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c"}}, true},
		{"nil result", aipapi.Item{Kind: aipapi.ItemKindToolResult}, false},
		{"message", itemsTextItem(aipapi.RoleAssistant, "hi"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasStructuredToolTranscriptItems([]aipapi.Item{tc.item}); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestConvertOrphanedToolResultsPreservesItemOrder(t *testing.T) {
	call := &aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "a", Name: "toolA"}},
		{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "toolC"}},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "a", Output: "A"}},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "orphan", Output: "B"}},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c", Output: "C"}},
	}}
	before := aipapi.CloneCall(*call)
	if err := convertOrphanedToolResultsItems(call); err != nil {
		t.Fatal(err)
	}
	if len(call.Items) != 5 || !reflect.DeepEqual(call.Items[:3], before.Items[:3]) || !reflect.DeepEqual(call.Items[4], before.Items[4]) {
		t.Fatalf("kept items changed: %+v", call.Items)
	}
	if call.Items[3].Kind != aipapi.ItemKindMessage || call.Items[3].Role != aipapi.RoleSystem || !strings.HasSuffix(itemText(call.Items[3]), "\nB") {
		t.Fatalf("orphan conversion lost its position: %+v", call.Items)
	}
	known := collectKnownToolCallIDsItems(call.Items)
	if len(known) != 2 {
		t.Fatalf("known ids: %v", known)
	}
}

func TestConvertOrphanedToolResultsLeavesKnownItemsUntouched(t *testing.T) {
	call := &aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "a", Name: "toolA"}},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "a", Output: "A"}},
	}}
	before := aipapi.CloneCall(*call)
	if err := convertOrphanedToolResultsItems(call); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, *call) {
		t.Fatalf("known-only call changed: %+v", call)
	}
}
