package bedrock

import (
	"encoding/json"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func internalThinkingPart(text, signature string) aipapi.Part {
	return aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
		Dialect:   aipapi.ReasoningDialectAnthropicThinkingV1,
		Text:      text,
		Signature: signature,
	}}
}

func internalRedactedPart(opaque string) aipapi.Part {
	return aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectAnthropicRedactedThinkingV1,
		Opaque:  json.RawMessage(opaque),
	}}
}

func TestLegacyViewForCall_signedReasoningNoProjectionError(t *testing.T) {
	t.Parallel()
	opaque, _ := json.Marshal(map[string]string{"type": "redacted_thinking", "data": "blob"})
	call := aipapi.Call{
		ID: "legacy-view",
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "plan", Signature: "sig-a"}},
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicRedactedThinkingV1, Opaque: opaque}},
				{Kind: aipapi.ContentPartText, Text: "answer"},
			}},
			{Kind: aipapi.ItemKindMessage, ID: "m3", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "next"}}},
		},
	}
	support := ModelReplaySupport(anthropicBedrockModelForTest, call)
	view, err := legacyViewForCall(call, anthropicBedrockModelForTest, support)
	if err != nil {
		t.Fatalf("declared model signed/redacted reasoning must project without error: %v", err)
	}
	found := 0
	for _, msg := range view.Messages {
		for _, part := range msg.Parts {
			if part.Kind == aipapi.PartReasoning {
				found++
			}
		}
	}
	if found != 2 {
		t.Fatalf("projected reasoning parts = %d want 2 (view %+v)", found, view.Messages)
	}
}

func TestLegacyViewForCall_unsignedThinkingErrors(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID: "legacy-view-unsigned",
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "plan"}},
				{Kind: aipapi.ContentPartText, Text: "answer"},
			}},
		},
	}
	support := ModelReplaySupport(anthropicBedrockModelForTest, call)
	if _, err := legacyViewForCall(call, anthropicBedrockModelForTest, support); err == nil {
		t.Fatal("unsigned thinking must fail projection with narrowed support")
	}
}

const anthropicBedrockModelForTest = "anthropic.claude-3-7-sonnet-20250219-v1:0"

func TestReasoningPartToBedrockBlock_variants(t *testing.T) {
	t.Parallel()

	// Missing opaque payload -> empty blob (Anthropic backend empty-data behavior).
	block, err := reasoningPartToBedrockBlock(aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectAnthropicRedactedThinkingV1,
	}})
	if err != nil {
		t.Fatalf("missing opaque: %v", err)
	}
	rc, ok := block.(*types.ContentBlockMemberReasoningContent)
	if !ok {
		t.Fatalf("missing opaque block type = %T", block)
	}
	redacted, ok := rc.Value.(*types.ReasoningContentBlockMemberRedactedContent)
	if !ok || len(redacted.Value) != 0 {
		t.Fatalf("missing opaque blob = %+v want empty redactedContent", rc.Value)
	}

	// Unsigned thinking is never emitted.
	if _, err := reasoningPartToBedrockBlock(internalThinkingPart("plan", "")); err == nil {
		t.Fatal("unsigned thinking must hard-error at emit")
	}

	// Foreign dialect hard-errors. (Withheld Anthropic dialects are
	// rejected earlier by legacy projection; see
	// TestConverseStreamInputForCall_nonAnthropicModelReasoningRejected.)
	foreign := aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "plan",
	}}
	if _, err := reasoningPartToBedrockBlock(foreign); err == nil {
		t.Fatal("foreign dialect must hard-error at emit")
	}
}

func TestReasoningPartToBedrockBlock_whitespaceSignatureAndRedactedEnvelope(t *testing.T) {
	t.Parallel()

	if _, err := reasoningPartToBedrockBlock(internalThinkingPart("plan", "   ")); err == nil {
		t.Fatal("whitespace-only signature must fail closed at emit")
	}

	block, err := reasoningPartToBedrockBlock(internalThinkingPart("plan", "  sig-a  "))
	if err != nil {
		t.Fatalf("whitespace-padded signature is signed: %v", err)
	}
	rc, ok := block.(*types.ContentBlockMemberReasoningContent)
	if !ok {
		t.Fatalf("padded signature block type = %T", block)
	}
	textBlock, ok := rc.Value.(*types.ReasoningContentBlockMemberReasoningText)
	if !ok {
		t.Fatalf("padded signature value type = %T", rc.Value)
	}
	if textBlock.Value.Signature == nil || *textBlock.Value.Signature != "  sig-a  " {
		t.Fatalf("padded signature must be preserved byte-exact, got %v", textBlock.Value.Signature)
	}

	for _, opaque := range []string{`{"type":"something_else","data":"xyz"}`, `{}`, `{"type":`} {
		if _, err := reasoningPartToBedrockBlock(internalRedactedPart(opaque)); err == nil {
			t.Fatalf("opaque %s: invalid redacted envelope must fail closed at emit", opaque)
		}
	}

	block, err = reasoningPartToBedrockBlock(internalRedactedPart(`{"type":"redacted_thinking","data":""}`))
	if err != nil {
		t.Fatalf("correct-type empty data must keep emitting empty blob: %v", err)
	}
	rc, ok = block.(*types.ContentBlockMemberReasoningContent)
	if !ok {
		t.Fatalf("empty-data block type = %T", block)
	}
	redacted, ok := rc.Value.(*types.ReasoningContentBlockMemberRedactedContent)
	if !ok || len(redacted.Value) != 0 {
		t.Fatalf("empty-data blob = %+v want empty", rc.Value)
	}
}

func TestHandleOutput_reasoningSignatureAndRedactedDeltas(t *testing.T) {
	t.Parallel()
	s := &converseStream{pending: stream.NewPendingEventQueue(0), anthropicFamily: true}
	delta := func(d types.ReasoningContentBlockDelta) types.ConverseStreamOutput {
		return &types.ConverseStreamOutputMemberContentBlockDelta{Value: types.ContentBlockDeltaEvent{
			ContentBlockIndex: awsInt32(0),
			Delta:             &types.ContentBlockDeltaMemberReasoningContent{Value: d},
		}}
	}
	steps := []types.ConverseStreamOutput{
		delta(&types.ReasoningContentBlockDeltaMemberText{Value: "plan"}),
		delta(&types.ReasoningContentBlockDeltaMemberSignature{Value: "sig-a"}),
		delta(&types.ReasoningContentBlockDeltaMemberRedactedContent{Value: []byte("YUhWc2JHOD0=")}),
	}
	for _, step := range steps {
		if err := s.handleOutput(step); err != nil {
			t.Fatal(err)
		}
	}
	events := stream.DrainPending(&s.pending)
	kinds := make([]aipapi.EventKind, 0, len(events))
	for _, ev := range events {
		kinds = append(kinds, ev.Kind)
	}
	wantKinds := []aipapi.EventKind{
		aipapi.EventResponseStarted,
		aipapi.EventMessageStarted,
		aipapi.EventReasoningDelta,
		aipapi.EventReasoningSignatureDelta,
		aipapi.EventReasoningOpaqueDelta,
	}
	if len(kinds) != len(wantKinds) {
		t.Fatalf("kinds = %v want %v", kinds, wantKinds)
	}
	for i := range wantKinds {
		if kinds[i] != wantKinds[i] {
			t.Fatalf("kinds = %v want %v", kinds, wantKinds)
		}
	}
	wantOpaque, _ := json.Marshal(map[string]string{"type": "redacted_thinking", "data": "YUhWc2JHOD0="})
	if string(events[4].Opaque) != string(wantOpaque) {
		t.Fatalf("opaque = %s want %s (blob bytes are canonical data; no second decode)", events[4].Opaque, wantOpaque)
	}

	// Empty signature delta is dropped without opening a frame.
	s2 := &converseStream{pending: stream.NewPendingEventQueue(0), anthropicFamily: true}
	if err := s2.handleOutput(delta(&types.ReasoningContentBlockDeltaMemberSignature{Value: ""})); err != nil {
		t.Fatal(err)
	}
	if got := stream.DrainPending(&s2.pending); len(got) != 0 {
		t.Fatalf("empty signature delta produced events %+v", got)
	}

	// Empty redacted blob is a present member: canonical opaque with empty data.
	s3 := &converseStream{pending: stream.NewPendingEventQueue(0), anthropicFamily: true}
	if err := s3.handleOutput(delta(&types.ReasoningContentBlockDeltaMemberRedactedContent{Value: []byte{}})); err != nil {
		t.Fatal(err)
	}
	got := stream.DrainPending(&s3.pending)
	var opaqueEv *aipapi.Event
	for i := range got {
		if got[i].Kind == aipapi.EventReasoningOpaqueDelta {
			opaqueEv = &got[i]
		}
	}
	if opaqueEv == nil {
		t.Fatalf("empty redacted blob produced no opaque event: %+v", got)
	}
	wantEmpty, _ := json.Marshal(map[string]string{"type": "redacted_thinking", "data": ""})
	if string(opaqueEv.Opaque) != string(wantEmpty) {
		t.Fatalf("empty opaque = %s want %s", opaqueEv.Opaque, wantEmpty)
	}
}

// A redacted blob that is not valid UTF-8 cannot be represented in the
// canonical string-typed envelope without silent replacement-character
// corruption. It must be dropped (no opaque event), not relabeled.
func TestHandleOutput_redactedNonUTF8BlobDroppedNotCorrupted(t *testing.T) {
	t.Parallel()
	s := &converseStream{pending: stream.NewPendingEventQueue(0), anthropicFamily: true}
	delta := &types.ConverseStreamOutputMemberContentBlockDelta{Value: types.ContentBlockDeltaEvent{
		ContentBlockIndex: awsInt32(0),
		Delta:             &types.ContentBlockDeltaMemberReasoningContent{Value: &types.ReasoningContentBlockDeltaMemberRedactedContent{Value: []byte{0xff, 0xfe}}},
	}}
	if err := s.handleOutput(delta); err != nil {
		t.Fatal(err)
	}
	for _, ev := range stream.DrainPending(&s.pending) {
		if ev.Kind == aipapi.EventReasoningOpaqueDelta {
			t.Fatalf("non-UTF-8 redacted blob must not produce an opaque event, got %s", ev.Opaque)
		}
	}
}

func awsInt32(v int32) *int32 { return &v }
