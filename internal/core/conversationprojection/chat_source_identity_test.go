package conversationprojection_test

import (
	"encoding/json"
	"testing"

	cp "github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	front "github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

type chatSourceFixture struct {
	name string
	call aipapi.Call
	// history is the legacy-shaped source message sequence whose last
	// message identity is the oracle; legacyItems is its enveloped
	// item-authority equivalent.
	history     []aipapi.Message
	legacyItems aipapi.Call
}

func chatSourceFixtures(t *testing.T) []chatSourceFixture {
	t.Helper()
	var fixtures []chatSourceFixture
	for _, tc := range []struct {
		name, assistant string
		parts           []aipapi.Part
		result          bool
	}{
		{"correlated_result", `{"role":"assistant","content":"before","tool_calls":[{"id":"x","type":"function","function":{"name":"w","arguments":"{}"}}]}`, []aipapi.Part{aipapi.TextPart("before"), {Kind: aipapi.PartJSON, ToolCallID: "x", ToolName: "w", Content: []byte("{}")}}, true},
		{"opaque_arguments", `{"role":"assistant","content":"before","tool_calls":[{"id":"x","type":"function","function":{"name":"w","arguments":"not JSON {"}}]}`, []aipapi.Part{aipapi.TextPart("before"), {Kind: aipapi.PartJSON, ToolCallID: "x", ToolName: "w", Content: []byte(`"not JSON {"`)}}, false},
		{"json_arguments_control", `{"role":"assistant","content":"do not send this","tool_calls":[{"id":"x","type":"function","function":{"name":"w","arguments":"{}"}}]}`, []aipapi.Part{aipapi.TextPart("do not send this"), {Kind: aipapi.PartJSON, ToolCallID: "x", ToolName: "w", Content: []byte("{}")}}, false},
		{"tool_only", `{"role":"assistant","tool_calls":[{"id":"x","type":"function","function":{"name":"w","arguments":"{}"}}]}`, []aipapi.Part{{Kind: aipapi.PartJSON, ToolCallID: "x", ToolName: "w", Content: []byte("{}")}}, false},
		{"refusal", `{"role":"assistant","refusal":"no"}`, []aipapi.Part{{Kind: aipapi.PartRefusal, Text: "no", ChatRefusalContent: aipapi.ChatRefusalContentOmitted}}, false},
		{"reasoning", `{"role":"assistant","content":"before","reasoning_content":"think"}`, []aipapi.Part{{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "think"}}, aipapi.TextPart("before")}, false},
	} {
		wire := `{"model":"m","messages":[{"role":"user","content":"q"},` + tc.assistant
		history := []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("q")}},
			{Role: aipapi.RoleAssistant, Parts: tc.parts},
		}
		if tc.result {
			wire += `,{"role":"tool","tool_call_id":"x","content":"answer"}`
			history = append(history, aipapi.Message{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "x", Content: []byte(`"answer"`)}}})
		}
		wire += "]}"
		d, err := front.DecodeChatRequest([]byte(wire), front.DecodeOptions{RouteSelector: "stub:m"})
		require.NoError(t, err, tc.name)
		require.NoError(t, d.Call.Validate(), tc.name)
		require.True(t, d.DirectiveSourceMappingComplete, tc.name)
		fixtures = append(fixtures, chatSourceFixture{tc.name, *d.Call, history, itemsCallFromMessages(nil, history...)})
	}
	return fixtures
}

func TestChatSourceIdentity_AnchorsMatchLegacy(t *testing.T) {
	for _, tc := range chatSourceFixtures(t) {
		t.Run(tc.name, func(t *testing.T) {
			id, err := cp.MessageIdentityOf(tc.history[len(tc.history)-1])
			require.NoError(t, err)
			snap := cp.Snapshot{Steering: []cp.Overlay{{
				OverlayID: "steer", Revision: 1, SlotOrdinal: 1, Active: true,
				Message:             cp.OverlayMessage{Role: aipapi.RoleSystem, Text: "steer"},
				Placement:           cp.Placement{Kind: cp.PlacementAfterMessage, Anchor: &cp.MessageAnchor{Identity: id, Occurrence: 1}},
				AnchorMissingPolicy: cp.AnchorFailClosed,
			}}}
			_, legacyEvidence, err := cp.Project(tc.legacyItems, snap)
			require.NoError(t, err, "legacy control")
			require.Empty(t, legacyEvidence.Fallbacks)
			if tc.name == "correlated_result" {
				view, err := aipapi.ProjectItemsToLegacyView(tc.call, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
				require.NoError(t, err, "the preceding call establishes result correlation")
				got, err := cp.MessageIdentityOf(view.Messages[len(view.Messages)-1])
				require.NoError(t, err)
				require.Equal(t, id, got)
			}
			before := aipapi.CloneCall(tc.call)
			out, ev, err := cp.Project(tc.call, snap)
			require.NoError(t, err)
			require.Equal(t, before, tc.call, "identity derivation must not mutate source content")
			require.Empty(t, ev.Fallbacks)
			require.Len(t, ev.Provenance, 1)
			require.Equal(t, len(tc.call.Items), ev.Provenance[0].InjectedItemIndex)
			require.Equal(t, tc.call.Items, out.Items[:len(tc.call.Items)])
			require.Equal(t, id, ev.Provenance[0].ResolvedAnchor.Identity)
			require.NoError(t, out.Validate())
			require.NoError(t, cp.VerifyOrderedProjection(out, snap, ev.Provenance))
			if tc.name == "refusal" || tc.name == "reasoning" {
				require.Error(t, aipapi.CheckProjectionFeasibility(tc.call, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{})), "identity must not widen actual candidate capability admission")
			}
		})
	}
}

func TestChatSourceIdentity_WholeGroupExclusion(t *testing.T) {
	for _, tc := range chatSourceFixtures(t) {
		t.Run(tc.name, func(t *testing.T) {
			id, err := cp.MessageIdentityOf(tc.history[len(tc.history)-1])
			require.NoError(t, err)
			snap := cp.Snapshot{NeverBackend: []cp.Tag{{Identity: id}}}
			normalizedLegacy := tc.legacyItems
			control, ev, err := cp.Project(normalizedLegacy, snap)
			require.NoError(t, err)
			require.Equal(t, 1, ev.FilteredCount)
			legacyStart := len(normalizedLegacy.Items) - normalizedLegacy.Items[len(normalizedLegacy.Items)-1].MessageEnvelope.Count
			require.Equal(t, normalizedLegacy.Items[:legacyStart], control.Items)

			start := len(tc.call.Items) - tc.call.Items[len(tc.call.Items)-1].MessageEnvelope.Count
			// References to any concrete member must not survive its original message.
			late := aipapi.CloneCall(tc.call)
			for _, item := range tc.call.Items[start:] {
				late.Items = append(late.Items, aipapi.Item{Kind: aipapi.ItemKindItemReference, Reference: &aipapi.ItemReference{ID: item.ID}})
			}
			require.NoError(t, late.Validate())
			before, err := json.Marshal(late)
			require.NoError(t, err)
			out, ev, err := cp.Project(late, snap)
			require.NoError(t, err)
			require.Equal(t, 1, ev.FilteredCount, "count original messages, not expansion fragments")
			require.Equal(t, tc.call.Items[:start], out.Items, "no tagged fragment, call or dependent reference may survive")
			require.NoError(t, out.Validate())
			filtered, err := cp.FilterNeverBackend(late, snap)
			require.NoError(t, err)
			require.Equal(t, out.Items, filtered.Items)
			reasserted, _, err := cp.Reassert(late, snap, nil, filtered)
			require.NoError(t, err)
			require.Equal(t, out.Items, reasserted.Items, "late transforms must not resurrect excluded groups")
			require.NoError(t, cp.VerifyOrderedProjection(reasserted, snap, nil))
			require.ErrorIs(t, cp.VerifyOrderedProjection(late, snap, nil), cp.ErrProjectionFailed, "ordered verification cannot restore a whole excluded group")
			after, err := json.Marshal(late)
			require.NoError(t, err)
			require.Equal(t, before, after)

			snap.Steering = []cp.Overlay{{
				OverlayID: "steer", Revision: 1, SlotOrdinal: 1, Active: true,
				Message:   cp.OverlayMessage{Role: aipapi.RoleSystem, Text: "prefix"},
				Placement: cp.Placement{Kind: cp.PlacementStablePrefix},
			}}
			early, evidence, baseline, baselineErr, err := cp.ProjectWithFilteredBaseline(tc.call, snap)
			require.NoError(t, err)
			require.NoError(t, baselineErr)
			require.Equal(t, out.Items, baseline.Items)
			reintroduced := aipapi.CloneCall(early)
			reintroduced.Items = append(reintroduced.Items, aipapi.CloneCall(tc.call).Items[start:]...)
			require.NoError(t, reintroduced.Validate())
			reasserted, _, err = cp.Reassert(reintroduced, snap, evidence.Provenance, baseline)
			require.NoError(t, err)
			require.Equal(t, early.Items, reasserted.Items, "frozen-baseline provenance removal must preserve atomic exclusion")
			require.NoError(t, cp.VerifyOrderedProjection(reasserted, snap, evidence.Provenance))
		})
	}
}

func TestChatSourceIdentity_ExcludingCallKeepsResult(t *testing.T) {
	legacyHistory := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("q")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, ToolCallID: "x", ToolName: "work", Content: []byte("{}")}}},
		{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "x", Content: []byte(`"answer"`)}}},
	}
	decoded, err := front.DecodeChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"q"},{"role":"assistant","tool_calls":[{"id":"x","type":"function","function":{"name":"work","arguments":"{}"}}]},{"role":"tool","tool_call_id":"x","content":"answer"}]}`), front.DecodeOptions{RouteSelector: "stub:m"})
	require.NoError(t, err)
	id, err := cp.MessageIdentityOf(legacyHistory[1])
	require.NoError(t, err)
	snap := cp.Snapshot{NeverBackend: []cp.Tag{{Identity: id}}}
	for _, tc := range []struct {
		name string
		call aipapi.Call
	}{{"enveloped-history", itemsCallFromMessages(nil, legacyHistory...)}, {"ordered", *decoded.Call}} {
		t.Run(tc.name, func(t *testing.T) {
			before := aipapi.CloneCall(tc.call)
			out, ev, baseline, baselineErr, err := cp.ProjectWithFilteredBaseline(tc.call, snap)
			require.NoError(t, err)
			require.NoError(t, baselineErr)
			require.Equal(t, 1, ev.FilteredCount)
			require.NoError(t, out.Validate())
			filtered, err := cp.FilterNeverBackend(tc.call, snap)
			require.NoError(t, err)
			require.Equal(t, out, filtered)
			require.Equal(t, out, baseline)
			if tc.call.HasItemAuthority() {
				require.Len(t, out.Items, 2)
				require.Equal(t, tc.call.Items[0], out.Items[0])
				want := aipapi.CloneCall(tc.call).Items[2]
				want.MessageEnvelope.ToolCorrelationUnavailable = true
				require.Equal(t, want, out.Items[1], "only correlation evidence changes; result content is retained exactly")
				native := aipapi.CloneCall(out)
				native.Items[1].MessageEnvelope = nil
				require.ErrorContains(t, native.Validate(), "orphan tool result", "projection must not relax native orphan validation")
				mixed := aipapi.CloneCall(tc.call)
				mixed.Items[2].MessageEnvelope = nil
				require.NoError(t, mixed.Validate())
				_, _, err = cp.Project(mixed, snap)
				require.ErrorContains(t, err, "orphan tool result", "exclusion cannot manufacture source provenance for a native result")
			}
			for _, late := range []aipapi.Call{out, tc.call} {
				reasserted, _, err := cp.Reassert(late, snap, ev.Provenance, baseline)
				require.NoError(t, err)
				require.Equal(t, out, reasserted, "final reassertion must keep the result even if the excluded call is restored")
				require.NoError(t, cp.VerifyOrderedProjection(reasserted, snap, ev.Provenance))
			}
			require.Equal(t, before, tc.call, "exclusion and reassertion must not mutate the source")
		})
	}
}

func TestChatSourceIdentity_ExclusionMarksOnlyAffectedResultGroup(t *testing.T) {
	legacyHistory := []aipapi.Message{
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, ToolCallID: "x", ToolName: "work", Content: []byte("{}")}}},
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{
			{Kind: aipapi.PartToolResult, ToolCallID: "x", Text: "answer"},
			aipapi.TextPart("before"),
			aipapi.TextPart("after"),
		}},
	}
	call := itemsCallFromMessages(nil, legacyHistory...)
	call.Items = append(call.Items,
		aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "y", Name: "work", Arguments: " \n{ }\t"}},
		aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "y", Output: "unrelated"}},
	)
	require.NoError(t, call.Validate())
	before := aipapi.CloneCall(call)
	id, err := cp.MessageIdentityOf(legacyHistory[0])
	require.NoError(t, err)
	snap := cp.Snapshot{NeverBackend: []cp.Tag{{Identity: id}}}
	out, _, err := cp.Project(call, snap)
	require.NoError(t, err)
	require.Len(t, out.Items, 4)
	want := aipapi.CloneCall(call).Items[1:]
	for i := 0; i < 2; i++ {
		want[i].MessageEnvelope.ToolCorrelationUnavailable = true
	}
	require.Equal(t, want, out.Items, "the flag is group-wide, but unrelated native correlation and exact arguments stay unchanged")
	require.NoError(t, out.Validate())
	require.Equal(t, before, call)
}

func TestChatSourceIdentity_FragmentTagCannotSplitGroup(t *testing.T) {
	for _, tc := range chatSourceFixtures(t) {
		if tc.name != "json_arguments_control" {
			continue
		}
		fragmentID, err := cp.ItemIdentityOf(tc.call.Items[1])
		require.NoError(t, err)
		snap := cp.Snapshot{NeverBackend: []cp.Tag{{Identity: fragmentID}}}
		out, ev, err := cp.Project(tc.call, snap)
		require.NoError(t, err)
		require.Zero(t, ev.FilteredCount)
		require.Equal(t, tc.call.Items, out.Items, "only complete source identities authorize exclusion")
		native := aipapi.CloneCall(tc.call)
		for i := range native.Items {
			native.Items[i].MessageEnvelope = nil
		}
		out, ev, err = cp.Project(native, snap)
		require.NoError(t, err)
		require.Equal(t, 1, ev.FilteredCount)
		require.Len(t, out.Items, 2, "native message exclusion must not coalesce an adjacent call")
		require.Equal(t, native.Items[2], out.Items[1])
	}
}
