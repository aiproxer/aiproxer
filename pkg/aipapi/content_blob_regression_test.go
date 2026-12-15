package aipapi_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Replacing one JSON payload clears only its handle, including empty strings
// and raw null. As with ordinary string fields, JSON null is a no-op on text.
func TestContentBlobDecodeReplacement(t *testing.T) {
	blob := contentBlob(t, blobString("old"))
	part := aipapi.Part{Kind: aipapi.PartToolResult, TextBlob: blob, ContentBlob: blob}
	if err := json.Unmarshal([]byte(`{"text":"new"}`), &part); err != nil {
		t.Fatal(err)
	}
	if part.Text != "new" || part.TextBlob != nil || part.ContentBlob != blob {
		t.Fatal("Part text replacement must preserve omitted content")
	}
	if err := json.Unmarshal([]byte(`{"Content":null}`), &part); err != nil {
		t.Fatal(err)
	}
	if string(part.Content) != "null" || part.ContentBlob != nil {
		t.Fatal("raw null must replace Part.Content")
	}

	content := aipapi.ContentPart{TextBlob: blob, RefusalBlob: blob, FileDataBlob: blob}
	if err := json.Unmarshal([]byte(`{"text":null,"REFUSAL":"","file_data":"abc","-blob-text":null,"-blob-refusal":"ignored"}`), &content); err != nil {
		t.Fatal(err)
	}
	if content.TextBlob != blob || content.RefusalBlob != nil || content.FileDataBlob != nil || content.FileData != "abc" {
		t.Fatal("ordered text null must preserve its handle and strings must replace theirs")
	}

	result := aipapi.ToolResultItem{OutputBlob: blob, CustomOutputBlob: blob}
	if err := json.Unmarshal([]byte(`{"output":"new","custom_output":["raw"]}`), &result); err != nil {
		t.Fatal(err)
	}
	if result.OutputBlob != nil || result.CustomOutputBlob != nil || result.Output != "new" || string(result.CustomOutput) != `["raw"]` {
		t.Fatal("ordered result payloads must replace their handles")
	}
}

func TestInlinePartsMarshalRawAtJSONDepthLimit(t *testing.T) {
	raw := json.RawMessage(nestedJSON(10_000))
	for _, v := range []any{
		aipapi.Part{Kind: aipapi.PartToolResult, Content: raw},
		aipapi.ToolResultItem{CustomOutput: raw},
		aipapi.ContentPart{Kind: aipapi.ContentPartAnnotation, Annotation: &aipapi.AnnotationPart{Data: raw}},
	} {
		if _, err := json.Marshal(v); err != nil {
			t.Errorf("%T failed to marshal valid raw JSON: %v", v, err)
		}
	}
}

func TestSpilledJSONValidationPreservesDepthAndReadErrors(t *testing.T) {
	for _, depth := range []int{10_000, 10_001} {
		raw := nestedJSON(depth)
		blob := contentBlob(t, blobString(raw))
		call := callWith(itemWith(aipapi.ContentPart{Kind: aipapi.ContentPartJSON, TextBlob: blob}))
		if err := call.Validate(); (err == nil) != (depth == 10_000) {
			t.Fatalf("spilled JSON depth %d: %v", depth, err)
		}
	}
	for name, src := range map[string]aipapi.BlobSource{
		"short": declaredBlobLen{blobString: `"s"`, n: 5},
		"long":  declaredBlobLen{blobString: `"s"`, n: 2},
		"close": &testBlobSource{blobString: `"s"`, open: func() (io.ReadCloser, error) {
			return failingBlobReader{Reader: strings.NewReader(`"s"`), closeErr: errors.New("private")}, nil
		}},
		"read": &testBlobSource{blobString: `"s"`, open: func() (io.ReadCloser, error) {
			return failingBlobReader{readErr: errors.New("private")}, nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			blob := contentBlob(t, src)
			call := callWith(itemWith(aipapi.ContentPart{Kind: aipapi.ContentPartJSON, TextBlob: blob}))
			err := call.Validate()
			if err == nil || !strings.Contains(err.Error(), aipapi.ErrContentBlobRead.Error()) || strings.Contains(err.Error(), "private") {
				t.Fatalf("expected a sanitized source failure, got %v", err)
			}
		})
	}
}

func FuzzSpilledJSONMatchesInline(f *testing.F) {
	for _, seed := range []string{
		"", `"string"`, `["x",{"dup":1,"dup":-0.502e-1,"u":"\uD800"}]`,
		"\u2002\"x\"\v", "\"" + string([]byte{0xff}) + "\"", `[0,]`, `{"a":1,}`, `[-1E,0]`, `{"x":true} null`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data string) {
		src := &testBlobSource{blobString: blobString(data), open: func() (io.ReadCloser, error) {
			return io.NopCloser(iotest.OneByteReader(strings.NewReader(data))), nil
		}}
		blob := contentBlob(t, src)
		pairs := [][2]aipapi.Call{
			{
				callWith(itemWith(aipapi.ContentPart{Kind: aipapi.ContentPartJSON, Text: data})),
				callWith(itemWith(aipapi.ContentPart{Kind: aipapi.ContentPartJSON, TextBlob: blob})),
			},
			{
				callWith(toolCallItem("1"), toolResultItem(aipapi.ToolResultItem{CallID: "1", ProviderItemID: "p", CustomOutput: json.RawMessage(data)})),
				callWith(toolCallItem("1"), toolResultItem(aipapi.ToolResultItem{CallID: "1", ProviderItemID: "p", CustomOutputBlob: blob})),
			},
		}
		for _, pair := range pairs {
			if want, got := pair[0].Validate(), pair[1].Validate(); (want == nil) != (got == nil) || (want != nil && got.Error() != want.Error()) {
				t.Fatalf("inline Validate: %v, spilled Validate: %v", want, got)
			}
		}
	})
}

func TestMarshalCallMaterializesSpillForCapture(t *testing.T) {
	const payload = "<original>"
	blob, err := aipapi.NewContentBlob(blobString(payload))
	if err != nil {
		t.Fatal(err)
	}
	inline := aipapi.Call{Instructions: []aipapi.Message{}, Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: payload}}}}}
	part := aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}
	spilled := aipapi.Call{Instructions: []aipapi.Message{}, Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{part}}}}
	want, err := json.Marshal(inline)
	if err != nil {
		t.Fatal(err)
	}
	got, err := aipapi.MarshalCallJSON(&spilled)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("captured JSON = %s, want %s, error = %v", got, want, err)
	}
	if spilled.Items[0].Content[0].TextBlob != blob {
		t.Fatal("canonical capture changed the input")
	}
	if err := json.Unmarshal(got, &spilled); err != nil {
		t.Fatal(err)
	}
	if part := spilled.Items[0].Content[0]; part.Text != payload || part.TextBlob != nil {
		t.Fatal("canonical capture did not round-trip to inline content")
	}

	blob, err = aipapi.NewContentBlob(&testBlobSource{open: func() (io.ReadCloser, error) {
		return nil, errors.New("private path")
	}})
	if err != nil {
		t.Fatal(err)
	}
	spilled.Items[0].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}
	if got, err := aipapi.MarshalCallJSON(&spilled); got != nil || !errors.Is(err, aipapi.ErrContentBlobRead) {
		t.Fatalf("failed source should produce no capture and a sanitized error, got %q, %v", got, err)
	}
}

func nestedJSON(depth int) string {
	return strings.Repeat("[", depth) + "0" + strings.Repeat("]", depth)
}

func BenchmarkCanonicalBlobValidation(b *testing.B) {
	for _, size := range []int{32 << 10, 4 << 20} {
		name := "32KiB"
		if size > 32<<10 {
			name = "4MiB"
		}
		b.Run(name, func(b *testing.B) {
			raw := `"` + strings.Repeat("x", size) + `"`
			blob, err := aipapi.NewContentBlob(blobString(raw))
			if err != nil {
				b.Fatal(err)
			}
			for name, call := range map[string]aipapi.Call{
				"custom-result": callWith(toolCallItem("1"), toolResultItem(aipapi.ToolResultItem{CallID: "1", CustomOutputBlob: blob})),
				"json-text":     callWith(itemWith(aipapi.ContentPart{Kind: aipapi.ContentPartJSON, TextBlob: blob})),
			} {
				b.Run(name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						if err := call.Validate(); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}

// A sparse blob must materialize without mutating the caller's call:
// blob-free items keep their inline payloads, and the spilled part's
// inline text stays empty with its blob handle intact.
func TestMarshalCallJSON_SparseBlobLeavesOriginalUnchanged(t *testing.T) {
	blobText := strings.Repeat("s", 64)
	blob := contentBlob(t, blobString(blobText))
	call := &aipapi.Call{Items: []aipapi.Item{
		itemWith(aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "before"}),
		itemWith(aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}),
		itemWith(aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "after"}),
		toolResultItem(aipapi.ToolResultItem{CallID: "1", OutputBlob: blob}),
	}}
	data, err := aipapi.MarshalCallJSON(call)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"before", blobText, "after"} {
		if !bytes.Contains(data, []byte(want)) {
			t.Fatalf("marshaled call missing %q: %s", want, data)
		}
	}
	spilled := call.Items[1].Content[0]
	if spilled.Text != "" || spilled.TextBlob == nil {
		t.Fatalf("spilled part mutated: Text=%q TextBlob=%v", spilled.Text, spilled.TextBlob)
	}
	if got := call.Items[0].Content[0].Text; got != "before" {
		t.Fatalf("blob-free item mutated: %q", got)
	}
	result := call.Items[3].ToolResult
	if result == nil || result.Output != "" || result.OutputBlob == nil {
		t.Fatalf("tool result mutated: %+v", result)
	}
}

func BenchmarkMarshalCallJSONSpilled(b *testing.B) {
	text := strings.Repeat("x", 4<<10)
	blob, err := aipapi.NewContentBlob(blobString(strings.Repeat("y", 4<<10)))
	if err != nil {
		b.Fatal(err)
	}
	items := make([]aipapi.Item, 100)
	for i := range items {
		part := aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: text}
		if i == 50 {
			part = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}
		}
		items[i] = aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{part}}
	}
	call := &aipapi.Call{Items: items}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := aipapi.MarshalCallJSON(call); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCanonicalInlineTextMarshal(b *testing.B) {
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: strings.Repeat("x", 32<<10)}}}}}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := json.Marshal(call); err != nil {
			b.Fatal(err)
		}
	}
}
