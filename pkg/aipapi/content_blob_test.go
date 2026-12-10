package aipapi_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type blobString string

func (s blobString) Len() int64       { return int64(len(s)) }
func (s blobString) SHA256() [32]byte { return sha256.Sum256([]byte(s)) }
func (s blobString) Open() (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(string(s))), nil
}

func contentBlob(t *testing.T, src aipapi.BlobSource) *aipapi.ContentBlob {
	t.Helper()
	blob, err := aipapi.NewContentBlob(src)
	if err != nil {
		t.Fatal(err)
	}
	return blob
}

func TestContentBlobFileDataHasCanonicalJSONParity(t *testing.T) {
	const data = "aGVsbG8="
	blob := contentBlob(t, blobString(data))
	for _, ref := range []string{"", "file-1"} {
		inline := aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: ref, FileData: data}
		spilled := aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: ref, FileDataBlob: blob}
		want, err := json.Marshal(inline)
		if err != nil {
			t.Fatal(err)
		}
		materialized, err := aipapi.MaterializeBlobs(callWith(itemWith(spilled)))
		if err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(materialized.Items[0].Content[0])
		if err != nil {
			t.Fatal(err)
		}
		literal := `{"kind":"file_ref","file_data":"aGVsbG8="}`
		if ref != "" {
			literal = `{"kind":"file_ref","file_ref":"file-1","file_data":"aGVsbG8="}`
		}
		if string(got) != literal || string(want) != literal {
			t.Fatalf("spilled JSON = %s, inline JSON = %s, want %s", got, want, literal)
		}
		roundTrip := spilled
		if err := json.Unmarshal(got, &roundTrip); err != nil {
			t.Fatal(err)
		}
		if roundTrip.FileData != data || roundTrip.FileRef != ref || roundTrip.FileDataBlob != nil {
			t.Fatalf("canonical fields did not round-trip: %+v", roundTrip)
		}
	}
}

func TestContentBlobEmptyRawPartDoesNotBecomeNull(t *testing.T) {
	spilled := aipapi.Call{Messages: []aipapi.Message{{Parts: []aipapi.Part{{
		Kind: aipapi.PartToolResult, ToolCallID: "1", ContentBlob: contentBlob(t, blobString("")),
	}}}}}
	materialized, err := aipapi.MaterializeBlobs(spilled)
	if err != nil {
		t.Fatal(err)
	}
	content := materialized.Messages[0].Parts[0].Content
	if content == nil || len(content) != 0 {
		t.Fatalf("zero-byte raw presence lost: %#v", content)
	}
	if _, err := aipapi.MarshalCallJSON(&spilled); err == nil {
		t.Fatal("zero-byte raw JSON must fail explicitly, not serialize as null")
	}
}

func TestContentBlobCanonicalJSONAndMaterialization(t *testing.T) {
	const quoted = "<output>&\"\n\xff"
	const jsonText = `{"answer":"<ok>&"}`
	const raw = ` [ "<ok>", {"status":true} ] `
	const refusal = "refusal <&>"
	textBlob := contentBlob(t, blobString(quoted))
	jsonBlob := contentBlob(t, blobString(jsonText))
	rawBlob := contentBlob(t, blobString(raw))
	refusalBlob := contentBlob(t, blobString(refusal))
	fileBlob := contentBlob(t, blobString("aGVsbG8="))
	cases := []struct {
		name            string
		inline, spilled aipapi.Call
	}{
		{"legacy", aipapi.Call{
			Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart(quoted)}}},
			Messages: []aipapi.Message{
				{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartRefusal, Text: refusal}}},
				{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "1", Content: json.RawMessage(raw)}}},
			},
		}, aipapi.Call{
			Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: textBlob}}}},
			Messages: []aipapi.Message{
				{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartRefusal, TextBlob: refusalBlob}}},
				{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "1", ContentBlob: rawBlob}}},
			},
		}},
		{"ordered", aipapi.Call{Items: []aipapi.Item{
			itemWith(aipapi.ContentPart{Kind: aipapi.ContentPartJSON, Text: jsonText}, aipapi.ContentPart{Kind: aipapi.ContentPartRefusal, Refusal: refusal}),
			toolCallItem("1"), toolResultItem(aipapi.ToolResultItem{CallID: "1", Output: quoted}),
			toolCallItem("2"), toolResultItem(aipapi.ToolResultItem{CallID: "2", CustomOutput: json.RawMessage(raw)}),
			toolCallItem("3"), toolResultItem(aipapi.ToolResultItem{CallID: "3", Parts: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartToolResult, Text: quoted}, {Kind: aipapi.ContentPartFileRef, FileRef: "file-1", FileData: "aGVsbG8="},
			}}),
		}}, aipapi.Call{Items: []aipapi.Item{
			itemWith(aipapi.ContentPart{Kind: aipapi.ContentPartJSON, TextBlob: jsonBlob}, aipapi.ContentPart{Kind: aipapi.ContentPartRefusal, RefusalBlob: refusalBlob}),
			toolCallItem("1"), toolResultItem(aipapi.ToolResultItem{CallID: "1", OutputBlob: textBlob}),
			toolCallItem("2"), toolResultItem(aipapi.ToolResultItem{CallID: "2", CustomOutputBlob: rawBlob}),
			toolCallItem("3"), toolResultItem(aipapi.ToolResultItem{CallID: "3", Parts: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartToolResult, TextBlob: textBlob}, {Kind: aipapi.ContentPartFileRef, FileRef: "file-1", FileDataBlob: fileBlob},
			}}),
		}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.spilled.Validate(); err != nil {
				t.Fatalf("spilled call rejected: %v", err)
			}
			for i := range tc.inline.Items {
				if got, want := tc.spilled.Items[i].PayloadBytes(), tc.inline.Items[i].PayloadBytes(); got != want {
					t.Fatalf("item %d payload bytes = %d, want %d", i, got, want)
				}
			}
			before := aipapi.CloneCall(tc.spilled)
			materialized, err := aipapi.MaterializeBlobs(tc.spilled)
			if err != nil || !reflect.DeepEqual(materialized, tc.inline) {
				t.Fatalf("materialization did not return byte-exact inline fields: %v", err)
			}
			for _, escape := range []bool{true, false} {
				want := encodeBlobTestJSON(t, tc.inline, escape)
				got := encodeBlobTestJSON(t, materialized, escape)
				if bytes.Contains(got, []byte("<")) == escape {
					t.Fatalf("canonical JSON did not honor escape HTML = %t", escape)
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("JSON parity (escape HTML = %t):\ngot  %s\nwant %s", escape, got, want)
				}
				var roundTrip, inlineRoundTrip aipapi.Call
				if err := json.Unmarshal(got, &roundTrip); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(want, &inlineRoundTrip); err != nil || !reflect.DeepEqual(roundTrip, inlineRoundTrip) {
					t.Fatalf("decode did not restore ordinary canonical fields: %v", err)
				}
			}
			if !reflect.DeepEqual(tc.spilled, before) {
				t.Fatal("materialization replaced the source call's blob slots")
			}
		})
	}
}

func toolCallItem(id string) aipapi.Item {
	return aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: id, Name: "work"}}
}

func toolResultItem(tr aipapi.ToolResultItem) aipapi.Item {
	return aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: &tr}
}

func encodeBlobTestJSON(t *testing.T, call aipapi.Call, escape bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(escape)
	if err := enc.Encode(call); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestContentBlobOpenAndMetadataMatchInline(t *testing.T) {
	const data = " \"café\\u0026\" "
	source := &testBlobSource{blobString: data}
	blob := contentBlob(t, source)
	for _, b := range []*aipapi.ContentBlob{nil, blob} {
		p := aipapi.Part{Kind: aipapi.PartToolResult, ContentBlob: b}
		if b == nil {
			p.Content = json.RawMessage(data)
		}
		before := source.opens
		if p.ContentLen() != int64(len(data)) || p.ContentSHA256() != sha256.Sum256([]byte(data)) || source.opens != before {
			t.Fatal("raw length/digest must describe the exact bytes without opening them")
		}
		r1, err := p.OpenContent()
		if err != nil {
			t.Fatal(err)
		}
		prefix := make([]byte, 3)
		if _, err := io.ReadFull(r1, prefix); err != nil {
			t.Fatal(err)
		}
		r2, err := p.OpenContent()
		if err != nil {
			t.Fatal(err)
		}
		full, err := io.ReadAll(r2)
		if err != nil || string(full) != data {
			t.Fatalf("second open = %q, %v; want offset-zero %q", full, err, data)
		}
		if err := r2.Close(); err != nil {
			t.Fatal(err)
		}
		rest, err := io.ReadAll(r1)
		if err != nil || string(prefix)+string(rest) != data {
			t.Fatalf("first reader interfered with second: %q, %v", rest, err)
		}
		if err := r1.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

type testBlobSource struct {
	blobString
	opens int
	open  func() (io.ReadCloser, error)
}

func (s *testBlobSource) Open() (io.ReadCloser, error) {
	s.opens++
	if s.open != nil {
		return s.open()
	}
	return s.blobString.Open()
}

type declaredBlobLen struct {
	blobString
	n int64
}

func (s declaredBlobLen) Len() int64 { return s.n }

func TestContentBlobValidationPreservesInlineRules(t *testing.T) {
	large := func(n int) *aipapi.ContentBlob {
		return contentBlob(t, declaredBlobLen{n: int64(n)})
	}
	b := func(s string) *aipapi.ContentBlob { return contentBlob(t, blobString(s)) }
	ordered := func(cp aipapi.ContentPart) aipapi.Call { return callWith(itemWith(cp)) }
	result := func(tr aipapi.ToolResultItem) aipapi.Call {
		tr.CallID = "1"
		return callWith(toolCallItem("1"), toolResultItem(tr))
	}
	legacy := func(p aipapi.Part) aipapi.Call {
		return aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleTool, Parts: []aipapi.Part{p}}}}
	}
	for _, tc := range []struct {
		name  string
		call  aipapi.Call
		field string
	}{
		{"text size", ordered(aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: large(aipapi.MaxPartTextBytes + 1)}), "Items[0].Content[0].Text"},
		{"file size", ordered(aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileDataBlob: large(aipapi.MaxFileDataBytes + 1)}), "Items[0].Content[0].FileData"},
		{"file ref size", ordered(aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: strings.Repeat("x", aipapi.MaxRefStringBytes+1), FileDataBlob: b("aGVsbG8=")}), "Items[0].Content[0].FileRef"},
		{"empty file", ordered(aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileDataBlob: b("")}), "Items[0].Content[0].FileRef"},
		{"invalid kind", ordered(aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "text", RefusalBlob: b("refused")}), "Items[0].Content[0].Refusal"},
		{"invalid handle", ordered(aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: &aipapi.ContentBlob{}}), "Items[0].Content[0].Text"},
		{"inline conflict", ordered(aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileData: "inline", FileDataBlob: b("spilled")}), "Items[0].Content[0].FileData"},
		{"json text grammar", ordered(aipapi.ContentPart{Kind: aipapi.ContentPartJSON, TextBlob: b("[")}), "Items[0].Content[0].Text"},
		{"ordinary result size", result(aipapi.ToolResultItem{OutputBlob: large(aipapi.MaxPartTextBytes + 1)}), "Items[1].ToolResult.Output"},
		{"ordinary output or parts", result(aipapi.ToolResultItem{OutputBlob: b("text"), Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "other"}}}), "Items[1].ToolResult"},
		{"function vs custom", result(aipapi.ToolResultItem{OutputBlob: b("text"), CustomOutputBlob: b(`"raw"`)}), "Items[1].ToolResult"},
		{"custom output shape", result(aipapi.ToolResultItem{CustomOutputBlob: b(`{"bad":true}`)}), "Items[1].ToolResult"},
		{"legacy raw size", legacy(aipapi.Part{Kind: aipapi.PartToolResult, ToolCallID: "1", ContentBlob: large(aipapi.MaxPartJSONBytes + 1)}), "Messages[0].Parts[0].Content"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err *aipapi.ValidationError
			if got := tc.call.Validate(); !errors.As(got, &err) || err.Field != tc.field {
				t.Fatalf("Validate = %v, want invalid field %s", got, tc.field)
			}
		})
	}
	malformed := legacy(aipapi.Part{Kind: aipapi.PartToolResult, ToolCallID: "1", ContentBlob: b("[")})
	if err := malformed.Validate(); err != nil {
		t.Fatalf("legacy ordinary result grammar is checked only upon serialization: %v", err)
	}
	materialized, err := aipapi.MaterializeBlobs(malformed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := json.Marshal(materialized); err == nil {
		t.Fatal("marshal accepted malformed raw tool output")
	}
	deep := strings.Repeat("[", aipapi.MaxJSONDepth+1) + "0" + strings.Repeat("]", aipapi.MaxJSONDepth+1)
	oversize := `"` + strings.Repeat("a", aipapi.MaxPartJSONBytes) + `"`
	for _, raw := range []string{deep, oversize} {
		if err := result(aipapi.ToolResultItem{CustomOutputBlob: b(raw)}).Validate(); err != nil {
			t.Fatalf("ordered custom result acquired a new depth or size limit: %v", err)
		}
	}
}

func TestContentBlobProjectionPreservesRepresentablePayloads(t *testing.T) {
	source := &testBlobSource{blobString: "refused or tool output"}
	blob := contentBlob(t, source)
	legacy := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartRefusal, TextBlob: blob}, {
			Kind: aipapi.PartJSON, ToolCallID: "1", ToolName: "work", Content: json.RawMessage(`{}`),
		}}},
		{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "1", TextBlob: blob}}},
	}}
	clone := aipapi.CloneCall(legacy)
	if clone.Messages[0].Parts[0].TextBlob != blob || clone.Messages[1].Parts[0].TextBlob != blob {
		t.Fatal("CloneCall did not share the immutable handle")
	}
	for _, items := range [][]aipapi.Item{aipapi.NormalizedItems(clone), aipapi.NormalizedItemsCapped(clone, 2)} {
		if items[0].Content[0].RefusalBlob != blob || items[1].Content[0].TextBlob != blob {
			t.Fatal("normalization lost refusal or tool text")
		}
	}
	items, _, err := aipapi.ProjectLegacyToOrderedItems(clone, aipapi.DefaultOrderedItemProjectionTarget())
	if err != nil {
		t.Fatal(err)
	}
	if items[0].Content[0].RefusalBlob != blob || items[2].ToolResult.OutputBlob != blob {
		t.Fatal("ordered projection lost refusal or tool output")
	}
	ordered, err := aipapi.AdaptCallForCandidate(clone, aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{}))
	if err != nil {
		t.Fatal(err)
	}
	target := aipapi.LegacyProjectionTarget{Caps: aipapi.BackendCaps{aipapi.CapabilityAssistantRefusal: {}}}
	view, err := aipapi.ProjectItemsToLegacyView(aipapi.CloneCall(ordered), target)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Messages) != 2 || len(view.Messages[0].Parts) != 2 {
		t.Fatalf("original assistant/tool boundaries lost: %#v", view.Messages)
	}
	if view.Messages[0].Parts[0].TextBlob != blob || view.Messages[1].Parts[0].TextBlob != blob || source.opens != 0 {
		t.Fatal("clone, validation, or view projection lost a handle or opened a string payload")
	}

	clone.Messages[1].Parts[0].TextBlob = nil
	clone.Messages[1].Parts[0].ContentBlob = contentBlob(t, blobString(`"decoded\noutput"`))
	items, _, err = aipapi.ProjectLegacyToOrderedItems(clone, aipapi.DefaultOrderedItemProjectionTarget())
	if err != nil || !items[2].ToolResult.RawOutput || items[2].ToolResult.OutputBlob != clone.Messages[1].Parts[0].ContentBlob {
		t.Fatalf("raw projection did not retain the exact JSON string blob: %v", err)
	}
	unavailable := &testBlobSource{blobString: `"failed"`, open: func() (io.ReadCloser, error) {
		return nil, errors.New("/tmp/private")
	}}
	clone.Messages[1].Parts[0].ContentBlob = contentBlob(t, unavailable)
	if items, _, err := aipapi.ProjectLegacyToOrderedItems(clone, aipapi.DefaultOrderedItemProjectionTarget()); items != nil || !errors.Is(err, aipapi.ErrContentBlobRead) {
		t.Fatalf("projection must fail rather than substitute empty output: %v", err)
	}
	clone.Messages[1].Role = aipapi.RoleUser
	// User-role tool results now split like tool-role results, so the
	// blob is opened (and its read failure surfaced) instead of being
	// rejected as an unsupported content part.
	if items, _, err := aipapi.ProjectLegacyToOrderedItems(clone, aipapi.DefaultOrderedItemProjectionTarget()); items != nil || !errors.Is(err, aipapi.ErrContentBlobRead) || unavailable.opens != 2 {
		t.Fatalf("user-role raw result must surface blob read failure like the tool-role path: %v (opens=%d)", err, unavailable.opens)
	}
}

func TestContentBlobFileDataLegacyProjection(t *testing.T) {
	const data = "aGVsbG8="
	const ref, mime, name = "file-1", "text/plain", "note.txt"
	source := &testBlobSource{blobString: data}
	blob := contentBlob(t, source)
	for _, tc := range []struct {
		name string
		part aipapi.ContentPart
	}{
		{"inline", aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileData: data}},
		{"blob", aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileDataBlob: blob}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := aipapi.LegacyProjectionTarget{Caps: aipapi.BackendCaps{aipapi.CapabilityDocuments: {}}}
			t.Run("with_reference", func(t *testing.T) {
				part := tc.part
				part.FileRef, part.FileMIME, part.FileName = ref, mime, name
				call := callWith(itemWith(part))
				view, err := aipapi.ProjectItemsToLegacyView(call, target)
				if err != nil {
					t.Fatal(err)
				}
				want := []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.FilePart(ref, mime, name)}}}
				if !reflect.DeepEqual(view.Messages, want) {
					t.Fatalf("legacy messages = %+v, want %+v", view.Messages, want)
				}
				if got := call.Items[0].Content[0]; got.FileData != part.FileData || got.FileDataBlob != part.FileDataBlob {
					t.Fatal("legacy projection changed the canonical file data")
				}
			})
			t.Run("data_only", func(t *testing.T) {
				call := callWith(itemWith(tc.part))
				view, err := aipapi.ProjectItemsToLegacyView(call, target)
				var projectionErr *aipapi.ProjectionError
				if !errors.As(err, &projectionErr) || projectionErr.Reason != aipapi.ProjectionReasonUnsupportedContent || view.Messages != nil {
					t.Fatalf("file data without a reference must be unrepresentable in legacy projection: %v", err)
				}
			})
		})
	}
	if source.opens != 0 {
		t.Fatalf("legacy projection opened file data %d times", source.opens)
	}
}

func TestContentBlobReadFailuresAreExplicitAndSanitized(t *testing.T) {
	const sensitive = "/tmp/private-path payload-secret"
	sourceErr := errors.New(sensitive)
	for name, open := range map[string]func() (io.ReadCloser, error){
		"open": func() (io.ReadCloser, error) { return nil, sourceErr },
		"read": func() (io.ReadCloser, error) { return failingBlobReader{readErr: sourceErr}, nil },
		"close": func() (io.ReadCloser, error) {
			return failingBlobReader{Reader: strings.NewReader("x"), closeErr: sourceErr}, nil
		},
		"short": func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("")), nil },
		"long":  func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("xx")), nil },
	} {
		t.Run(name, func(t *testing.T) {
			source := &testBlobSource{blobString: "x", open: open}
			blob := contentBlob(t, source)
			call := callWith(itemWith(aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileDataBlob: blob}))
			if err := call.Validate(); err != nil || source.opens != 0 {
				t.Fatalf("file validation should only use metadata: %v", err)
			}
			got, materializeErr := aipapi.MaterializeBlobs(call)
			if got.Items != nil || call.Items[0].Content[0].FileDataBlob != blob {
				t.Fatal("failed materialization returned a partial call or mutated its input")
			}
			if !errors.Is(materializeErr, aipapi.ErrContentBlobRead) || strings.Contains(materializeErr.Error(), sensitive) || errors.Is(materializeErr, sourceErr) {
				t.Fatalf("expected sanitized read failure; got %v", materializeErr)
			}
			if raw, err := json.Marshal(call); raw != nil || !errors.Is(err, aipapi.ErrUnmaterializedContentBlob) {
				t.Fatalf("ordinary JSON encoding must fail before dropping spill data: %s (%v)", raw, err)
			}
		})
	}
	blobWithSecret := contentBlob(t, blobString(sensitive))
	if debug := fmt.Sprintf("%+v %#v", blobWithSecret, *blobWithSecret); strings.Contains(debug, sensitive) {
		t.Fatal("formatting the handle exposed the source")
	}
	if _, err := aipapi.NewContentBlob((*testBlobSource)(nil)); !errors.Is(err, aipapi.ErrInvalidContentBlob) {
		t.Fatalf("typed nil should be rejected, got: %v", err)
	}
	blob := contentBlob(t, declaredBlobLen{n: math.MaxInt64})
	e := aipapi.Event{Item: &aipapi.Item{ToolResult: &aipapi.ToolResultItem{CustomOutputBlob: blob}}}
	if got := e.PayloadBytes(); got != math.MaxInt {
		t.Fatalf("accounting overflow: got %d, want saturation", got)
	}
}

type failingBlobReader struct {
	io.Reader
	readErr, closeErr error
}

func (r failingBlobReader) Read(p []byte) (int, error) {
	if r.readErr != nil {
		return 0, r.readErr
	}
	return r.Reader.Read(p)
}

func (r failingBlobReader) Close() error { return r.closeErr }
