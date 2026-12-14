package aipapi_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestCallValidate_sizeLimitFieldPaths pins the diagnostic field paths of
// envelope size violations. Those labels are rendered on the error path only, so
// this test keeps the deferred rendering byte-identical to the eager form for
// every part and tool branch.
func TestCallValidate_sizeLimitFieldPaths(t *testing.T) {
	t.Parallel()

	okPart := func() aipapi.Part { return aipapi.TextPart("ok") }
	validItems := []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ok"}}}}

	cases := []struct {
		name  string
		call  aipapi.Call
		field string
	}{
		{
			name: "instruction part text",
			call: aipapi.Call{Instructions: []aipapi.Message{
				{Role: aipapi.RoleUser, Parts: []aipapi.Part{okPart()}},
				{Role: aipapi.RoleUser, Parts: []aipapi.Part{okPart(), aipapi.TextPart(strings.Repeat("x", aipapi.MaxPartTextBytes+1))}},
			}, Items: validItems},
			field: "Instructions[1].Parts[1].Text",
		},
		{
			name: "instruction part image ref",
			call: aipapi.Call{Instructions: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{{
				Kind:     aipapi.PartImageRef,
				ImageRef: strings.Repeat("r", aipapi.MaxRefStringBytes+1),
			}}}}, Items: validItems},
			field: "Instructions[0].Parts[0].ImageRef",
		},
		{
			name: "instruction part file mime",
			call: aipapi.Call{Items: validItems, Instructions: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{{
				Kind:     aipapi.PartFileRef,
				FileRef:  "file:///tmp/x",
				FileMIME: strings.Repeat("m", aipapi.MaxRefStringBytes+1),
			}}}}},
			field: "Instructions[0].Parts[0].FileMIME",
		},
		{
			name: "instruction part tool call id",
			call: aipapi.Call{Instructions: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{{
				Kind:       aipapi.PartToolResult,
				ToolCallID: strings.Repeat("c", aipapi.MaxRefStringBytes+1),
			}}}}, Items: validItems},
			field: "Instructions[0].Parts[0].ToolCallID",
		},
		{
			name: "instruction part tool result text",
			call: aipapi.Call{Instructions: []aipapi.Message{{Role: aipapi.RoleTool, Parts: []aipapi.Part{{
				Kind:       aipapi.PartToolResult,
				ToolCallID: "call_text",
				Text:       strings.Repeat("x", aipapi.MaxPartTextBytes+1),
			}}}}, Items: validItems},
			field: "Instructions[0].Parts[0].Text",
		},
		{
			name: "instruction part json content",
			call: aipapi.Call{Instructions: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{{
				Kind:    aipapi.PartJSON,
				Content: json.RawMessage(strings.Repeat("1", aipapi.MaxPartJSONBytes+1)),
			}}}}, Items: validItems},
			field: "Instructions[0].Parts[0].Content",
		},
		{
			name:  "tool name whitespace",
			call:  aipapi.Call{Items: validItems, Tools: []aipapi.ToolDef{{Name: " fn"}}},
			field: "Tools[0].Name",
		},
		{
			name: "tool description",
			call: aipapi.Call{Items: validItems, Tools: []aipapi.ToolDef{
				{Name: "a"},
				{Name: "b", Description: strings.Repeat("d", aipapi.MaxToolDescriptionBytes+1)},
			}},
			field: "Tools[1].Description",
		},
		{
			name: "tool parameters",
			call: aipapi.Call{Items: validItems, Tools: []aipapi.ToolDef{
				{Name: "a"},
				{Name: "b"},
				{Name: "c", Parameters: json.RawMessage(strings.Repeat("p", aipapi.MaxToolParametersBytes+1))},
			}},
			field: "Tools[2].Parameters",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.call.Validate()
			if err == nil {
				t.Fatal("expected validation error")
			}
			var ve *aipapi.ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("error type = %T (%v), want *aipapi.ValidationError", err, err)
			}
			if ve.Field != tc.field {
				t.Fatalf("ValidationError.Field = %q, want %q", ve.Field, tc.field)
			}
			if ve.Message == "" {
				t.Fatalf("ValidationError for %q carries no message", tc.field)
			}
		})
	}
}

// TestCallValidate_toolResultTextBoundary pins the canonical tool-result text
// bound.
func TestCallValidate_toolResultTextBoundary(t *testing.T) {
	t.Parallel()
	validItems := []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ok"}}}}
	atLimit := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleTool, Parts: []aipapi.Part{{
			Kind:       aipapi.PartToolResult,
			ToolCallID: "call_text",
			Text:       strings.Repeat("x", aipapi.MaxPartTextBytes),
		}}}},
		Items: validItems,
	}
	if err := atLimit.Validate(); err != nil {
		t.Fatalf("tool-result text exactly at the canonical bound must be accepted: %v", err)
	}
	overLimit := atLimit
	overLimit.Instructions = []aipapi.Message{{Role: aipapi.RoleTool, Parts: []aipapi.Part{{
		Kind:       aipapi.PartToolResult,
		ToolCallID: "call_text",
		Text:       strings.Repeat("x", aipapi.MaxPartTextBytes+1),
	}}}}
	err := overLimit.Validate()
	if err == nil {
		t.Fatal("tool-result text over the canonical bound must be refused")
	}
	var ve *aipapi.ValidationError
	if !errors.As(err, &ve) || ve.Field != "Instructions[0].Parts[0].Text" {
		t.Fatalf("validation error=%v, want Instructions[0].Parts[0].Text", err)
	}
}
