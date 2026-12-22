package gemini_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/gemini"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func geminiThoughtCarrier(sig []byte) []byte {
	raw, _ := json.Marshal(base64.StdEncoding.EncodeToString(sig))
	return raw
}

func geminiCall() *aipapi.Call {
	return &aipapi.Call{
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}}}},
	}
}

func TestWriteStreamSSE_exactGeminiReasoningPartEmitsThoughtSignature(t *testing.T) {
	t.Parallel()
	es := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventReasoningPart, Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectGeminiThoughtV1,
			Text:    "plan",
			Opaque:  geminiThoughtCarrier([]byte("sig-1")),
		}},
		{Kind: aipapi.EventTextDelta, Delta: "ans"},
		{Kind: aipapi.EventResponseFinished},
	})
	rec := httptest.NewRecorder()
	require.NoError(t, gemini.WriteStreamSSE(context.Background(), rec, geminiCall(), es, gemini.EncodeOptions{}))
	var found map[string]any
	for _, fr := range testkit.ParseRecorderSSE(rec) {
		if fr.Data == "" || fr.Data == "[DONE]" {
			continue
		}
		var body map[string]any
		require.NoError(t, json.Unmarshal([]byte(fr.Data), &body))
		cands, _ := body["candidates"].([]any)
		if len(cands) == 0 {
			continue
		}
		content := testkit.MustMapStringAny(t, testkit.MustMapStringAny(t, cands[0])["content"])
		for _, p := range testkit.MustSliceAny(t, content["parts"]) {
			pm := testkit.MustMapStringAny(t, p)
			if pm["text"] == "plan" {
				found = pm
			}
		}
	}
	require.NotNil(t, found)
	require.Equal(t, true, found["thought"])
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("sig-1")), found["thoughtSignature"])
}

func TestWriteNonStreamJSON_geminiReasoningPartsEmittedBeforeText(t *testing.T) {
	t.Parallel()
	es := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventReasoningPart, Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectGeminiThoughtV1,
			Text:    "plan",
			Opaque:  geminiThoughtCarrier([]byte("sig-1")),
		}},
		{Kind: aipapi.EventReasoningPart, Reasoning: &aipapi.ReasoningPart{
			Dialect:   aipapi.ReasoningDialectAnthropicThinkingV1,
			Text:      "foreign",
			Signature: "anthropic-sig",
		}},
		{Kind: aipapi.EventTextDelta, Delta: "ans"},
		{Kind: aipapi.EventResponseFinished},
	})
	rec := httptest.NewRecorder()
	require.NoError(t, gemini.WriteNonStreamJSON(context.Background(), rec, geminiCall(), es, gemini.EncodeOptions{}))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	cands, _ := body["candidates"].([]any)
	require.Len(t, cands, 1)
	content := testkit.MustMapStringAny(t, testkit.MustMapStringAny(t, cands[0])["content"])
	parts := testkit.MustSliceAny(t, content["parts"])
	require.Len(t, parts, 2, "foreign-dialect exact part must not be emitted as a Gemini thought part")
	first := testkit.MustMapStringAny(t, parts[0])
	require.Equal(t, "plan", first["text"])
	require.Equal(t, true, first["thought"])
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("sig-1")), first["thoughtSignature"])
	require.Equal(t, "ans", testkit.MustMapStringAny(t, parts[1])["text"])
}

func geminiFrameParts(t *testing.T, rec *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, fr := range testkit.ParseRecorderSSE(rec) {
		if fr.Data == "" || fr.Data == "[DONE]" {
			continue
		}
		var body map[string]any
		require.NoError(t, json.Unmarshal([]byte(fr.Data), &body))
		cands, _ := body["candidates"].([]any)
		if len(cands) == 0 {
			continue
		}
		content := testkit.MustMapStringAny(t, testkit.MustMapStringAny(t, cands[0])["content"])
		rawParts, ok := content["parts"].([]any)
		if !ok {
			continue
		}
		for _, p := range rawParts {
			out = append(out, testkit.MustMapStringAny(t, p))
		}
	}
	return out
}

func sigOnlyGeminiReasoningPart(sig []byte) aipapi.Event {
	return aipapi.Event{Kind: aipapi.EventReasoningPart, Reasoning: &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectGeminiThoughtV1,
		Opaque:  geminiThoughtCarrier(sig),
	}}
}

func geminiToolCallEvents(id, name, args string) []aipapi.Event {
	return []aipapi.Event{
		{Kind: aipapi.EventToolCallStarted, ToolCallID: id, ToolName: name},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: id, Delta: args},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: id},
	}
}

// A signature-only exact reasoning part buffers in FE encode and attaches
// to the following functionCall part (immediate neighbor, mirroring the
// backend), instead of emitting a standalone thought part.
func TestWriteStreamSSE_sigOnlyPartAttachesToFollowingFunctionCall(t *testing.T) {
	t.Parallel()
	ev := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		sigOnlyGeminiReasoningPart([]byte("sig-call")),
	}
	ev = append(ev, geminiToolCallEvents("c1", "search", `{"q":"x"}`)...)
	ev = append(ev, aipapi.Event{Kind: aipapi.EventResponseFinished})
	rec := httptest.NewRecorder()
	require.NoError(t, gemini.WriteStreamSSE(context.Background(), rec, geminiCall(), aipapi.NewFixedEventStream(ev), gemini.EncodeOptions{}))
	parts := geminiFrameParts(t, rec)
	require.Len(t, parts, 1, "buffered signature must ride the functionCall, not a standalone thought part: %v", parts)
	fc, ok := parts[0]["functionCall"].(map[string]any)
	require.True(t, ok, "part must be a functionCall: %v", parts[0])
	require.Equal(t, "search", fc["name"])
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("sig-call")), parts[0]["thoughtSignature"])
}

func TestWriteStreamSSE_sigOnlyPartWithoutToolCallEmitsStandaloneThoughtPart(t *testing.T) {
	t.Parallel()
	es := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		sigOnlyGeminiReasoningPart([]byte("sig-solo")),
		{Kind: aipapi.EventTextDelta, Delta: "ans"},
		{Kind: aipapi.EventResponseFinished},
	})
	rec := httptest.NewRecorder()
	require.NoError(t, gemini.WriteStreamSSE(context.Background(), rec, geminiCall(), es, gemini.EncodeOptions{}))
	parts := geminiFrameParts(t, rec)
	require.Len(t, parts, 2)
	require.Equal(t, true, parts[0]["thought"])
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("sig-solo")), parts[0]["thoughtSignature"])
	// Vendor/SDK signature-only parts carry "text":"" (the wire shape a raw
	// replay depends on); streaming must not drop the field.
	require.Contains(t, parts[0], "text")
	require.Equal(t, "", parts[0]["text"])
	require.Equal(t, "ans", parts[1]["text"])
}

func TestWriteStreamSSE_sigOnlyPartFlushedBeforeFinish(t *testing.T) {
	t.Parallel()
	es := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		sigOnlyGeminiReasoningPart([]byte("sig-end")),
		{Kind: aipapi.EventResponseFinished},
	})
	rec := httptest.NewRecorder()
	require.NoError(t, gemini.WriteStreamSSE(context.Background(), rec, geminiCall(), es, gemini.EncodeOptions{}))
	parts := geminiFrameParts(t, rec)
	require.Len(t, parts, 1)
	require.Equal(t, true, parts[0]["thought"])
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("sig-end")), parts[0]["thoughtSignature"])
}

func TestWriteNonStreamJSON_sigOnlyPartAttachesToFollowingFunctionCall(t *testing.T) {
	t.Parallel()
	ev := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		sigOnlyGeminiReasoningPart([]byte("sig-call")),
	}
	ev = append(ev, geminiToolCallEvents("c1", "search", `{"q":"x"}`)...)
	ev = append(ev, aipapi.Event{Kind: aipapi.EventResponseFinished})
	rec := httptest.NewRecorder()
	require.NoError(t, gemini.WriteNonStreamJSON(context.Background(), rec, geminiCall(), aipapi.NewFixedEventStream(ev), gemini.EncodeOptions{}))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	cands, _ := body["candidates"].([]any)
	require.Len(t, cands, 1)
	content := testkit.MustMapStringAny(t, testkit.MustMapStringAny(t, cands[0])["content"])
	parts := testkit.MustSliceAny(t, content["parts"])
	require.Len(t, parts, 1, "signature must ride the functionCall part: %v", parts)
	first := testkit.MustMapStringAny(t, parts[0])
	require.Contains(t, first, "functionCall")
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("sig-call")), first["thoughtSignature"])
}

func TestWriteNonStreamJSON_sigOnlyPartBeforeTextAttachesToTextPart(t *testing.T) {
	t.Parallel()
	ev := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		sigOnlyGeminiReasoningPart([]byte("sig-mid")),
		{Kind: aipapi.EventTextDelta, Delta: "ans"},
	}
	ev = append(ev, aipapi.Event{Kind: aipapi.EventResponseFinished})
	rec := httptest.NewRecorder()
	require.NoError(t, gemini.WriteNonStreamJSON(context.Background(), rec, geminiCall(), aipapi.NewFixedEventStream(ev), gemini.EncodeOptions{}))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	cands, _ := body["candidates"].([]any)
	require.Len(t, cands, 1)
	content := testkit.MustMapStringAny(t, testkit.MustMapStringAny(t, cands[0])["content"])
	parts := testkit.MustSliceAny(t, content["parts"])
	require.Len(t, parts, 1)
	textPart := testkit.MustMapStringAny(t, parts[0])
	require.Equal(t, "ans", textPart["text"])
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("sig-mid")), textPart["thoughtSignature"])
	require.NotContains(t, textPart, "thought")
}

// Non-stream assembly must not move a trailing signature-only part ahead
// of the text it followed: the signature rides the text part (the vendor
// final-part shape) instead of becoming a leading standalone thought part.
func TestWriteNonStreamJSON_trailingSigOnlyRidesTextPart(t *testing.T) {
	t.Parallel()
	es := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "Hello"},
		sigOnlyGeminiReasoningPart([]byte("sig-tail")),
		{Kind: aipapi.EventResponseFinished},
	})
	rec := httptest.NewRecorder()
	require.NoError(t, gemini.WriteNonStreamJSON(context.Background(), rec, geminiCall(), es, gemini.EncodeOptions{}))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	cands, _ := body["candidates"].([]any)
	require.Len(t, cands, 1)
	content := testkit.MustMapStringAny(t, testkit.MustMapStringAny(t, cands[0])["content"])
	parts := testkit.MustSliceAny(t, content["parts"])
	require.Len(t, parts, 1, "trailing signature must ride the text part: %v", parts)
	p := testkit.MustMapStringAny(t, parts[0])
	require.Equal(t, "Hello", p["text"])
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("sig-tail")), p["thoughtSignature"])
	require.NotContains(t, p, "thought")
}

// Non-stream assembly loses collector placement between text and exact
// reasoning parts: when the turn contains a functionCall, a buffered
// signature must ride the functionCall (thinking contract: the signature
// must be returned on the FC), not the intervening text part.
func TestWriteNonStreamJSON_sigOnlyWithTextAndToolCallAttachesToFunctionCall(t *testing.T) {
	t.Parallel()
	ev := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "Let me check"},
		sigOnlyGeminiReasoningPart([]byte("sig-fc")),
	}
	ev = append(ev, geminiToolCallEvents("c1", "search", `{}`)...)
	ev = append(ev, aipapi.Event{Kind: aipapi.EventResponseFinished})
	rec := httptest.NewRecorder()
	require.NoError(t, gemini.WriteNonStreamJSON(context.Background(), rec, geminiCall(), aipapi.NewFixedEventStream(ev), gemini.EncodeOptions{}))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	cands, _ := body["candidates"].([]any)
	require.Len(t, cands, 1)
	content := testkit.MustMapStringAny(t, testkit.MustMapStringAny(t, cands[0])["content"])
	parts := testkit.MustSliceAny(t, content["parts"])
	require.Len(t, parts, 2, "signature must ride the functionCall: %v", parts)
	textPart := testkit.MustMapStringAny(t, parts[0])
	require.Equal(t, "Let me check", textPart["text"])
	require.NotContains(t, textPart, "thoughtSignature")
	fc := testkit.MustMapStringAny(t, parts[1])
	require.Contains(t, fc, "functionCall")
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("sig-fc")), fc["thoughtSignature"])
}

// A buffered signature before a media part rides the media part (stock
// {fileData, thoughtSignature} shape) in both stream and non-stream.
func TestWriteStreamSSE_sigOnlyPartAttachesToFollowingMediaPart(t *testing.T) {
	t.Parallel()
	es := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		sigOnlyGeminiReasoningPart([]byte("sig-media")),
		{Kind: aipapi.EventAssistantImageRef, AssistantRef: "https://example.test/img.png", AssistantMIME: "image/png"},
		{Kind: aipapi.EventResponseFinished},
	})
	rec := httptest.NewRecorder()
	require.NoError(t, gemini.WriteStreamSSE(context.Background(), rec, geminiCall(), es, gemini.EncodeOptions{}))
	parts := geminiFrameParts(t, rec)
	require.Len(t, parts, 1, "signature must ride the media part: %v", parts)
	require.Contains(t, parts[0], "fileData")
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("sig-media")), parts[0]["thoughtSignature"])
}

func TestWriteNonStreamJSON_sigOnlyPartAttachesToFollowingMediaPart(t *testing.T) {
	t.Parallel()
	es := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		sigOnlyGeminiReasoningPart([]byte("sig-media")),
		{Kind: aipapi.EventAssistantImageRef, AssistantRef: "https://example.test/img.png", AssistantMIME: "image/png"},
		{Kind: aipapi.EventResponseFinished},
	})
	rec := httptest.NewRecorder()
	require.NoError(t, gemini.WriteNonStreamJSON(context.Background(), rec, geminiCall(), es, gemini.EncodeOptions{}))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	cands, _ := body["candidates"].([]any)
	require.Len(t, cands, 1)
	content := testkit.MustMapStringAny(t, testkit.MustMapStringAny(t, cands[0])["content"])
	parts := testkit.MustSliceAny(t, content["parts"])
	require.Len(t, parts, 1, "signature must ride the media part: %v", parts)
	p := testkit.MustMapStringAny(t, parts[0])
	require.Contains(t, p, "fileData")
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("sig-media")), p["thoughtSignature"])
}

// FE encode validates the signature carrier like the backend encoder:
// non-base64 signature material is an error, never emitted verbatim.
func TestWriteStreamSSE_invalidSignatureCarrierRejected(t *testing.T) {
	t.Parallel()
	bad, err := json.Marshal("!!!not-base64!!!")
	require.NoError(t, err)
	es := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventReasoningPart, Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectGeminiThoughtV1,
			Text:    "plan",
			Opaque:  bad,
		}},
		{Kind: aipapi.EventResponseFinished},
	})
	rec := httptest.NewRecorder()
	require.Error(t, gemini.WriteStreamSSE(context.Background(), rec, geminiCall(), es, gemini.EncodeOptions{}))
}

// Non-stream encode must not lose streamed thought-summary text: delta
// thought text collected alongside a later signature-only exact part is
// emitted as a thought part (streaming already emits both chunks).
func TestWriteNonStreamJSON_reasoningDeltaThoughtTextEmitted(t *testing.T) {
	t.Parallel()
	es := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan"},
		sigOnlyGeminiReasoningPart([]byte("sig-delta")),
		{Kind: aipapi.EventTextDelta, Delta: "ans"},
		{Kind: aipapi.EventResponseFinished},
	})
	rec := httptest.NewRecorder()
	require.NoError(t, gemini.WriteNonStreamJSON(context.Background(), rec, geminiCall(), es, gemini.EncodeOptions{}))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	cands, _ := body["candidates"].([]any)
	require.Len(t, cands, 1)
	content := testkit.MustMapStringAny(t, testkit.MustMapStringAny(t, cands[0])["content"])
	parts := testkit.MustSliceAny(t, content["parts"])
	var thoughtText string
	for _, p := range parts {
		pm := testkit.MustMapStringAny(t, p)
		if pm["thought"] == true {
			if txt, _ := pm["text"].(string); txt != "" {
				thoughtText = txt
			}
		}
	}
	require.Equal(t, "plan", thoughtText, "delta thought summary must survive non-stream assembly: %v", parts)
}

// Media refs carrying inline bytes (data: URIs) encode as inlineData
// parts, not fileData, in both stream and non-stream FE output.
func TestWrite_mediaDataURIRefEmitsInlineDataPart(t *testing.T) {
	t.Parallel()
	dataRef := "data:image/png;base64,QUJD"
	streamES := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventAssistantImageRef, AssistantRef: dataRef, AssistantMIME: "image/png"},
		{Kind: aipapi.EventResponseFinished},
	})
	rec := httptest.NewRecorder()
	require.NoError(t, gemini.WriteStreamSSE(context.Background(), rec, geminiCall(), streamES, gemini.EncodeOptions{}))
	parts := geminiFrameParts(t, rec)
	require.Len(t, parts, 1)
	inline, ok := parts[0]["inlineData"].(map[string]any)
	require.True(t, ok, "stream media must be inlineData: %v", parts[0])
	require.Equal(t, "image/png", inline["mimeType"])
	require.Equal(t, "QUJD", inline["data"])
	require.NotContains(t, parts[0], "fileData")

	nonStreamES := aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventAssistantImageRef, AssistantRef: dataRef, AssistantMIME: "image/png"},
		{Kind: aipapi.EventResponseFinished},
	})
	rec2 := httptest.NewRecorder()
	require.NoError(t, gemini.WriteNonStreamJSON(context.Background(), rec2, geminiCall(), nonStreamES, gemini.EncodeOptions{}))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &body))
	cands, _ := body["candidates"].([]any)
	require.Len(t, cands, 1)
	content := testkit.MustMapStringAny(t, testkit.MustMapStringAny(t, cands[0])["content"])
	nsParts := testkit.MustSliceAny(t, content["parts"])
	require.Len(t, nsParts, 1)
	p := testkit.MustMapStringAny(t, nsParts[0])
	inline, ok = p["inlineData"].(map[string]any)
	require.True(t, ok, "non-stream media must be inlineData: %v", p)
	require.Equal(t, "QUJD", inline["data"])
	require.NotContains(t, p, "fileData")
}

// Signed functionCall round-trips FE decode -> canonical -> FE encode with
// the signature on the functionCall part and no standalone thought part.
func TestGeminiSignedFunctionCallRoundTripsFEEncode(t *testing.T) {
	t.Parallel()
	sigB64 := base64.StdEncoding.EncodeToString([]byte("sig-roundtrip"))
	call, err := decodeGeminiThoughtContents(`
		{"role":"user","parts":[{"text":"hi"}]},
		{"role":"model","parts":[{"functionCall":{"name":"search","args":{"q":"x"}},"thoughtSignature":"` + sigB64 + `"}]}`)
	require.NoError(t, err)
	rps := reasoningPartsOf(call)
	require.Len(t, rps, 1)
	require.Empty(t, rps[0].Text)
	var tc *aipapi.ToolCallItem
	for _, item := range call.Items {
		if item.Kind == aipapi.ItemKindToolCall {
			tc = item.ToolCall
		}
	}
	require.NotNil(t, tc)
	ev := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventReasoningPart, Reasoning: rps[0]},
	}
	ev = append(ev, geminiToolCallEvents(tc.CallID, tc.Name, tc.Arguments)...)
	ev = append(ev, aipapi.Event{Kind: aipapi.EventResponseFinished})

	rec := httptest.NewRecorder()
	require.NoError(t, gemini.WriteStreamSSE(context.Background(), rec, geminiCall(), aipapi.NewFixedEventStream(ev), gemini.EncodeOptions{}))
	parts := geminiFrameParts(t, rec)
	require.Len(t, parts, 1, "round-trip stream must carry only the signed functionCall: %v", parts)
	require.Equal(t, sigB64, parts[0]["thoughtSignature"])
	require.Contains(t, parts[0], "functionCall")

	rec2 := httptest.NewRecorder()
	require.NoError(t, gemini.WriteNonStreamJSON(context.Background(), rec2, geminiCall(), aipapi.NewFixedEventStream(ev), gemini.EncodeOptions{}))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec2.Body.Bytes(), &body))
	cands, _ := body["candidates"].([]any)
	require.Len(t, cands, 1)
	content := testkit.MustMapStringAny(t, testkit.MustMapStringAny(t, cands[0])["content"])
	nonStreamParts := testkit.MustSliceAny(t, content["parts"])
	require.Len(t, nonStreamParts, 1)
	first := testkit.MustMapStringAny(t, nonStreamParts[0])
	require.Equal(t, sigB64, first["thoughtSignature"])
	require.Contains(t, first, "functionCall")
}
