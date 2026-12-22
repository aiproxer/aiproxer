package reasoningpreservation_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

// Claim: caching the validation verdict at memoryTurnStore.Append never
// bypasses state_error for a malformed artifact stored in memoryTurnStore
// (both on restore and on observe).
// Source: pre-optimization HandleAttempt ran validateArtifacts on every
// snapshot read; invalid artifacts stored via Append still yield state_error.
// Mutants: snapshotValidated hardcodes allValid = true -> FAIL;
// snapshotValidated overwrites allValid with the last turn's verdict
// -> FAIL via the valid artifact appended after each corrupt one.
func TestHandleAttempt_InvalidStoredArtifactStillYieldsStateError(t *testing.T) {
	t.Parallel()
	const cfgTemplate = `
action: %s
use_builtin_catalog: false
rules:
  - id: be
    backend: be
    enabled: true
on_ambiguous: log_skip
on_unrepresentable: log_skip
on_state_error: reject
state:
  ttl: 1h
  max_turns_per_session: 4
  max_reasoning_bytes_per_turn: 4096
  max_session_bytes: 16384
`
	for name, tc := range map[string]struct {
		action   string
		corrupt  reasoningpreservation.TurnArtifact
		wantKind request.AttemptDecisionKind
	}{
		"restore_invalid_json_opaque": {
			// Anchored to a turn absent from the call so the restore
			// outcome cannot be masked by post-insert work.Validate:
			// only a true allValid=false routes this to state_error.
			action: reasoningpreservation.ActionRestore,
			corrupt: turnArtifact("bad-opaque", anchorFor(t, aipapi.TextPart("other")),
				placedReasoning(0, reasoningPart(aipapi.ReasoningDialectAnthropicRedactedThinkingV1, "", "", json.RawMessage(`{not-json`)))),
			wantKind: request.AttemptExcludeCandidate,
		},
		"restore_negative_bytes": {
			action:   reasoningpreservation.ActionRestore,
			corrupt:  reasoningpreservation.TurnArtifact{ID: "bad-bytes", Anchor: anchorFor(t, aipapi.TextPart("v")), ReasoningBytes: -1},
			wantKind: request.AttemptExcludeCandidate,
		},
		"observe_invalid_json_opaque": {
			action: reasoningpreservation.ActionObserve,
			corrupt: turnArtifact("bad-obs", anchorFor(t, aipapi.TextPart("v")),
				placedReasoning(0, reasoningPart(aipapi.ReasoningDialectAnthropicRedactedThinkingV1, "", "", json.RawMessage(`{not-json`)))),
			wantKind: request.AttemptContinue,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := decodeValidConfig(t, fmt.Sprintf(cfgTemplate, tc.action))
			st := newMemoryStore(t, reasoningpreservation.StoreOptions{
				TTL: time.Hour, MaxTurnsPerSession: 4, MaxReasoningBytesPerTurn: 4096,
				MaxSessionBytes: 16384, Now: time.Now,
			})
			tc.corrupt.CreatedAt = time.Now()
			partition := reasoningpreservation.NewSessionPartition("sess-bad")
			if _, err := st.Append(context.Background(), partition, tc.corrupt); err != nil {
				t.Fatalf("Append corrupt: %v", err)
			}
			validAfter := turnArtifact("good-after", anchorFor(t, aipapi.TextPart("other-valid")),
				placedReasoning(0, reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "ok", "", nil)))
			validAfter.CreatedAt = time.Now()
			if _, err := st.Append(context.Background(), partition, validAfter); err != nil {
				t.Fatalf("Append valid: %v", err)
			}
			tel := reasoningpreservation.NewTelemetry()
			call := itemsCallOf(t, assistantMsg(aipapi.TextPart("v")))
			dec, err := reasoningpreservation.NewAttemptTransform(cfg, st, tel).HandleAttempt(context.Background(), &call, request.AttemptMeta{
				BackendID:     "be",
				Model:         "m",
				ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicRedactedThinkingV1}},
				Session:       session.SessionView{AuthoritativeSessionID: "sess-bad"},
			}, request.Services{})
			if err != nil {
				t.Fatalf("HandleAttempt: %v", err)
			}
			if dec.Kind != tc.wantKind {
				t.Fatalf("decision = %+v, want kind %v", dec, tc.wantKind)
			}
			if tc.wantKind == request.AttemptExcludeCandidate && dec.ReasonCode != "state_error" {
				t.Fatalf("reason = %q, want state_error", dec.ReasonCode)
			}
			if got := tel.Snapshot()[reasoningpreservation.OutcomeStateError]; got != 1 {
				t.Fatalf("state_error telemetry = %d, want 1", got)
			}
		})
	}
}

// Claim: the compression-attempt path honours the cached validation
// verdict too: an invalid stored artifact yields state_error under
// compression shadow mode instead of being classified as a candidate.
// Mutants: snapshotValidated hardcodes allValid = true, or overwrites
// it with the last turn's verdict (valid artifact appended last) -> FAIL.
func TestHandleAttempt_InvalidStoredArtifactStillYieldsStateError_Compression(t *testing.T) {
	t.Parallel()
	cfg := decodeValidConfig(t, `
action: restore
use_builtin_catalog: false
rules:
  - id: be
    backend: be
    enabled: true
on_ambiguous: log_skip
on_unrepresentable: log_skip
on_state_error: reject
state:
  ttl: 1h
  max_turns_per_session: 4
  max_reasoning_bytes_per_turn: 4096
  max_session_bytes: 16384
`+validCompressionBlock())
	st := newMemoryStore(t, reasoningpreservation.StoreOptions{
		TTL: time.Hour, MaxTurnsPerSession: 4, MaxReasoningBytesPerTurn: 4096,
		MaxSessionBytes: 16384, Now: time.Now,
	})
	partition := reasoningpreservation.NewSessionPartition("sess-bad-comp")
	corrupt := turnArtifact("bad-opaque-comp", anchorFor(t, aipapi.TextPart("other")),
		placedReasoning(0, reasoningPart(aipapi.ReasoningDialectAnthropicRedactedThinkingV1, "", "", json.RawMessage(`{not-json`))))
	corrupt.CreatedAt = time.Now()
	if _, err := st.Append(context.Background(), partition, corrupt); err != nil {
		t.Fatalf("Append corrupt: %v", err)
	}
	validAfter := turnArtifact("good-after-comp", anchorFor(t, aipapi.TextPart("other-valid")),
		placedReasoning(0, reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "ok", "", nil)))
	validAfter.CreatedAt = time.Now()
	if _, err := st.Append(context.Background(), partition, validAfter); err != nil {
		t.Fatalf("Append valid: %v", err)
	}
	tel := reasoningpreservation.NewTelemetry()
	call := itemsCallOf(t, assistantMsg(aipapi.TextPart("v")))
	dec, err := reasoningpreservation.NewAttemptTransform(cfg, st, tel).HandleAttempt(context.Background(), &call, request.AttemptMeta{
		BackendID:     "be",
		Model:         "m",
		ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicRedactedThinkingV1}},
		Session:       session.SessionView{AuthoritativeSessionID: "sess-bad-comp"},
	}, request.Services{})
	if err != nil {
		t.Fatalf("HandleAttempt: %v", err)
	}
	if dec.Kind != request.AttemptExcludeCandidate || dec.ReasonCode != "state_error" {
		t.Fatalf("decision = %+v, want state_error exclude", dec)
	}
	if got := tel.Snapshot()[reasoningpreservation.OutcomeStateError]; got != 1 {
		t.Fatalf("state_error telemetry = %d, want 1", got)
	}
}

// Claim: ClassifyAssistantTurns still fails with an error if a nil reasoning
// payload follows an earlier mismatching reasoning part in the same turn.
// Source: pre-optimization DerivePlacementsFromParts validated every part
// before equality comparison.
// Mutant: return ClassConflicting early on first mismatch -> FAIL.
func TestClassifyAssistantTurns_NilReasoningAfterMismatchStillErrors(t *testing.T) {
	t.Parallel()
	visible := aipapi.TextPart("answer")
	art := turnArtifact("art-1", anchorFor(t, visible), placedReasoning(0,
		reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "stored", "", nil)))
	msg := assistantMsg(
		reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "different", "", nil),
		aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: nil},
		visible,
	)
	if _, err := reasoningpreservation.ClassifyAssistantTurns([]aipapi.Message{msg}, []reasoningpreservation.TurnArtifact{art}); err == nil {
		t.Fatal("nil reasoning payload after mismatch must still return an error")
	}
}
