package aipapi_test

import (
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func anyRoleCallItem(id string) aipapi.Part {
	return aipapi.Part{Kind: aipapi.PartJSON, ToolCallID: id, ToolName: "weather", Content: json.RawMessage(`{"city":"SF"}`)}
}

// A tool result in a user message splits into a real ToolResultItem instead of
// the former text-only content part, which dropped the correlation ID and
// name and left the Anthropic/Gemini legacy backends unable to encode it.
func TestProjectLegacyToOrderedItems_splitsUserRoleToolResultRoundTrip(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{anyRoleCallItem("call_1")}},
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{
			aipapi.TextPart("before"),
			{Kind: aipapi.PartToolResult, ToolCallID: "call_1", ToolName: "weather", Text: "72F"},
			aipapi.TextPart("after"),
		}},
	}}
	items, _, err := aipapi.ProjectLegacyToOrderedItems(call, aipapi.DefaultOrderedItemProjectionTarget())
	require.NoError(t, err)
	require.Len(t, items, 5)
	require.Equal(t, aipapi.ItemKindMessage, items[2].Kind)
	require.Equal(t, aipapi.RoleUser, items[2].Role)
	require.Equal(t, []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "before"}}, items[2].Content)
	require.Equal(t, aipapi.ItemKindToolResult, items[3].Kind)
	require.Equal(t, aipapi.ToolResultItem{CallID: "call_1", Name: "weather", Output: "72F"}, *items[3].ToolResult)
	require.Equal(t, aipapi.ItemKindMessage, items[4].Kind)
	require.Equal(t, []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "after"}}, items[4].Content)
	require.NoError(t, (aipapi.Call{Items: items}).Validate())

	view, err := aipapi.ProjectItemsToLegacyView(aipapi.Call{Items: items}, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
	require.NoError(t, err)
	require.Len(t, view.Messages, 5)
	require.Equal(t, aipapi.RoleTool, view.Messages[3].Role)
	require.Equal(t, []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "call_1", ToolName: "weather", Text: "72F"}}, view.Messages[3].Parts)
}

func TestProjectLegacyToOrderedItems_splitsStructuredAndCustomUserRoleToolResults(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		content json.RawMessage
		want    string
	}{
		{name: "object", content: json.RawMessage(`{"ok":true,"error":null}`), want: `{"ok":true,"error":null}`},
		{name: "json string", content: json.RawMessage(`"contents"`), want: `"contents"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := aipapi.Call{Messages: []aipapi.Message{
				{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{anyRoleCallItem("call_1")}},
				{Role: aipapi.RoleUser, Parts: []aipapi.Part{
					{Kind: aipapi.PartToolResult, ToolCallID: "call_1", ToolName: "weather", Content: tc.content},
				}},
			}}
			items, _, err := aipapi.ProjectLegacyToOrderedItems(call, aipapi.DefaultOrderedItemProjectionTarget())
			require.NoError(t, err)
			require.Len(t, items, 2)
			require.Equal(t, aipapi.ItemKindToolResult, items[1].Kind)
			require.Equal(t, tc.want, items[1].ToolResult.Output)
			require.NoError(t, (aipapi.Call{Items: items}).Validate())
		})
	}

	t.Run("blob borrows structured raw", func(t *testing.T) {
		t.Parallel()
		blob := contentBlob(t, blobString(`{"ok":true}`))
		call := aipapi.Call{Messages: []aipapi.Message{
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{anyRoleCallItem("call_1")}},
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{
				{Kind: aipapi.PartToolResult, ToolCallID: "call_1", ToolName: "weather", ContentBlob: blob},
			}},
		}}
		items, _, err := aipapi.ProjectLegacyToOrderedItems(call, aipapi.DefaultOrderedItemProjectionTarget())
		require.NoError(t, err)
		require.Len(t, items, 2)
		require.Same(t, blob, items[1].ToolResult.OutputBlob)
		require.Empty(t, items[1].ToolResult.Output)
		require.NoError(t, (aipapi.Call{Items: items}).Validate())
	})

	t.Run("blob read failure keeps field", func(t *testing.T) {
		t.Parallel()
		source := &testBlobSource{blobString: blobString(`{"ok":true}`), open: func() (io.ReadCloser, error) {
			return nil, errors.New("private path")
		}}
		call := aipapi.Call{Messages: []aipapi.Message{
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{anyRoleCallItem("call_1")}},
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{
				aipapi.TextPart("before"),
				{Kind: aipapi.PartToolResult, ToolCallID: "call_1", ContentBlob: contentBlob(t, source)},
			}},
		}}
		items, _, err := aipapi.ProjectLegacyToOrderedItems(call, aipapi.DefaultOrderedItemProjectionTarget())
		require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
		require.Equal(t, "Messages[1].Parts[1]: Part.Content: "+aipapi.ErrContentBlobRead.Error(), err.Error())
		require.Nil(t, items)
	})

	t.Run("custom", func(t *testing.T) {
		t.Parallel()
		call := aipapi.Call{Messages: []aipapi.Message{
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{
				Kind: aipapi.PartJSON, CustomTool: true, ProviderToolItemID: "prov-1",
				ToolCallID: "call_1", ToolName: "weather", Content: json.RawMessage(`"arg"`),
			}}},
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{{
				Kind: aipapi.PartToolResult, CustomTool: true, ProviderToolItemID: "prov-1",
				ToolCallID: "call_1", ToolName: "weather", Content: json.RawMessage(`"freeform"`),
			}}},
		}}
		items, _, err := aipapi.ProjectLegacyToOrderedItems(call, aipapi.DefaultOrderedItemProjectionTarget())
		require.NoError(t, err)
		require.Len(t, items, 2)
		require.Equal(t, aipapi.ItemKindToolResult, items[1].Kind)
		require.Equal(t, "call_1", items[1].ToolResult.CallID)
		require.Equal(t, "weather", items[1].ToolResult.Name)
		require.Equal(t, "prov-1", items[1].ToolResult.ProviderItemID)
		require.Equal(t, json.RawMessage(`"freeform"`), items[1].ToolResult.CustomOutput)
		require.NoError(t, (aipapi.Call{Items: items}).Validate())

		view, err := aipapi.ProjectItemsToLegacyView(aipapi.Call{Items: items}, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
		require.NoError(t, err)
		require.Len(t, view.Messages, 2)
		require.Equal(t, aipapi.RoleTool, view.Messages[1].Role)
		part := view.Messages[1].Parts[0]
		require.True(t, part.CustomTool)
		require.Equal(t, "prov-1", part.ProviderToolItemID)
		require.Equal(t, "call_1", part.ToolCallID)
		require.Equal(t, json.RawMessage(`"freeform"`), part.Content)
	})
}

// Anthropic decode leaves Text empty for absent, null, or non-text tool
// content. The former text-only content part was invalid (tool_result parts
// require non-empty Text); a ToolResultItem with empty output validates.
func TestProjectLegacyToOrderedItems_emptyUserRoleToolResultValidates(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{anyRoleCallItem("call_1")}},
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{
			{Kind: aipapi.PartToolResult, ToolCallID: "call_1", Text: ""},
		}},
	}}
	items, _, err := aipapi.ProjectLegacyToOrderedItems(call, aipapi.DefaultOrderedItemProjectionTarget())
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.Equal(t, aipapi.ItemKindToolResult, items[1].Kind)
	require.Equal(t, aipapi.ToolResultItem{CallID: "call_1"}, *items[1].ToolResult)
	require.NoError(t, (aipapi.Call{Items: items}).Validate())

	view, err := aipapi.ProjectItemsToLegacyView(aipapi.Call{Items: items}, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
	require.NoError(t, err)
	require.Len(t, view.Messages, 2)
	require.Equal(t, []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "call_1"}}, view.Messages[1].Parts)
}

// Candidate adaptation marks the expansion with the original user envelope;
// the marked items must validate and restore the original user messages.
func TestCandidateProjectionUserRoleToolResultEnvelopeRoundTrip(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
			{Kind: aipapi.PartJSON, ToolCallID: "a", ToolName: "first", Content: json.RawMessage(`{}`)},
			{Kind: aipapi.PartJSON, ToolCallID: "b", ToolName: "second", Content: json.RawMessage(`[]`)},
		}},
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{
			{Kind: aipapi.PartToolResult, ToolCallID: "a", ToolName: "first", Text: "one"},
			aipapi.TextPart("mid"),
		}},
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{
			aipapi.TextPart("before"),
			{Kind: aipapi.PartToolResult, ToolCallID: "b", ToolName: "second", Text: "two"},
		}},
	}}
	orderedTarget := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{})
	ordered, positions, err := aipapi.AdaptCallForCandidateWithPositions(call, orderedTarget)
	require.NoError(t, err)
	require.Nil(t, positions, "expanded messages have no one-to-one occurrence proof")
	require.NoError(t, ordered.Validate())
	var results []*aipapi.ToolResultItem
	for _, item := range ordered.Items {
		if item.Kind == aipapi.ItemKindToolResult {
			results = append(results, item.ToolResult)
			require.NotNil(t, item.MessageEnvelope)
			require.Equal(t, aipapi.RoleUser, item.MessageEnvelope.Role)
		}
	}
	require.Len(t, results, 2)
	require.Equal(t, "a", results[0].CallID)
	require.Equal(t, "one", results[0].Output)
	require.Equal(t, "b", results[1].CallID)
	require.Equal(t, "two", results[1].Output)

	legacyTarget := aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{})
	back, err := aipapi.AdaptCallForCandidate(ordered, legacyTarget)
	require.NoError(t, err)
	require.Equal(t, call.Messages, back.Messages)
	require.Empty(t, back.Instructions)
}

func TestMessageEnvelopeToolResultRejectsNonCanonicalRole(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage,
		Role: aipapi.RoleAssistant,
		ToolCall: &aipapi.ToolCallItem{
			CallID: "a", Name: "first", Arguments: `{}`,
		},
	}, {
		Kind:       aipapi.ItemKindToolResult,
		ToolResult: &aipapi.ToolResultItem{CallID: "a", Name: "first", Output: "one"},
		MessageEnvelope: &aipapi.MessageEnvelope{
			GroupID: "group-1", Index: 0, Count: 1,
			Origin: aipapi.MessageOriginMessages, Role: "bogus-role",
		},
	}}}
	// Tool-result fragments may carry any canonical role (legacy projection
	// splits tool results in messages of every role); bogus and empty roles
	// stay rejected.
	require.ErrorContains(t, call.Validate(), "tool result requires original message with canonical role")

	call.Items[1].MessageEnvelope.Role = ""
	require.ErrorContains(t, call.Validate(), "tool result requires original message with canonical role")
}

// Assistant messages carrying tool-result parts (invalid-wire shapes that
// legacy validation accepts) split into correlated ToolResultItems like
// PartJSON tool calls, preserving correlation instead of degrading the part
// to a text-only content part.
func TestProjectLegacyToOrderedItems_splitsAssistantRoleToolResult(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{anyRoleCallItem("call_1")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
			aipapi.TextPart("before"),
			{Kind: aipapi.PartToolResult, ToolCallID: "call_1", ToolName: "weather", Text: "72F"},
			aipapi.TextPart("after"),
		}},
	}}
	items, _, err := aipapi.ProjectLegacyToOrderedItems(call, aipapi.DefaultOrderedItemProjectionTarget())
	require.NoError(t, err)
	require.Len(t, items, 4)
	require.Equal(t, aipapi.ItemKindToolCall, items[0].Kind)
	require.Equal(t, aipapi.ItemKindMessage, items[1].Kind)
	require.Equal(t, aipapi.RoleAssistant, items[1].Role)
	require.Equal(t, []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "before"}}, items[1].Content)
	require.Equal(t, aipapi.ItemKindToolResult, items[2].Kind)
	require.Equal(t, aipapi.ToolResultItem{CallID: "call_1", Name: "weather", Output: "72F"}, *items[2].ToolResult)
	require.Equal(t, aipapi.ItemKindMessage, items[3].Kind)
	require.Equal(t, []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "after"}}, items[3].Content)
	require.NoError(t, (aipapi.Call{Items: items}).Validate())
}

// System/developer messages split tool results likewise. The enveloped
// candidate-adaptation path stamps one shared GroupID with the original
// role on every fragment, and reverse projection restores the original
// messages exactly.
func TestCandidateProjectionAssistantAndSystemRoleToolResultEnvelopeRoundTrip(t *testing.T) {
	t.Parallel()

	for _, role := range []aipapi.Role{aipapi.RoleAssistant, aipapi.RoleSystem, aipapi.RoleDeveloper} {
		call := aipapi.Call{Messages: []aipapi.Message{
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{anyRoleCallItem("call_1")}},
			{Role: role, Parts: []aipapi.Part{
				aipapi.TextPart("before"),
				{Kind: aipapi.PartToolResult, ToolCallID: "call_1", ToolName: "weather", Text: "72F"},
				aipapi.TextPart("after"),
			}},
		}}
		orderedTarget := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{})
		ordered, positions, err := aipapi.AdaptCallForCandidateWithPositions(call, orderedTarget)
		require.NoError(t, err, "role %s", role)
		require.Nil(t, positions, "role %s", role)
		require.NoError(t, ordered.Validate(), "role %s", role)
		require.Len(t, ordered.Items, 4, "role %s", role)

		group := ordered.Items[1:]
		for _, item := range group {
			require.NotNil(t, item.MessageEnvelope, "role %s", role)
			require.Equal(t, group[0].MessageEnvelope.GroupID, item.MessageEnvelope.GroupID, "role %s", role)
			require.Equal(t, role, item.MessageEnvelope.Role, "role %s", role)
			require.Equal(t, 3, item.MessageEnvelope.Count, "role %s", role)
		}
		require.Equal(t, aipapi.ItemKindToolResult, ordered.Items[2].Kind)
		require.Equal(t, "call_1", ordered.Items[2].ToolResult.CallID)

		legacyTarget := aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{})
		back, err := aipapi.AdaptCallForCandidate(ordered, legacyTarget)
		require.NoError(t, err, "role %s", role)
		require.Equal(t, call.Messages, back.Messages, "role %s: enveloped round-trip must restore originals exactly", role)
		require.Empty(t, back.Instructions)
	}
}

// Segment-relative error fields: a blob read failure on a tool-result part
// after split points must name the true source part index, in the assistant
// PartJSON flush path and the new assistant tool-result path alike.
func TestProjectLegacyToOrderedItems_blobFailureAfterSplitNamesSourceIndex(t *testing.T) {
	t.Parallel()

	source := &testBlobSource{blobString: blobString(`{"ok":true}`), open: func() (io.ReadCloser, error) {
		return nil, errors.New("private path")
	}}
	call := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
			aipapi.TextPart("before"), // Parts[0], flushed at the tool call
			anyRoleCallItem("call_1"), // Parts[1], split point
			{Kind: aipapi.PartToolResult, ToolCallID: "call_1", ContentBlob: contentBlob(t, source)}, // Parts[2]
		}},
	}}
	items, _, err := aipapi.ProjectLegacyToOrderedItems(call, aipapi.DefaultOrderedItemProjectionTarget())
	require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
	require.Equal(t, "Messages[1].Parts[2]: Part.Content: "+aipapi.ErrContentBlobRead.Error(), err.Error())
	require.Nil(t, items)
}

// The instructions region does not split: a raw tool-result blob there
// stays a projection error naming its true source index.
func TestProjectLegacyToOrderedItems_instructionToolResultBlobNamesSourceIndex(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{
			aipapi.TextPart("before"),
			{Kind: aipapi.PartToolResult, ToolCallID: "call_1", ContentBlob: contentBlob(t, blobString(`"raw"`))},
		}}},
		Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}}},
	}
	items, _, err := aipapi.ProjectLegacyToOrderedItems(call, aipapi.DefaultOrderedItemProjectionTarget())
	require.Nil(t, items)
	var projErr *aipapi.ProjectionError
	require.ErrorAs(t, err, &projErr)
	require.Equal(t, aipapi.ProjectionReasonUnsupportedContent, projErr.Reason)
	require.Equal(t, "Instructions[0].Parts[1]", projErr.Field)
}
