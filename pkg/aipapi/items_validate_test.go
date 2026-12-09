package aipapi_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestAdmitCandidate_ItemInstructionEnvelopeRetainsReasoningDowngrade(t *testing.T) {
	for _, ordered := range []bool{false, true} {
		name := "legacy"
		if ordered {
			name = "items"
		}
		t.Run(name, func(t *testing.T) {
			call := aipapi.Call{
				Instructions: []aipapi.Message{{
					Role: aipapi.RoleAssistant,
					Parts: []aipapi.Part{
						aipapi.TextPart("keep this instruction"),
						{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
							Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Text: "unreplayable reasoning",
						}},
					},
				}},
				Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("input")}}},
			}
			if ordered {
				call.Items = []aipapi.Item{{
					Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
					Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "input"}},
				}}
				call.Messages = nil
			}
			if err := call.Validate(); err != nil {
				t.Fatal(err)
			}
			caps := aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems)
			result := admitWithPolicy(call, caps, aipapi.ReasoningReplaySupport{}, aipapi.DialectSupport{}, aipapi.AttemptLogSkip)
			if result.Kind != aipapi.NegotiationDowngrade {
				t.Errorf("log_skip must retain the legacy downgrade, got %s: %v", result.Kind, result.Err())
			}
			attempt := aipapi.CloneCall(call)
			if !aipapi.StripReasoningForAttempt(&attempt) {
				t.Error("attempt strip omitted the instruction envelope")
			}
			if len(attempt.Instructions) != 1 || len(attempt.Instructions[0].Parts) != 1 ||
				attempt.Instructions[0].Parts[0].Text != "keep this instruction" {
				t.Errorf("attempt instructions retain unreplayable reasoning or lost text: %+v", attempt.Instructions)
			}
			if len(call.Instructions[0].Parts) != 2 || call.Instructions[0].Parts[1].Reasoning.Text != "unreplayable reasoning" {
				t.Fatal("source instruction envelope was mutated")
			}
		})
	}
}

func TestCallValidate_ItemsWithInstructionEnvelope(t *testing.T) {
	call := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("top")}}},
		Items:        []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "input"}}}},
	}
	if err := call.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, instruction := range []aipapi.Message{
		{Parts: []aipapi.Part{aipapi.TextPart("bad")}},
		{Role: aipapi.RoleSystem},
		{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartRefusal, Text: "bad"}}},
		{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Text: "bad"}}}},
		{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, Content: []byte("{")}}},
	} {
		c := aipapi.CloneCall(call)
		c.Instructions[0] = instruction
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "Instructions[0]") {
			t.Fatalf("instruction validation lost: %+v: %v", instruction, err)
		}
	}
	call.Instructions[0] = aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialect("test"), Text: strings.Repeat("x", aipapi.MaxReasoningBytesPerCall)}}}}
	if err := call.Validate(); err != nil {
		t.Fatal(err)
	}
	call.Items = append(call.Items, aipapi.Item{Kind: aipapi.ItemKindReasoning, Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialect("test"), Text: "x"}}})
	if err := call.Validate(); err == nil || !strings.Contains(err.Error(), "total reasoning payload") {
		t.Fatalf("shared reasoning bound: %v", err)
	}
}

func TestCallValidateForAssembly(t *testing.T) {
	result := aipapi.Item{ID: "result", Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "parent-call", Output: "result"}}
	invocation := aipapi.Item{ID: "call", Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "parent-call", Name: "lookup", Arguments: "{}"}}
	suffix := aipapi.Call{PreviousResponseID: "parent", Items: []aipapi.Item{result}}
	if err := suffix.ValidateForAssembly(); err != nil {
		t.Fatal(err)
	}
	if err := suffix.Validate(); err == nil {
		t.Fatal("parent reference authorized an orphan result")
	}
	suffix.PreviousResponseID = ""
	if err := suffix.Validate(); err == nil {
		t.Fatal("standalone orphan result accepted")
	}
	if err := suffix.ValidateForAssembly(); err == nil {
		t.Fatal("standalone orphan result accepted by assembly validation")
	}
	suffix.Items = []aipapi.Item{invocation, result}
	if err := suffix.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*aipapi.Call)
	}{
		{"duplicate item", func(c *aipapi.Call) { c.Items[1].ID = c.Items[0].ID }},
		{"duplicate call", func(c *aipapi.Call) { c.Items = append(c.Items, c.Items[0]); c.Items[2].ID = "another" }},
		{"invalid union", func(c *aipapi.Call) { c.Items[1].ToolCall = c.Items[0].ToolCall }},
		{"missing identity", func(c *aipapi.Call) { c.Items[1].ToolResult.CallID = "" }},
		{"invalid UTF-8", func(c *aipapi.Call) { c.Items[0].ToolCall.Arguments = string([]byte{0xff}) }},
		{"oversized result", func(c *aipapi.Call) { c.Items[1].ToolResult.Output = string(make([]byte, aipapi.MaxPartTextBytes+1)) }},
		{"conflicting authorities", func(c *aipapi.Call) {
			c.Messages = []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}}}
		}},
		{"legacy invalid JSON", func(c *aipapi.Call) {
			c.Items = nil
			c.Messages = []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, Content: []byte("{")}}}}
		}},
		{"forward reference", func(c *aipapi.Call) {
			c.Items = append([]aipapi.Item{{Kind: aipapi.ItemKindItemReference, Reference: &aipapi.ItemReference{ID: "call"}}}, c.Items...)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := aipapi.CloneCall(suffix)
			tc.mutate(&c)
			bounded, full := c.ValidateForAssembly(), c.Validate()
			if bounded == nil || full == nil || bounded.Error() != full.Error() {
				t.Fatalf("bounded=%v full=%v", bounded, full)
			}
		})
	}
}

// TestCallValidate_itemFieldLabels locks the diagnostic field labels rendered
// lazily for ordered item authority: a valid history must not build them, and a
// violation must still name the same field as the previously eager form.
func TestCallValidate_itemFieldLabels(t *testing.T) {
	t.Parallel()

	validCall := aipapi.Call{
		ID: "call-1",
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage,
			ID:   "item-1",
			Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, Text: "hello"},
			},
		}},
	}
	if err := validCall.Validate(); err != nil {
		t.Fatalf("valid item call rejected: %v", err)
	}

	cases := []struct {
		name  string
		call  aipapi.Call
		field string
	}{
		{
			name: "content part field",
			call: aipapi.Call{Items: []aipapi.Item{{
				Kind:    aipapi.ItemKindMessage,
				ID:      "m",
				Role:    aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartImageRef}},
			}}},
			field: "Items[0].Content[0].ImageRef",
		},
		{
			name: "tool result part field",
			call: aipapi.Call{Items: []aipapi.Item{
				{Kind: aipapi.ItemKindToolCall, ID: "c", ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: "fn"}},
				{Kind: aipapi.ItemKindToolResult, ID: "r", ToolResult: &aipapi.ToolResultItem{
					CallID: "call_1",
					Parts:  []aipapi.ContentPart{{Kind: aipapi.ContentPartText}},
				}},
			}},
			field: "Items[1].ToolResult.Parts[0].Text",
		},
		{
			name: "tool call name whitespace",
			call: aipapi.Call{Items: []aipapi.Item{{
				Kind:     aipapi.ItemKindToolCall,
				ID:       "c",
				ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: " fn"},
			}}},
			field: "Items[0].ToolCall.Name",
		},
		{
			name: "duplicate item ID",
			call: aipapi.Call{Items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, ID: "dup", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "a"}}},
				{Kind: aipapi.ItemKindMessage, ID: "dup", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "b"}}},
			}},
			field: "Items[1].ID",
		},
		{
			name: "orphan tool result",
			call: aipapi.Call{Items: []aipapi.Item{{
				Kind:       aipapi.ItemKindToolResult,
				ID:         "r",
				ToolResult: &aipapi.ToolResultItem{CallID: "missing", Output: "out"},
			}}},
			field: "Items[0].ToolResult.CallID",
		},
		{
			name: "extension item field",
			call: aipapi.Call{Items: []aipapi.Item{{
				Kind:      aipapi.ItemKindExtension,
				ID:        "e",
				Extension: &aipapi.OpaqueExtension{},
			}}},
			field: "Items[0].Extension.Namespace",
		},
		{
			name: "item level variant conflict",
			call: aipapi.Call{Items: []aipapi.Item{{
				Kind:     aipapi.ItemKindMessage,
				ID:       "m",
				Role:     aipapi.RoleUser,
				Content:  []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "a"}},
				ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: "fn"},
			}}},
			field: "Items[0]",
		},
		{
			name: "reasoning item field",
			call: aipapi.Call{Items: []aipapi.Item{{
				Kind: aipapi.ItemKindReasoning,
				ID:   "r",
			}}},
			field: "Items[0].Reasoning",
		},
		{
			name: "compaction item field",
			call: aipapi.Call{Items: []aipapi.Item{{
				Kind:       aipapi.ItemKindCompaction,
				ID:         "c",
				Compaction: &aipapi.CompactionItem{Opaque: []byte("{")},
			}}},
			field: "Items[0].Compaction.Opaque",
		},
		{
			name: "unknown item kind",
			call: aipapi.Call{Items: []aipapi.Item{{
				Kind: "mystery",
				ID:   "x",
			}}},
			field: "Items[0].Kind",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.call.Validate()
			if err == nil {
				t.Fatal("expected validation error")
			}
			var v *aipapi.ValidationError
			if !errors.As(err, &v) {
				t.Fatalf("error type = %T, want *aipapi.ValidationError", err)
			}
			if v.Field != tc.field {
				t.Fatalf("Field = %q, want %q (message %q)", v.Field, tc.field, v.Message)
			}
		})
	}
}

// TestValidateEventEnvelope_itemFieldNamesStandaloneItem locks the standalone
// event-item labels, which use "Item" rather than an "Items[index]" path.
func TestValidateEventEnvelope_itemFieldNamesStandaloneItem(t *testing.T) {
	t.Parallel()

	ev := &aipapi.Event{
		Kind: aipapi.EventItem,
		Item: &aipapi.Item{
			Kind: aipapi.ItemKindMessage,
			ID:   "m",
			Role: aipapi.RoleUser,
		},
	}
	err := aipapi.ValidateEventEnvelope(ev)
	if err == nil {
		t.Fatal("expected validation error")
	}
	var v *aipapi.ValidationError
	if !errors.As(err, &v) {
		t.Fatalf("error type = %T, want *aipapi.ValidationError", err)
	}
	if v.Field != "Item" {
		t.Fatalf("Field = %q, want %q", v.Field, "Item")
	}
	const want = "Item.Content: at least one content part is required for message item"
	if v.Message != want {
		t.Fatalf("Message = %q, want %q", v.Message, want)
	}
}

// TestCallValidate_itemHistoryAllocBudget ratchets the valid ordered-item path.
// Two duplicate-detection maps sized to the history remain; field labels are
// rendered only on violation, so the budget does not grow per item or part.
//
//nolint:paralleltest // AllocsPerRun forbids parallel tests.
func TestCallValidate_itemHistoryAllocBudget(t *testing.T) {
	call := benchValidateItemHistoryCall(300)
	allocs := testing.AllocsPerRun(5, func() {
		if err := call.Validate(); err != nil {
			t.Fatalf("valid item call rejected: %v", err)
		}
	})
	// Pre-lazy-labels baseline was ~1,450 allocs per run for this history. The
	// cap leaves headroom for duplicate-map growth across Go versions while
	// still failing on any restored per-item or per-part label allocation.
	const maxAllocs = 64
	if allocs > maxAllocs {
		t.Fatalf("allocs per run=%g for a 300-item history, want <= %d", allocs, maxAllocs)
	}
}
