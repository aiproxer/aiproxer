package aipapi_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type expectedBlobSlot struct {
	blob  *aipapi.ContentBlob
	raw   bool
	exact bool
}

func fillBlobFields(t *testing.T, value any, owner string, expected map[string]expectedBlobSlot) {
	t.Helper()
	elem := reflect.ValueOf(value).Elem()
	blobType := reflect.TypeFor[*aipapi.ContentBlob]()
	rawType := reflect.TypeFor[json.RawMessage]()
	for i := range elem.NumField() {
		field := elem.Type().Field(i)
		if field.Type != blobType {
			continue
		}
		inlineName := strings.TrimSuffix(field.Name, "Blob")
		inline, ok := elem.Type().FieldByName(inlineName)
		if !ok {
			t.Fatalf("%s has blob field %s without inline field %s", owner, field.Name, inlineName)
		}
		name := owner + "." + inlineName
		blob := contentBlob(t, blobString(fmt.Sprintf("%s-%d", name, i)))
		elem.Field(i).Set(reflect.ValueOf(blob))
		expected[name] = expectedBlobSlot{blob: blob, raw: inline.Type == rawType}
	}
}

func TestWalkBlobSlotsVisitsEveryBlobField(t *testing.T) {
	t.Parallel()
	expected := make(map[string]expectedBlobSlot)
	part := &aipapi.Part{Kind: aipapi.PartToolResult, ToolCallID: "1", CustomTool: true}
	content := &aipapi.ContentPart{Kind: aipapi.ContentPartText}
	result := &aipapi.ToolResultItem{CallID: "2"}
	fillBlobFields(t, part, "Part", expected)
	fillBlobFields(t, content, "ContentPart", expected)
	fillBlobFields(t, result, "ToolResultItem", expected)
	result.Parts = []aipapi.ContentPart{*content}
	for name, slot := range expected {
		slot.exact = name == "Part.Content" || name == "ToolResultItem.CustomOutput"
		expected[name] = slot
	}
	call := aipapi.Call{
		Instructions: []aipapi.Message{{Parts: []aipapi.Part{*part}}},
		Messages:     []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{*part}}},
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, Content: []aipapi.ContentPart{*content}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: result},
		},
	}
	seen := make(map[string]int, len(expected))
	if err := aipapi.WalkBlobSlots(&call, func(value aipapi.BlobSlotValue) error {
		slot, ok := expected[value.Name]
		if !ok {
			return fmt.Errorf("walker visited unexpected slot %s", value.Name)
		}
		seen[value.Name]++
		if *value.Blob != slot.blob {
			return fmt.Errorf("walker visited %s with the wrong blob", value.Name)
		}
		if slot.raw != (value.Raw != nil) || slot.raw == (value.Text != nil) {
			return fmt.Errorf("walker exposed the wrong inline field for %s", value.Name)
		}
		if value.ExactJSON != slot.exact {
			return fmt.Errorf("walker exact JSON for %s = %t, want %t", value.Name, value.ExactJSON, slot.exact)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for name := range expected {
		want := 1
		if strings.HasPrefix(name, "Part.") || strings.HasPrefix(name, "ContentPart.") {
			want = 2
		}
		if seen[name] != want {
			t.Errorf("walker visited %s %d times, want %d", name, seen[name], want)
		}
	}
	if !aipapi.HasContentBlobs(call) {
		t.Fatal("HasContentBlobs missed a spilled call")
	}
	if aipapi.HasContentBlobs(aipapi.Call{}) {
		t.Fatal("HasContentBlobs reported an empty call")
	}
	inline := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("text")}}}}
	if aipapi.HasContentBlobs(inline) {
		t.Fatal("HasContentBlobs reported an inline-only call")
	}
}

func TestBlobEligibilityPredicates(t *testing.T) {
	t.Parallel()
	for _, kind := range []aipapi.PartKind{
		aipapi.PartText, aipapi.PartRefusal, aipapi.PartImageRef, aipapi.PartFileRef,
		aipapi.PartToolResult, aipapi.PartJSON, aipapi.PartReasoning,
	} {
		wantText := kind == aipapi.PartText || kind == aipapi.PartRefusal || kind == aipapi.PartToolResult
		if got := aipapi.PartTextBlobAllowed(kind); got != wantText {
			t.Errorf("PartTextBlobAllowed(%q) = %t, want %t", kind, got, wantText)
		}
		if got, want := aipapi.PartContentBlobAllowed(kind), kind == aipapi.PartToolResult; got != want {
			t.Errorf("PartContentBlobAllowed(%q) = %t, want %t", kind, got, want)
		}
	}
	for _, kind := range []aipapi.ContentPartKind{
		aipapi.ContentPartText, aipapi.ContentPartImageRef, aipapi.ContentPartFileRef,
		aipapi.ContentPartVideoRef, aipapi.ContentPartRefusal, aipapi.ContentPartReasoning,
		aipapi.ContentPartSummary, aipapi.ContentPartAnnotation, aipapi.ContentPartAssistantRef,
		aipapi.ContentPartJSON, aipapi.ContentPartToolResult, aipapi.ContentPartExtension,
	} {
		want := kind == aipapi.ContentPartText || kind == aipapi.ContentPartToolResult || kind == aipapi.ContentPartJSON
		if got := aipapi.ContentPartTextBlobAllowed(kind); got != want {
			t.Errorf("ContentPartTextBlobAllowed(%q) = %t, want %t", kind, got, want)
		}
	}
}
