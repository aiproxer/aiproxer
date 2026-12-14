package anthropicmessages_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestParamsForCallRejectsUnprojectedSpill(t *testing.T) {
	t.Parallel()
	s := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(s.Close)
	src, err := s.Store(strings.NewReader(strings.Repeat("x", spill.Threshold)), spill.Threshold)
	if err != nil || src == nil {
		t.Fatalf("spill source present=%v: %v", src != nil, err)
	}
	blob, err := aipapi.NewContentBlob(src)
	if err != nil {
		t.Fatal(err)
	}
	call := aipapi.Call{Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: blob}}}}, Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}}}
	_, err = anthropicmessages.ParamsForCall(&call, routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}})
	if !errors.Is(err, aipapi.ErrUnmaterializedContentBlob) {
		t.Fatalf("unprojected payload must not silently lose content: %v", err)
	}
}

// Ordered spill must meet the same unprojected-payload guard: ParamsForCall
// consumes inline or streamjson-projected content only, for either
// authority. A spilled instruction item must never vanish from System.
func TestParamsForCallRejectsUnprojectedOrderedSpill(t *testing.T) {
	t.Parallel()
	s := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(s.Close)
	src, err := s.Store(strings.NewReader(strings.Repeat("x", spill.Threshold)), spill.Threshold)
	if err != nil || src == nil {
		t.Fatalf("spill source present=%v: %v", src != nil, err)
	}
	blob, err := aipapi.NewContentBlob(src)
	if err != nil {
		t.Fatal(err)
	}
	textItem := func(id string, role aipapi.Role, cp aipapi.ContentPart) aipapi.Item {
		return aipapi.Item{Kind: aipapi.ItemKindMessage, ID: id, Status: aipapi.ItemStatusCompleted, Role: role, Content: []aipapi.ContentPart{cp}}
	}
	cases := []struct {
		name string
		call aipapi.Call
	}{
		{
			name: "spilled instruction item",
			call: aipapi.Call{Items: []aipapi.Item{
				textItem("s1", aipapi.RoleSystem, aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}),
				textItem("u1", aipapi.RoleUser, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "hello"}),
			}},
		},
		{
			name: "spilled user item",
			call: aipapi.Call{Items: []aipapi.Item{
				textItem("u1", aipapi.RoleUser, aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}),
			}},
		},
		{
			name: "spilled tool result output",
			call: aipapi.Call{Items: []aipapi.Item{
				textItem("u1", aipapi.RoleUser, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "run"}),
				{Kind: aipapi.ItemKindToolCall, ID: "c1", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "lookup", Arguments: `{}`}},
				{Kind: aipapi.ItemKindToolResult, ID: "r1", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "c1", Name: "lookup", OutputBlob: blob}},
			}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := anthropicmessages.ParamsForCall(&tc.call, routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}})
			if !errors.Is(err, aipapi.ErrUnmaterializedContentBlob) {
				t.Fatalf("unprojected ordered spill must be rejected as unmaterialized: %v", err)
			}
		})
	}
}
