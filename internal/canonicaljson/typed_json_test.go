package canonicaljson

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"reflect"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type typedStaticBlobSource struct{ data []byte }

func (s typedStaticBlobSource) Len() int64       { return int64(len(s.data)) }
func (s typedStaticBlobSource) SHA256() [32]byte { return sha256.Sum256(s.data) }
func (s typedStaticBlobSource) Open() (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s.data)), nil
}

func typedTestBlob(t *testing.T, data string) *aipapi.ContentBlob {
	t.Helper()
	blob, err := aipapi.NewContentBlob(typedStaticBlobSource{data: []byte(data)})
	if err != nil {
		t.Fatal(err)
	}
	return blob
}

func reflectMessageBytes(msg aipapi.Message) ([]byte, error) {
	var buf bytes.Buffer
	w := identityJSON{out: &buf}
	if !writeMessageIdentity(&w, reflect.ValueOf(msg)) && w.err == nil {
		return buf.Bytes(), errors.New("canonical message cannot be encoded as JSON")
	}
	w.flush()
	return buf.Bytes(), w.err
}

func reflectItemBytes(item aipapi.Item) ([]byte, error) {
	var buf bytes.Buffer
	w := identityJSON{out: &buf}
	if !writeItemIdentity(&w, reflect.ValueOf(item)) && w.err == nil {
		return buf.Bytes(), ErrItemJSON
	}
	w.flush()
	return buf.Bytes(), w.err
}

func TestTypedMessageMatchesReflect(t *testing.T) {
	blob := typedTestBlob(t, "blob <& \"text\" \r\n end")
	emptyBlob := typedTestBlob(t, "")
	name := "participant <&"
	emptyName := ""
	cases := []struct {
		name string
		msg  aipapi.Message
	}{
		{"empty", aipapi.Message{}},
		{"empty parts slice", aipapi.Message{Role: aipapi.RoleSystem, Parts: []aipapi.Part{}}},
		{"text escapes", aipapi.Message{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("a<b>&\"\\\n\t\r\x00\xff  😀")}}},
		{"name", aipapi.Message{Role: aipapi.RoleUser, Name: &name, Parts: []aipapi.Part{aipapi.TextPart("x")}}},
		{"empty name pointer", aipapi.Message{Role: aipapi.RoleUser, Name: &emptyName, Parts: []aipapi.Part{aipapi.TextPart("x")}}},
		{"all part kinds plain", aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
			{Kind: aipapi.PartText, Text: "t"},
			{Kind: aipapi.PartRefusal, Text: "r"},
			{Kind: aipapi.PartImageRef, ImageRef: "img", ImageMIME: "image/png"},
			{Kind: aipapi.PartFileRef, FileRef: "f", FileMIME: "text/plain", FileName: "n"},
			{Kind: aipapi.PartToolResult, ToolCallID: "call", ToolName: "fn", Text: "out", ChatRefusalContent: "x"},
			{Kind: aipapi.PartToolResult, ToolCallID: "call2", Content: jsoncodec.RawMessage(` {"b":1,"a":"<&"} `), CustomTool: true, ProviderToolItemID: "prov"},
			{Kind: aipapi.PartJSON, Content: jsoncodec.RawMessage(`[1, 2]`)},
			{Kind: aipapi.PartReasoning},
		}}},
		{"invalid raw content", aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, Content: jsoncodec.RawMessage(`{"broken":`)}}}},
		{"text blob", aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: blob}}}},
		{"empty text blob", aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: emptyBlob}}}},
		{"refusal blob", aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartRefusal, TextBlob: blob}}}},
		{"tool result blob", aipapi.Message{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "c", TextBlob: blob}}}},
		{"blob with inline text falls back", aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: "inline", TextBlob: blob}}}},
		{"blob on disallowed kind falls back", aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartImageRef, ImageRef: "i", TextBlob: blob}}}},
		{"content blob falls back", aipapi.Message{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "c", ContentBlob: blob}}}},
		{"reasoning falls back", aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: "x", Text: "think"}}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, wantErr := reflectMessageBytes(tc.msg)
			var buf bytes.Buffer
			_, err := WriteMessageJSON(&buf, tc.msg)
			if !bytes.Equal(buf.Bytes(), want) {
				t.Fatalf("bytes:\n got %q\nwant %q", buf.Bytes(), want)
			}
			if (err != nil) != (wantErr != nil) {
				t.Fatalf("err got %v want %v", err, wantErr)
			}
		})
	}
}

func TestTypedItemMatchesReflect(t *testing.T) {
	blob := typedTestBlob(t, "blob <& text")
	emptyBlob := typedTestBlob(t, "")
	cases := []struct {
		name string
		item aipapi.Item
	}{
		{"empty", aipapi.Item{}},
		{"message text", aipapi.Item{Kind: aipapi.ItemKindMessage, ID: "i1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi <& \xff"}}}},
		{"message phase", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Phase: aipapi.AssistantPhaseCommentary, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}}}},
		{"all content kinds plain", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartText, Text: "t"},
			{Kind: aipapi.ContentPartImageRef, ImageRef: "img", ImageMIME: "image/png"},
			{Kind: aipapi.ContentPartFileRef, FileRef: "f", FileData: "data", FileMIME: "m", FileName: "n"},
			{Kind: aipapi.ContentPartVideoRef, VideoRef: "v", VideoMIME: "video/mp4"},
			{Kind: aipapi.ContentPartRefusal, Refusal: "r", ChatRefusalContent: aipapi.ChatRefusalContentArray},
			{Kind: aipapi.ContentPartSummary, Summary: "s"},
			{Kind: aipapi.ContentPartAssistantRef, AssistantRef: "a"},
			{Kind: aipapi.ContentPartJSON, Text: "raw"},
			{Kind: aipapi.ContentPartToolResult, Text: "out"},
		}}},
		{"text blob", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}},
		{"empty text blob omitted but read", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: emptyBlob}}}},
		{"refusal blob", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartRefusal, RefusalBlob: blob}}}},
		{"empty refusal blob", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartRefusal, RefusalBlob: emptyBlob}}}},
		{"file data blob", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartFileRef, FileDataBlob: blob}}}},
		{"empty file data blob", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartFileRef, FileDataBlob: emptyBlob}}}},
		{"json kind text blob", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, TextBlob: blob}}}},
		{"tool result kind text blob", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleTool, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartToolResult, TextBlob: blob}}}},
		{"blob with inline falls back", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "inline", TextBlob: blob}}}},
		{"annotation falls back", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "t", Annotation: &aipapi.AnnotationPart{Type: "x"}}}}},
		{"reasoning part falls back", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: "x", Text: "t"}}}}},
		{"extension part falls back", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartExtension, Extension: &aipapi.ExtensionContentPart{Type: "x:y"}}}}},
		{"tool call item falls back", aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "f", Arguments: "{}"}}},
		{"tool result item falls back", aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c", Name: "f", Output: "o"}}},
		{"reasoning item falls back", aipapi.Item{Kind: aipapi.ItemKindReasoning, Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{Dialect: "x", Text: "t"}}}},
		{"reference item falls back", aipapi.Item{Kind: aipapi.ItemKindItemReference, Reference: &aipapi.ItemReference{ID: "r"}}},
		{"compaction item falls back", aipapi.Item{Kind: aipapi.ItemKindCompaction, Compaction: &aipapi.CompactionItem{EncapsulatedID: "e"}}},
		{"extension item falls back", aipapi.Item{Kind: aipapi.ItemKindExtension, Extension: &aipapi.OpaqueExtension{Namespace: "n", Type: "t"}}},
		{"enveloped message falls back", aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, MessageEnvelope: &aipapi.MessageEnvelope{GroupID: "g", Count: 1}, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "t"}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, wantErr := reflectItemBytes(tc.item)
			var buf bytes.Buffer
			_, err := WriteItemJSON(&buf, tc.item)
			if !bytes.Equal(buf.Bytes(), want) {
				t.Fatalf("bytes:\n got %q\nwant %q", buf.Bytes(), want)
			}
			if (err != nil) != (wantErr != nil) {
				t.Fatalf("err got %v want %v", err, wantErr)
			}
		})
	}
}

// TestTypedWriterStructShapes is the drift tripwire for the hand-written
// typed writers: they mirror the reflect encoders field-for-field, so adding,
// removing, or renaming a field on any of these structs must fail here and
// force a deliberate update of typed_json.go (writers and eligibility) plus
// this inventory. Zero-valued omitempty fields would otherwise be silently
// dropped from typed output while byte-parity cases stay green.
func TestTypedWriterStructShapes(t *testing.T) {
	fieldNames := func(v any) []string {
		typ := reflect.TypeOf(v)
		names := make([]string, 0, typ.NumField())
		for i := range typ.NumField() {
			names = append(names, typ.Field(i).Name)
		}
		return names
	}
	for _, tc := range []struct {
		name string
		got  []string
		want []string
	}{
		{"Message", fieldNames(aipapi.Message{}), []string{"Role", "Parts", "Name", "Metadata"}},
		{"Part", fieldNames(aipapi.Part{}), []string{"Kind", "Text", "TextBlob", "ChatRefusalContent", "ImageRef", "ImageMIME", "FileRef", "FileMIME", "FileName", "ToolCallID", "ToolName", "Content", "ContentBlob", "Reasoning", "CustomTool", "ProviderToolItemID"}},
		{"Item", fieldNames(aipapi.Item{}), []string{"Kind", "ID", "Status", "Role", "Phase", "Content", "Reference", "ToolCall", "ToolResult", "Reasoning", "Compaction", "Extension", "MessageEnvelope"}},
		{"ContentPart", fieldNames(aipapi.ContentPart{}), []string{"Kind", "Text", "TextBlob", "ImageRef", "ImageMIME", "FileRef", "FileData", "FileDataBlob", "FileMIME", "FileName", "VideoRef", "VideoMIME", "Refusal", "ChatRefusalContent", "RefusalBlob", "Reasoning", "Summary", "Annotation", "AssistantRef", "Extension"}},
	} {
		if !slices.Equal(tc.got, tc.want) {
			t.Fatalf("%s fields = %v, want %v; update typed_json.go and this inventory together", tc.name, tc.got, tc.want)
		}
	}
}

type typedErrBlobSource struct{}

func (typedErrBlobSource) Len() int64       { return 0 }
func (typedErrBlobSource) SHA256() [32]byte { return [32]byte{} }
func (typedErrBlobSource) Open() (io.ReadCloser, error) {
	return nil, errors.New("typed blob open error")
}

// TestTypedWritersFullyPopulatedMatchReflect covers shapes the table cases
// leave zero: every plain field populated at once (including the
// never-serialized Message.Metadata) and zero-length blobs whose read
// fails, which the typed writers must still attempt to read.
func TestTypedWritersFullyPopulatedMatchReflect(t *testing.T) {
	errBlob, err := aipapi.NewContentBlob(typedErrBlobSource{})
	if err != nil {
		t.Fatal(err)
	}
	name := "participant"
	msg := aipapi.Message{
		Role:     aipapi.RoleAssistant,
		Name:     &name,
		Metadata: map[string]string{"trace": "x"},
		Parts: []aipapi.Part{{
			Kind: aipapi.PartToolResult, Text: "out", ChatRefusalContent: "cr",
			ImageRef: "img", ImageMIME: "image/png", FileRef: "f", FileMIME: "text/plain", FileName: "n",
			ToolCallID: "call", ToolName: "fn", Content: jsoncodec.RawMessage(`{"a":1}`),
			CustomTool: true, ProviderToolItemID: "prov",
		}},
	}
	want, wantErr := reflectMessageBytes(msg)
	var buf bytes.Buffer
	if _, err := WriteMessageJSON(&buf, msg); err != nil || wantErr != nil || !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("fully populated message: err=%v wantErr=%v bytes=%q want=%q", err, wantErr, buf.Bytes(), want)
	}

	item := aipapi.Item{
		Kind: aipapi.ItemKindMessage, ID: "i1", Status: aipapi.ItemStatusCompleted,
		Role: aipapi.RoleAssistant, Phase: aipapi.AssistantPhaseCommentary,
		Content: []aipapi.ContentPart{{
			Kind: aipapi.ContentPartRefusal, Text: "t", ImageRef: "img", ImageMIME: "image/png",
			FileRef: "f", FileData: "fd", FileMIME: "text/plain", FileName: "n",
			VideoRef: "v", VideoMIME: "video/mp4", Refusal: "r", ChatRefusalContent: aipapi.ChatRefusalContentArray,
			Summary: "s", AssistantRef: "a",
		}},
	}
	wantItem, wantItemErr := reflectItemBytes(item)
	buf.Reset()
	if _, err := WriteItemJSON(&buf, item); err != nil || wantItemErr != nil || !bytes.Equal(buf.Bytes(), wantItem) {
		t.Fatalf("fully populated item: err=%v wantErr=%v bytes=%q want=%q", err, wantItemErr, buf.Bytes(), wantItem)
	}

	for _, tc := range []struct {
		name string
		msg  aipapi.Message
		item aipapi.Item
	}{
		{"message zero-length erroring blob", aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: errBlob}}}, aipapi.Item{}},
		{"item zero-length erroring blob", aipapi.Message{}, aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: errBlob}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.item.Kind != "" {
				want, wantErr := reflectItemBytes(tc.item)
				buf.Reset()
				_, err := WriteItemJSON(&buf, tc.item)
				if (err != nil) != (wantErr != nil) || !bytes.Equal(buf.Bytes(), want) {
					t.Fatalf("err=%v wantErr=%v bytes=%q want=%q", err, wantErr, buf.Bytes(), want)
				}
				return
			}
			want, wantErr := reflectMessageBytes(tc.msg)
			buf.Reset()
			_, err := WriteMessageJSON(&buf, tc.msg)
			if (err != nil) != (wantErr != nil) || !bytes.Equal(buf.Bytes(), want) {
				t.Fatalf("err=%v wantErr=%v bytes=%q want=%q", err, wantErr, buf.Bytes(), want)
			}
		})
	}
}
