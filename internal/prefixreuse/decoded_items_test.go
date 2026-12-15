package prefixreuse

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func orderedMessageItem(index int, text string) DecodedItem {
	return DecodedItem{
		SourceIndex: index,
		Outcome:     DecodedItems,
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage,
			ID:   "msg-0",
			Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, Text: text},
			},
		}},
	}
}

func orderedToolCallItem(index int) DecodedItem {
	return DecodedItem{
		SourceIndex: index,
		Outcome:     DecodedItems,
		Items: []aipapi.Item{{
			Kind:   aipapi.ItemKindToolCall,
			ID:     "tool_call-1",
			Status: aipapi.ItemStatusCompleted,
			ToolCall: &aipapi.ToolCallItem{
				CallID: "c1", Name: "multi__get", Arguments: "{}",
			},
		}},
		Namespace: NamespaceReplay{
			Kind: NamespaceReplayProjected, Namespace: "multi", Name: "get",
		},
	}
}

func TestValueOwnerRefusalFormRetainsAndCharges(t *testing.T) {
	var part aipapi.ContentPart
	if err := json.Unmarshal([]byte(`{"kind":"refusal","refusal":"no","chat_refusal_content":"null"}`), &part); err != nil {
		t.Fatal(err)
	}
	owner := valueOwner{ok: true, clone: true}
	got := owner.contentPart(part)
	wire, err := json.Marshal(got)
	if err != nil || !strings.Contains(string(wire), `"chat_refusal_content":"null"`) {
		t.Fatalf("refusal form lost: %s (%v)", wire, err)
	}
	if !owner.ok || owner.bytes != int64(len("refusal")+len("no")+len("null")) {
		t.Fatalf("refusal form charge = %d, ok = %v", owner.bytes, owner.ok)
	}
}

func TestValueOwnerRawOutputRetainsAndCharges(t *testing.T) {
	original := aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c", Output: "null", RawOutput: true}}
	owner := valueOwner{ok: true, clone: true}
	got := owner.item(original)
	wantBytes := int64(unsafe.Sizeof(aipapi.Item{})+unsafe.Sizeof(aipapi.ToolResultItem{})) + int64(len("tool_result")+1+4)
	if !owner.ok || owner.bytes != wantBytes || !reflect.DeepEqual(got, original) || got.ToolResult == original.ToolResult {
		t.Fatalf("raw result ownership/charge: got=%+v bytes=%d want=%d ok=%v", got, owner.bytes, wantBytes, owner.ok)
	}
	original.ToolResult.RawOutput = false
	if !got.ToolResult.RawOutput {
		t.Fatal("returned raw output aliases the source")
	}
}

func TestCustomSpelling_ValueOwnerRetainsAndCharges(t *testing.T) {
	original := aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "work", CustomTool: true, Arguments: "a", CustomArgumentJSON: `"\u0061"`}}
	owner := valueOwner{ok: true, clone: true}
	got := owner.item(original)
	want := int64(unsafe.Sizeof(aipapi.Item{})+unsafe.Sizeof(aipapi.ToolCallItem{})) + int64(len("tool_call")+1+4+1+8)
	if !owner.ok || owner.bytes != want || !reflect.DeepEqual(original, got) || got.ToolCall == original.ToolCall {
		t.Fatalf("retained spelling ownership/charge: got=%+v bytes=%d want=%d ok=%v", got, owner.bytes, want, owner.ok)
	}
	original.ToolCall.CustomArgumentJSON = `"changed"`
	if got.ToolCall.CustomArgumentJSON != `"\u0061"` {
		t.Fatal("cache copy aliases original")
	}
}

func TestValueOwnerItem_ReferenceFieldsRequireExplicitHandling(t *testing.T) {
	for _, tc := range []struct {
		typ    reflect.Type
		fields string
	}{
		{reflect.TypeFor[aipapi.Item](), "Kind ID Status Role Phase Content Reference ToolCall ToolResult Reasoning Compaction Extension MessageEnvelope"},
		{reflect.TypeFor[aipapi.ContentPart](), "Kind Text TextBlob ImageRef ImageMIME FileRef FileData FileDataBlob FileMIME FileName VideoRef VideoMIME Refusal ChatRefusalContent RefusalBlob Reasoning Summary Annotation AssistantRef Extension"},
		{reflect.TypeFor[aipapi.ToolCallItem](), "CallID Name Arguments CustomArgumentJSON ProviderItemID"},
		{reflect.TypeFor[aipapi.ToolResultItem](), "CallID Name Output OutputBlob Parts CustomOutput CustomOutputBlob ProviderItemID"},
		{reflect.TypeFor[aipapi.ReasoningItem](), "Reasoning"},
		{reflect.TypeFor[aipapi.ReasoningPart](), "Dialect ID Status Text Signature Opaque Summary Content EncryptedContent"},
		{reflect.TypeFor[aipapi.CompactionItem](), "EncapsulatedID Dialect Implementor EncryptedContent Opaque"},
		{reflect.TypeFor[aipapi.OpaqueExtension](), "Namespace Type Implementor Direction Data"},
		{reflect.TypeFor[aipapi.ItemReference](), "ID"},
		{reflect.TypeFor[aipapi.AnnotationPart](), "Type Data"},
		{reflect.TypeFor[aipapi.ExtensionContentPart](), "Namespace Type Implementor Data"},
	} {
		t.Run(tc.typ.Name(), func(t *testing.T) {
			handled := make(map[string]bool)
			for _, name := range strings.Fields(tc.fields) {
				handled[name] = true
			}
			for i := range tc.typ.NumField() {
				field := tc.typ.Field(i)
				switch field.Type.Kind() {
				case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr, reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
					continue
				}
				if !handled[field.Name] {
					t.Errorf("valueOwner must clone or refuse new reference-bearing field %s.%s (%s)", tc.typ.Name(), field.Name, field.Type)
				}
				delete(handled, field.Name)
			}
			if len(handled) != 0 {
				t.Errorf("ownership guard lists absent fields: %v", handled)
			}
		})
	}
}

func TestStore_DecodedItemsCopiesDetachAndChargeExactly(t *testing.T) {
	items := []DecodedItem{
		orderedMessageItem(0, "alpha"),
		orderedToolCallItem(1),
		{
			SourceIndex: 2,
			Outcome:     DecodedItems,
			Items: []aipapi.Item{{
				Kind: aipapi.ItemKindToolResult,
				ID:   "tool_result-2",
				ToolResult: &aipapi.ToolResultItem{
					CallID: "c1", Name: "multi__get", Output: "ok",
					CustomOutput: []byte(`{"r":1}`),
				},
			}},
			Namespace: NamespaceReplay{Kind: NamespaceReplayResult, Namespace: "multi"},
		},
		{
			SourceIndex: 3,
			Outcome:     DecodedItems,
			Items: []aipapi.Item{{
				Kind: aipapi.ItemKindReasoning,
				ID:   "reasoning-3",
				Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
					Dialect: "d", Text: "thought", Opaque: []byte(`{"x":1}`),
				}},
			}},
		},
	}
	view := testView(`{"i":0}`, `{"i":1}`, `{"i":2}`, `{"i":3}`)
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	seedDecoded(t, f, view, items)

	wantData := int64(4 * unsafe.Sizeof(historyItem{}))
	wantData += int64(unsafe.Sizeof(aipapi.Item{})) + 7 + 5 + 4 + int64(unsafe.Sizeof(aipapi.ContentPart{})) + 4 + 5                                                   // message item
	wantData += int64(unsafe.Sizeof(aipapi.Item{})) + int64(unsafe.Sizeof(aipapi.ToolCallItem{})) + 9 + 11 + 9 + 2 + 10 + 2 + 5 + 3                                    // tool call + namespace
	wantData += int64(unsafe.Sizeof(aipapi.Item{})) + int64(unsafe.Sizeof(aipapi.ToolResultItem{})) + 11 + 13 + 2 + 10 + 2 + 7 + 5                                     // tool result + namespace
	wantData += int64(unsafe.Sizeof(aipapi.Item{})) + int64(unsafe.Sizeof(aipapi.ReasoningItem{})) + int64(unsafe.Sizeof(aipapi.ReasoningPart{})) + 9 + 11 + 1 + 7 + 7 // reasoning
	for _, raw := range []string{`{"i":0}`, `{"i":1}`, `{"i":2}`, `{"i":3}`} {
		wantData += int64(len(raw))
	}
	wantCharge := storeBytes + entryBytes + segmentBytes + segmentPtrBytes + wantData +
		int64(len(f.scope.Key)+len(f.scope.ALegID))
	if got := f.b.Stats().Bytes; got != wantCharge {
		t.Fatalf("ordered retained charge=%d want %d", got, wantCharge)
	}

	l := f.acquire(t, 2)
	first, err := l.Verify(t.Context(), input(2), view)
	if err != nil || !reflect.DeepEqual(first.Items, items) {
		t.Fatalf("copy fidelity: %+v err=%v", first.Items, err)
	}
	// Neither the seeded originals nor a returned copy may share mutable backing.
	items[1].Items[0].ToolCall.Name = "changed original"
	items[2].Items[0].ToolResult.CustomOutput[1] = 'X'
	first.Items[0].Items[0].Content[0].Text = "changed output"
	first.Items[1].Items[0].ToolCall.Arguments = "changed"
	first.Items[3].Items[0].Reasoning.Reasoning.Opaque[1] = 'Y'
	again, err := l.Verify(t.Context(), input(2), view)
	if err != nil {
		t.Fatal(err)
	}
	got := again.Items
	if got[0].Items[0].Content[0].Text != "alpha" || got[1].Items[0].ToolCall.Name != "multi__get" ||
		got[1].Items[0].ToolCall.Arguments != "{}" || string(got[2].Items[0].ToolResult.CustomOutput) != `{"r":1}` ||
		string(got[3].Items[0].Reasoning.Reasoning.Opaque) != `{"x":1}` {
		t.Fatalf("shared mutable backing leaked into retained copy: %+v", got)
	}
	l.Release()
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("ordered retention leaked charges: %+v", got)
	}
}

func TestStore_DecodedItemsRefusalsStayCold(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	view := testView(`{"a":1}`)
	good := orderedMessageItem(0, "alpha")
	cases := []DecodedItem{
		{SourceIndex: 0, Outcome: DecodedItems, Message: aipapi.Message{Role: aipapi.RoleUser}, Items: good.Items},
		{SourceIndex: 0, Outcome: DecodedMessage, Items: good.Items},
		{SourceIndex: 0, Outcome: OmittedMalformedHistory, Items: good.Items},
		{SourceIndex: 0, Outcome: DecodedItems},
		{SourceIndex: 0, Outcome: DecodedItems, Items: []aipapi.Item{{
			Kind:       aipapi.ItemKindToolResult,
			ToolResult: &aipapi.ToolResultItem{CallID: "c", OutputBlob: &aipapi.ContentBlob{}},
		}}},
		{SourceIndex: 0, Outcome: DecodedItems, Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: &aipapi.ContentBlob{}}},
		}}},
		{
			SourceIndex: 0, Outcome: DecodedItems, Items: good.Items,
			Namespace: NamespaceReplay{Kind: NamespaceReplayKind(99)},
		},
	}
	// Correct the DecodedMessage case to a well-formed legacy message carrying
	// items, which is exactly the mixed representation that must be refused.
	cases[1].Message = aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("alpha")}}
	for i, item := range cases {
		before := f.b.Stats()
		if c, ok := f.s.StageDecoded(t.Context(), input(1), view, []DecodedItem{item}); ok {
			c.Discard()
			t.Fatalf("case %d: unprovable representation retained", i)
		}
		if f.b.Stats() != before {
			t.Fatalf("case %d: refusal changed retained charges", i)
		}
	}
	f.s.Close()
}

func TestStore_DecodedItemsStageFromVerifiedBase(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	first := orderedMessageItem(0, "alpha")
	second := orderedToolCallItem(1)
	seedDecoded(t, f, testView(`{"i":0}`), []DecodedItem{first})

	l := f.acquire(t, 2)
	current := testView(`{"i":0}`, `{"i":1}`)
	if _, err := l.Verify(t.Context(), input(2), current); err != nil {
		t.Fatal(err)
	}
	pin, ok := l.Base()
	if !ok {
		t.Fatal("pin refused")
	}
	cand, ok := f.s.StageDecodedFrom(t.Context(), input(2), current, []DecodedItem{first, second}, pin)
	pin.Release()
	if !ok {
		t.Fatal("staging ordered items from the verified base refused")
	}
	l.Release()
	if !f.s.Publish(t.Context(), cand) {
		t.Fatal("publication refused")
	}

	next := f.acquire(t, 3)
	got, err := next.Verify(t.Context(), input(3), current)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Items, []DecodedItem{first, second}) {
		t.Fatalf("staged-from-base fidelity: %+v", got.Items)
	}
	next.Release()
	f.s.Close()
	if got := f.b.Stats(); got != (BudgetStats{}) {
		t.Fatalf("base staging leaked charges: %+v", got)
	}
}
