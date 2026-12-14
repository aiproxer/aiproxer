package tiktoken

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestCountCallItemAuthority_ToolResultCountsOutput proves the item-authority
// walker counts tool-result output text (the legacy message walker could not
// represent tool results in a countable form), so item calls with tool results
// stay estimable after the normalized-walker change.
func TestCountCallItemAuthority_ToolResultCountsOutput(t *testing.T) {
	t.Parallel()
	counter, err := NewCounter(Config{DefaultEncoding: "cl100k_base"})
	if err != nil {
		t.Fatalf("NewCounter() error = %v", err)
	}
	call := aipapi.Call{
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "call the tool"}},
			},
			{
				Kind: aipapi.ItemKindToolResult, ID: "t1", Status: aipapi.ItemStatusCompleted,
				ToolResult: &aipapi.ToolResultItem{CallID: "call_1", Name: "lookup", Output: "warsaw, poland"},
			},
		},
	}
	with, err := counter.CountCall(context.Background(), app.CountCallInput{Model: "cl100k_base", Call: call})
	if err != nil {
		t.Fatalf("CountCall(item tool result) error = %v", err)
	}
	// Base (message only) minus the tool-result output tokens must be positive.
	base := aipapi.Call{Items: call.Items[:1]}
	without, err := counter.CountCall(context.Background(), app.CountCallInput{Model: "cl100k_base", Call: base})
	if err != nil {
		t.Fatalf("CountCall(base item) error = %v", err)
	}
	if with.InputTokens <= without.InputTokens {
		t.Fatalf("tool-result output tokens = %d, want > %d", with.InputTokens, without.InputTokens)
	}
}
