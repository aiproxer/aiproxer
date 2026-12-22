package reasoningpreservation_test

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/response"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

// Claim: two consecutive signed thinking blocks in one turn are recorded
// as two preserved reasoning parts, each carrying only its own signature.
// Source: Anthropic/Bedrock backends emit signature_delta as the terminal
// delta of a thinking block; pkg/aipsdk/continuation stream_recorder
// already splits on reasoning-after-signature, and a preserved part whose
// signature concatenates two blocks' signatures can never verify on replay.
// Mutant: drop the flush-on-reasoning-after-signature ->
// one part with concatenated text "plan-aplan-b" and signature
// "sig-asig-b" -> FAIL.
func TestStreamObserver_ConsecutiveThinkingBlocksSplit(t *testing.T) {
	t.Parallel()
	now, _ := newTestClock(time.Unix(1_700_000_000, 0).UTC())
	st := newMemoryStore(t, defaultStoreOptions(now))
	cfg := decodeValidConfig(t, `
action: restore
use_builtin_catalog: false
rules:
  - id: r1
    backend: anthropic
    enabled: true
on_ambiguous: log_skip
on_unrepresentable: reject
on_state_error: reject
state:
  ttl: 1h
  max_turns_per_session: 8
  max_reasoning_bytes_per_turn: 65536
  max_session_bytes: 262144
`)
	factory := reasoningpreservation.NewStreamObserverFactory(cfg, st)
	obs, err := factory.Open(context.Background(), response.StreamMeta{
		BackendID: "anthropic",
		Model:     "claude-3-5-haiku-20241022",
		Session:   session.SessionView{AuthoritativeSessionID: "sess-blocks-1"},
	}, response.Services{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	events := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan-a"},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig-a"},
		{Kind: aipapi.EventReasoningDelta, Delta: "plan-b"},
		{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig-b"},
		{Kind: aipapi.EventTextDelta, Delta: "ans"},
		{Kind: aipapi.EventResponseFinished},
	}
	for _, ev := range events {
		if err := obs.Observe(context.Background(), ev); err != nil {
			t.Fatalf("Observe: %v", err)
		}
	}
	if err := obs.Finish(context.Background(), response.OutcomeSuccessReleased); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	snap, err := st.Snapshot(context.Background(), reasoningpreservation.NewSessionPartition("sess-blocks-1"))
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap) != 1 {
		t.Fatalf("artifact_count=%d want 1", len(snap))
	}
	got := snap[0].Reasoning
	if len(got) != 2 {
		t.Fatalf("reasoning_parts=%d want 2 (two signed thinking blocks)", len(got))
	}
	for i, want := range []struct{ text, sig string }{{"plan-a", "sig-a"}, {"plan-b", "sig-b"}} {
		rp := got[i].Part.Reasoning
		if rp == nil {
			t.Fatalf("part %d reasoning is nil", i)
		}
		if rp.Dialect != aipapi.ReasoningDialectAnthropicThinkingV1 {
			t.Fatalf("part %d dialect=%s want anthropic thinking", i, rp.Dialect)
		}
		if rp.Text != want.text || rp.Signature != want.sig {
			t.Fatalf("part %d text/signature=%q/%q want %s/%s", i, rp.Text, rp.Signature, want.text, want.sig)
		}
	}
}
