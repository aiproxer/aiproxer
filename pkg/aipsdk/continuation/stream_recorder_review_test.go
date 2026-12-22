package continuation

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func TestStreamRecorder_SeparatesMultipleOpaqueReasoningBlocks(t *testing.T) {
	recorder := &lineageCaptureRecorder{}
	sr := NewStreamRecorder(recorder, ContinuationRecord{Policy: StoragePolicy{}}, func() {})
	sr.SetReasoningDialects([]aipapi.ReasoningDialect{
		aipapi.ReasoningDialectAnthropicThinkingV1,
		aipapi.ReasoningDialectAnthropicRedactedThinkingV1,
	})
	first := `{"type":"redacted_thinking","data":"one"}`
	second := `{"type":"redacted_thinking","data":"two"}`
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningOpaqueDelta, Opaque: []byte(first)})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningOpaqueDelta, Opaque: []byte(second)})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventResponseFinished})

	items := recorder.record.OutputItems
	if len(items) != 2 {
		t.Fatalf("output items = %+v, want two separate redacted reasoning items", items)
	}
	for i, want := range []string{first, second} {
		if items[i].Kind != aipapi.ItemKindReasoning || items[i].Reasoning == nil || items[i].Reasoning.Reasoning == nil {
			t.Fatalf("item %d = %+v, want reasoning item", i, items[i])
		}
		part := items[i].Reasoning.Reasoning
		if part.Dialect != aipapi.ReasoningDialectAnthropicRedactedThinkingV1 {
			t.Fatalf("item %d dialect = %q, want %q", i, part.Dialect, aipapi.ReasoningDialectAnthropicRedactedThinkingV1)
		}
		if string(part.Opaque) != want {
			t.Fatalf("item %d opaque = %s, want %s", i, part.Opaque, want)
		}
	}
	if err := (aipapi.Call{Items: items}).Validate(); err != nil {
		t.Fatalf("recorded reasoning output must be canonical-valid: %v", err)
	}
}

func TestStreamRecorder_SeparatesConsecutiveSignedThinkingBlocks(t *testing.T) {
	recorder := &lineageCaptureRecorder{}
	sr := NewStreamRecorder(recorder, ContinuationRecord{Policy: StoragePolicy{}}, func() {})
	sr.SetReasoningDialects([]aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicThinkingV1})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "one"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig-one"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "two"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig-two"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventResponseFinished})

	items := recorder.record.OutputItems
	if len(items) != 2 {
		t.Fatalf("output items = %+v, want two signed thinking items", items)
	}
	for i, want := range []struct{ text, sig string }{{"one", "sig-one"}, {"two", "sig-two"}} {
		part := items[i].Reasoning.Reasoning
		if part.Text != want.text || part.Signature != want.sig || part.Dialect != aipapi.ReasoningDialectAnthropicThinkingV1 {
			t.Fatalf("item %d = %+v, want anthropic thinking %q/%q", i, part, want.text, want.sig)
		}
	}
	if err := (aipapi.Call{Items: items}).Validate(); err != nil {
		t.Fatalf("recorded reasoning output must be canonical-valid: %v", err)
	}
}

func TestStreamRecorder_PreservesEventReasoningPartAndDoesNotMergeNextDelta(t *testing.T) {
	recorder := &lineageCaptureRecorder{}
	sr := NewStreamRecorder(recorder, ContinuationRecord{Policy: StoragePolicy{}}, func() {})
	sr.SetReasoningDialects([]aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIResponsesItemV1})
	summary := jsoncodec.RawMessage(`[{"type":"summary_text","text":"s"}]`)
	content := jsoncodec.RawMessage(`[{"type":"reasoning_text","text":"c"}]`)
	encrypted := jsoncodec.RawMessage(`"enc"`)
	opaque := jsoncodec.RawMessage(`{"id":"rs_exact","type":"reasoning","summary":[],"content":[],"encrypted_content":"enc"}`)
	part := &aipapi.ReasoningPart{
		Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
		ID:                      "rs_exact",
		Status:                  aipapi.ItemStatusCompleted,
		Summary:                 summary,
		Content:                 content,
		EncryptedContent:        encrypted,
		EncryptedContentPresent: true,
		Opaque:                  opaque,
	}
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningPart, Reasoning: part})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "separate"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventResponseFinished})

	items := recorder.record.OutputItems
	if len(items) != 2 {
		t.Fatalf("output items = %+v, want exact reasoning part and separate delta item", items)
	}
	got := items[0].Reasoning.Reasoning
	if got.ID != part.ID || got.Status != part.Status {
		t.Fatalf("reasoning identity = %+v, want id %q status %q", got, part.ID, part.Status)
	}
	if string(got.Summary) != string(summary) || string(got.Content) != string(content) || string(got.EncryptedContent) != string(encrypted) || !got.EncryptedContentPresent {
		t.Fatalf("reasoning exact fields = %+v, want summary/content/encrypted preserved", got)
	}
	if string(got.Opaque) != string(opaque) {
		t.Fatalf("reasoning opaque = %s, want %s", got.Opaque, opaque)
	}
	if items[1].Reasoning.Reasoning.Text != "separate" {
		t.Fatalf("second item = %+v, want separate delta", items[1].Reasoning.Reasoning)
	}
	if err := (aipapi.Call{Items: items}).Validate(); err != nil {
		t.Fatalf("recorded reasoning output must be canonical-valid: %v", err)
	}
}

func TestStreamRecorder_PreservesCustomToolIdentity(t *testing.T) {
	recorder := &lineageCaptureRecorder{}
	sr := NewStreamRecorder(recorder, ContinuationRecord{Policy: StoragePolicy{}}, func() {})
	sr.Observe(context.Background(), aipapi.Event{
		Kind: aipapi.EventToolCallStarted, ToolCallID: "call-1", ToolName: "shell",
		CustomTool: true, ProviderToolItemID: "ctc_1",
	})
	sr.Observe(context.Background(), aipapi.Event{
		Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-1",
		CustomTool: true, ProviderToolItemID: "ctc_1", Delta: "echo hello",
	})
	sr.Observe(context.Background(), aipapi.Event{
		Kind: aipapi.EventToolCallFinished, ToolCallID: "call-1",
		CustomTool: true, ProviderToolItemID: "ctc_1",
	})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventResponseFinished})

	items := recorder.record.OutputItems
	if len(items) != 1 || items[0].ToolCall == nil {
		t.Fatalf("output items = %+v, want one tool call", items)
	}
	tc := items[0].ToolCall
	if !tc.CustomTool || tc.ProviderItemID != "ctc_1" || tc.Arguments != "echo hello" {
		t.Fatalf("tool call = %+v, want custom tool with provider item ID and exact arguments", tc)
	}
	if err := (aipapi.Call{Items: items}).Validate(); err != nil {
		t.Fatalf("recorded tool call must be canonical-valid: %v", err)
	}
}

func TestStreamRecorder_LabelsReasoningDialectsAtObservationTime(t *testing.T) {
	recorder := &lineageCaptureRecorder{}
	sr := NewStreamRecorder(recorder, ContinuationRecord{Policy: StoragePolicy{}}, func() {})
	sr.SetReasoningDialects([]aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicThinkingV1})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "one"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig-one"})
	sr.SetReasoningDialects([]aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIResponsesItemV1})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "two"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig-two"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventResponseFinished})

	items := recorder.record.OutputItems
	if len(items) != 2 {
		t.Fatalf("output items = %+v, want two reasoning items", items)
	}
	if got := items[0].Reasoning.Reasoning; got.Dialect != aipapi.ReasoningDialectAnthropicThinkingV1 || got.Text != "one" || got.Signature != "sig-one" {
		t.Fatalf("first item = %+v, want anthropic thinking one/sig-one", got)
	}
	if got := items[1].Reasoning.Reasoning; got.Dialect != aipapi.ReasoningDialectOpenAIResponsesItemV1 || got.Text != "two" || got.Signature != "sig-two" {
		t.Fatalf("second item = %+v, want openai responses two/sig-two", got)
	}
}

func TestStreamRecorder_AccumulatesChunkedReasoningSignature(t *testing.T) {
	recorder := &lineageCaptureRecorder{}
	sr := NewStreamRecorder(recorder, ContinuationRecord{Policy: StoragePolicy{}}, func() {})
	sr.SetReasoningDialects([]aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicThinkingV1})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "think"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig-"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningSignatureDelta, Signature: "one"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventResponseFinished})

	items := recorder.record.OutputItems
	if len(items) != 1 {
		t.Fatalf("output items = %+v, want one reasoning item", items)
	}
	got := items[0].Reasoning.Reasoning
	if got.Dialect != aipapi.ReasoningDialectAnthropicThinkingV1 || got.Text != "think" || got.Signature != "sig-one" {
		t.Fatalf("reasoning = %+v, want one anthropic thinking item with full signature sig-one", got)
	}
	if err := (aipapi.Call{Items: items}).Validate(); err != nil {
		t.Fatalf("recorded reasoning output must be canonical-valid: %v", err)
	}
}

func TestStreamRecorder_PreservesAssistantMediaRefs(t *testing.T) {
	recorder := &lineageCaptureRecorder{}
	sr := NewStreamRecorder(recorder, ContinuationRecord{Policy: StoragePolicy{}}, func() {})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "answer"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventAssistantImageRef, AssistantRef: "https://example.test/out.png", AssistantMIME: "image/png"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventAssistantFileRef, AssistantRef: "file-1", AssistantMIME: "application/pdf", AssistantName: "doc.pdf"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventResponseFinished})

	items := recorder.record.OutputItems
	if len(items) != 1 || items[0].Kind != aipapi.ItemKindMessage || items[0].Role != aipapi.RoleAssistant {
		t.Fatalf("output items = %+v, want one assistant message", items)
	}
	content := items[0].Content
	if len(content) != 3 || content[0].Kind != aipapi.ContentPartText || content[0].Text != "answer" {
		t.Fatalf("message content = %+v, want text then image then file", content)
	}
	if content[1].Kind != aipapi.ContentPartImageRef || content[1].ImageRef != "https://example.test/out.png" || content[1].ImageMIME != "image/png" {
		t.Fatalf("image content part = %+v", content[1])
	}
	if content[2].Kind != aipapi.ContentPartFileRef || content[2].FileRef != "file-1" || content[2].FileMIME != "application/pdf" || content[2].FileName != "doc.pdf" {
		t.Fatalf("file content part = %+v", content[2])
	}
	if err := (aipapi.Call{Items: items}).Validate(); err != nil {
		t.Fatalf("recorded media output must be canonical-valid: %v", err)
	}
}

// TestStreamRecorder_PreservesAssistantMediaOrderBetweenTextDeltas proves
// recorded assistant content keeps arrival order when a media reference
// lands between two text deltas: text, image, text must not collapse into
// text+text, image.
func TestStreamRecorder_PreservesAssistantMediaOrderBetweenTextDeltas(t *testing.T) {
	recorder := &lineageCaptureRecorder{}
	sr := NewStreamRecorder(recorder, ContinuationRecord{Policy: StoragePolicy{}}, func() {})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "A"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventAssistantImageRef, AssistantRef: "https://example.test/out.png", AssistantMIME: "image/png"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "B"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventResponseFinished})

	items := recorder.record.OutputItems
	if len(items) != 1 || items[0].Kind != aipapi.ItemKindMessage {
		t.Fatalf("output items = %+v, want one assistant message", items)
	}
	content := items[0].Content
	if len(content) != 3 {
		t.Fatalf("message content = %+v, want text, image, text in arrival order", content)
	}
	if content[0].Kind != aipapi.ContentPartText || content[0].Text != "A" {
		t.Fatalf("part 0 = %+v, want text A", content[0])
	}
	if content[1].Kind != aipapi.ContentPartImageRef {
		t.Fatalf("part 1 = %+v, want image ref between text deltas", content[1])
	}
	if content[2].Kind != aipapi.ContentPartText || content[2].Text != "B" {
		t.Fatalf("part 2 = %+v, want text B after image", content[2])
	}
	if err := (aipapi.Call{Items: items}).Validate(); err != nil {
		t.Fatalf("recorded media order must be canonical-valid: %v", err)
	}
}
