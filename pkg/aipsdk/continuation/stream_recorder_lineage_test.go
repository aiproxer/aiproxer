package continuation

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type lineageCaptureRecorder struct {
	record ContinuationRecord
	calls  int
}

func (r *lineageCaptureRecorder) RecordTerminal(_ context.Context, record ContinuationRecord) error {
	r.record = record
	r.calls++
	return nil
}

func TestStreamRecorder_SetLineageStampsTerminalRecordAndReasoningDialect(t *testing.T) {
	recorder := &lineageCaptureRecorder{}
	sr := NewStreamRecorder(recorder, ContinuationRecord{Policy: StoragePolicy{}}, func() {})
	sr.SetLineage(
		Lineage{ProfileID: "openresponses", ProviderBound: true, ProviderID: "provider-a", CandidateKey: "provider-a:m", Model: "m"},
		[]NativeRequirement{{BackendID: "provider-a", Model: "m", Kind: "reasoning"}},
	)
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "think"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventResponseFinished})

	if recorder.calls != 1 {
		t.Fatalf("terminal writes = %d, want 1", recorder.calls)
	}
	got := recorder.record
	if !got.Lineage.ProviderBound || got.Lineage.ProviderID != "provider-a" || got.Lineage.CandidateKey != "provider-a:m" || got.Lineage.Model != "m" {
		t.Fatalf("lineage = %+v, want provider-a:m provider-bound", got.Lineage)
	}
	if len(got.NativeRequirements) != 1 || got.NativeRequirements[0].BackendID != "provider-a" {
		t.Fatalf("native requirements = %+v, want provider-a reasoning", got.NativeRequirements)
	}
	if len(got.OutputItems) != 1 || got.OutputItems[0].Reasoning == nil || got.OutputItems[0].Reasoning.Reasoning == nil {
		t.Fatalf("output items = %+v, want one reasoning item", got.OutputItems)
	}
	part := got.OutputItems[0].Reasoning.Reasoning
	if part.Dialect != aipapi.ReasoningDialectOpenResponsesItemV1 || part.Text != "think" {
		t.Fatalf("reasoning part = %+v, want dialect %q and text think", part, aipapi.ReasoningDialectOpenResponsesItemV1)
	}
	if err := (aipapi.Call{Items: got.OutputItems}).Validate(); err != nil {
		t.Fatalf("recorded reasoning output must be canonical-valid: %v", err)
	}
}

func TestStreamRecorder_UsesObservedReasoningDialects(t *testing.T) {
	recorder := &lineageCaptureRecorder{}
	sr := NewStreamRecorder(recorder, ContinuationRecord{Policy: StoragePolicy{}}, func() {})
	sr.SetLineage(
		Lineage{ProfileID: "openresponses", ProviderBound: true, ProviderID: "provider-a", CandidateKey: "provider-a:m", Model: "m"},
		[]NativeRequirement{
			{BackendID: "provider-a", Model: "m", Kind: "reasoning", Dialect: string(aipapi.ReasoningDialectAnthropicThinkingV1)},
			{BackendID: "provider-a", Model: "m", Kind: "reasoning", Dialect: string(aipapi.ReasoningDialectAnthropicRedactedThinkingV1)},
		},
	)
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "think"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig"})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventReasoningOpaqueDelta, Opaque: []byte(`{"type":"redacted_thinking","data":"opaque"}`)})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventResponseFinished})

	if recorder.calls != 1 {
		t.Fatalf("terminal writes = %d, want 1", recorder.calls)
	}
	items := recorder.record.OutputItems
	if len(items) != 2 {
		t.Fatalf("output items = %+v, want thinking and redacted reasoning items", items)
	}
	thinking := items[0].Reasoning.Reasoning
	if thinking.Dialect != aipapi.ReasoningDialectAnthropicThinkingV1 || thinking.Text != "think" || thinking.Signature != "sig" {
		t.Fatalf("thinking part = %+v, want anthropic thinking dialect with signature", thinking)
	}
	redacted := items[1].Reasoning.Reasoning
	if redacted.Dialect != aipapi.ReasoningDialectAnthropicRedactedThinkingV1 || len(redacted.Opaque) == 0 {
		t.Fatalf("redacted part = %+v, want anthropic redacted thinking dialect", redacted)
	}
	if err := (aipapi.Call{Items: items}).Validate(); err != nil {
		t.Fatalf("recorded reasoning output must be canonical-valid: %v", err)
	}
}

func TestStreamRecorder_ClearsEventItemIDs(t *testing.T) {
	recorder := &lineageCaptureRecorder{}
	input := aipapi.Item{ID: "dup", Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "in"}}}
	sr := NewStreamRecorder(recorder, ContinuationRecord{Policy: StoragePolicy{}, InputItems: []aipapi.Item{input}}, func() {})
	item := aipapi.Item{ID: "dup", Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "out"}}}
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventItem, Item: &item})
	sr.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventResponseFinished})

	if recorder.calls != 1 || len(recorder.record.OutputItems) != 1 {
		t.Fatalf("record calls=%d output=%+v", recorder.calls, recorder.record.OutputItems)
	}
	if recorder.record.OutputItems[0].ID != "" {
		t.Fatalf("recorded output item ID = %q, want cleared", recorder.record.OutputItems[0].ID)
	}
	if item.ID != "dup" {
		t.Fatalf("observed event item was mutated: ID = %q", item.ID)
	}
	items := append(append([]aipapi.Item(nil), recorder.record.InputItems...), recorder.record.OutputItems...)
	if err := (aipapi.Call{Items: items}).Validate(); err != nil {
		t.Fatalf("input plus recorded output must be canonical-valid: %v", err)
	}
}
