package reasoningpreservation_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func lossyReasoningItem(id string, rp *aipapi.ReasoningPart) aipapi.Item {
	return aipapi.Item{
		Kind:      aipapi.ItemKindReasoning,
		ID:        id,
		Status:    aipapi.ItemStatusCompleted,
		Reasoning: &aipapi.ReasoningItem{Reasoning: rp},
	}
}

func lossyTextItem(id, text string) aipapi.Item {
	return aipapi.Item{
		Kind:    aipapi.ItemKindMessage,
		ID:      id,
		Status:  aipapi.ItemStatusCompleted,
		Role:    aipapi.RoleAssistant,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
	}
}

func lossyEmbeddedReasoningCount(call *aipapi.Call) int {
	n := 0
	for _, item := range call.Items {
		for _, cp := range item.Content {
			if cp.Kind == aipapi.ContentPartReasoning {
				n++
			}
		}
	}
	return n
}

func lossyStandaloneReasoningCount(call *aipapi.Call) int {
	n := 0
	for _, item := range call.Items {
		if item.Kind == aipapi.ItemKindReasoning {
			n++
		}
	}
	return n
}

func anthropicSupport() aipapi.ReasoningReplaySupport {
	return aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicThinkingV1}}
}

func nativeResponsesSupport() aipapi.ReasoningReplaySupport {
	return aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIResponsesItemV1}}
}

// Anthropic unsigned echo (same plaintext, signature dropped by the client)
// upgrades to the exact signed artifact on the attempt clone; the embedded
// client reasoning part is stripped and the shared client part is untouched.
func TestLossyEcho_AnthropicUnsignedEchoUpgradesToSignedExact(t *testing.T) {
	t.Parallel()
	visible := []aipapi.Part{aipapi.TextPart("visible answer")}
	anchor := anchorFor(t, visible...)
	stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "sig-exact", nil)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-lossy", anchor, placedReasoning(0, stored)),
	}
	client := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "", nil)
	call := itemsCallOf(t, assistantMsg(client, visible[0]))
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: anthropicSupport(),
	})
	if !got.Mutated || got.RestoredCount != 1 {
		t.Fatalf("unsigned anthropic echo must upgrade, got=%+v", got)
	}
	if len(got.Outcomes) != 1 || got.Outcomes[0] != reasoningpreservation.OutcomeRestored {
		t.Fatalf("upgraded outcome must be restored, got=%v", got.Outcomes)
	}
	if lossyStandaloneReasoningCount(&call) != 1 || lossyEmbeddedReasoningCount(&call) != 0 {
		t.Fatalf("upgrade must replace embedded echo with one standalone item, items=%+v", call.Items)
	}
	rp := restoredReasoningPart(t, call, 0)
	if !reflect.DeepEqual(rp, stored.Reasoning) {
		t.Fatalf("upgraded part must be the exact signed artifact:\nwant %+v\ngot  %+v", stored.Reasoning, rp)
	}
	if rp.Signature != "sig-exact" {
		t.Fatalf("upgraded signature=%q want sig-exact", rp.Signature)
	}
	if client.Reasoning.Signature != "" || client.Reasoning.Text != "think" {
		t.Fatalf("client part must not be mutated, got %+v", client.Reasoning)
	}
	if artifacts[0].Reasoning[0].Part.Reasoning.Signature != "sig-exact" {
		t.Fatalf("stored artifact must not be mutated, got %+v", artifacts[0].Reasoning[0].Part.Reasoning)
	}
	// Non-reasoning content of the turn is byte-identical.
	if len(call.Items) != 2 || len(call.Items[1].Content) != 1 || call.Items[1].Content[0].Text != "visible answer" {
		t.Fatalf("text content must survive unchanged, items=%+v", call.Items)
	}
}

// Observe mode records the lossy-echo classification as its own safe outcome
// and never mutates.
func TestLossyEcho_ObserveCountsLossyWithoutMutation(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("visible answer"))
	stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "sig-exact", nil)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-lossy", anchor, placedReasoning(0, stored)),
	}
	client := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "", nil)
	call := itemsCallOf(t, assistantMsg(client, aipapi.TextPart("visible answer")))
	before := cloneCall(t, call)
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionObserve,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: anthropicSupport(),
	})
	if got.Mutated || got.RestoredCount != 0 {
		t.Fatalf("observe must not mutate, got=%+v", got)
	}
	if !reflect.DeepEqual(before.Items, call.Items) {
		t.Fatal("observe must leave items unchanged")
	}
	if len(got.Outcomes) != 1 || got.Outcomes[0] != reasoningpreservation.OutcomeLossyEcho {
		t.Fatalf("observe outcome must be lossy_echo, got=%v", got.Outcomes)
	}
}

// Summary-carrier artifact + Text-carrier stored text: plaintext equality is
// Summary->Content->Text extraction on both sides.
func responsesStoredPart(id, text, encrypted string) aipapi.Part {
	return aipapi.Part{
		Kind: aipapi.PartReasoning,
		Reasoning: &aipapi.ReasoningPart{
			Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
			ID:                      id,
			Text:                    text,
			Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"` + text + `"}]`),
			SummaryPresent:          true,
			EncryptedContent:        jsoncodec.RawMessage(encrypted),
			EncryptedContentPresent: true,
		},
	}
}

func TestLossyEcho_ResponsesIDKeptEncryptedDroppedUpgrades(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("visible answer"))
	stored := responsesStoredPart("rs_1", "plan", `"enc-exact"`)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-rs", anchor, placedReasoning(0, stored)),
	}
	// Pi shape: identity lives only on the standalone item, encrypted dropped.
	clientRP := &aipapi.ReasoningPart{
		Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Text:           "plan",
		Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
		SummaryPresent: true,
	}
	call := aipapi.Call{Items: []aipapi.Item{
		lossyReasoningItem("rs_1", clientRP),
		lossyTextItem("msg-1", "visible answer"),
	}}
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: nativeResponsesSupport(),
	})
	if !got.Mutated || got.RestoredCount != 1 {
		t.Fatalf("rs_ echo with dropped encrypted must upgrade, got=%+v", got)
	}
	if lossyStandaloneReasoningCount(&call) != 1 {
		t.Fatalf("exactly one standalone reasoning item must remain, items=%+v", call.Items)
	}
	if call.Items[0].ID != "rs_1" {
		t.Fatalf("restored item id=%q want rs_1", call.Items[0].ID)
	}
	rp := restoredReasoningPart(t, call, 0)
	if !reflect.DeepEqual(rp, stored.Reasoning) {
		t.Fatalf("upgraded part must be exact:\nwant %+v\ngot  %+v", stored.Reasoning, rp)
	}
	if len(call.Items) != 2 || call.Items[1].Content[0].Text != "visible answer" {
		t.Fatalf("text item must survive unchanged, items=%+v", call.Items)
	}
}

func TestLossyEcho_EncryptedOnlyArtifactIDEqualEchoUpgrades(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("visible answer"))
	stored := aipapi.Part{
		Kind: aipapi.PartReasoning,
		Reasoning: &aipapi.ReasoningPart{
			Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
			ID:                      "rs_enc",
			EncryptedContent:        jsoncodec.RawMessage(`"enc-only"`),
			EncryptedContentPresent: true,
		},
	}
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-enc", anchor, placedReasoning(0, stored)),
	}
	// Identity lives only on the client item here (Pi shape); the part ID
	// is empty, so the proof must come through the item identity.
	clientRP := &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
	}
	call := aipapi.Call{Items: []aipapi.Item{
		lossyReasoningItem("rs_enc", clientRP),
		lossyTextItem("msg-1", "visible answer"),
	}}
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: nativeResponsesSupport(),
	})
	if !got.Mutated || got.RestoredCount != 1 {
		t.Fatalf("encrypted-only ID-equal echo must upgrade, got=%+v", got)
	}
	rp := restoredReasoningPart(t, call, 0)
	if !reflect.DeepEqual(rp, stored.Reasoning) {
		t.Fatalf("upgraded part must be exact encrypted artifact:\nwant %+v\ngot  %+v", stored.Reasoning, rp)
	}
}

// Envelope-only artifact: identity and carriers exist only inside the
// stored Opaque envelope. The comparison must backfill from the envelope
// (as restore does) to find both the ID proof and the plaintext.
func TestLossyEcho_EnvelopeOnlyArtifactBackfilledIdentity(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("visible answer"))
	envelope := `{"id":"rs_env","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"enc-env"}`
	stored := reasoningPart(aipapi.ReasoningDialectOpenAIResponsesItemV1, "", "", mustOpaqueJSON(t, envelope))
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-env", anchor, placedReasoning(0, stored)),
	}
	clientRP := &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Text:    "plan",
	}
	call := aipapi.Call{Items: []aipapi.Item{
		lossyReasoningItem("rs_env", clientRP),
		lossyTextItem("msg-1", "visible answer"),
	}}
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: nativeResponsesSupport(),
	})
	if !got.Mutated || got.RestoredCount != 1 {
		t.Fatalf("envelope-only artifact echo must upgrade, got=%+v", got)
	}
	if call.Items[0].ID != "rs_env" {
		t.Fatalf("restored item id=%q want rs_env", call.Items[0].ID)
	}
	rp := restoredReasoningPart(t, call, 0)
	if rp.ID != "rs_env" || !rp.SummaryPresent || string(rp.EncryptedContent) != `"enc-env"` {
		t.Fatalf("restored part must carry backfilled envelope carriers, got %+v", rp)
	}
	if string(rp.Opaque) != envelope {
		t.Fatalf("restored opaque must pass through verbatim, got %s", rp.Opaque)
	}
}

// Chat-frontend text echo of a Responses-origin artifact upgrades when the
// candidate natively supports the artifact dialect.
func TestLossyEcho_ChatTextEchoOfResponsesArtifactUpgradesNative(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("visible answer"))
	stored := responsesStoredPart("rs_9", "plan", `"enc-9"`)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-chatfe", anchor, placedReasoning(0, stored)),
	}
	client := reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "plan", "", nil)
	call := itemsCallOf(t, assistantMsg(client, aipapi.TextPart("visible answer")))
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: nativeResponsesSupport(),
	})
	if !got.Mutated || got.RestoredCount != 1 {
		t.Fatalf("chat text echo must upgrade onto native responses candidate, got=%+v", got)
	}
	if lossyEmbeddedReasoningCount(&call) != 0 || lossyStandaloneReasoningCount(&call) != 1 {
		t.Fatalf("chat echo must be replaced by exact standalone item, items=%+v", call.Items)
	}
	rp := restoredReasoningPart(t, call, 0)
	if !reflect.DeepEqual(rp, stored.Reasoning) {
		t.Fatalf("upgraded part must be exact responses artifact:\nwant %+v\ngot  %+v", stored.Reasoning, rp)
	}
}

// Bridge-converted upgrade: a pure-plaintext responses artifact whose
// client echo kept only the item ID upgrades onto a chat-only candidate
// as bridged chat plaintext, never the foreign part. A capsule-bearing
// artifact (signature or encrypted beside plaintext) is unbridgeable
// under the merged bridge contract and follows on_unrepresentable
// instead (see TestLossyEcho_UnrepresentableBlockedFollowsPolicy).
func TestLossyEcho_BridgeConvertedUpgradeOntoChat(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("visible answer"))
	stored := aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, ID: "rs_bridge",
		Summary: jsoncodec.RawMessage(`[{"type":"summary_text","text":"think"}]`), SummaryPresent: true,
	}}
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-bridge-up", anchor, placedReasoning(0, stored)),
	}
	client := aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, ID: "rs_bridge",
	}}
	call := itemsCallOf(t, assistantMsg(client, aipapi.TextPart("visible answer")))
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: chatSupport(),
	})
	if !got.Mutated || got.RestoredCount != 1 {
		t.Fatalf("bridgeable lossy echo must upgrade onto chat candidate, got=%+v", got)
	}
	rp := restoredReasoningPart(t, call, 0)
	if aipapi.NormalizeReasoningDialect(rp.Dialect) != aipapi.ReasoningDialectOpenAIChatTextV1 || rp.Text != "think" || rp.Signature != "" {
		t.Fatalf("bridged upgrade must carry chat plaintext without signature, got %+v", rp)
	}
	if lossyEmbeddedReasoningCount(&call) != 0 {
		t.Fatalf("embedded echo must be stripped, items=%+v", call.Items)
	}
}

// Embedded reasoning in a later message item of the turn: stripped in place,
// exact placement inserted at the recorded boundary, other parts intact.
func TestLossyEcho_EmbeddedStripPreservesInterleaving(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("before"), aipapi.TextPart("after"))
	stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "sig-exact", nil)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-interleave", anchor, placedReasoning(1, stored)),
	}
	clientRP := &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "think"}
	call := aipapi.Call{Items: []aipapi.Item{
		lossyTextItem("msg-before", "before"),
		{
			Kind:   aipapi.ItemKindMessage,
			ID:     "msg-after",
			Status: aipapi.ItemStatusCompleted,
			Role:   aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: clientRP},
				{Kind: aipapi.ContentPartText, Text: "after"},
			},
		},
	}}
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: anthropicSupport(),
	})
	if !got.Mutated || got.RestoredCount != 1 {
		t.Fatalf("interleaved embedded echo must upgrade, got=%+v", got)
	}
	if len(call.Items) != 3 {
		t.Fatalf("want before, reasoning, after items, got=%+v", call.Items)
	}
	if call.Items[0].Content[0].Text != "before" || call.Items[2].Content[0].Text != "after" {
		t.Fatalf("text order must be preserved, items=%+v", call.Items)
	}
	rp := restoredReasoningPart(t, call, 1)
	if rp.Signature != "sig-exact" {
		t.Fatalf("inserted reasoning must be exact signed artifact, got %+v", rp)
	}
	if lossyEmbeddedReasoningCount(&call) != 0 {
		t.Fatalf("embedded echo must be stripped, items=%+v", call.Items)
	}
}

// Upgrade blocked by representability follows the missing-restore
// on_unrepresentable policy: reject excludes without mutation, log_skip
// continues with the client turn untouched.
func TestLossyEcho_UnrepresentableBlockedFollowsPolicy(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("visible answer"))
	stored := aipapi.Part{
		Kind: aipapi.PartReasoning,
		Reasoning: &aipapi.ReasoningPart{
			Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
			ID:                      "rs_enc",
			EncryptedContent:        jsoncodec.RawMessage(`"enc-only"`),
			EncryptedContentPresent: true,
		},
	}
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-enc", anchor, placedReasoning(0, stored)),
	}
	build := func() aipapi.Call {
		return aipapi.Call{Items: []aipapi.Item{
			lossyReasoningItem("rs_enc", &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, ID: "rs_enc"}),
			lossyTextItem("msg-1", "visible answer"),
		}}
	}

	t.Run("reject excludes atomically", func(t *testing.T) {
		t.Parallel()
		call := build()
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
			t.Fatalf("unrepresentable upgrade must exclude under reject, got=%+v", got)
		}
		if !reflect.DeepEqual(before.Items, call.Items) {
			t.Fatal("reject must not partially mutate")
		}
	})

	t.Run("log_skip continues untouched", func(t *testing.T) {
		t.Parallel()
		call := build()
		before := cloneCall(t, call)
		got := restoreMissing(t, reasoningpreservation.RestoreInput{
			Action:            reasoningpreservation.ActionRestore,
			OnUnrepresentable: reasoningpreservation.PolicyLogSkip,
			Call:              &call,
			Artifacts:         artifacts,
			Eligible:          true,
			ReplaySupport:     chatSupport(),
		})
		if got.Mutated || got.Exclude || got.RestoredCount != 0 {
			t.Fatalf("log_skip must continue without upgrade, got=%+v", got)
		}
		if !reflect.DeepEqual(before.Items, call.Items) {
			t.Fatal("log_skip must leave the client turn untouched")
		}
	})
}

func lossyNegativeCase(t *testing.T, name string, stored aipapi.Part, call aipapi.Call, support aipapi.ReasoningReplaySupport) {
	t.Helper()
	_ = name
	anchor := anchorFor(t, aipapi.TextPart("visible answer"))
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-neg", anchor, placedReasoning(0, stored)),
	}
	before := cloneCall(t, call)
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:            reasoningpreservation.ActionRestore,
		OnUnrepresentable: reasoningpreservation.PolicyReject,
		Call:              &call,
		Artifacts:         artifacts,
		Eligible:          true,
		ReplaySupport:     support,
	})
	if got.Mutated || got.RestoredCount != 0 || got.Exclude {
		t.Fatalf("%s: ineligible turn must stay untouched (no mutate, no exclude), got=%+v", name, got)
	}
	if !reflect.DeepEqual(before.Items, call.Items) {
		t.Fatalf("%s: items must be byte-identical, got=%+v", name, call.Items)
	}
	if len(got.Outcomes) != 1 || got.Outcomes[0] != reasoningpreservation.OutcomeConflicting {
		t.Fatalf("%s: outcome must be conflicting, got=%v", name, got.Outcomes)
	}
}

func TestLossyEcho_NegativesUntouched(t *testing.T) {
	t.Parallel()

	t.Run("edited plaintext", func(t *testing.T) {
		t.Parallel()
		stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "sig-a", nil)
		client := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think edited", "sig-a", nil)
		call := itemsCallOf(t, assistantMsg(client, aipapi.TextPart("visible answer")))
		lossyNegativeCase(t, "edited plaintext", stored, call, anthropicSupport())
	})

	t.Run("id and plaintext both differ", func(t *testing.T) {
		t.Parallel()
		stored := responsesStoredPart("rs_1", "plan", `"enc-a"`)
		clientRP := &aipapi.ReasoningPart{
			Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
			ID:             "rs_2",
			Text:           "other",
			Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"other"}]`),
			SummaryPresent: true,
		}
		call := aipapi.Call{Items: []aipapi.Item{
			lossyReasoningItem("rs_2", clientRP),
			lossyTextItem("msg-1", "visible answer"),
		}}
		lossyNegativeCase(t, "id and plaintext differ", stored, call, nativeResponsesSupport())
	})

	t.Run("extra client part", func(t *testing.T) {
		t.Parallel()
		stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "sig-a", nil)
		clientA := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "", nil)
		clientB := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "", nil)
		call := itemsCallOf(t, assistantMsg(clientA, clientB, aipapi.TextPart("visible answer")))
		lossyNegativeCase(t, "extra client part", stored, call, anthropicSupport())
	})

	t.Run("differing signatures", func(t *testing.T) {
		t.Parallel()
		stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "sig-a", nil)
		client := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "sig-b", nil)
		call := itemsCallOf(t, assistantMsg(client, aipapi.TextPart("visible answer")))
		lossyNegativeCase(t, "differing signatures", stored, call, anthropicSupport())
	})

	t.Run("differing encrypted both present", func(t *testing.T) {
		t.Parallel()
		stored := responsesStoredPart("rs_1", "plan", `"enc-a"`)
		clientRP := &aipapi.ReasoningPart{
			Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
			ID:                      "rs_1",
			Text:                    "plan",
			Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
			SummaryPresent:          true,
			EncryptedContent:        jsoncodec.RawMessage(`"enc-b"`),
			EncryptedContentPresent: true,
		}
		call := aipapi.Call{Items: []aipapi.Item{
			lossyReasoningItem("rs_1", clientRP),
			lossyTextItem("msg-1", "visible answer"),
		}}
		lossyNegativeCase(t, "differing encrypted", stored, call, nativeResponsesSupport())
	})
}

func TestLossyEcho_AmbiguousUntouched(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("visible answer"))
	stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "sig-a", nil)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-1", anchor, placedReasoning(0, stored)),
		turnArtifact("art-2", anchor, placedReasoning(0, stored)),
	}
	client := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "", nil)
	call := itemsCallOf(t, assistantMsg(client, aipapi.TextPart("visible answer")))
	before := cloneCall(t, call)
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:            reasoningpreservation.ActionRestore,
		OnUnrepresentable: reasoningpreservation.PolicyReject,
		Call:              &call,
		Artifacts:         artifacts,
		Eligible:          true,
		ReplaySupport:     anthropicSupport(),
	})
	if got.Mutated || got.Exclude {
		t.Fatalf("ambiguous turn must stay untouched, got=%+v", got)
	}
	if !reflect.DeepEqual(before.Items, call.Items) {
		t.Fatal("ambiguous turn items must be unchanged")
	}
	if len(got.Outcomes) != 1 || got.Outcomes[0] != reasoningpreservation.OutcomeAmbiguous {
		t.Fatalf("outcome must be ambiguous, got=%v", got.Outcomes)
	}
}

// Upgrade is idempotent: a second restore over the upgraded call classifies
// preserved and does not re-mutate.
func TestLossyEcho_UpgradeIdempotent(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("visible answer"))
	stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "sig-exact", nil)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-lossy", anchor, placedReasoning(0, stored)),
	}
	client := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "", nil)
	call := itemsCallOf(t, assistantMsg(client, aipapi.TextPart("visible answer")))
	in := reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: anthropicSupport(),
	}
	first := restoreMissing(t, in)
	if !first.Mutated {
		t.Fatalf("first upgrade must mutate, got=%+v", first)
	}
	afterFirst := cloneCall(t, call)
	second := restoreMissing(t, in)
	if second.Mutated || second.RestoredCount != 0 {
		t.Fatalf("second pass must be no-op, got=%+v", second)
	}
	if !reflect.DeepEqual(afterFirst.Items, call.Items) {
		t.Fatal("second pass must not change items")
	}
	if len(second.Outcomes) != 1 || second.Outcomes[0] != reasoningpreservation.OutcomePreserved {
		t.Fatalf("second pass outcome must be preserved, got=%v", second.Outcomes)
	}
}

// The classifier itself names the derivable-lossy case lossy_echo, distinct
// from conflicting.
func TestLossyEcho_ClassifiesLossyEchoNotConflicting(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("visible answer"))
	stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "sig-exact", nil)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-lossy", anchor, placedReasoning(0, stored)),
	}
	client := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "", nil)
	got, err := reasoningpreservation.ClassifyAssistantTurns(
		[]aipapi.Message{assistantMsg(client, aipapi.TextPart("visible answer"))}, artifacts)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if len(got) != 1 || got[0].Classification != reasoningpreservation.ClassLossyEcho {
		t.Fatalf("got=%+v want lossy_echo", got)
	}
	if got[0].ArtifactID != "art-lossy" {
		t.Fatalf("artifact id=%q want art-lossy", got[0].ArtifactID)
	}
}

// A recorded placement that falls inside a single multi-part message
// item cannot be applied by the replacement surgery. That mechanics
// failure must never exclude a previously servable turn: the upgrade is
// skipped transactionally, the client turn stays byte-identical, the
// candidate is served, and the outcome stays lossy_echo (not restored,
// not state_error) even under on_state_error=reject.
func TestLossyEcho_MidItemPlacementMechanicsFailureServesUntouched(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("text1"), aipapi.TextPart("text2"))
	stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "sig-exact", nil)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-mid-item", anchor, placedReasoning(1, stored)),
	}
	clientRP := &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "think"}
	call := aipapi.Call{Items: []aipapi.Item{{
		Kind:   aipapi.ItemKindMessage,
		ID:     "msg-1",
		Status: aipapi.ItemStatusCompleted,
		Role:   aipapi.RoleAssistant,
		Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartText, Text: "text1"},
			{Kind: aipapi.ContentPartReasoning, Reasoning: clientRP},
			{Kind: aipapi.ContentPartText, Text: "text2"},
		},
	}}}
	before := cloneCall(t, call)
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:            reasoningpreservation.ActionRestore,
		OnUnrepresentable: reasoningpreservation.PolicyReject,
		OnStateError:      reasoningpreservation.PolicyReject,
		Call:              &call,
		Artifacts:         artifacts,
		Eligible:          true,
		ReplaySupport:     anthropicSupport(),
	})
	if got.Mutated || got.Exclude || got.RestoredCount != 0 {
		t.Fatalf("mechanics failure must serve the candidate untouched, got=%+v", got)
	}
	if got.ReasonCode != "" {
		t.Fatalf("mechanics failure must not surface a policy reason, got=%q", got.ReasonCode)
	}
	if len(got.Outcomes) != 1 || got.Outcomes[0] != reasoningpreservation.OutcomeLossyEcho {
		t.Fatalf("outcome must stay lossy_echo, got=%v", got.Outcomes)
	}
	if !reflect.DeepEqual(before.Items, call.Items) {
		t.Fatalf("client turn must be byte-identical, items=%+v", call.Items)
	}
}

// Transactional semantics are per candidate: a lossy upgrade whose
// surgery fails is skipped while another turn's missing restore in the
// same call still commits.
func TestLossyEcho_MechanicsFailureSkipsOnlyThatCandidate(t *testing.T) {
	t.Parallel()
	lossyAnchor := anchorFor(t, aipapi.TextPart("text1"), aipapi.TextPart("text2"))
	missingAnchor := anchorFor(t, aipapi.TextPart("visible2"))
	storedLossy := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "sig-exact", nil)
	storedMissing := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "other-think", "sig-other", nil)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-lossy-mid", lossyAnchor, placedReasoning(1, storedLossy)),
		turnArtifact("art-missing", missingAnchor, placedReasoning(0, storedMissing)),
	}
	clientRP := &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "think"}
	call := aipapi.Call{Items: []aipapi.Item{
		{
			Kind:   aipapi.ItemKindMessage,
			ID:     "msg-1",
			Status: aipapi.ItemStatusCompleted,
			Role:   aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, Text: "text1"},
				{Kind: aipapi.ContentPartReasoning, Reasoning: clientRP},
				{Kind: aipapi.ContentPartText, Text: "text2"},
			},
		},
		{
			Kind:    aipapi.ItemKindMessage,
			ID:      "user-1",
			Status:  aipapi.ItemStatusCompleted,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "question"}},
		},
		lossyTextItem("msg-2", "visible2"),
	}}
	before := cloneCall(t, call)
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:            reasoningpreservation.ActionRestore,
		OnUnrepresentable: reasoningpreservation.PolicyReject,
		OnStateError:      reasoningpreservation.PolicyReject,
		Call:              &call,
		Artifacts:         artifacts,
		Eligible:          true,
		ReplaySupport:     anthropicSupport(),
	})
	if !got.Mutated || got.Exclude || got.RestoredCount != 1 {
		t.Fatalf("missing restore must still commit while failed upgrade is skipped, got=%+v", got)
	}
	wantOutcomes := []reasoningpreservation.SafeOutcome{reasoningpreservation.OutcomeLossyEcho, reasoningpreservation.OutcomeRestored}
	if !reflect.DeepEqual(got.Outcomes, wantOutcomes) {
		t.Fatalf("outcomes=%v want %v", got.Outcomes, wantOutcomes)
	}
	if len(call.Items) != 4 {
		t.Fatalf("want lossy turn, user turn, restored reasoning, visible item, got=%+v", call.Items)
	}
	if !reflect.DeepEqual(before.Items[0], call.Items[0]) || !reflect.DeepEqual(before.Items[1], call.Items[1]) {
		t.Fatalf("skipped lossy turn and intervening user turn must be unchanged, items=%+v", call.Items)
	}
	rp := restoredReasoningPart(t, call, 2)
	if rp.Signature != "sig-other" || rp.Text != "other-think" {
		t.Fatalf("missing restore must insert the exact artifact, got %+v", rp)
	}
}

// An equal non-empty provider ID is an identity proof that trumps a
// plaintext mismatch: same-ID client text edited by the frontend
// (trim/glue damage) still upgrades to the exact artifact.
func TestLossyEcho_IDMatchTrumpsEditedPlaintext(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("visible answer"))
	stored := responsesStoredPart("rs_1", "plan", `"enc-exact"`)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-id-trumps", anchor, placedReasoning(0, stored)),
	}
	clientRP := &aipapi.ReasoningPart{
		Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
		ID:                      "rs_1",
		Text:                    "completely different plan",
		Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"completely different plan"}]`),
		SummaryPresent:          true,
		EncryptedContent:        jsoncodec.RawMessage(`"enc-exact"`),
		EncryptedContentPresent: true,
	}
	call := aipapi.Call{Items: []aipapi.Item{
		lossyReasoningItem("rs_1", clientRP),
		lossyTextItem("msg-1", "visible answer"),
	}}
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: responsesSupport(),
	})
	if !got.Mutated || got.RestoredCount != 1 {
		t.Fatalf("same-ID edited plaintext must upgrade, got=%+v", got)
	}
	rp := restoredReasoningPart(t, call, 0)
	if !reflect.DeepEqual(rp, stored.Reasoning) {
		t.Fatalf("upgrade must insert the exact artifact, replacing edited client text:\nwant %+v\ngot  %+v", stored.Reasoning, rp)
	}
}

// Client-only capsule material (a signature or encrypted content the
// artifact does not carry) does not block the upgrade: the exact
// artifact replaces the client part and the one-sided material is
// dropped. Pinned for a native-target cell and a chat-target
// (bridge-converted) cell.
func TestLossyEcho_ClientOnlyMaterialDroppedOnUpgrade(t *testing.T) {
	t.Parallel()

	t.Run("native target drops client-only signature", func(t *testing.T) {
		t.Parallel()
		anchor := anchorFor(t, aipapi.TextPart("visible answer"))
		stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "", nil)
		artifacts := []reasoningpreservation.TurnArtifact{
			turnArtifact("art-client-sig", anchor, placedReasoning(0, stored)),
		}
		client := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "client-added-sig", nil)
		call := itemsCallOf(t, assistantMsg(client, aipapi.TextPart("visible answer")))
		got := restoreMissing(t, reasoningpreservation.RestoreInput{
			Action:        reasoningpreservation.ActionRestore,
			Call:          &call,
			Artifacts:     artifacts,
			Eligible:      true,
			ReplaySupport: anthropicSupport(),
		})
		if !got.Mutated || got.RestoredCount != 1 {
			t.Fatalf("client-only signature must not block the upgrade, got=%+v", got)
		}
		rp := restoredReasoningPart(t, call, 0)
		if !reflect.DeepEqual(rp, stored.Reasoning) {
			t.Fatalf("upgrade must insert the exact unsigned artifact, dropping the client signature:\nwant %+v\ngot  %+v", stored.Reasoning, rp)
		}
		if rp.Signature != "" {
			t.Fatalf("client-only signature must be dropped, got %q", rp.Signature)
		}
	})

	t.Run("chat target drops client-only encrypted", func(t *testing.T) {
		t.Parallel()
		anchor := anchorFor(t, aipapi.TextPart("visible answer"))
		stored := aipapi.Part{
			Kind: aipapi.PartReasoning,
			Reasoning: &aipapi.ReasoningPart{
				Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
				ID:             "rs_1",
				Text:           "plan",
				Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
				SummaryPresent: true,
			},
		}
		artifacts := []reasoningpreservation.TurnArtifact{
			turnArtifact("art-client-enc", anchor, placedReasoning(0, stored)),
		}
		clientRP := &aipapi.ReasoningPart{
			Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
			ID:                      "rs_1",
			Text:                    "plan",
			Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
			SummaryPresent:          true,
			EncryptedContent:        jsoncodec.RawMessage(`"client-enc"`),
			EncryptedContentPresent: true,
		}
		call := aipapi.Call{Items: []aipapi.Item{
			lossyReasoningItem("rs_1", clientRP),
			lossyTextItem("msg-1", "visible answer"),
		}}
		got := restoreMissing(t, reasoningpreservation.RestoreInput{
			Action:        reasoningpreservation.ActionRestore,
			Call:          &call,
			Artifacts:     artifacts,
			Eligible:      true,
			ReplaySupport: chatSupport(),
		})
		if !got.Mutated || got.RestoredCount != 1 {
			t.Fatalf("client-only encrypted must not block the bridge upgrade, got=%+v", got)
		}
		rp := restoredReasoningPart(t, call, 0)
		if aipapi.NormalizeReasoningDialect(rp.Dialect) != aipapi.ReasoningDialectOpenAIChatTextV1 || rp.Text != "plan" {
			t.Fatalf("chat-target upgrade must insert bridged chat plaintext, got %+v", rp)
		}
		if rp.EncryptedContentPresent || len(rp.EncryptedContent) != 0 {
			t.Fatalf("client-only encrypted must be dropped, got present=%v bytes=%q", rp.EncryptedContentPresent, rp.EncryptedContent)
		}
		if rp.Signature != "" {
			t.Fatalf("bridged part must carry no signature, got %q", rp.Signature)
		}
	})
}

// Ineligible (inert) candidates never upgrade and emit no outcomes.
func TestLossyEcho_IneligibleCandidateInert(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("visible answer"))
	stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "sig-exact", nil)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-lossy", anchor, placedReasoning(0, stored)),
	}
	client := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, "think", "", nil)
	call := itemsCallOf(t, assistantMsg(client, aipapi.TextPart("visible answer")))
	before := cloneCall(t, call)
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      false,
		ReplaySupport: anthropicSupport(),
	})
	if got.Mutated || len(got.Outcomes) != 0 {
		t.Fatalf("ineligible candidate must stay inert, got=%+v", got)
	}
	if !reflect.DeepEqual(before.Items, call.Items) {
		t.Fatal("ineligible candidate must leave items unchanged")
	}
}

// Claim: the whole-call reasoning ceiling counts a replaced lossy echo
// once: the final call (echo stripped, exact artifact inserted) is what
// Call.Validate totals, so three max-size unsigned echoes upgraded to
// signed exact artifacts stay within the ceiling and all upgrade.
// Source: Call.Validate totals reasoning in the final call;
// reasoning-output-preservation docs (whole-call ceiling).
// Mutant: count pre-existing echo bytes plus resolved artifact bytes
// -> FAIL (double-counts to ~48MiB, excludes as unrepresentable).
func TestLossyEcho_UpgradeCeilingCountsReplacedEchoesOnce(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("x", aipapi.MaxPartTextBytes)
	msgWithEcho := func(id, visible string, echo aipapi.Part) aipapi.Item {
		return aipapi.Item{
			Kind: aipapi.ItemKindMessage, ID: id, Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: echo.Reasoning},
				{Kind: aipapi.ContentPartText, Text: visible},
			},
		}
	}
	userSep := func(id string) aipapi.Item {
		return aipapi.Item{
			Kind: aipapi.ItemKindMessage, ID: id, Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "continue"}},
		}
	}
	var artifacts []reasoningpreservation.TurnArtifact
	items := []aipapi.Item{}
	for i, visible := range []string{"visible-ceil-1", "visible-ceil-2", "visible-ceil-3"} {
		stored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, big, "sig", nil)
		echo := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, big, "", nil)
		artifacts = append(artifacts, turnArtifact(string(rune('a'+i))+"-ceil", anchorFor(t, aipapi.TextPart(visible)), placedReasoning(0, stored)))
		items = append(items, msgWithEcho("msg-ceil-"+string(rune('1'+i)), visible, echo))
		if i < 2 {
			items = append(items, userSep("user-ceil-"+string(rune('1'+i))))
		}
	}
	call := aipapi.Call{Items: items}
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:            reasoningpreservation.ActionRestore,
		OnUnrepresentable: reasoningpreservation.PolicyReject,
		OnStateError:      reasoningpreservation.PolicyReject,
		Call:              &call,
		Artifacts:         artifacts,
		Eligible:          true,
		ReplaySupport:     anthropicSupport(),
	})
	if !got.Mutated || got.RestoredCount != 3 || got.Exclude {
		t.Fatalf("three max-size lossy upgrades must fit the whole-call ceiling once counted, got=%+v", got)
	}
	if lossyStandaloneReasoningCount(&call) != 3 || lossyEmbeddedReasoningCount(&call) != 0 {
		t.Fatalf("all echoes must be replaced by standalone exact items, items=%+v", call.Items)
	}
}

// Claim: when a lossy upgrade is skipped transactionally but its large
// client echo remains, committing other restores that push the final
// call over the whole-call ceiling classifies unrepresentable (the
// strict-fidelity policy), not state_error via the Validate backstop.
// Source: docs carrier-tightened strict fidelity; transactional skip
// semantics (mechanics failure serves the turn untouched only while the
// committed call stays valid).
// Mutant: net-account the pre-check but omit the committed-projection
// guard -> final Validate fails -> state_error -> FAIL.
func TestLossyEcho_SkippedLargerEchoOverCeilingIsUnrepresentableNotStateError(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("y", aipapi.MaxPartTextBytes)
	anchorA := anchorFor(t, aipapi.TextPart("text1"), aipapi.TextPart("text2"))
	storedA := aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, ID: "rs_big",
		Summary: jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`), SummaryPresent: true,
	}}
	echoBig := &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, ID: "rs_big", Text: big}
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-big-skip", anchorA, placedReasoning(1, storedA)),
	}
	items := []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, ID: "msg-a", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
		Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartText, Text: "text1"},
			{Kind: aipapi.ContentPartReasoning, Reasoning: echoBig},
			{Kind: aipapi.ContentPartText, Text: "text2"},
		},
	}}
	for i, visible := range []string{"visible-big-b", "visible-big-c", "visible-big-d"} {
		items = append(items, aipapi.Item{
			Kind: aipapi.ItemKindMessage, ID: string(rune('u'+i)) + "-sep", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "continue"}},
		})
		items = append(items, lossyTextItem("msg-big-"+string(rune('b'+i)), visible))
		artifacts = append(artifacts, turnArtifact("art-big-"+string(rune('b'+i)), anchorFor(t, aipapi.TextPart(visible)),
			placedReasoning(0, reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, strings.Repeat("x", aipapi.MaxPartTextBytes), "", nil))))
	}
	call := aipapi.Call{Items: items}
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:            reasoningpreservation.ActionRestore,
		OnUnrepresentable: reasoningpreservation.PolicyReject,
		OnStateError:      reasoningpreservation.PolicyReject,
		Call:              &call,
		Artifacts:         artifacts,
		Eligible:          true,
		ReplaySupport:     chatSupport(),
	})
	if !got.Exclude || got.ReasonCode != "unrepresentable_replay" {
		t.Fatalf("committed call over the ceiling via a retained skipped echo must be unrepresentable, got=%+v", got)
	}
}

// Claim: an echo whose carriers match the artifact exactly but whose
// provider ID was dropped is a lossy echo, not preserved: the turn
// upgrades to the exact artifact carrying its stored identity.
// Source: #2886 admission/execution agreement (ID-less OpenResponses
// parts fail the execution bridge); preserved means wire-exact.
// Mutant: reasoningPartsEqual ignores ID -> preserved, no upgrade -> FAIL.
func TestLossyEcho_IDDroppedEchoUpgradesNotPreserved(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("visible answer"))
	stored := responsesStoredPart("rs_1", "plan", `"enc-1"`)
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-id-drop", anchor, placedReasoning(0, stored)),
	}
	client := aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
		Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Text:                    "plan",
		Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
		SummaryPresent:          true,
		EncryptedContent:        jsoncodec.RawMessage(`"enc-1"`),
		EncryptedContentPresent: true,
	}}
	call := itemsCallOf(t, assistantMsg(client, aipapi.TextPart("visible answer")))
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: nativeResponsesSupport(),
	})
	if !got.Mutated || got.RestoredCount != 1 {
		t.Fatalf("ID-dropped echo must upgrade, not stay preserved, got=%+v", got)
	}
	rp := restoredReasoningPart(t, call, 0)
	if !reflect.DeepEqual(rp, stored.Reasoning) {
		t.Fatalf("upgrade must restore the stored identity:\nwant %+v\ngot  %+v", stored.Reasoning, rp)
	}
}

// Claim: BridgedCount/text_bridged telemetry counts only conversions
// actually committed: a bridged lossy upgrade skipped transactionally
// (mid-item placement) contributes zero while another restore commits.
// Source: RestoreResult.BridgedCount (placements converted lossily
// by a committed restore); VISION no hidden degradation.
// Mutant: accumulate bridged in the resolution loop -> FAIL (counts 1).
func TestLossyEcho_SkippedBridgedUpgradeNotCountedInBridgedCount(t *testing.T) {
	t.Parallel()
	anchorA := anchorFor(t, aipapi.TextPart("text1"), aipapi.TextPart("text2"))
	storedA := aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, ID: "rs_bridge",
		Summary: jsoncodec.RawMessage(`[{"type":"summary_text","text":"think"}]`), SummaryPresent: true,
	}}
	echoA := &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, ID: "rs_bridge", Text: "think"}
	anchorB := anchorFor(t, aipapi.TextPart("visible-bridge-skip"))
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-bridge-skip", anchorA, placedReasoning(1, storedA)),
		turnArtifact("art-bridge-missing", anchorB, placedReasoning(0, reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "other-think", "", nil))),
	}
	call := aipapi.Call{Items: []aipapi.Item{
		{
			Kind: aipapi.ItemKindMessage, ID: "msg-a", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, Text: "text1"},
				{Kind: aipapi.ContentPartReasoning, Reasoning: echoA},
				{Kind: aipapi.ContentPartText, Text: "text2"},
			},
		},
		{
			Kind: aipapi.ItemKindMessage, ID: "user-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "continue"}},
		},
		lossyTextItem("msg-b", "visible-bridge-skip"),
	}}
	got := restoreMissing(t, reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: chatSupport(),
	})
	if !got.Mutated || got.RestoredCount != 1 {
		t.Fatalf("missing restore must commit while bridged upgrade skips, got=%+v", got)
	}
	if got.BridgedCount != 0 {
		t.Fatalf("skipped bridged upgrade must not count as bridged, got BridgedCount=%d", got.BridgedCount)
	}
	wantOutcomes := []reasoningpreservation.SafeOutcome{reasoningpreservation.OutcomeLossyEcho, reasoningpreservation.OutcomeRestored}
	if !reflect.DeepEqual(got.Outcomes, wantOutcomes) {
		t.Fatalf("outcomes=%v want %v", got.Outcomes, wantOutcomes)
	}
}

// Claim: an explicit JSON null encrypted_content is absence, not a
// conflicting ciphertext: echoes that cleared the nullable field (or
// artifacts carrying null against client-only ciphertext) still
// upgrade by ID/plaintext proof.
// Source: pkg/aipapi encrypted_content presence semantics (null is
// the standard wire form for cleared ciphertext).
// Mutant: both-present byte comparison treats null as ciphertext
// -> conflicting, no upgrade -> FAIL.
func TestLossyEcho_NullEncryptedEchoUpgrades(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("visible answer"))

	t.Run("stored ciphertext, client null", func(t *testing.T) {
		t.Parallel()
		stored := responsesStoredPart("rs_null", "plan", `"enc-exact"`)
		artifacts := []reasoningpreservation.TurnArtifact{
			turnArtifact("art-null-1", anchor, placedReasoning(0, stored)),
		}
		clientRP := &aipapi.ReasoningPart{
			Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Text:                    "plan",
			Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
			SummaryPresent:          true,
			EncryptedContent:        jsoncodec.RawMessage(`null`),
			EncryptedContentPresent: true,
		}
		call := aipapi.Call{Items: []aipapi.Item{
			lossyReasoningItem("rs_null", clientRP),
			lossyTextItem("msg-1", "visible answer"),
		}}
		got := restoreMissing(t, reasoningpreservation.RestoreInput{
			Action:        reasoningpreservation.ActionRestore,
			Call:          &call,
			Artifacts:     artifacts,
			Eligible:      true,
			ReplaySupport: nativeResponsesSupport(),
		})
		if !got.Mutated || got.RestoredCount != 1 {
			t.Fatalf("null-encrypted echo must upgrade, got=%+v", got)
		}
		rp := restoredReasoningPart(t, call, 0)
		if !reflect.DeepEqual(rp, stored.Reasoning) {
			t.Fatalf("upgrade must insert the exact ciphertext artifact:\nwant %+v\ngot  %+v", stored.Reasoning, rp)
		}
	})

	t.Run("stored null, client ciphertext", func(t *testing.T) {
		t.Parallel()
		stored := aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
			Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
			ID:                      "rs_null2",
			Text:                    "plan",
			Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
			SummaryPresent:          true,
			EncryptedContent:        jsoncodec.RawMessage(`null`),
			EncryptedContentPresent: true,
		}}
		artifacts := []reasoningpreservation.TurnArtifact{
			turnArtifact("art-null-2", anchor, placedReasoning(0, stored)),
		}
		clientRP := &aipapi.ReasoningPart{
			Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
			ID:                      "rs_null2",
			Text:                    "plan",
			Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
			SummaryPresent:          true,
			EncryptedContent:        jsoncodec.RawMessage(`"client-enc"`),
			EncryptedContentPresent: true,
		}
		call := aipapi.Call{Items: []aipapi.Item{
			lossyReasoningItem("rs_null2", clientRP),
			lossyTextItem("msg-1", "visible answer"),
		}}
		got := restoreMissing(t, reasoningpreservation.RestoreInput{
			Action:        reasoningpreservation.ActionRestore,
			Call:          &call,
			Artifacts:     artifacts,
			Eligible:      true,
			ReplaySupport: nativeResponsesSupport(),
		})
		if !got.Mutated || got.RestoredCount != 1 {
			t.Fatalf("client-only ciphertext against null artifact must not block, got=%+v", got)
		}
		rp := restoredReasoningPart(t, call, 0)
		if !reflect.DeepEqual(rp, stored.Reasoning) {
			t.Fatalf("upgrade must insert the exact null artifact:\nwant %+v\ngot  %+v", stored.Reasoning, rp)
		}
	})
}

// Claim: the whole-call ceiling is evaluated on the final projection, not
// on intermediate prefix/suffix states, so replacement turn order cannot
// change the outcome. A positive-delta signed upgrade (+3 signature bytes)
// followed by a negative-delta ID-proven upgrade (max-size echo replaced by
// a small summary artifact) fits the ceiling only as a whole: the existing
// call sits 1 byte below the ceiling, the positive step alone crosses it,
// and the final call is ~8MiB below it. Both candidate orderings must
// commit both upgrades.
// Source: MaxReasoningBytesPerCall whole-call ceiling semantics.
// Mutant: enforce the ceiling per candidate during resolution, or validate
// each lossy trial call against the transient ceiling -> FAIL (exclude or
// silently skip one upgrade depending on order).
func TestLossyEcho_CeilingProjectionIsOrderIndependent(t *testing.T) {
	t.Parallel()
	big := strings.Repeat("x", aipapi.MaxPartTextBytes)
	fillerTail := strings.Repeat("y", aipapi.MaxPartTextBytes-7)
	msgWithReasoning := func(id, visible string, rp *aipapi.ReasoningPart) aipapi.Item {
		return aipapi.Item{
			Kind: aipapi.ItemKindMessage, ID: id, Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: rp},
				{Kind: aipapi.ContentPartText, Text: visible},
			},
		}
	}
	userSep := func(id string) aipapi.Item {
		return aipapi.Item{
			Kind: aipapi.ItemKindMessage, ID: id, Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "continue"}},
		}
	}
	build := func(positiveFirst bool) (aipapi.Call, []reasoningpreservation.TurnArtifact) {
		posStored := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, big, "sig", nil)
		posEcho := reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, big, "", nil).Reasoning
		negStored := aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, ID: "rs_neg",
			Summary: jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`), SummaryPresent: true,
		}}
		negEcho := &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, ID: "rs_neg", Text: big}
		artifacts := []reasoningpreservation.TurnArtifact{
			turnArtifact("art-ceil-pos", anchorFor(t, aipapi.TextPart("visible-pos")), placedReasoning(0, posStored)),
			turnArtifact("art-ceil-neg", anchorFor(t, aipapi.TextPart("visible-neg")), placedReasoning(0, negStored)),
		}
		items := []aipapi.Item{
			msgWithReasoning("msg-filler-1", "visible-filler-1", reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, big, "", nil).Reasoning),
			userSep("user-filler-1"),
			msgWithReasoning("msg-filler-2", "visible-filler-2", reasoningPart(aipapi.ReasoningDialectAnthropicThinkingV1, fillerTail, "", nil).Reasoning),
			userSep("user-filler-2"),
		}
		posItem := msgWithReasoning("msg-pos", "visible-pos", posEcho)
		negItem := msgWithReasoning("msg-neg", "visible-neg", negEcho)
		if positiveFirst {
			items = append(items, posItem, userSep("user-mid"), negItem)
		} else {
			items = append(items, negItem, userSep("user-mid"), posItem)
		}
		return aipapi.Call{Items: items}, artifacts
	}
	support := aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicThinkingV1, aipapi.ReasoningDialectOpenAIResponsesItemV1}}
	for _, tc := range []struct {
		name          string
		positiveFirst bool
	}{
		{name: "positive first", positiveFirst: true},
		{name: "negative first", positiveFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call, artifacts := build(tc.positiveFirst)
			if got := aipapi.CallReasoningPayloadBytes(&call); got > int64(aipapi.MaxReasoningBytesPerCall) {
				t.Fatalf("precondition: existing reasoning %d already over the ceiling", got)
			}
			got := restoreMissing(t, reasoningpreservation.RestoreInput{
				Action:            reasoningpreservation.ActionRestore,
				OnUnrepresentable: reasoningpreservation.PolicyReject,
				OnStateError:      reasoningpreservation.PolicyReject,
				Call:              &call,
				Artifacts:         artifacts,
				Eligible:          true,
				ReplaySupport:     support,
			})
			if got.Exclude || !got.Mutated || got.RestoredCount != 2 {
				t.Fatalf("%s: both upgrades must commit under the final ceiling projection, got=%+v", tc.name, got)
			}
			restoredOutcomes := 0
			for _, o := range got.Outcomes {
				if o == reasoningpreservation.OutcomeRestored {
					restoredOutcomes++
				}
			}
			if restoredOutcomes != 2 {
				t.Fatalf("%s: outcomes=%v want two restored", tc.name, got.Outcomes)
			}
			// The two filler turns carry unmatched embedded reasoning that
			// must stay untouched; both upgraded echoes become standalone.
			if lossyStandaloneReasoningCount(&call) != 2 || lossyEmbeddedReasoningCount(&call) != 2 {
				t.Fatalf("%s: both echoes must become standalone exact items (standalone=%d embedded=%d), items=%+v", tc.name, lossyStandaloneReasoningCount(&call), lossyEmbeddedReasoningCount(&call), call.Items)
			}
			if bytes := aipapi.CallReasoningPayloadBytes(&call); bytes > int64(aipapi.MaxReasoningBytesPerCall) {
				t.Fatalf("%s: final reasoning bytes %d over the ceiling", tc.name, bytes)
			}
		})
	}
}

// Claim: a bridge-converted lossy upgrade is idempotent, like the native
// upgrade. Re-running restore over the already-converted Chat plaintext
// must commit nothing: classification still sees a derivable lossy echo
// against the foreign-dialect artifact, but the resolved destination
// representation is already in place, so no replacement or bridge count
// may be reported.
// Source: TestLossyEcho_UpgradeIdempotent (native); VISION no hidden
// degradation (telemetry must not recount a no-op conversion).
// Mutant: commit the replacement whenever the classification is lossy_echo
// without comparing the resolved placements to the existing ones -> FAIL
// (second pass reports mutated/restored/bridged again).
func TestLossyEcho_BridgeConvertedUpgradeIdempotent(t *testing.T) {
	t.Parallel()
	anchor := anchorFor(t, aipapi.TextPart("visible answer"))
	stored := aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, ID: "rs_bridge",
		Summary: jsoncodec.RawMessage(`[{"type":"summary_text","text":"think"}]`), SummaryPresent: true,
	}}
	artifacts := []reasoningpreservation.TurnArtifact{
		turnArtifact("art-bridge-idem", anchor, placedReasoning(0, stored)),
	}
	client := aipapi.Part{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, ID: "rs_bridge",
	}}
	call := itemsCallOf(t, assistantMsg(client, aipapi.TextPart("visible answer")))
	in := reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     artifacts,
		Eligible:      true,
		ReplaySupport: chatSupport(),
	}
	first := restoreMissing(t, in)
	if !first.Mutated || first.RestoredCount != 1 || first.BridgedCount != 1 {
		t.Fatalf("first bridged upgrade must commit once, got=%+v", first)
	}
	afterFirst := cloneCall(t, call)
	second := restoreMissing(t, in)
	if second.Mutated || second.RestoredCount != 0 || second.BridgedCount != 0 {
		t.Fatalf("second pass must be a no-op, got=%+v", second)
	}
	if !reflect.DeepEqual(afterFirst.Items, call.Items) {
		t.Fatalf("second pass must not change items:\nbefore %+v\nafter  %+v", afterFirst.Items, call.Items)
	}
}
