package reasoningpreservation_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func restoreMissing(t *testing.T, in reasoningpreservation.RestoreInput) reasoningpreservation.RestoreResult {
	t.Helper()
	got, err := reasoningpreservation.RestoreMissingReasoning(in)
	redNotImplemented(t, err, "RestoreMissingReasoning must be implemented")
	if err != nil {
		t.Fatalf("RestoreMissingReasoning: %v", err)
	}
	return got
}

func cloneCall(t *testing.T, c aipapi.Call) aipapi.Call {
	t.Helper()
	return aipapi.CloneCall(c)
}

func missingRestoreFixture(t *testing.T) (aipapi.Call, []reasoningpreservation.TurnArtifact) {
	t.Helper()
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	anchor := anchorFor(t, visible...)
	stored := reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "stored-thought", "", nil)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-1", anchor, placedReasoning(0, stored)),
	}
	call := itemsCallOf(t, assistantMsg(visible...))
	return call, artifacts
}

func TestRestoreMissingReasoning_observeNeverMutates(t *testing.T) {
	t.Parallel()
	call, artifacts := missingRestoreFixture(t)
	before := cloneCall(t, call)
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionObserve,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIChatTextV1}},
	})
	if got.Mutated {
		t.Fatal("observe must not mutate call")
	}
	if !reflect.DeepEqual(before.Items, call.Items) {
		t.Fatal("observe must leave items unchanged")
	}
}

func TestRestoreMissingReasoning_restoresOnlyMissingEligibleDialects(t *testing.T) {
	t.Parallel()
	call, artifacts := missingRestoreFixture(t)
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIChatTextV1}},
	})
	if !got.Mutated || got.RestoredCount != 1 {
		t.Fatalf("expected one restored turn, got=%+v", got)
	}
	if len(call.Items) < 2 || call.Items[0].Kind != aipapi.ItemKindReasoning || call.Items[0].Reasoning == nil || call.Items[0].Reasoning.Reasoning == nil || call.Items[0].Reasoning.Reasoning.Text != "stored-thought" {
		t.Fatalf("restored reasoning must be prepended at recorded placement, items=%+v", call.Items)
	}
}

func TestRestoreMissingReasoning_skipsIneligibleCandidate(t *testing.T) {
	t.Parallel()
	call, artifacts := missingRestoreFixture(t)
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      false,
		ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIChatTextV1}},
	})
	if got.Mutated || got.RestoredCount != 0 {
		t.Fatalf("ineligible candidate must not restore, got=%+v", got)
	}
	if len(got.Outcomes) != 0 {
		t.Fatalf("ineligible candidate must emit no feature outcomes, got %v", got.Outcomes)
	}
}

func TestRestoreMissingReasoning_idempotent(t *testing.T) {
	t.Parallel()
	call, artifacts := missingRestoreFixture(t)
	in := reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIChatTextV1}},
	}
	first := restoreMissing(t, in)
	afterFirst := cloneCall(t, call)
	second := restoreMissing(t, in)
	if !first.Mutated {
		t.Fatal("first restore must mutate")
	}
	if second.Mutated || second.RestoredCount != 0 {
		t.Fatalf("second restore must be idempotent, got=%+v", second)
	}
	if !reflect.DeepEqual(afterFirst.Items, call.Items) {
		t.Fatal("idempotent second pass must not change items further")
	}
}

func TestRestoreMissingReasoning_atomicNoPartialOnValidationFailure(t *testing.T) {
	t.Parallel()
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	anchor := anchorFor(t, visible...)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-ok", anchor, placedReasoning(0,
			reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "ok-thought", "", nil))),
		turnArtifact("art-bad", anchorFor(t, aipapi.TextPart("other turn")), placedReasoning(0,
			reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "needs-signature", "needs-signature", nil))),
	}
	call := itemsCallOf(t,
		assistantMsg(visible...),
		aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("continue")}},
		assistantMsg(aipapi.TextPart("other turn")),
	)
	before := cloneCall(t, call)
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:            reasoningpreservation.ActionRestore,
		OnUnrepresentable: reasoningpreservation.PolicyReject,
		Call:              &call,
		Artifacts:         artifacts,
		Eligible:          true,
		ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{
			aipapi.ReasoningDialectOpenAIChatTextV1,
		}},
	})
	if got.Mutated {
		t.Fatal("reject policy with unrepresentable dialect must not partially mutate")
	}
	if !reflect.DeepEqual(before.Items, call.Items) {
		t.Fatal("partial restoration is forbidden")
	}
	if !got.Exclude {
		t.Fatal("expected candidate exclusion on unrepresentable reject policy")
	}
}

func TestRestoreMissingReasoning_unrepresentableLogSkipContinuesWithoutRestore(t *testing.T) {
	t.Parallel()
	call, artifacts := missingRestoreFixture(t)
	// Force unrepresentable by advertising no supported dialects while restore requested.
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:            reasoningpreservation.ActionRestore,
		OnUnrepresentable: reasoningpreservation.PolicyLogSkip,
		Call:              &call,
		Artifacts:         artifacts,
		Eligible:          true,
		ReplaySupport:     aipapi.ReasoningReplaySupport{Dialects: nil},
	})
	if got.Mutated || got.RestoredCount != 0 {
		t.Fatalf("log_skip unrepresentable must not restore, got=%+v", got)
	}
	if got.Exclude {
		t.Fatal("log_skip must continue without exclude")
	}
}

func TestRestoreMissingReasoning_stateErrorPolicies(t *testing.T) {
	t.Parallel()
	corruptArtifacts := []reasoningpreservation.TurnArtifact{
		{
			ID:             "corrupt",
			ReasoningBytes: -1,
			Reasoning:      nil,
			SourceBackend:  "backend",
			SourceModel:    "model",
		},
	}
	t.Run("reject", func(t *testing.T) {
		t.Parallel()
		call, _ := missingRestoreFixture(t)
		got, err := reasoningpreservation.RestoreMissingReasoning(reasoningpreservation.RestoreInput{
			Action:        reasoningpreservation.ActionRestore,
			OnStateError:  reasoningpreservation.PolicyReject,
			Call:          &call,
			Artifacts:     corruptArtifacts,
			Eligible:      true,
			ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIChatTextV1}},
		})
		redNotImplemented(t, err, "state error handling must be implemented")
		if err == nil {
			if got.Mutated {
				t.Fatal("state error reject must not mutate")
			}
			if !got.Exclude {
				t.Fatalf("state error reject must exclude candidate, got=%+v", got)
			}
		}
	})
	t.Run("log_skip", func(t *testing.T) {
		t.Parallel()
		call, _ := missingRestoreFixture(t)
		before := cloneCall(t, call)
		got, err := reasoningpreservation.RestoreMissingReasoning(reasoningpreservation.RestoreInput{
			Action:        reasoningpreservation.ActionRestore,
			OnStateError:  reasoningpreservation.PolicyLogSkip,
			Call:          &call,
			Artifacts:     corruptArtifacts,
			Eligible:      true,
			ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIChatTextV1}},
		})
		redNotImplemented(t, err, "state error handling must be implemented")
		if err == nil {
			if got.Mutated {
				t.Fatalf("state error log_skip must not mutate, got=%+v", got)
			}
			if !reflect.DeepEqual(before.Items, call.Items) {
				t.Fatal("state error log_skip must leave call unchanged")
			}
		}
	})
}

// Claim: restoring an artifact whose Responses part carries only the
// opaque envelope backfills the canonical carriers (identity, status,
// summary, encrypted_content) on the restored part, so the restored item
// is encodable on carrier-reading egress instead of failing the
// OpenResponses request encoder as envelope-only (#2886).
// Source: restore already reads the envelope identity at
// restore; the restored clone must carry the same canonical carriers a
// dual-carrying capture would have stored.
// Mutant: restore clones the envelope-only part unchanged -> restored
// part has no SummaryPresent/EncryptedContentPresent -> FAIL; measure
// RestoredBytes on the stored pre-backfill part -> FAIL.
func TestRestoreMissingReasoning_BackfillsEnvelopeCarriers2886(t *testing.T) {
	t.Parallel()
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	anchor := anchorFor(t, visible...)
	envelope := json.RawMessage(`{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"enc-opaque","status":"incomplete"}`)
	stored := reasoningPart(aipapi.ReasoningDialectOpenAIResponsesItemV1, "", "", envelope)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-env", anchor, placedReasoning(0, stored)),
	}
	call := itemsCallOf(t, assistantMsg(visible...))
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIResponsesItemV1}},
	})
	if !got.Mutated || got.RestoredCount != 1 {
		t.Fatalf("expected one restored turn, got=%+v", got)
	}
	if len(call.Items) < 1 || call.Items[0].Kind != aipapi.ItemKindReasoning || call.Items[0].Reasoning == nil || call.Items[0].Reasoning.Reasoning == nil {
		t.Fatalf("restored reasoning item missing, items=%+v", call.Items)
	}
	rp := call.Items[0].Reasoning.Reasoning
	if call.Items[0].ID != "rs_1" || rp.ID != "rs_1" {
		t.Fatalf("identity carriers = item %q part %q, want rs_1/rs_1", call.Items[0].ID, rp.ID)
	}
	if !rp.SummaryPresent || !strings.Contains(string(rp.Summary), "plan") {
		t.Fatalf("summary carrier = %s present=%v, want plan summary", rp.Summary, rp.SummaryPresent)
	}
	if !rp.EncryptedContentPresent || string(rp.EncryptedContent) != `"enc-opaque"` {
		t.Fatalf("encrypted carrier = %s present=%v, want enc-opaque", rp.EncryptedContent, rp.EncryptedContentPresent)
	}
	if rp.Status != aipapi.ItemStatusIncomplete {
		t.Fatalf("status carrier = %q, want incomplete", rp.Status)
	}
	if want := aipapi.ReasoningPayloadBytes(rp); got.RestoredBytes != want {
		t.Fatalf("restored bytes = %d, want %d (the restored part, not the stored envelope-only part)", got.RestoredBytes, want)
	}
}

// Claim: restoring an artifact whose Responses envelope is not
// canonizable (or whose canonized id cannot be an item reference) leaves
// the restored part exactly as stored: no carriers are backfilled from
// lenient parsing, valid stored carriers are not wiped, and the item
// stays id-less instead of splitting identity between Item.ID and
// part.ID (#2886 review remediation). Such a part therefore stays
// envelope-only and the OpenResponses request encoder fails closed on
// it explicitly, rather than carrier-reading egress emitting the
// leniently parsed invalid fields under a restored identity.
// Source: PR #2980 decision 3 — uncanonizable envelopes are deliberately
// left unchanged; no faithful carrier extraction exists for them.
// Mutant: backfill via lenient envelope parsing -> missing-summary
// envelope sets part.ID (bypassing fail-closed), invalid shapes write
// summary:null/status:bogus onto the part, stored carriers are wiped,
// and an oversize id splits Item.ID from part.ID -> FAIL.
func TestRestoreMissingReasoning_UncanonicalizableEnvelopeLeavesPartUnchanged2886(t *testing.T) {
	t.Parallel()
	oversizeID := strings.Repeat("r", aipapi.MaxItemReferenceIDBytes+1)
	for name, tc := range map[string]struct {
		envelope         string
		preserveCarriers bool
	}{
		"missing summary": {
			envelope: `{"id":"rs_1"}`,
		},
		"invalid carrier shapes": {
			envelope: `{"id":"rs_1","type":"other","summary":null,"content":null,"encrypted_content":42,"status":"bogus"}`,
		},
		"oversize id": {
			envelope: `{"id":"` + oversizeID + `","summary":[]}`,
		},
		"preserves stored carriers": {
			envelope:         `{"id":"rs_1"}`,
			preserveCarriers: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			visible := []aipapi.Part{aipapi.TextPart("visible answer")}
			anchor := anchorFor(t, visible...)
			envelope := json.RawMessage(tc.envelope)
			stored := reasoningPart(aipapi.ReasoningDialectOpenAIResponsesItemV1, "", "", envelope)
			if tc.preserveCarriers {
				stored.Reasoning.Summary = json.RawMessage(`[{"type":"summary_text","text":"keep"}]`)
				stored.Reasoning.SummaryPresent = true
				stored.Reasoning.EncryptedContent = json.RawMessage(`"keep"`)
				stored.Reasoning.EncryptedContentPresent = true
			}
			artifacts := []reasoningpreservation.TurnArtifact{
				turnArtifact("art-env", anchor, placedReasoning(0, stored)),
			}
			call := itemsCallOf(t, assistantMsg(visible...))
			got := restoreMissing(t, reasoningpreservation.RestoreInput{
				Action:        reasoningpreservation.ActionRestore,
				Call:          &call,
				Artifacts:     artifacts,
				Eligible:      true,
				ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIResponsesItemV1}},
			})
			if !got.Mutated || got.RestoredCount != 1 {
				t.Fatalf("expected one restored turn, got=%+v", got)
			}
			if len(call.Items) < 1 || call.Items[0].Kind != aipapi.ItemKindReasoning || call.Items[0].Reasoning == nil || call.Items[0].Reasoning.Reasoning == nil {
				t.Fatalf("restored reasoning item missing, items=%+v", call.Items)
			}
			rp := call.Items[0].Reasoning.Reasoning
			if call.Items[0].ID != "" || rp.ID != "" {
				t.Fatalf("identity must stay unset, got item %q part %q", call.Items[0].ID, rp.ID)
			}
			if string(rp.Opaque) != tc.envelope {
				t.Fatalf("opaque must pass through verbatim, got %s", rp.Opaque)
			}
			if rp.Status != "" {
				t.Fatalf("status carrier must stay unset, got %q", rp.Status)
			}
			if tc.preserveCarriers {
				if !rp.SummaryPresent || !strings.Contains(string(rp.Summary), "keep") || !rp.EncryptedContentPresent || string(rp.EncryptedContent) != `"keep"` {
					t.Fatalf("stored carriers must survive, got summary=%s present=%v encrypted=%s present=%v", rp.Summary, rp.SummaryPresent, rp.EncryptedContent, rp.EncryptedContentPresent)
				}
			} else if rp.SummaryPresent || rp.ContentPresent || rp.EncryptedContentPresent {
				t.Fatalf("no carriers may be backfilled, got summary=%s/%v content=%s/%v encrypted=%s/%v", rp.Summary, rp.SummaryPresent, rp.Content, rp.ContentPresent, rp.EncryptedContent, rp.EncryptedContentPresent)
			}
		})
	}
}

func TestRestoreMissingReasoning_conflictingNeverOverwritten(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("visible answer"))
	stored := reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "stored-thought", "", nil)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-1", anchor, placedReasoning(0, stored)),
	}
	clientReasoning := reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "client-thought", "", nil)
	call := itemsCallOf(t, assistantMsg(clientReasoning, aipapi.TextPart("visible answer")))
	before := cloneCall(t, call)
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIChatTextV1}},
	})
	if got.Mutated || got.RestoredCount != 0 {
		t.Fatalf("conflicting reasoning must not be overwritten, got=%+v", got)
	}
	if !reflect.DeepEqual(before.Items[0].Content[0].Reasoning.Text, call.Items[0].Content[0].Reasoning.Text) {
		t.Fatal("client reasoning text changed")
	}
}
