package conversationprojection_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func assertEmptyViewValidation(t *testing.T, call aipapi.Call, wantErr bool) {
	t.Helper()
	got, gotEvidence, err := conversationprojection.Project(call, conversationprojection.Snapshot{})
	want, wantEvidence, wantPathErr := conversationprojection.Project(call, conversationprojection.Snapshot{NeverBackend: []conversationprojection.Tag{unrelatedNeverBackendTag()}})
	if wantErr {
		require.ErrorIs(t, wantPathErr, conversationprojection.ErrProjectionFailed)
		require.ErrorIs(t, err, conversationprojection.ErrProjectionFailed)
		require.Equal(t, wantPathErr, err, "error type, cause and wrapping")
	} else {
		require.NoError(t, wantPathErr)
		require.NoError(t, err)
		require.Equal(t, want, got)
		require.Equal(t, wantEvidence, gotEvidence)
	}
}

func legacyPartCall(parts ...aipapi.Part) aipapi.Call {
	return aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: parts}}}
}

func orderedPartCall(parts ...aipapi.ContentPart) aipapi.Call {
	return aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Status: aipapi.ItemStatusCompleted, Content: parts}}}
}

func TestEmptyViewValidation_MixedContentMatchesIdentityPath(t *testing.T) {
	text := " \r\n<>&\t\x00\xff\u2028\u2029\"\\😀\r "
	raw := json.RawMessage(` {"z":null,"a":"<>&","z":1} `)
	reasoning := &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Text: text, Opaque: raw, EncryptedContentPresent: true, EncryptedContent: json.RawMessage("null")}
	assertEmptyViewValidation(t, legacyPartCall(
		aipapi.TextPart(text),
		aipapi.Part{Kind: aipapi.PartRefusal, ChatRefusalContent: aipapi.ChatRefusalContentNull},
		aipapi.Part{Kind: aipapi.PartImageRef, ImageRef: "image", Content: raw},
		aipapi.FilePart("file", "text/plain", "file.txt"),
		aipapi.Part{Kind: aipapi.PartToolResult, ToolCallID: "call", Text: text},
		aipapi.Part{Kind: aipapi.PartJSON, Content: raw},
		aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: reasoning},
	), false)
	assertEmptyViewValidation(t, orderedPartCall(
		aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: text},
		aipapi.ContentPart{Kind: aipapi.ContentPartRefusal, Refusal: text},
		aipapi.ContentPart{Kind: aipapi.ContentPartImageRef, ImageRef: "image", Annotation: &aipapi.AnnotationPart{Type: "detail", Data: raw}},
		aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileData: text, FileName: "file.txt"},
		aipapi.ContentPart{Kind: aipapi.ContentPartVideoRef, VideoRef: "video"},
		aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: reasoning},
		aipapi.ContentPart{Kind: aipapi.ContentPartSummary, Summary: text},
		aipapi.ContentPart{Kind: aipapi.ContentPartAnnotation, Annotation: &aipapi.AnnotationPart{Type: "fixture", Data: json.RawMessage("null")}},
		aipapi.ContentPart{Kind: aipapi.ContentPartAssistantRef, AssistantRef: "assistant"},
		aipapi.ContentPart{Kind: aipapi.ContentPartJSON, Text: string(raw)},
		aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, Text: text},
		aipapi.ContentPart{Kind: aipapi.ContentPartExtension, Extension: &aipapi.ExtensionContentPart{Namespace: "fixture", Type: "fixture:example", Data: json.RawMessage(`{"type":"fixture:example","data":null}`)}},
	), false)
}

func TestEmptyViewValidation_PreservesErrorPrecedence(t *testing.T) {
	bad := json.RawMessage(`{"broken":`)
	blob, err := aipapi.NewContentBlob(identityBlobSource{openErr: true, length: 1})
	require.NoError(t, err)
	deep := strings.Repeat("[", 10000) + "0" + strings.Repeat("]", 10000)
	for _, tc := range []struct {
		name string
		call aipapi.Call
	}{
		{"legacy unsupported kind", legacyPartCall(aipapi.Part{Kind: "unknown"})},
		{"legacy raw tool JSON", legacyPartCall(aipapi.Part{Kind: aipapi.PartJSON, ToolCallID: "call", Content: bad})},
		{"legacy raw image JSON", legacyPartCall(aipapi.Part{Kind: aipapi.PartImageRef, ImageRef: "image", Content: bad})},
		{"legacy empty text", legacyPartCall(aipapi.TextPart(""))},
		{"legacy inline size", legacyPartCall(aipapi.TextPart(strings.Repeat("x", aipapi.MaxPartTextBytes+1)))},
		{"legacy normalization before blob read", legacyPartCall(aipapi.Part{Kind: aipapi.PartText, TextBlob: blob}, aipapi.Part{Kind: aipapi.PartJSON, Content: bad})},
		{"ordered unsupported kind", orderedPartCall(aipapi.ContentPart{Kind: "unknown"})},
		{"ordered normalization before blob read", orderedPartCall(aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}, aipapi.ContentPart{Kind: aipapi.ContentPartJSON, Text: string(bad)})},
		{"ordered annotation JSON", orderedPartCall(aipapi.ContentPart{Kind: aipapi.ContentPartAnnotation, Annotation: &aipapi.AnnotationPart{Data: bad}})},
		{"ordered reasoning JSON", orderedPartCall(aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{EncryptedContent: bad}})},
		{"ordered extension JSON", orderedPartCall(aipapi.ContentPart{Kind: aipapi.ContentPartExtension, Extension: &aipapi.ExtensionContentPart{Data: bad}})},
		{"ordered empty text", orderedPartCall(aipapi.ContentPart{Kind: aipapi.ContentPartText})},
		{"ordered inline size", orderedPartCall(aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: strings.Repeat("x", aipapi.MaxPartTextBytes+1)})},
		{"legacy deep raw JSON", legacyPartCall(aipapi.Part{Kind: aipapi.PartJSON, Content: json.RawMessage(deep + "[")})},
		{"ordered invalid trailing JSON", orderedPartCall(aipapi.ContentPart{Kind: aipapi.ContentPartJSON, Text: "null x"})},
		{"ordered invalid tool arguments", aipapi.Call{Items: []aipapi.Item{
			{Kind: aipapi.ItemKindToolCall, Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "f", Arguments: string([]byte{0xff})}},
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) { assertEmptyViewValidation(t, tc.call, true) })
	}
}

func TestEmptyViewValidation_BlobKindsAndReadFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source identityBlobSource
	}{
		{"open", identityBlobSource{openErr: true, length: 1}},
		{"close", identityBlobSource{text: "x", length: 1, closeErr: true}},
		{"short", identityBlobSource{text: "x", length: 2}},
		{"long", identityBlobSource{text: "xx", length: 1}},
		{"zero length but nonempty source", identityBlobSource{text: "x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blob, err := aipapi.NewContentBlob(tc.source)
			require.NoError(t, err)
			for _, call := range []aipapi.Call{
				legacyPartCall(aipapi.Part{Kind: aipapi.PartText, TextBlob: blob}),
				legacyPartCall(aipapi.Part{Kind: aipapi.PartToolResult, ToolCallID: "c", TextBlob: blob}),
				orderedPartCall(aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}),
				orderedPartCall(aipapi.ContentPart{Kind: aipapi.ContentPartRefusal, RefusalBlob: blob}),
				orderedPartCall(aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileDataBlob: blob}),
				orderedPartCall(aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, TextBlob: blob}),
				orderedPartCall(aipapi.ContentPart{Kind: aipapi.ContentPartJSON, TextBlob: blob}),
			} {
				assertEmptyViewValidation(t, call, true)
				_, err := conversationprojection.FilterNeverBackend(call, conversationprojection.Snapshot{})
				require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
			}
		})
	}
	for _, raw := range []string{`{"a":null}`, `{"broken":`} {
		blob, err := aipapi.NewContentBlob(identityBlobSource{text: raw, length: int64(len(raw))})
		require.NoError(t, err)
		assertEmptyViewValidation(t, orderedPartCall(aipapi.ContentPart{Kind: aipapi.ContentPartJSON, TextBlob: blob}), raw != `{"a":null}`)
	}
	// An expired encrypted extent must still fail on the original source open.
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	text := strings.Repeat("x", spill.Threshold)
	source, err := session.Store(strings.NewReader(text), int64(len(text)))
	require.NoError(t, err)
	require.NotNil(t, source)
	blob, err := aipapi.NewContentBlob(source)
	require.NoError(t, err)
	call := orderedPartCall(aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob})
	assertEmptyViewValidation(t, call, false)
	session.Close()
	assertEmptyViewValidation(t, call, true)
}

func toolCallFixture(callID, name string, arguments []byte) *aipapi.ToolCallItem {
	return &aipapi.ToolCallItem{CallID: callID, Name: name, Arguments: string(arguments)}
}
