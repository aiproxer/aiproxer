package reasoningpreservation_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openairesponsesitem"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openresponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestItemRestore_unanchorableCanonicalItemStaysUnmatched pins that a canonical
// item whose argument text has no anchor form neither fails the call nor borrows
// another turn's reasoning.
func TestItemRestore_unanchorableCanonicalItemStaysUnmatched(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
		{Kind: aipapi.ItemKindToolCall, Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{
			CallID: "call-1", Name: "shell", Arguments: "ls -la", CustomTool: true,
		}},
	}}
	if err := call.Validate(); err != nil {
		t.Fatalf("the fixture must be canonical: %v", err)
	}
	before := aipapi.CloneCall(call)
	got, err := reasoningpreservation.RestoreMissingReasoning(reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		OnStateError:  reasoningpreservation.PolicyReject,
		Call:          &call,
		ReplaySupport: exactResponsesSupport(),
		Eligible:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Mutated || got.Exclude {
		t.Fatalf("free-form argument text must stay unmatched, never a state error: %+v", got)
	}
	if len(got.Outcomes) != 1 || got.Outcomes[0] != reasoningpreservation.OutcomeUnmatched {
		t.Fatalf("outcomes = %+v, want one unmatched turn", got.Outcomes)
	}
	if len(call.Items) != len(before.Items) {
		t.Fatalf("unanchorable history must stay unchanged: %+v", call.Items)
	}
}

// TestItemRestore_restoresAnchorableTurnsBesideUnanchorableOnes pins per-turn
// tolerance: one unanchorable turn must not stop the restore of the turns around
// it.
func TestItemRestore_restoresAnchorableTurnsBesideUnanchorableOnes(t *testing.T) {
	t.Parallel()
	reasoning := reasoningPart(aipapi.ReasoningDialectOpenAIResponsesItemV1, "", "",
		mustOpaqueJSON(t, `{"id":"rs_done","type":"reasoning","summary":[],"encrypted_content":"stored"}`))
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
		{Kind: aipapi.ItemKindToolCall, Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{
			CallID: "call-1", Name: "shell", Arguments: "ls -la",
		}},
		{Kind: aipapi.ItemKindToolResult, Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{
			CallID: "call-1", Output: "file list",
		}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "done"}}},
	}}
	if err := call.Validate(); err != nil {
		t.Fatalf("the fixture must be canonical: %v", err)
	}
	got, err := reasoningpreservation.RestoreMissingReasoning(reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		OnStateError:  reasoningpreservation.PolicyReject,
		Call:          &call,
		Artifacts:     []reasoningpreservation.TurnArtifact{turnArtifact("stored", anchorFor(t, aipapi.TextPart("done")), placedReasoning(0, reasoning))},
		ReplaySupport: exactResponsesSupport(),
		Eligible:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Mutated || got.Exclude || got.RestoredCount != 1 {
		t.Fatalf("restore = %+v, want the anchorable turn restored", got)
	}
	want := []reasoningpreservation.SafeOutcome{reasoningpreservation.OutcomeUnmatched, reasoningpreservation.OutcomeRestored}
	if len(got.Outcomes) != len(want) || got.Outcomes[0] != want[0] || got.Outcomes[1] != want[1] {
		t.Fatalf("outcomes = %+v, want %+v", got.Outcomes, want)
	}
	if len(call.Items) != 5 {
		t.Fatalf("restored items = %+v", call.Items)
	}
	if call.Items[1].Kind != aipapi.ItemKindToolCall || call.Items[1].ToolCall.Arguments != "ls -la" {
		t.Fatalf("the unanchorable turn must stay byte-identical: %+v", call.Items[1])
	}
	restored := call.Items[3]
	if restored.Kind != aipapi.ItemKindReasoning || restored.ID != "rs_done" {
		t.Fatalf("reasoning must precede the anchored assistant message with its provider identity: %+v", restored)
	}
	if call.Items[4].Kind != aipapi.ItemKindMessage {
		t.Fatalf("restored reasoning must not displace the anchored message: %+v", call.Items)
	}
}

// TestItemRestore_keepsProviderReasoningItemIdentity pins that the restored item
// equals the client-replayed encoded envelope, identity included.
func TestItemRestore_keepsProviderReasoningItemIdentity(t *testing.T) {
	t.Parallel()
	replayedCanon, err := openairesponsesitem.CanonizeReasoningItemOpaque(
		[]byte(`{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"enc","status":"completed"}`),
	)
	if err != nil {
		t.Fatalf("the client-replayed envelope must canonicalize: %v", err)
	}
	reasoning := reasoningPart(aipapi.ReasoningDialectOpenAIResponsesItemV1, "", "", replayedCanon)
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "done"}}},
	}}
	got, err := reasoningpreservation.RestoreMissingReasoning(reasoningpreservation.RestoreInput{
		Action:        reasoningpreservation.ActionRestore,
		Call:          &call,
		Artifacts:     []reasoningpreservation.TurnArtifact{turnArtifact("stored", anchorFor(t, aipapi.TextPart("done")), placedReasoning(0, reasoning))},
		ReplaySupport: exactResponsesSupport(),
		Eligible:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Mutated || got.RestoredCount != 1 || len(call.Items) != 2 {
		t.Fatalf("restore = %+v items = %+v", got, call.Items)
	}
	restored := call.Items[0]
	if restored.Kind != aipapi.ItemKindReasoning || restored.ID != "rs_1" {
		t.Fatalf("restored item identity = %q, want the envelope id", restored.ID)
	}
	if restored.Reasoning == nil || restored.Reasoning.Reasoning == nil {
		t.Fatalf("restored reasoning payload is missing: %+v", restored)
	}
	if string(restored.Reasoning.Reasoning.Opaque) != string(replayedCanon) {
		t.Fatalf("restored envelope = %s, want the client-replayed envelope %s", restored.Reasoning.Reasoning.Opaque, replayedCanon)
	}
	encoded, err := openresponses.EncodeItem(restored)
	if err != nil {
		t.Fatalf("encode the restored item: %v", err)
	}
	if encoded.ID != "rs_1" || encoded.Type != "reasoning" {
		t.Fatalf("restored wire item = %+v, want id rs_1 as a reasoning item", encoded)
	}
}

// TestItemRestore_neverFabricatesReasoningItemIdentity pins that only an exact
// envelope identity is carried: other dialects and id-less envelopes restore
// exactly as before, with no invented id.
func TestItemRestore_neverFabricatesReasoningItemIdentity(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		reasoning aipapi.Part
	}{
		{
			name:      "chat dialect",
			reasoning: reasoningPart(aipapi.ReasoningDialectOpenAIChatTextV1, "thought", "", nil),
		},
		{
			name: "envelope without id",
			reasoning: reasoningPart(aipapi.ReasoningDialectOpenAIResponsesItemV1, "", "",
				mustOpaqueJSON(t, `{"type":"reasoning","summary":[]}`)),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := aipapi.Call{Items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "done"}}},
			}}
			got, err := reasoningpreservation.RestoreMissingReasoning(reasoningpreservation.RestoreInput{
				Action:        reasoningpreservation.ActionRestore,
				Call:          &call,
				Artifacts:     []reasoningpreservation.TurnArtifact{turnArtifact("stored", anchorFor(t, aipapi.TextPart("done")), placedReasoning(0, tc.reasoning))},
				ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.NormalizeReasoningDialect(tc.reasoning.Reasoning.Dialect)}},
				Eligible:      true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if !got.Mutated || got.RestoredCount != 1 {
				t.Fatalf("restore = %+v", got)
			}
			if call.Items[0].ID != "" {
				t.Fatalf("restored id = %q, want no fabricated identity", call.Items[0].ID)
			}
		})
	}
}

// TestItemRestore_toleratedArgumentsRemainCanonicalText pins that tolerance does
// not rewrite the client's argument text: only item identity is added.
func TestItemRestore_toleratedArgumentsRemainCanonicalText(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindToolCall, Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{
			CallID: "call-1", Name: "shell", Arguments: `{"cmd":"ls"}`,
		}},
	}}
	raw, err := json.Marshal(call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reasoningpreservation.RestoreMissingReasoning(reasoningpreservation.RestoreInput{
		Action:   reasoningpreservation.ActionRestore,
		Call:     &call,
		Eligible: true,
	}); err != nil {
		t.Fatal(err)
	}
	after, err := json.Marshal(call)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != string(after) {
		t.Fatalf("a call with nothing to restore must stay byte-identical:\nbefore %s\nafter  %s", raw, after)
	}
}

func TestItemRestore_identityCollisionsDoNotExcludeCanonicalHistory(t *testing.T) {
	t.Parallel()
	const id = "rs_shared"
	reasoning := reasoningPart(aipapi.ReasoningDialectOpenAIResponsesItemV1, "", "",
		mustOpaqueJSON(t, `{"id":"rs_shared","type":"reasoning","summary":[],"encrypted_content":"stored"}`))
	message := func(text string) aipapi.Item {
		return aipapi.Item{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
		}
	}
	for _, retained := range []bool{false, true} {
		name := "another placement in this restore"
		call := aipapi.Call{Items: []aipapi.Item{message("first"), message("second")}}
		artifact := turnArtifact("stored", anchorFor(t, aipapi.TextPart("first"), aipapi.TextPart("second")),
			placedReasoning(0, reasoning), placedReasoning(1, reasoning))
		if retained {
			name = "retained item"
			call.Items = []aipapi.Item{
				{Kind: aipapi.ItemKindReasoning, ID: id, Reasoning: &aipapi.ReasoningItem{Reasoning: reasoning.Reasoning}},
				message("earlier"),
				{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "next"}}},
				message("done"),
			}
			artifact = turnArtifact("stored", anchorFor(t, aipapi.TextPart("done")), placedReasoning(0, reasoning))
		}
		t.Run(name, func(t *testing.T) {
			if err := call.Validate(); err != nil {
				t.Fatalf("fixture is not canonical: %v", err)
			}
			got, err := reasoningpreservation.RestoreMissingReasoning(reasoningpreservation.RestoreInput{
				Action: reasoningpreservation.ActionRestore, OnStateError: reasoningpreservation.PolicyReject,
				Call: &call, Artifacts: []reasoningpreservation.TurnArtifact{artifact},
				ReplaySupport: exactResponsesSupport(), Eligible: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if !got.Mutated || got.Exclude || got.RestoredCount != 1 {
				t.Fatalf("identity collision must not exclude the call: %+v", got)
			}
			if err := call.Validate(); err != nil {
				t.Fatalf("restored history is not canonical: %v", err)
			}
			identified, idless := 0, 0
			for _, item := range call.Items {
				if item.Kind != aipapi.ItemKindReasoning {
					continue
				}
				switch item.ID {
				case id:
					identified++
				case "":
					idless++
				default:
					t.Fatalf("restore fabricated identity %q", item.ID)
				}
				if item.Reasoning == nil || item.Reasoning.Reasoning == nil || string(item.Reasoning.Reasoning.Opaque) != string(reasoning.Reasoning.Opaque) {
					t.Fatal("restore changed the exact reasoning envelope")
				}
			}
			if identified != 1 || idless != 1 {
				t.Fatalf("reasoning identities: identified=%d idless=%d, want one of each", identified, idless)
			}
		})
	}
}
