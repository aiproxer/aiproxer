package reasoningpreservation_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func chatSupport() aipapi.ReasoningReplaySupport {
	return aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIChatTextV1}}
}

// fullChatSupport mirrors the Chat ReplaySupport that admission
// (openaicaps.ChatReplaySupportForCall) declares for a call whose
// client reasoning was stripped: the native chat dialect plus every
// plaintext-bridgeable foreign dialect.
func fullChatSupport() aipapi.ReasoningReplaySupport {
	return aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{
		aipapi.ReasoningDialectOpenAIChatTextV1,
		aipapi.ReasoningDialectOpenAIResponsesItemV1,
		aipapi.ReasoningDialectOpenResponsesItemV1,
		aipapi.ReasoningDialectAnthropicThinkingV1,
	}}
}

func restoredReasoningPart(t *testing.T, call aipapi.Call, idx int) *aipapi.ReasoningPart {
	t.Helper()
	if idx < 0 || idx >= len(call.Items) {
		t.Fatalf("item %d out of range, items=%+v", idx, call.Items)
	}
	item := call.Items[idx]
	if item.Kind != aipapi.ItemKindReasoning || item.Reasoning == nil || item.Reasoning.Reasoning == nil {
		t.Fatalf("item %d is not a reasoning item: %+v", idx, item)
	}
	return item.Reasoning.Reasoning
}

// A missing Responses-dialect artifact whose summary plaintext can legally
// cross to a Chat-support candidate restores as a converted chat-dialect
// placement: no capsule crosses (capsule-bearing parts are unbridgeable,
// see TestRestoreMissingReasoning_CapsuleBearingArtifactRejectsUnderRejectPolicy),
// and the verbatim Summary carrier wins over derived Text.
func TestRestoreMissingReasoning_BridgeableResponsesArtifactRestoresAsChat(t *testing.T) {
	t.Parallel()
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	anchor := anchorFor(t, visible...)
	stored := aipapi.Part{
		Kind: aipapi.PartReasoning,
		Reasoning: &aipapi.ReasoningPart{
			Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Text:           "derived text",
			Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"verbatim plan"}]`),
			SummaryPresent: true,
		},
	}
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-bridge", anchor, placedReasoning(0, stored)),
	}
	call := itemsCallOf(t, assistantMsg(visible...))
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:            reasoningpreservation.ActionRestore,
		OnUnrepresentable: reasoningpreservation.PolicyLogSkip,
		Call:              &call,
		Artifacts:         artifacts,
		Eligible:          true,
		ReplaySupport:     chatSupport(),
	})
	if !got.Mutated || got.RestoredCount != 1 {
		t.Fatalf("bridgeable artifact must restore onto chat candidate, got=%+v", got)
	}
	if len(got.Outcomes) != 1 || got.Outcomes[0] != reasoningpreservation.OutcomeRestored {
		t.Fatalf("restored outcome must remain OutcomeRestored, got=%v", got.Outcomes)
	}
	rp := restoredReasoningPart(t, call, 0)
	if aipapi.NormalizeReasoningDialect(rp.Dialect) != aipapi.ReasoningDialectOpenAIChatTextV1 {
		t.Fatalf("restored dialect=%q want chat text dialect", rp.Dialect)
	}
	if rp.Text != "verbatim plan" {
		t.Fatalf("restored text=%q want verbatim Summary carrier", rp.Text)
	}
	if len(rp.Opaque) != 0 || len(rp.EncryptedContent) != 0 || rp.EncryptedContentPresent || len(rp.Summary) != 0 || rp.Signature != "" {
		t.Fatalf("capsule bytes must never cross bridged, got %+v", rp)
	}
}

// Unsigned Anthropic thinking plaintext bridges to chat. A signed
// Anthropic part is capsule-bearing and unbridgeable (covered by
// TestRestoreMissingReasoning_CapsuleBearingArtifactRejectsUnderRejectPolicy).
func TestRestoreMissingReasoning_BridgeableAnthropicArtifactRestoresAsChat(t *testing.T) {
	t.Parallel()
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	anchor := anchorFor(t, visible...)
	stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "thinking text", "", nil)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-anth", anchor, placedReasoning(0, stored)),
	}
	call := itemsCallOf(t, assistantMsg(visible...))
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: chatSupport(),
	})
	if !got.Mutated || got.RestoredCount != 1 {
		t.Fatalf("bridgeable anthropic artifact must restore onto chat candidate, got=%+v", got)
	}
	rp := restoredReasoningPart(t, call, 0)
	if aipapi.NormalizeReasoningDialect(rp.Dialect) != aipapi.ReasoningDialectOpenAIChatTextV1 || rp.Text != "thinking text" || rp.Signature != "" {
		t.Fatalf("restored part must be chat plaintext without signature, got %+v", rp)
	}
}

// An encrypted-only artifact has no plaintext to bridge: onto a Chat
// candidate it takes the unrepresentable path (log_skip continues without
// restore; reject excludes the candidate), never a silent restore.
func TestRestoreMissingReasoning_EncryptedOnlyArtifactUnrepresentableOnChat(t *testing.T) {
	t.Parallel()
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	anchor := anchorFor(t, visible...)
	stored := aipapi.Part{
		Kind: aipapi.PartReasoning,
		Reasoning: &aipapi.ReasoningPart{
			Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
			EncryptedContent:        jsoncodec.RawMessage(`"enc-only"`),
			EncryptedContentPresent: true,
		},
	}
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-enc", anchor, placedReasoning(0, stored)),
	}

	t.Run("log_skip continues without restore", func(t *testing.T) {
		t.Parallel()
		call := itemsCallOf(t, assistantMsg(visible...))
		before := cloneCall(t, call)
		got := restoreMissing(t, reasoningpreservation.RestoreInput{
			Action:            reasoningpreservation.ActionRestore,
			OnUnrepresentable: reasoningpreservation.PolicyLogSkip,
			Call:              &call,
			Artifacts:         artifacts,
			Eligible:          true,
			ReplaySupport:     chatSupport(),
		})
		if got.Mutated || got.RestoredCount != 0 || got.Exclude {
			t.Fatalf("encrypted-only on chat must not restore or exclude under log_skip, got=%+v", got)
		}
		if !reflect.DeepEqual(before.Items, call.Items) {
			t.Fatal("log_skip unrepresentable must leave the call unchanged")
		}
	})

	t.Run("reject excludes candidate atomically", func(t *testing.T) {
		t.Parallel()
		call := itemsCallOf(t, assistantMsg(visible...))
		before := cloneCall(t, call)
		got := restoreMissing(t, reasoningpreservation.RestoreInput{
			Action:            reasoningpreservation.ActionRestore,
			OnUnrepresentable: reasoningpreservation.PolicyReject,
			Call:              &call,
			Artifacts:         artifacts,
			Eligible:          true,
			ReplaySupport:     chatSupport(),
		})
		if got.Mutated || !got.Exclude {
			t.Fatalf("encrypted-only on chat must exclude candidate under reject, got=%+v", got)
		}
		if !reflect.DeepEqual(before.Items, call.Items) {
			t.Fatal("reject unrepresentable must not partially mutate")
		}
	})
}

// A natively supported placement inserts verbatim: dialect identity and all
// carriers (signature included) survive untouched. Only unsupported-but-
// bridgeable placements are converted.
func TestRestoreMissingReasoning_NativeSupportRestoresVerbatim(t *testing.T) {
	t.Parallel()
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	anchor := anchorFor(t, visible...)
	stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "native think", "native-sig", nil)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-native", anchor, placedReasoning(0, stored)),
	}
	call := itemsCallOf(t, assistantMsg(visible...))
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicThinkingV1}},
	})
	if !got.Mutated || got.RestoredCount != 1 {
		t.Fatalf("native artifact must restore, got=%+v", got)
	}
	rp := restoredReasoningPart(t, call, 0)
	if !reflect.DeepEqual(rp, stored.Reasoning) {
		t.Fatalf("native placement must insert verbatim:\nwant %+v\ngot  %+v", stored.Reasoning, rp)
	}
}

// Mixed placements in one artifact: the natively supported chat placement
// inserts verbatim, the bridgeable Responses placement inserts converted,
// both at their recorded positions.
func TestRestoreMissingReasoning_MixedNativeAndBridgedPlacements(t *testing.T) {
	t.Parallel()
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	anchor := anchorFor(t, visible...)
	nativeChat := reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "native chat thought", "", nil)
	bridged := aipapi.Part{
		Kind: aipapi.PartReasoning,
		Reasoning: &aipapi.ReasoningPart{
			Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
			Content:        jsoncodec.RawMessage(`[{"type":"reasoning_text","text":"bridged content"}]`),
			ContentPresent: true,
		},
	}
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-mixed", anchor, placedReasoning(0, nativeChat), placedReasoning(0, bridged)),
	}
	call := itemsCallOf(t, assistantMsg(visible...))
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: chatSupport(),
	})
	if !got.Mutated || got.RestoredCount != 1 {
		t.Fatalf("mixed artifact must restore, got=%+v", got)
	}
	first := restoredReasoningPart(t, call, 0)
	if !reflect.DeepEqual(first, nativeChat.Reasoning) {
		t.Fatalf("native placement must insert verbatim, got %+v", first)
	}
	second := restoredReasoningPart(t, call, 1)
	if aipapi.NormalizeReasoningDialect(second.Dialect) != aipapi.ReasoningDialectOpenAIChatTextV1 || second.Text != "bridged content" {
		t.Fatalf("bridgeable placement must insert converted chat part, got %+v", second)
	}
}

// A bridgeable artifact on an ineligible candidate stays fully inert.
func TestRestoreMissingReasoning_BridgeableArtifactIneligibleCandidateInert(t *testing.T) {
	t.Parallel()
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	anchor := anchorFor(t, visible...)
	stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "thinking text", "", nil)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-inert", anchor, placedReasoning(0, stored)),
	}
	call := itemsCallOf(t, assistantMsg(visible...))
	before := cloneCall(t, call)
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      false,
		ReplaySupport: chatSupport(),
	})
	if got.Mutated || got.RestoredCount != 0 || len(got.Outcomes) != 0 {
		t.Fatalf("ineligible candidate must stay inert, got=%+v", got)
	}
	if !reflect.DeepEqual(before.Items, call.Items) {
		t.Fatal("ineligible candidate must leave the call unchanged")
	}
}

// Bridged placements whose total payload exceeds MaxReasoningBytesPerCall
// fail closed as unrepresentable instead of restoring an invalid call.
func TestRestoreMissingReasoning_OversizeBridgedTotalUnrepresentable(t *testing.T) {
	t.Parallel()
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	anchor := anchorFor(t, visible...)
	// Per-part envelope cap is MaxPartTextBytes; five max-size bridged
	// placements total 40 MiB, above the 32 MiB whole-call ceiling.
	big := strings.Repeat("x", aipapi.MaxPartTextBytes)
	stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, big, "", nil)
	placements := make([]reasoningpreservation.PlacedReasoning, 5)
	for i := range placements {
		placements[i] = placedReasoning(0, stored)
	}
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-big", anchor, placements...),
	}
	call := itemsCallOf(t, assistantMsg(visible...))
	before := cloneCall(t, call)
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:            reasoningpreservation.ActionRestore,
		OnUnrepresentable: reasoningpreservation.PolicyLogSkip,
		Call:              &call,
		Artifacts:         artifacts,
		Eligible:          true,
		ReplaySupport:     chatSupport(),
	})
	if got.Mutated || got.RestoredCount != 0 {
		t.Fatalf("oversize bridged total must not restore, got=%+v", got)
	}
	if got.Exclude || got.ReasonCode != "unrepresentable" || len(got.Outcomes) != 1 || got.Outcomes[0] != reasoningpreservation.OutcomeUnrepresentable {
		t.Fatalf("oversize bridged total must classify unrepresentable (not state_error), got=%+v", got)
	}
	if !reflect.DeepEqual(before.Items, call.Items) {
		t.Fatal("oversize bridged restore must leave the call unchanged")
	}
}

// Claim: a capsule-bearing foreign artifact — encrypted content beside
// Summary plaintext, or an Anthropic signature beside text — is
// unbridgeable and follows on_unrepresentable: under PolicyReject the
// candidate is excluded, never restored by silently dropping the
// capsule, and the call is left unchanged.
// Source: merged #3406 chatreasoning contract (a part carrying any
// capsule payload is unbridgeable even beside plaintext) +
// VISION.md: no hidden degradation; operators switch to strict reject.
// Mutant: bridge only the plaintext and drop the capsule -> FAIL.
func TestRestoreMissingReasoning_CapsuleBearingArtifactRejectsUnderRejectPolicy(t *testing.T) {
	t.Parallel()
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	anchor := anchorFor(t, visible...)

	t.Run("responses summary plus encrypted", func(t *testing.T) {
		t.Parallel()
		stored := aipapi.Part{
			Kind: aipapi.PartReasoning,
			Reasoning: &aipapi.ReasoningPart{
				Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
				Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"verbatim plan"}]`),
				SummaryPresent:          true,
				EncryptedContent:        jsoncodec.RawMessage(`"enc-capsule"`),
				EncryptedContentPresent: true,
			},
		}
		artifacts := []reasoningpreservation.TurnArtifact{turnArtifact("art-enc", anchor, placedReasoning(0, stored))}
		call := itemsCallOf(t, assistantMsg(visible...))
		before := cloneCall(t, call)
		got := restoreMissing(t, reasoningpreservation.RestoreInput{
			Action:            reasoningpreservation.ActionRestore,
			OnUnrepresentable: reasoningpreservation.PolicyReject,
			OnStateError:      reasoningpreservation.PolicyReject,
			Call:              &call,
			Artifacts:         artifacts,
			Eligible:          true,
			ReplaySupport:     chatSupport(),
		})
		if got.Mutated || !got.Exclude || got.ReasonCode != "unrepresentable_replay" {
			t.Fatalf("capsule-bearing responses artifact must exclude under reject, got=%+v", got)
		}
		if !reflect.DeepEqual(before.Items, call.Items) {
			t.Fatal("reject of capsule-bearing artifact must leave the call unchanged")
		}
	})

	t.Run("anthropic text plus signature", func(t *testing.T) {
		t.Parallel()
		stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "thinking text", "sig-capsule", nil)
		artifacts := []reasoningpreservation.TurnArtifact{turnArtifact("art-sig", anchor, placedReasoning(0, stored))}
		call := itemsCallOf(t, assistantMsg(visible...))
		before := cloneCall(t, call)
		got := restoreMissing(t, reasoningpreservation.RestoreInput{
			Action:            reasoningpreservation.ActionRestore,
			OnUnrepresentable: reasoningpreservation.PolicyReject,
			OnStateError:      reasoningpreservation.PolicyReject,
			Call:              &call,
			Artifacts:         artifacts,
			Eligible:          true,
			ReplaySupport:     chatSupport(),
		})
		if got.Mutated || !got.Exclude || got.ReasonCode != "unrepresentable_replay" {
			t.Fatalf("signed anthropic artifact must exclude under reject, got=%+v", got)
		}
		if !reflect.DeepEqual(before.Items, call.Items) {
			t.Fatal("reject of signed artifact must leave the call unchanged")
		}
	})
}

// Claim: dialects a Chat candidate merely declares as bridgeable
// (ChatReplaySupportForCall output) are not native support for proxy
// restore: a plaintext foreign artifact bridges into the chat dialect
// instead of inserting verbatim, and a capsule-only foreign artifact
// is unrepresentable instead of inserting ciphertext verbatim.
// Source: #3406 admission semantics — the declaration is evaluated on
// the client call (reasoning stripped), so it cannot vouch for the
// stored artifact; restore must bridge/filter the artifact itself.
// Mutant: treat every declared dialect as native -> verbatim insert.
func TestRestoreMissingReasoning_BridgeableDialectsInSupportAreNotNative(t *testing.T) {
	t.Parallel()
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	anchor := anchorFor(t, visible...)

	t.Run("plaintext responses bridges instead of verbatim", func(t *testing.T) {
		t.Parallel()
		stored := aipapi.Part{
			Kind: aipapi.PartReasoning,
			Reasoning: &aipapi.ReasoningPart{
				Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
				Text:           "derived text",
				Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"verbatim plan"}]`),
				SummaryPresent: true,
			},
		}
		artifacts := []reasoningpreservation.TurnArtifact{turnArtifact("art-f2", anchor, placedReasoning(0, stored))}
		call := itemsCallOf(t, assistantMsg(visible...))
		got := restoreMissing(t, reasoningpreservation.RestoreInput{
			Action:            reasoningpreservation.ActionRestore,
			OnUnrepresentable: reasoningpreservation.PolicyLogSkip,
			OnStateError:      reasoningpreservation.PolicyReject,
			Call:              &call,
			Artifacts:         artifacts,
			Eligible:          true,
			ReplaySupport:     fullChatSupport(),
		})
		if !got.Mutated || got.RestoredCount != 1 {
			t.Fatalf("plaintext foreign artifact must bridge-restore onto chat candidate, got=%+v", got)
		}
		rp := restoredReasoningPart(t, call, 0)
		if aipapi.NormalizeReasoningDialect(rp.Dialect) != aipapi.ReasoningDialectOpenAIChatTextV1 || rp.Text != "verbatim plan" {
			t.Fatalf("declared-bridgeable dialect must not insert verbatim, got=%+v", rp)
		}
	})

	t.Run("capsule-only responses is unrepresentable", func(t *testing.T) {
		t.Parallel()
		stored := aipapi.Part{
			Kind: aipapi.PartReasoning,
			Reasoning: &aipapi.ReasoningPart{
				Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
				EncryptedContent:        jsoncodec.RawMessage(`"enc-only"`),
				EncryptedContentPresent: true,
			},
		}
		artifacts := []reasoningpreservation.TurnArtifact{turnArtifact("art-f2cap", anchor, placedReasoning(0, stored))}
		call := itemsCallOf(t, assistantMsg(visible...))
		before := cloneCall(t, call)
		got := restoreMissing(t, reasoningpreservation.RestoreInput{
			Action:            reasoningpreservation.ActionRestore,
			OnUnrepresentable: reasoningpreservation.PolicyLogSkip,
			OnStateError:      reasoningpreservation.PolicyReject,
			Call:              &call,
			Artifacts:         artifacts,
			Eligible:          true,
			ReplaySupport:     fullChatSupport(),
		})
		if got.Mutated || got.Exclude || got.ReasonCode != "unrepresentable" {
			t.Fatalf("capsule-only artifact declared bridgeable must stay unrepresentable, got=%+v", got)
		}
		if !reflect.DeepEqual(before.Items, call.Items) {
			t.Fatal("unrepresentable capsule-only artifact must leave the call unchanged")
		}
	})
}

// Claim: the MaxReasoningBytesPerCall ceiling is whole-call: bridged
// payload split across artifacts, or mixed native + bridged in one
// artifact, exceeding the cap classifies unrepresentable
// (on_unrepresentable), never state_error via the post-insert
// Validate backstop.
// Source: pkg/aipapi Call.Validate totals all reasoning payloads in
// the call; chatreasoning bridge enforces the same whole-call total.
// Mutant: count bridged bytes per artifact only -> Validate rejects
// as state_error.
func TestRestoreMissingReasoning_OversizeAcrossArtifactsIsUnrepresentableNotStateError(t *testing.T) {
	t.Parallel()
	// Each placement sits at the per-part envelope cap; no single
	// artifact exceeds the whole-call ceiling on its bridged bytes
	// alone, but the restored total does.
	big := strings.Repeat("x", aipapi.MaxPartTextBytes)
	bridgedArtifact := func(id string, anchor [32]byte) reasoningpreservation.TurnArtifact {
		stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, big, "", nil)
		return turnArtifact(id, anchor,
			placedReasoning(0, stored), placedReasoning(0, stored), placedReasoning(0, stored))
	}

	assertUnrepresentable := func(t *testing.T, got reasoningpreservation.RestoreResult, call, before aipapi.Call) {
		t.Helper()
		if got.Mutated || got.Exclude || got.ReasonCode != "unrepresentable" || len(got.Outcomes) != 1 || got.Outcomes[0] != reasoningpreservation.OutcomeUnrepresentable {
			t.Fatalf("whole-call oversize must classify unrepresentable, got=%+v", got)
		}
		if !reflect.DeepEqual(before.Items, call.Items) {
			t.Fatal("whole-call oversize must leave the call unchanged")
		}
	}

	t.Run("across artifacts", func(t *testing.T) {
		t.Parallel()
		visible := []aipapi.Part{aipapi.TextPart("visible answer")}
		other := []aipapi.Part{aipapi.TextPart("other turn")}
		artifacts := []reasoningpreservation.TurnArtifact{
			bridgedArtifact("art-big-a", anchorFor(t, visible...)),
			bridgedArtifact("art-big-b", anchorFor(t, other...)),
		}
		call := itemsCallOf(t,
			assistantMsg(visible...),
			aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("continue")}},
			assistantMsg(other...),
		)
		before := cloneCall(t, call)
		got := restoreMissing(t, reasoningpreservation.RestoreInput{
			Action:            reasoningpreservation.ActionRestore,
			OnUnrepresentable: reasoningpreservation.PolicyLogSkip,
			OnStateError:      reasoningpreservation.PolicyReject,
			Call:              &call,
			Artifacts:         artifacts,
			Eligible:          true,
			ReplaySupport:     chatSupport(),
		})
		assertUnrepresentable(t, got, call, before)
	})

	t.Run("mixed native and bridged in one artifact", func(t *testing.T) {
		t.Parallel()
		visible := []aipapi.Part{aipapi.TextPart("visible answer")}
		anchor := anchorFor(t, visible...)
		nativeBig := reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, big, "", nil)
		bridgedBig := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, big, "", nil)
		artifacts := []reasoningpreservation.TurnArtifact{
			turnArtifact("art-mixed-big", anchor,
				placedReasoning(0, nativeBig), placedReasoning(0, nativeBig), placedReasoning(0, nativeBig),
				placedReasoning(0, bridgedBig), placedReasoning(0, bridgedBig), placedReasoning(0, bridgedBig)),
		}
		call := itemsCallOf(t, assistantMsg(visible...))
		before := cloneCall(t, call)
		got := restoreMissing(t, reasoningpreservation.RestoreInput{
			Action:            reasoningpreservation.ActionRestore,
			OnUnrepresentable: reasoningpreservation.PolicyLogSkip,
			OnStateError:      reasoningpreservation.PolicyReject,
			Call:              &call,
			Artifacts:         artifacts,
			Eligible:          true,
			ReplaySupport:     chatSupport(),
		})
		assertUnrepresentable(t, got, call, before)
	})
}
