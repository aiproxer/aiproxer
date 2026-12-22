package reasoningpreservation_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openairesponsesitem"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// responsesSupport mirrors the Responses replay declaration
// (openaicaps.ResolveCompatibleReplaySupport, FlavorResponses, narrowed by
// ResponsesReplaySupportForCall on the stripped client call): the native
// Responses item dialect plus the openresponses dialect the Responses
// encoder bridges at execution (#2886).
func responsesSupport() aipapi.ReasoningReplaySupport {
	return aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{
		aipapi.ReasoningDialectOpenAIResponsesItemV1,
		aipapi.ReasoningDialectOpenResponsesItemV1,
	}}
}

// Claim: a restored call never carries an openresponses-dialect part the
// Responses execution bridge (openairesponsesitem.BridgeOpenResponsesReasoningCall,
// run by the openai-responses backend before projection) rejects. An
// unbridgeable stored artifact (ID-less or signed) follows on_unrepresentable
// instead of failing the attempt mid-projection; a bridgeable one restores.
// Source: #2886 admission/execution agreement (ResponsesReplaySupportForCall is
// evaluated on the stripped client call and cannot vouch for a stored
// artifact) + VISION.md no hidden degradation.
// Mutant: treat every declared dialect as native -> verbatim insert of an
// unbridgeable part -> FAIL.
func TestRestoreMissingReasoning_OpenResponsesArtifactOnResponsesCandidateMatchesExecutionBridge(t *testing.T) {
	t.Parallel()
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	anchor := anchorFor(t, visible...)
	summary := jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`)

	for name, tc := range map[string]struct {
		part        *aipapi.ReasoningPart
		wantRestore bool
	}{
		"id-less plaintext is unrepresentable": {
			part: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenResponsesItemV1, Summary: summary, SummaryPresent: true},
		},
		"signed is unrepresentable": {
			part: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenResponsesItemV1, ID: "rs_signed", Summary: summary, SummaryPresent: true, Signature: "sig"},
		},
		"identified plaintext restores": {
			part:        &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenResponsesItemV1, ID: "rs_ok", Summary: summary, SummaryPresent: true},
			wantRestore: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stored := aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: tc.part}
			artifacts := []reasoningpreservation.TurnArtifact{turnArtifact("art-or", anchor, placedReasoning(0, stored))}
			call := itemsCallOf(t, assistantMsg(visible...))
			before := cloneCall(t, call)
			got := restoreMissing(t, reasoningpreservation.RestoreInput{
				Action:            reasoningpreservation.ActionRestore,
				OnUnrepresentable: reasoningpreservation.PolicyLogSkip,
				OnStateError:      reasoningpreservation.PolicyReject,
				Call:              &call,
				Artifacts:         artifacts,
				Eligible:          true,
				ReplaySupport:     responsesSupport(),
			})
			if got.Mutated && !openairesponsesitem.CanBridgeOpenResponsesReasoningCall(call) {
				t.Fatalf("restore produced a call the Responses execution bridge rejects: %+v", call.Items)
			}
			if !tc.wantRestore {
				if got.Mutated || got.Exclude || got.ReasonCode != "unrepresentable" {
					t.Fatalf("unbridgeable openresponses artifact must classify unrepresentable, got=%+v", got)
				}
				if !reflect.DeepEqual(before.Items, call.Items) {
					t.Fatal("unrepresentable restore must leave the call unchanged")
				}
				return
			}
			if !got.Mutated || got.RestoredCount != 1 {
				t.Fatalf("bridgeable openresponses artifact must restore, got=%+v", got)
			}
		})
	}
}

// Claim: an openresponses artifact converts to the candidate's native
// dialect, never verbatim: exact Responses form (not lossy) on a Responses
// candidate, lossy chat plaintext on a Chat candidate whose declaration
// lists openresponses only as a bridgeable source.
// Source: single-flavor producers (openaicaps.ResolveCompatibleReplaySupport
// selected by flavor; connector profile declares Responses only) plus
// nativeDialectSet stripping bridge sources whose target is declared.
// Mutant: treat every declared dialect as native -> the chat row inserts
// the openresponses part verbatim -> FAIL.
func TestRestoreMissingReasoning_OpenResponsesArtifactConvertsToCandidateNativeDialect(t *testing.T) {
	t.Parallel()
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	anchor := anchorFor(t, visible...)
	summary := jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`)
	stored := aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenResponsesItemV1, ID: "rs_ok", Summary: summary, SummaryPresent: true,
	}}
	for name, tc := range map[string]struct {
		support     aipapi.ReasoningReplaySupport
		wantDialect aipapi.ReasoningDialect
		wantBridged int
	}{
		"chat candidate bridges lossily to chat": {
			support: fullChatSupport(), wantDialect: aipapi.ReasoningDialectOpenAIChatTextV1, wantBridged: 1,
		},
		"responses candidate bridges exactly to responses": {
			support: responsesSupport(), wantDialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, wantBridged: 0,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			artifacts := []reasoningpreservation.TurnArtifact{turnArtifact("art-or-native", anchor, placedReasoning(0, stored))}
			call := itemsCallOf(t, assistantMsg(visible...))
			got := restoreMissing(t, reasoningpreservation.RestoreInput{
				Action:            reasoningpreservation.ActionRestore,
				OnUnrepresentable: reasoningpreservation.PolicyLogSkip,
				OnStateError:      reasoningpreservation.PolicyReject,
				Call:              &call,
				Artifacts:         artifacts,
				Eligible:          true,
				ReplaySupport:     tc.support,
			})
			if !got.Mutated || got.RestoredCount != 1 || got.BridgedCount != tc.wantBridged {
				t.Fatalf("openresponses artifact must restore converted, got=%+v", got)
			}
			rp := restoredReasoningPart(t, call, 0)
			if aipapi.NormalizeReasoningDialect(rp.Dialect) != tc.wantDialect {
				t.Fatalf("restored dialect=%q want %q", rp.Dialect, tc.wantDialect)
			}
			if tc.wantBridged > 0 && (rp.Text != "plan" || len(rp.Summary) != 0) {
				t.Fatalf("lossy chat restore must carry only plaintext, got=%+v", rp)
			}
			if tc.wantBridged == 0 && !rp.SummaryPresent {
				t.Fatalf("exact responses restore must keep the summary carrier, got=%+v", rp)
			}
		})
	}
}

// Claim: the whole-call reasoning ceiling counts pre-existing reasoning in
// every location Call.Validate totals, Instructions included: restore that
// would push the call over MaxReasoningBytesPerCall classifies
// unrepresentable, not state_error via the post-insert Validate backstop.
// Source: pkg/aipapi Call.Validate totals item, content, tool-result and
// instruction reasoning against MaxReasoningBytesPerCall.
// Mutant: drop the Instructions projection from the shared
// CallReasoningPayloadBytes total -> restore proceeds and Validate
// fails -> state_error -> FAIL.
func TestRestoreMissingReasoning_InstructionReasoningCountsTowardWholeCallCeiling(t *testing.T) {
	t.Parallel()
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	anchor := anchorFor(t, visible...)
	big := strings.Repeat("x", aipapi.MaxPartTextBytes)
	// Four max-size instruction reasoning parts sit exactly at the ceiling:
	// the input call is valid, any restored byte pushes it over.
	instruction := aipapi.Message{Role: aipapi.RoleAssistant}
	for range aipapi.MaxReasoningBytesPerCall / aipapi.MaxPartTextBytes {
		instruction.Parts = append(instruction.Parts, reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, big, "", nil))
	}
	call := itemsCallOf(t, assistantMsg(visible...))
	call.Instructions = []aipapi.Message{instruction}
	if err := call.Validate(); err != nil {
		t.Fatalf("fixture must start valid at the ceiling: %v", err)
	}
	before := cloneCall(t, call)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-small", anchor, placedReasoning(0, reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "thought", "", nil))),
	}
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:            reasoningpreservation.ActionRestore,
		OnUnrepresentable: reasoningpreservation.PolicyLogSkip,
		OnStateError:      reasoningpreservation.PolicyReject,
		Call:              &call,
		Artifacts:         artifacts,
		Eligible:          true,
		ReplaySupport:     chatSupport(),
	})
	if got.Mutated || got.Exclude || got.ReasonCode != "unrepresentable" {
		t.Fatalf("restore over the whole-call ceiling must classify unrepresentable, got=%+v", got)
	}
	if !reflect.DeepEqual(before.Items, call.Items) {
		t.Fatal("over-ceiling restore must leave the call unchanged")
	}
}

// Claim: a proxy restore that crosses a foreign artifact into the chat
// dialect is observable as a lossy text bridge, distinct from a verbatim
// native restore: feature telemetry records text_bridged with the number of
// converted placements, and a native-only restore records none.
// Source: VISION.md no hidden degradation (logged, observable); #3402
// "distinguish lossless vs text_bridged vs stripped in diagnostics/metrics".
// Mutant: report bridged restores as plain restored -> FAIL.
func TestHandleAttempt_TextBridgedRestoreIsObservable(t *testing.T) {
	t.Parallel()
	const restoreYAML = `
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
  ttl: 1h
  max_turns_per_session: 4
  max_reasoning_bytes_per_turn: 4096
  max_session_bytes: 16384
`
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	run := func(t *testing.T, stored aipapi.Part) map[reasoningpreservation.SafeOutcome]int64 {
		t.Helper()
		cfg := decodeValidConfig(t, restoreYAML)
		store := newMemoryStore(t, reasoningpreservation.StoreOptions{
			TTL: time.Hour, MaxTurnsPerSession: 4, MaxReasoningBytesPerTurn: 4096,
			MaxSessionBytes: 16384, Now: time.Now,
		})
		art := turnArtifact("art-tel", anchorFor(t, visible...), placedReasoning(0, stored))
		art.CreatedAt = time.Now()
		if _, err := store.Append(context.Background(), reasoningpreservation.NewSessionPartition("sess-tel"), art); err != nil {
			t.Fatalf("Append: %v", err)
		}
		tel := reasoningpreservation.NewTelemetry()
		call := itemsCallOf(t, assistantMsg(visible...))
		dec, err := reasoningpreservation.NewAttemptTransform(cfg, store, tel).HandleAttempt(context.Background(), &call, request.AttemptMeta{
			BackendID: "be", Model: "m",
			ReplaySupport: fullChatSupport(),
			Session:       session.SessionView{AuthoritativeSessionID: "sess-tel"},
			AttemptPolicy: aipapi.AttemptLogSkip,
		}, request.Services{})
		if err != nil || dec.Kind != request.AttemptContinue {
			t.Fatalf("HandleAttempt dec=%+v err=%v", dec, err)
		}
		if len(call.Items) != 2 || call.Items[0].Kind != aipapi.ItemKindReasoning {
			t.Fatalf("restore must insert one reasoning item, got %+v", call.Items)
		}
		return tel.Snapshot()
	}

	t.Run("bridged", func(t *testing.T) {
		t.Parallel()
		snap := run(t, reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "thinking text", "", nil))
		if snap[reasoningpreservation.OutcomeRestored] != 1 || snap[reasoningpreservation.OutcomeTextBridged] != 1 {
			t.Fatalf("bridged restore must record restored and text_bridged, got %v", snap)
		}
	})
	t.Run("native", func(t *testing.T) {
		t.Parallel()
		snap := run(t, reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "native thought", "", nil))
		if snap[reasoningpreservation.OutcomeRestored] != 1 || snap[reasoningpreservation.OutcomeTextBridged] != 0 {
			t.Fatalf("native restore must not record text_bridged, got %v", snap)
		}
	})
}

// Claim: text_bridged counts converted placements, not restore events: one
// artifact restoring three bridged placements records text_bridged=3 while
// restored stays one for the restored turn.
// Source: RestoreResult.BridgedCount ("number of restored placements
// converted lossily"); #3402 lossless vs text_bridged distinction.
// Mutant: Telemetry.Record increments the outcome by one and ignores the
// text_bridged count -> FAIL (records 1).
func TestHandleAttempt_TextBridgedCountsEveryBridgedPlacement(t *testing.T) {
	t.Parallel()
	const restoreYAML = `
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
  ttl: 1h
  max_turns_per_session: 4
  max_reasoning_bytes_per_turn: 4096
  max_session_bytes: 16384
`
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	cfg := decodeValidConfig(t, restoreYAML)
	store := newMemoryStore(t, reasoningpreservation.StoreOptions{
		TTL: time.Hour, MaxTurnsPerSession: 4, MaxReasoningBytesPerTurn: 4096,
		MaxSessionBytes: 16384, Now: time.Now,
	})
	stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "thinking text", "", nil)
	art := turnArtifact("art-tel-multi", anchorFor(t, visible...),
		placedReasoning(0, stored), placedReasoning(0, stored), placedReasoning(0, stored))
	art.CreatedAt = time.Now()
	if _, err := store.Append(context.Background(), reasoningpreservation.NewSessionPartition("sess-tel-multi"), art); err != nil {
		t.Fatalf("Append: %v", err)
	}
	tel := reasoningpreservation.NewTelemetry()
	call := itemsCallOf(t, assistantMsg(visible...))
	dec, err := reasoningpreservation.NewAttemptTransform(cfg, store, tel).HandleAttempt(context.Background(), &call, request.AttemptMeta{
		BackendID: "be", Model: "m",
		ReplaySupport: fullChatSupport(),
		Session:       session.SessionView{AuthoritativeSessionID: "sess-tel-multi"},
		AttemptPolicy: aipapi.AttemptLogSkip,
	}, request.Services{})
	if err != nil || dec.Kind != request.AttemptContinue {
		t.Fatalf("HandleAttempt dec=%+v err=%v", dec, err)
	}
	if len(call.Items) != 4 {
		t.Fatalf("restore must insert three reasoning items, got %+v", call.Items)
	}
	for i := range 3 {
		if call.Items[i].Kind != aipapi.ItemKindReasoning {
			t.Fatalf("restored placement %d must be a reasoning item, got %+v", i, call.Items[i])
		}
	}
	snap := tel.Snapshot()
	if snap[reasoningpreservation.OutcomeTextBridged] != 3 {
		t.Fatalf("three bridged placements must record text_bridged=3, got %v", snap)
	}
	if snap[reasoningpreservation.OutcomeRestored] != 1 {
		t.Fatalf("one restored turn must record restored=1, got %v", snap)
	}
}
