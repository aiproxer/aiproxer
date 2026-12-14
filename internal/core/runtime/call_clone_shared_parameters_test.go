package runtime

import (
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func TestCloneCallSharingToolParameters(t *testing.T) {
	t.Parallel()

	src := aipapi.Call{
		Tools: []aipapi.ToolDef{{
			Name:       "tool",
			Parameters: jsoncodec.RawMessage(`{"type":"object"}`),
			Custom:     &aipapi.CustomToolFormat{Type: "grammar", Syntax: "lark", Definition: "start: "},
		}},
	}
	clone := cloneCallSharingToolParameters(src)

	// Parameters backing is deliberately shared within the request.
	clone.Tools[0].Parameters[0] = 'X'
	if got := string(src.Tools[0].Parameters); got != `X"type":"object"}` {
		t.Fatalf("source Parameters = %q, want shared backing mutated through clone", got)
	}

	// Tools slice, ToolDef structs, and Custom formats stay isolated.
	clone.Tools[0].Name = "changed"
	clone.Tools[0].Parameters = jsoncodec.RawMessage(`{"changed":true}`)
	clone.Tools[0].Custom.Type = "text"
	clone.Tools = append(clone.Tools, aipapi.ToolDef{Name: "extra"})
	if src.Tools[0].Name != "tool" || src.Tools[0].Custom.Type != "grammar" || len(src.Tools) != 1 {
		t.Fatalf("source tool mutated through clone: %+v (custom %+v)", src.Tools[0], src.Tools[0].Custom)
	}
	if got := string(src.Tools[0].Parameters); got != `X"type":"object"}` {
		t.Fatalf("source Parameters after header assignment = %q, want original bytes", got)
	}
}

func TestCloneCallSharingToolParametersPreservesContainers(t *testing.T) {
	t.Parallel()

	if got := cloneCallSharingToolParameters(aipapi.Call{}); got.Tools != nil {
		t.Fatal("nil Tools must stay nil")
	}
	empty := cloneCallSharingToolParameters(aipapi.Call{Tools: []aipapi.ToolDef{}})
	if empty.Tools == nil || len(empty.Tools) != 0 {
		t.Fatal("empty Tools must stay non-nil and empty")
	}
	tool := cloneCallSharingToolParameters(aipapi.Call{Tools: []aipapi.ToolDef{{Name: "x"}}})
	if tool.Tools[0].Parameters != nil {
		t.Fatal("nil Parameters must stay nil")
	}
	emptyParams := cloneCallSharingToolParameters(aipapi.Call{Tools: []aipapi.ToolDef{{Parameters: jsoncodec.RawMessage{}}}})
	if emptyParams.Tools[0].Parameters == nil || len(emptyParams.Tools[0].Parameters) != 0 {
		t.Fatal("empty Parameters must stay non-nil and empty")
	}
}

func TestCloneCallSharingToolParametersDeepClonesOtherFields(t *testing.T) {
	t.Parallel()

	temp := 0.5
	src := aipapi.Call{
		Items:   []aipapi.Item{{Kind: aipapi.ItemKindMessage, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "original"}}}},
		Options: aipapi.GenerationOptions{Temperature: &temp},
		Tools:   []aipapi.ToolDef{{Name: "tool", Parameters: jsoncodec.RawMessage(`{}`)}},
	}
	clone := cloneCallSharingToolParameters(src)
	clone.Items[0].Content[0].Text = "changed"
	*clone.Options.Temperature = 1.5
	if src.Items[0].Content[0].Text != "original" || *src.Options.Temperature != 0.5 {
		t.Fatal("non-Tools fields must stay deep-cloned")
	}
}

// TestCloneCallSharingToolParametersAppendDoesNotBleed pins the spare-capacity
// append class: decoded Parameters commonly carry cap > len, so appending to
// one clone's Parameters must reallocate instead of writing into the shared
// backing array that other request-local clones (and the source) observe.
func TestCloneCallSharingToolParametersAppendDoesNotBleed(t *testing.T) {
	t.Parallel()

	params := make(jsoncodec.RawMessage, 2, 8)
	copy(params, `{}`)
	src := aipapi.Call{Tools: []aipapi.ToolDef{{Name: "tool", Parameters: params}}}
	first := cloneCallSharingToolParameters(src)
	second := cloneCallSharingToolParameters(src)

	first.Tools[0].Parameters = append(first.Tools[0].Parameters, '1')
	second.Tools[0].Parameters = append(second.Tools[0].Parameters, '2')

	if got := string(first.Tools[0].Parameters); got != `{}1` {
		t.Fatalf("first clone Parameters = %q, want append isolated from second clone", got)
	}
	if got := string(second.Tools[0].Parameters); got != `{}2` {
		t.Fatalf("second clone Parameters = %q, want %q", got, `{}2`)
	}
	if got := string(src.Tools[0].Parameters); got != `{}` {
		t.Fatalf("source Parameters = %q, want unchanged", got)
	}
}

// TestCloneCallSharingToolParametersToolDefFieldInventory guards the hand-
// maintained field handling in cloneToolsSharingParameters: it mirrors
// pkg/aipapi.cloneTools across the package boundary, so adding a field to
// ToolDef or CustomToolFormat must fail here until the sharing clone is
// audited for the new field's aliasing semantics.
func TestCloneCallSharingToolParametersToolDefFieldInventory(t *testing.T) {
	t.Parallel()

	requireStructFieldInventory(t, reflect.TypeOf(aipapi.ToolDef{}), []string{"Name", "Description", "Parameters", "Custom", "OriginalDeclaration"})
	requireStructFieldInventory(t, reflect.TypeOf(aipapi.CustomToolFormat{}), []string{"Type", "Syntax", "Definition"})
}

func requireStructFieldInventory(t *testing.T, typ reflect.Type, want []string) {
	t.Helper()
	got := make([]string, 0, typ.NumField())
	for i := range typ.NumField() {
		got = append(got, typ.Field(i).Name)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s fields = %v, want %v; audit cloneToolsSharingParameters for the new field", typ.Name(), got, want)
	}
}
