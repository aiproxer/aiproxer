package openailegacy

import (
	"encoding/json"
	"testing"

	"github.com/openai/openai-go/v3"

	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestChatStream_UsageDraftSharesTheCanonicalSourceIdentity pins the SSE
// evidence draft and the canonical accounting event of one provider report to a
// single source identity. Keying the draft by the upstream response id instead
// made the runtime treat it as a second, independent provider observation of the
// same report, so one streamed turn was rated twice.
func TestChatStream_UsageDraftSharesTheCanonicalSourceIdentity(t *testing.T) {
	t.Parallel()
	raw := `{"id":"chatcmpl-dedupe","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini",` +
		`"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":100,"completion_tokens":30,"total_tokens":130}}`
	var chunk openai.ChatCompletionChunk
	if err := json.Unmarshal([]byte(raw), &chunk); err != nil {
		t.Fatal(err)
	}
	s := &chatStream{
		pending:                stream.NewPendingEventQueue(16),
		ProviderEvidenceBuffer: coremetering.NewProviderEvidenceBuffer(),
	}
	s.BindEconomicEvidence(coremetering.ObservationIdentity{StoreID: "store-bf805", BLegID: "b-bf805"})
	if err := s.handleChunk(chunk); err != nil {
		t.Fatalf("handle the usage chunk: %v", err)
	}
	var canonicalKey string
	for _, event := range stream.DrainPending(&s.pending) {
		if event.Kind == aipapi.EventUsageDelta {
			canonicalKey = event.Accounting.DedupeKey
		}
	}
	if canonicalKey == "" {
		t.Fatal("the usage chunk produced no canonical accounting event")
	}
	observations := s.DrainEconomicObservations()
	if len(observations) != 1 {
		t.Fatalf("provider evidence drafts = %d, want exactly one", len(observations))
	}
	if got := observations[0].SourceEventKey; got != canonicalKey {
		t.Fatalf("evidence draft source key = %q, want the canonical accounting key %q", got, canonicalKey)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close the stream: %v", err)
	}
}
