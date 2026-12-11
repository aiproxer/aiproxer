package aipapi_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestSetMessageEnvelopes_StableIdentityAndOwnedAttributes(t *testing.T) {
	message := aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("x")}, Metadata: map[string]string{"trace": "private"}}
	items := make([]aipapi.Item, 2)
	aipapi.SetMessageEnvelopes(items, message, aipapi.MessageOriginMessages)
	for i, item := range items {
		require.Equal(t, &aipapi.MessageEnvelope{
			GroupID: "message-v1:24010930b788a4b681eb0de8bf0ed127db927d4eeeb2953059110a7276aee4f8",
			Index:   i, Count: 2, Origin: aipapi.MessageOriginMessages, Role: aipapi.RoleUser,
			Metadata: map[string]string{"trace": "private"},
		}, item.MessageEnvelope)
	}
	message.Name = new("speaker")
	aipapi.SetMessageEnvelopes(items, message, aipapi.MessageOriginInstructions)
	*message.Name = "changed"
	message.Metadata["trace"] = "changed"
	*items[0].MessageEnvelope.Name = "fragment"
	items[0].MessageEnvelope.Metadata["trace"] = "fragment"
	require.Equal(t, "speaker", *items[1].MessageEnvelope.Name)
	require.Equal(t, "private", items[1].MessageEnvelope.Metadata["trace"])
	require.Equal(t, aipapi.MessageOriginInstructions, items[1].MessageEnvelope.Origin)
}

func envelopeTarget(ordered bool) aipapi.LegacyProjectionTarget {
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
	if ordered {
		caps = aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOrderedItems)
	}
	return aipapi.DefaultLegacyProjectionTarget(caps, aipapi.ReasoningReplaySupport{})
}

func envelopeRoundTrip(t *testing.T, call aipapi.Call) aipapi.Call {
	t.Helper()
	ordered, err := aipapi.AdaptCallForCandidate(call, envelopeTarget(true))
	require.NoError(t, err)
	inline, err := aipapi.MaterializeBlobs(ordered)
	require.NoError(t, err)
	out, err := aipapi.AdaptCallForCandidate(inline, envelopeTarget(false))
	require.NoError(t, err)
	return out
}

func TestMessageEnvelopeRoundTrip(t *testing.T) {
	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleUser, Name: new(""), Metadata: map[string]string{}, Parts: []aipapi.Part{aipapi.TextPart("question")}},
		{Role: aipapi.RoleAssistant, Name: new("agent"), Metadata: map[string]string{"trace": "private"}, Parts: []aipapi.Part{
			aipapi.TextPart("before"),
			{Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "first", Content: []byte(`{}`)},
			{Kind: aipapi.PartJSON, ToolCallID: "b", ToolName: "second", Content: []byte(`[]`)},
			aipapi.TextPart("after"),
		}},
		{Role: aipapi.RoleTool, Name: new("results"), Metadata: map[string]string{"trace": "results"}, Parts: []aipapi.Part{
			{Kind: aipapi.PartToolResult, ToolCallID: "a", ToolName: "first", Text: "one"},
			{Kind: aipapi.PartToolResult, ToolCallID: "b", ToolName: "second", Text: "two"},
		}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("same")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("same")}},
	}}
	out := envelopeRoundTrip(t, call)
	require.Equal(t, call.Messages, out.Messages)
	require.Empty(t, out.Instructions)

	ordered, positions, err := aipapi.AdaptCallForCandidateWithPositions(call, envelopeTarget(true))
	require.NoError(t, err)
	require.Nil(t, positions, "expanded messages have no one-to-one occurrence proof")
	_, positions, err = aipapi.AdaptCallForCandidateWithPositions(ordered, envelopeTarget(false))
	require.NoError(t, err)
	require.Nil(t, positions, "collapsing groups must not claim one-to-one correspondence")
}

func TestMessageEnvelopeInstructionOrigin(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(map[bool]string{false: "inline only", true: "request and inline"}[explicit], func(t *testing.T) {
			call := aipapi.Call{Messages: []aipapi.Message{
				{Role: aipapi.RoleSystem, Name: new(""), Metadata: map[string]string{"origin": "inline"}, Parts: []aipapi.Part{aipapi.TextPart("inline")}},
				{Role: aipapi.RoleDeveloper, Parts: []aipapi.Part{aipapi.TextPart("inline developer")}},
				{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("question")}},
			}}
			if explicit {
				call.Instructions = []aipapi.Message{
					{Role: aipapi.RoleDeveloper, Name: new("guide"), Metadata: map[string]string{"origin": "request"}, Parts: []aipapi.Part{aipapi.TextPart("request")}},
				}
			}
			out := envelopeRoundTrip(t, call)
			require.Equal(t, call.Instructions, out.Instructions)
			require.Equal(t, call.Messages, out.Messages)
		})
	}
}

func TestMessageEnvelopeAttributeIsolation(t *testing.T) {
	source := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleAssistant, Name: new("agent"), Metadata: map[string]string{"trace": "private"}, Parts: []aipapi.Part{
			aipapi.TextPart("before"), {Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "tool", Content: []byte(`{}`)}, aipapi.TextPart("after"),
		}},
	}}
	ordered, err := aipapi.AdaptCallForCandidate(source, envelopeTarget(true))
	require.NoError(t, err)
	cloned := aipapi.CloneCall(ordered)
	inline, err := aipapi.MaterializeBlobs(ordered)
	require.NoError(t, err)
	first := envelopeRoundTrip(t, source)
	require.NotNil(t, first.Messages[0].Name)
	*first.Messages[0].Name = "changed"
	first.Messages[0].Metadata["trace"] = "changed"
	*source.Messages[0].Name = "source changed"
	source.Messages[0].Metadata["trace"] = "source changed"
	for _, retained := range []aipapi.Call{ordered, cloned, inline} {
		view, err := aipapi.AdaptCallForCandidate(retained, envelopeTarget(false))
		require.NoError(t, err)
		require.Equal(t, "agent", *view.Messages[0].Name)
		require.Equal(t, "private", view.Messages[0].Metadata["trace"])
	}
}

func TestMessageEnvelopeCloneOwnsDescriptors(t *testing.T) {
	source := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleAssistant, Name: new("agent"), Metadata: map[string]string{"trace": "private"}, Parts: []aipapi.Part{
		aipapi.TextPart("before"), {Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "tool", Content: []byte(`{}`)}, aipapi.TextPart("after"),
	}}}}
	ordered, err := aipapi.AdaptCallForCandidate(source, envelopeTarget(true))
	require.NoError(t, err)
	for _, copyCall := range []func(aipapi.Call) aipapi.Call{
		aipapi.CloneCall,
		func(call aipapi.Call) aipapi.Call {
			inline, err := aipapi.MaterializeBlobs(call)
			require.NoError(t, err)
			return inline
		},
	} {
		copied := copyCall(ordered)
		*copied.Items[0].MessageEnvelope.Name = "changed"
		copied.Items[0].MessageEnvelope.Metadata["trace"] = "changed"
		copied.Items[0].MessageEnvelope.Count = 9
		require.Equal(t, "agent", *ordered.Items[0].MessageEnvelope.Name)
		require.Equal(t, "private", ordered.Items[0].MessageEnvelope.Metadata["trace"])
		require.Equal(t, 3, ordered.Items[0].MessageEnvelope.Count)
		require.Equal(t, "agent", *copied.Items[1].MessageEnvelope.Name, "sibling fragments must not share attribute storage")
		require.Equal(t, "private", copied.Items[1].MessageEnvelope.Metadata["trace"])
	}
}

func TestMessageEnvelopeCrossGroupSpliceRefused(t *testing.T) {
	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
			aipapi.TextPart("before a"), {Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "tool", Content: []byte(`{}`)}, aipapi.TextPart("after a"),
		}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
			aipapi.TextPart("before b"), {Kind: aipapi.PartJSON, ToolCallID: "b", ToolName: "tool", Content: []byte(`{}`)}, aipapi.TextPart("after b"),
		}},
	}}
	ordered, err := aipapi.AdaptCallForCandidate(call, envelopeTarget(true))
	require.NoError(t, err)
	ordered.Items[1], ordered.Items[4] = ordered.Items[4], ordered.Items[1]
	out, err := aipapi.ProjectItemsToLegacyView(ordered, envelopeTarget(false))
	require.Error(t, err, "matching envelope attributes/offsets do not establish original group membership")
	require.Empty(t, out.Messages)
}

func TestMessageEnvelopeNativeItemsStaySeparate(t *testing.T) {
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "native directive"}}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "same"}}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "same"}}},
	}}
	out, err := aipapi.AdaptCallForCandidate(call, envelopeTarget(false))
	require.NoError(t, err)
	require.Len(t, out.Instructions, 1, "unknown provenance retains current leading-directive interpretation")
	require.Len(t, out.Messages, 2)
}

func TestMessageEnvelopeSurvivesItemIDChanges(t *testing.T) {
	source := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleDeveloper, Name: new("guide"), Metadata: map[string]string{"origin": "request"}, Parts: []aipapi.Part{aipapi.TextPart("request")}}},
		Messages: []aipapi.Message{
			{Role: aipapi.RoleSystem, Name: new(""), Metadata: map[string]string{}, Parts: []aipapi.Part{aipapi.TextPart("inline")}},
			{Role: aipapi.RoleAssistant, Name: new("agent"), Metadata: map[string]string{"trace": "private"}, Parts: []aipapi.Part{
				aipapi.TextPart("before"),
				{Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "tool", Content: []byte(`{}`)},
				{Kind: aipapi.PartJSON, ToolCallID: "b", ToolName: "tool", Content: []byte(`[]`)},
				aipapi.TextPart("after"),
			}},
			{Role: aipapi.RoleTool, Parts: []aipapi.Part{
				{Kind: aipapi.PartToolResult, ToolCallID: "a", ToolName: "tool", Text: "one"},
				{Kind: aipapi.PartToolResult, ToolCallID: "b", ToolName: "tool", Text: "two"},
			}},
		},
	}
	ordered, err := aipapi.AdaptCallForCandidate(source, envelopeTarget(true))
	require.NoError(t, err)
	for _, clear := range []bool{false, true} {
		t.Run(map[bool]string{false: "renumbered", true: "cleared"}[clear], func(t *testing.T) {
			changed := aipapi.CloneCall(ordered)
			for i := range changed.Items {
				changed.Items[i].ID = fmt.Sprintf("renumbered-%d", i+20)
				if clear {
					changed.Items[i].ID = ""
				}
			}
			require.NoError(t, changed.Validate())
			inline, err := aipapi.MaterializeBlobs(changed)
			require.NoError(t, err)
			out, err := aipapi.AdaptCallForCandidate(inline, envelopeTarget(false))
			require.NoError(t, err)
			require.Equal(t, source.Instructions, out.Instructions)
			require.Equal(t, source.Messages, out.Messages)
		})
	}
}

func TestMessageEnvelopeNativeHelperStaysUnmarked(t *testing.T) {
	source := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("reply")}},
	}}
	items, _, err := aipapi.ProjectLegacyToOrderedItems(source, aipapi.DefaultOrderedItemProjectionTarget())
	require.NoError(t, err)
	want := []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}},
		{Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "reply"}}},
	}
	for _, item := range items {
		require.Nil(t, item.MessageEnvelope, "native helper production must not acquire candidate provenance")
	}
	require.Equal(t, want, items)
	wantJSON, err := json.Marshal(want)
	require.NoError(t, err)
	gotJSON, err := json.Marshal(items)
	require.NoError(t, err)
	require.Equal(t, string(wantJSON), string(gotJSON))
}

func TestMessageEnvelopeIndexCorruptionIsRejected(t *testing.T) {
	source := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
		aipapi.TextPart("before"), {Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "tool", Content: []byte(`{}`)}, aipapi.TextPart("after"),
	}}}}
	ordered, err := aipapi.AdaptCallForCandidate(source, envelopeTarget(true))
	require.NoError(t, err)
	ordered.Items[1].MessageEnvelope.Index++
	out, err := aipapi.ProjectItemsToLegacyView(ordered, envelopeTarget(false))
	require.Error(t, err, "non-contiguous group fragments must be refused")
	require.Empty(t, out.Instructions)
	require.Empty(t, out.Messages)
}

func TestMessageEnvelopeIndependentConversionsCannotSplice(t *testing.T) {
	source := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleDeveloper, Parts: []aipapi.Part{aipapi.TextPart("guide")}}},
		Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("question")}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
				aipapi.TextPart("before a"), {Kind: aipapi.PartJSON, ToolCallID: "call-a", ToolName: "tool", Content: []byte(`{}`)}, aipapi.TextPart("after a"),
			}},
		},
	}
	for _, tc := range []struct {
		name  string
		part  int
		value aipapi.Part
	}{
		{"prefix", 0, aipapi.TextPart("before b")},
		{"tool", 1, aipapi.Part{Kind: aipapi.PartJSON, ToolCallID: "call-b", ToolName: "tool", Content: []byte(`{}`)}},
		{"suffix", 2, aipapi.TextPart("after b")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, err := aipapi.AdaptCallForCandidate(source, envelopeTarget(true))
			require.NoError(t, err)
			other := aipapi.CloneCall(source)
			other.Messages[1].Parts[tc.part] = tc.value
			second, err := aipapi.AdaptCallForCandidate(other, envelopeTarget(true))
			require.NoError(t, err)
			// Swap the tool at the same offset, even when only surrounding text differs.
			first.Items[3] = second.Items[3]
			out, err := aipapi.ProjectItemsToLegacyView(first, envelopeTarget(false))
			require.Error(t, err, "different original messages cannot supply fragments of one group")
			require.Empty(t, out.Instructions, "no partial instruction prefix")
			require.Empty(t, out.Messages, "no partial message prefix")
		})
	}
}

func TestMessageEnvelopeIndependentConversionsRemainEqual(t *testing.T) {
	source := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
		aipapi.TextPart("before"), {Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "tool", Content: []byte(`{}`)}, aipapi.TextPart("after"),
	}}}}
	for _, spilled := range []bool{false, true} {
		t.Run(map[bool]string{false: "inline", true: "spilled"}[spilled], func(t *testing.T) {
			first, err := aipapi.AdaptCallForCandidate(source, envelopeTarget(true))
			require.NoError(t, err)
			other := aipapi.CloneCall(source)
			blobSource := &testBlobSource{blobString: "before"}
			if spilled {
				other.Messages[0].Parts[0] = aipapi.Part{Kind: aipapi.PartText, TextBlob: contentBlob(t, blobSource)}
			}
			second, err := aipapi.AdaptCallForCandidate(other, envelopeTarget(true))
			require.NoError(t, err)
			require.Zero(t, blobSource.opens, "envelope integrity must not open blob sources")
			firstSum, ok := canonicaljson.SumCall(&first, false)
			require.True(t, ok)
			secondSum, ok := canonicaljson.SumCall(&second, false)
			require.True(t, ok)
			require.Equal(t, firstSum, secondSum, "independent logical conversions must stay fingerprint-equal")
			first.Items[1] = second.Items[1]
			out, err := aipapi.ProjectItemsToLegacyView(first, envelopeTarget(false))
			require.NoError(t, err, "same-content substitutions are harmless")
			require.Equal(t, source.Messages, out.Messages)
			require.Empty(t, out.Instructions)
		})
	}
}

func TestMessageEnvelopeIncompleteGroupRefused(t *testing.T) {
	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
			aipapi.TextPart("before"), {Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "tool", Content: []byte(`{}`)}, aipapi.TextPart("after"),
		}},
	}}
	ordered, err := aipapi.AdaptCallForCandidate(call, envelopeTarget(true))
	require.NoError(t, err)
	for _, keep := range [][]aipapi.Item{ordered.Items[1:], ordered.Items[:2], {ordered.Items[0], ordered.Items[2]}} {
		broken := ordered
		broken.Items = keep
		out, err := aipapi.ProjectItemsToLegacyView(broken, envelopeTarget(false))
		require.Error(t, err, "missing fragments must not become fabricated messages")
		require.Empty(t, out.Messages)
	}
}
