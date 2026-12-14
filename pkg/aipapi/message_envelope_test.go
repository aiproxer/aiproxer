package aipapi_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/stretchr/testify/require"
)

func TestSetMessageEnvelopes_StableIdentityAndOwnedAttributes(t *testing.T) {
	message := aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("x")}, Metadata: map[string]string{"trace": "private"}}
	items := make([]aipapi.Item, 2)
	aipapi.SetMessageEnvelopes(items, message, aipapi.MessageOriginMessages)
	for i, item := range items {
		require.Equal(t, &aipapi.MessageEnvelope{
			GroupID: "message-v2:371d87a827a5890e7e48ce6c4de08a06",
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

// TestSetMessageEnvelopesGroupIDReasoningGolden pins the persisted
// GroupID bytes for the non-nil Reasoning and CustomTool framing
// branches, which the plain-text golden above does not reach.
func TestSetMessageEnvelopesGroupIDReasoningGolden(t *testing.T) {
	part := aipapi.TextPart("x")
	part.CustomTool = true
	part.Reasoning = &aipapi.ReasoningPart{
		Dialect:                 "anthropic.thinking.v1",
		Text:                    "thinking",
		Signature:               "sig",
		Opaque:                  jsoncodec.RawMessage{0xff, 0x00, 'o'},
		Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"s"}]`),
		SummaryPresent:          true,
		Content:                 jsoncodec.RawMessage(`[{"type":"reasoning_text","text":"c"}]`),
		ContentPresent:          false,
		EncryptedContent:        jsoncodec.RawMessage(`"enc"`),
		EncryptedContentPresent: true,
	}
	message := aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{part}}
	items := make([]aipapi.Item, 1)
	aipapi.SetMessageEnvelopes(items, message, aipapi.MessageOriginMessages)
	require.Equal(t, "message-v2:4d0bc238eca5671a5d7473a3be5afbcf", items[0].MessageEnvelope.GroupID)
}

func envelopeTarget(ordered bool) aipapi.LegacyProjectionTarget {
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
	if ordered {
		caps = aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOrderedItems)
	}
	return aipapi.DefaultLegacyProjectionTarget(caps, aipapi.ReasoningReplaySupport{})
}

// envelopeItems splits one original message into the enveloped items its
// conversion produced: text-like parts accumulate into message items, tool
// calls and tool results split into their own items, and every fragment
// carries the message envelope.
func envelopeItems(t *testing.T, msg aipapi.Message) []aipapi.Item {
	t.Helper()
	var items []aipapi.Item
	var pending []aipapi.ContentPart
	flush := func() {
		if len(pending) == 0 {
			return
		}
		items = append(items, aipapi.Item{
			Kind: aipapi.ItemKindMessage, Status: aipapi.ItemStatusCompleted, Role: msg.Role, Content: pending,
		})
		pending = nil
	}
	for _, p := range msg.Parts {
		switch {
		case p.Kind == aipapi.PartJSON && p.ToolCallID != "":
			flush()
			tc := &aipapi.ToolCallItem{CallID: p.ToolCallID, Name: p.ToolName, Arguments: string(p.Content), CustomTool: p.CustomTool, ProviderItemID: p.ProviderToolItemID}
			if p.CustomTool {
				var decoded string
				if err := json.Unmarshal(p.Content, &decoded); err == nil {
					tc.Arguments = decoded
					tc.CustomArgumentJSON = string(p.Content)
				}
			}
			items = append(items, aipapi.Item{
				Kind: aipapi.ItemKindToolCall, Status: aipapi.ItemStatusCompleted,
				ToolCall: tc,
			})
		case p.Kind == aipapi.PartToolResult:
			flush()
			tr := &aipapi.ToolResultItem{CallID: p.ToolCallID, Name: p.ToolName}
			switch {
			case p.CustomTool:
				tr.CustomOutput, tr.CustomOutputBlob, tr.ProviderItemID = p.Content, p.ContentBlob, p.ProviderToolItemID
			case p.TextLen() > 0:
				tr.Output, tr.OutputBlob = p.Text, p.TextBlob
			default:
				if p.Content != nil {
					tr.RawOutput = true
					tr.Output = string(p.Content)
				}
				if p.ContentBlob != nil {
					tr.RawOutput = true
					tr.OutputBlob = p.ContentBlob
				}
			}
			items = append(items, aipapi.Item{Kind: aipapi.ItemKindToolResult, Status: aipapi.ItemStatusCompleted, ToolResult: tr})
		default:
			cp := aipapi.ContentPart{Kind: aipapi.ContentPartKind(p.Kind)}
			switch p.Kind {
			case aipapi.PartText:
				cp.Text, cp.TextBlob = p.Text, p.TextBlob
			case aipapi.PartRefusal:
				cp.Refusal, cp.RefusalBlob, cp.ChatRefusalContent = p.Text, p.TextBlob, p.ChatRefusalContent
			case aipapi.PartReasoning:
				cp.Reasoning = p.Reasoning
			case aipapi.PartImageRef:
				cp.ImageRef, cp.ImageMIME = p.ImageRef, p.ImageMIME
			case aipapi.PartFileRef:
				cp.FileRef, cp.FileMIME, cp.FileName = p.FileRef, p.FileMIME, p.FileName
			}
			pending = append(pending, cp)
		}
	}
	flush()
	aipapi.SetMessageEnvelopes(items, msg, aipapi.MessageOriginMessages)
	return items
}

func envelopeCall(t *testing.T, instructions, messages []aipapi.Message) aipapi.Call {
	t.Helper()
	var items []aipapi.Item
	for _, msg := range messages {
		items = append(items, envelopeItems(t, msg)...)
	}
	return aipapi.Call{Instructions: instructions, Items: items}
}

func envelopeRoundTrip(t *testing.T, call aipapi.Call) aipapi.LegacyProjectionResult {
	t.Helper()
	ordered, err := aipapi.AdaptCallForCandidate(call, envelopeTarget(true))
	require.NoError(t, err)
	inline, err := aipapi.MaterializeBlobs(ordered)
	require.NoError(t, err)
	out, err := aipapi.ProjectItemsToLegacyView(inline, envelopeTarget(false))
	require.NoError(t, err)
	return out
}

func TestMessageEnvelopeRoundTrip(t *testing.T) {
	messages := []aipapi.Message{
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
	}
	call := envelopeCall(t, nil, messages)
	out := envelopeRoundTrip(t, call)
	require.Equal(t, messages, out.Messages)
	require.Empty(t, out.Instructions)

	ordered, positions, err := aipapi.AdaptCallForCandidateWithPositions(call, envelopeTarget(true))
	require.NoError(t, err)
	require.Nil(t, positions, "no adaptation is required for an ordered candidate")
	_, positions, err = aipapi.AdaptCallForCandidateWithPositions(ordered, envelopeTarget(false))
	require.NoError(t, err)
	occs := aipapi.AuthorityOccurrences(ordered)
	require.Len(t, positions, len(occs), "adaptation preserves one-to-one occurrence correspondence")
	for i, occ := range occs {
		require.Equal(t, occ.Position, positions[i], "positions are the identity occurrences")
	}
}

func TestMessageEnvelopeInstructionOrigin(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(map[bool]string{false: "inline only", true: "request and inline"}[explicit], func(t *testing.T) {
			messages := []aipapi.Message{
				{Role: aipapi.RoleSystem, Name: new(""), Metadata: map[string]string{"origin": "inline"}, Parts: []aipapi.Part{aipapi.TextPart("inline")}},
				{Role: aipapi.RoleDeveloper, Parts: []aipapi.Part{aipapi.TextPart("inline developer")}},
				{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("question")}},
			}
			var instructions []aipapi.Message
			if explicit {
				instructions = []aipapi.Message{
					{Role: aipapi.RoleDeveloper, Name: new("guide"), Metadata: map[string]string{"origin": "request"}, Parts: []aipapi.Part{aipapi.TextPart("request")}},
				}
			}
			call := envelopeCall(t, instructions, messages)
			out := envelopeRoundTrip(t, call)
			require.Equal(t, instructions, out.Instructions)
			require.Equal(t, messages, out.Messages)
		})
	}
}

func TestMessageEnvelopeAttributeIsolation(t *testing.T) {
	messages := []aipapi.Message{
		{Role: aipapi.RoleAssistant, Name: new("agent"), Metadata: map[string]string{"trace": "private"}, Parts: []aipapi.Part{
			aipapi.TextPart("before"), {Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "tool", Content: []byte(`{}`)}, aipapi.TextPart("after"),
		}},
	}
	source := envelopeCall(t, nil, messages)
	ordered, err := aipapi.AdaptCallForCandidate(source, envelopeTarget(true))
	require.NoError(t, err)
	cloned := aipapi.CloneCall(ordered)
	inline, err := aipapi.MaterializeBlobs(ordered)
	require.NoError(t, err)
	first := envelopeRoundTrip(t, source)
	require.NotNil(t, first.Messages[0].Name)
	*first.Messages[0].Name = "changed"
	first.Messages[0].Metadata["trace"] = "changed"
	*messages[0].Name = "source changed"
	messages[0].Metadata["trace"] = "source changed"
	for _, retained := range []aipapi.Call{ordered, cloned, inline} {
		view, err := aipapi.ProjectItemsToLegacyView(retained, envelopeTarget(false))
		require.NoError(t, err)
		require.Equal(t, "agent", *view.Messages[0].Name)
		require.Equal(t, "private", view.Messages[0].Metadata["trace"])
	}
}

func TestMessageEnvelopeCloneOwnsDescriptors(t *testing.T) {
	messages := []aipapi.Message{{Role: aipapi.RoleAssistant, Name: new("agent"), Metadata: map[string]string{"trace": "private"}, Parts: []aipapi.Part{
		aipapi.TextPart("before"), {Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "tool", Content: []byte(`{}`)}, aipapi.TextPart("after"),
	}}}
	ordered := envelopeCall(t, nil, messages)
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
	messages := []aipapi.Message{
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
			aipapi.TextPart("before a"), {Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "tool", Content: []byte(`{}`)}, aipapi.TextPart("after a"),
		}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
			aipapi.TextPart("before b"), {Kind: aipapi.PartJSON, ToolCallID: "b", ToolName: "tool", Content: []byte(`{}`)}, aipapi.TextPart("after b"),
		}},
	}
	ordered := envelopeCall(t, nil, messages)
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
	out, err := aipapi.ProjectItemsToLegacyView(call, envelopeTarget(false))
	require.NoError(t, err)
	require.Len(t, out.Instructions, 1, "unknown provenance retains current leading-directive interpretation")
	require.Len(t, out.Messages, 2)
}

func TestMessageEnvelopeSurvivesItemIDChanges(t *testing.T) {
	instructions := []aipapi.Message{{Role: aipapi.RoleDeveloper, Name: new("guide"), Metadata: map[string]string{"origin": "request"}, Parts: []aipapi.Part{aipapi.TextPart("request")}}}
	messages := []aipapi.Message{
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
	}
	ordered := envelopeCall(t, instructions, messages)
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
			out, err := aipapi.ProjectItemsToLegacyView(inline, envelopeTarget(false))
			require.NoError(t, err)
			require.Equal(t, instructions, out.Instructions)
			require.Equal(t, messages, out.Messages)
		})
	}
}

func TestMessageEnvelopeIndexCorruptionIsRejected(t *testing.T) {
	messages := []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
		aipapi.TextPart("before"), {Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "tool", Content: []byte(`{}`)}, aipapi.TextPart("after"),
	}}}
	ordered := envelopeCall(t, nil, messages)
	ordered.Items[1].MessageEnvelope.Index++
	out, err := aipapi.ProjectItemsToLegacyView(ordered, envelopeTarget(false))
	require.Error(t, err, "non-contiguous group fragments must be refused")
	require.Empty(t, out.Instructions)
	require.Empty(t, out.Messages)
}

func TestMessageEnvelopeIndependentConversionsCannotSplice(t *testing.T) {
	instructions := []aipapi.Message{{Role: aipapi.RoleDeveloper, Parts: []aipapi.Part{aipapi.TextPart("guide")}}}
	messages := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("question")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
			aipapi.TextPart("before a"), {Kind: aipapi.PartJSON, ToolCallID: "call-a", ToolName: "tool", Content: []byte(`{}`)}, aipapi.TextPart("after a"),
		}},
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
			first := envelopeCall(t, instructions, messages)
			otherMessages := []aipapi.Message{
				messages[0],
				{Role: aipapi.RoleAssistant, Parts: append([]aipapi.Part(nil), messages[1].Parts...)},
			}
			otherMessages[1].Parts[tc.part] = tc.value
			second := envelopeCall(t, instructions, otherMessages)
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
	messages := []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
		aipapi.TextPart("before"), {Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "tool", Content: []byte(`{}`)}, aipapi.TextPart("after"),
	}}}
	for _, spilled := range []bool{false, true} {
		t.Run(map[bool]string{false: "inline", true: "spilled"}[spilled], func(t *testing.T) {
			first := envelopeCall(t, nil, messages)
			blobSource := &testBlobSource{blobString: "before"}
			otherMessages := []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: append([]aipapi.Part(nil), messages[0].Parts...)}}
			if spilled {
				otherMessages[0].Parts[0] = aipapi.Part{Kind: aipapi.PartText, TextBlob: contentBlob(t, blobSource)}
			}
			second := envelopeCall(t, nil, otherMessages)
			require.Zero(t, blobSource.opens, "envelope integrity must not open blob sources")
			firstSum, ok := canonicaljson.SumCall(&first, false)
			require.True(t, ok)
			secondSum, ok := canonicaljson.SumCall(&second, false)
			require.True(t, ok)
			require.Equal(t, firstSum, secondSum, "independent logical conversions must stay fingerprint-equal")
			first.Items[1] = second.Items[1]
			out, err := aipapi.ProjectItemsToLegacyView(first, envelopeTarget(false))
			require.NoError(t, err, "same-content substitutions are harmless")
			require.Equal(t, messages, out.Messages)
			require.Empty(t, out.Instructions)
		})
	}
}

func TestMessageEnvelopeIncompleteGroupRefused(t *testing.T) {
	messages := []aipapi.Message{
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
			aipapi.TextPart("before"), {Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "tool", Content: []byte(`{}`)}, aipapi.TextPart("after"),
		}},
	}
	ordered := envelopeCall(t, nil, messages)
	for _, keep := range [][]aipapi.Item{ordered.Items[1:], ordered.Items[:2], {ordered.Items[0], ordered.Items[2]}} {
		broken := ordered
		broken.Items = keep
		out, err := aipapi.ProjectItemsToLegacyView(broken, envelopeTarget(false))
		require.Error(t, err, "missing fragments must not become fabricated messages")
		require.Empty(t, out.Messages)
	}
}
