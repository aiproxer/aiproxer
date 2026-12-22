package reasoningpreservation_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

const benchAttemptYAML = `
action: restore
use_builtin_catalog: false
rules:
  - id: be
    backend: be
    enabled: true
on_ambiguous: log_skip
on_unrepresentable: log_skip
on_state_error: log_skip
state:
  ttl: 24h
  max_turns_per_session: 256
  max_reasoning_bytes_per_turn: 1048576
  max_session_bytes: 33554432
`

// BenchmarkHandleAttempt_SessionHistory measures one restore-mode attempt over
// a session of stored turns: "preserved" is the steady state where the client
// echoes every turn's reasoning; "missing_last" restores the newest turn.
func BenchmarkHandleAttempt_SessionHistory(b *testing.B) {
	for _, carrier := range []string{"text", "opaque"} {
		for _, turns := range []int{16, 64} {
			for _, missingLast := range []bool{false, true} {
				state := "preserved"
				if missingLast {
					state = "missing_last"
				}
				b.Run(fmt.Sprintf("carrier=%s/turns=%d/%s", carrier, turns, state), func(b *testing.B) {
					benchHandleAttempt(b, carrier, turns, missingLast)
				})
			}
		}
	}
}

func benchHandleAttempt(b *testing.B, carrier string, turns int, missingLast bool) {
	xform, call, tel := benchAttemptFixture(b, carrier, turns, missingLast)
	meta := request.AttemptMeta{
		BackendID: "be", Model: "m",
		ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIChatTextV1, aipapi.ReasoningDialectAnthropicRedactedThinkingV1}},
		Session:       session.SessionView{AuthoritativeSessionID: "bench-session"},
		AttemptPolicy: aipapi.AttemptLogSkip,
	}
	ctx := context.Background()
	// The timed path must exercise classification of every turn and,
	// for missing_last, one real restore. The probe asserts exact
	// telemetry outcomes: under log_skip a state_error/conflicting
	// regression still returns AttemptContinue with zero inserts, so
	// the inserted-count check alone cannot catch a broken fixture.
	probe := aipapi.CloneCall(call)
	if _, err := xform.HandleAttempt(ctx, &probe, meta, request.Services{}); err != nil {
		b.Fatal(err)
	}
	inserted := len(probe.Items) - len(call.Items)
	if (missingLast && inserted != 1) || (!missingLast && inserted != 0) {
		b.Fatalf("fixture inserted %d reasoning items, missingLast=%v", inserted, missingLast)
	}
	wantPreserved, wantRestored := turns, 0
	if missingLast {
		wantPreserved, wantRestored = turns-1, 1
	}
	snap := tel.Snapshot()
	if got := snap[reasoningpreservation.OutcomePreserved]; got != int64(wantPreserved) {
		b.Fatalf("preserved outcomes = %d, want %d", got, wantPreserved)
	}
	if got := snap[reasoningpreservation.OutcomeRestored]; got != int64(wantRestored) {
		b.Fatalf("restored outcomes = %d, want %d", got, wantRestored)
	}
	if got := snap[reasoningpreservation.OutcomeStateError]; got != 0 {
		b.Fatalf("state_error outcomes = %d, want 0", got)
	}
	b.ReportAllocs()
	for b.Loop() {
		// Shallow copy suffices: HandleAttempt only reassigns
		// attempt.Items on restore and never mutates shared items
		// in place, so CloneCall here would time the harness.
		attempt := call
		dec, err := xform.HandleAttempt(ctx, &attempt, meta, request.Services{})
		if err != nil || dec.Kind != request.AttemptContinue {
			b.Fatalf("HandleAttempt dec=%+v err=%v", dec, err)
		}
	}
}

func benchAttemptFixture(b *testing.B, carrier string, turns int, missingLast bool) (*reasoningpreservation.AttemptTransform, aipapi.Call, *reasoningpreservation.Telemetry) {
	b.Helper()
	cfg := decodeValidConfig(b, benchAttemptYAML)
	st, err := reasoningpreservation.NewMemoryTurnStore(reasoningpreservation.StoreOptions{
		TTL: 24 * time.Hour, MaxTurnsPerSession: 256, MaxReasoningBytesPerTurn: 1 << 20,
		MaxSessionBytes: 32 << 20, Now: time.Now,
	})
	if err != nil {
		b.Fatal(err)
	}
	reasoning := strings.Repeat("r", 16<<10)
	partition := reasoningpreservation.NewSessionPartition("bench-session")
	var msgs []aipapi.Message
	for i := range turns {
		visible := aipapi.TextPart(fmt.Sprintf("answer %d", i))
		stored := reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, fmt.Sprintf("%d:%s", i, reasoning), "", nil)
		if carrier == "opaque" {
			stored = reasoningPart(aipapi.ReasoningDialectAnthropicRedactedThinkingV1, "", "", []byte(fmt.Sprintf(`{"type":"redacted_thinking","data":"%d%s"}`, i, reasoning)))
		}
		anchor, err := reasoningpreservation.ComputeAnchor(aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{visible}})
		if err != nil {
			b.Fatal(err)
		}
		art := reasoningpreservation.TurnArtifact{
			ID:             fmt.Sprintf("art-%d", i),
			Anchor:         anchor,
			Reasoning:      []reasoningpreservation.PlacedReasoning{placedReasoning(0, stored)},
			CreatedAt:      time.Now(),
			ReasoningBytes: aipapi.ReasoningPayloadBytes(stored.Reasoning),
		}
		if _, err := st.Append(context.Background(), partition, art); err != nil {
			b.Fatal(err)
		}
		msgs = append(msgs, aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart(fmt.Sprintf("ask %d", i))}})
		if missingLast && i == turns-1 {
			msgs = append(msgs, assistantMsg(visible))
			continue
		}
		msgs = append(msgs, assistantMsg(stored, visible))
	}
	tel := reasoningpreservation.NewTelemetry()
	return reasoningpreservation.NewAttemptTransform(cfg, st, tel), aipapi.Call{Items: messagesToOrderedItems(msgs)}, tel
}
