package aipapi_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func orderedRefusal(t *testing.T, form string) aipapi.ContentPart {
	t.Helper()
	var part aipapi.ContentPart
	require.NoError(t, json.Unmarshal([]byte(`{"kind":"refusal","refusal":"  declined\n","chat_refusal_content":"`+form+`"}`), &part))
	return part
}

func TestAssistantRefusalProjectionUsesTheRichContentFormLosslessly(t *testing.T) {
	target := aipapi.LegacyProjectionTargetFromCaps(aipapi.NewBackendCaps(aipapi.CapabilityAssistantRefusal), aipapi.ReasoningReplaySupport{})
	for _, form := range []string{"", "omitted", "null", "text", "array"} {
		t.Run(form, func(t *testing.T) {
			part := orderedRefusal(t, form)
			content := []aipapi.ContentPart{part}
			if form == "text" || form == "array" {
				content = append([]aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: " \n "}}, content...)
			}
			call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: content}}}
			require.NoError(t, call.Validate())
			view, err := aipapi.ProjectItemsToLegacyView(call, target)
			require.NoError(t, err)
			want := aipapi.Part{Kind: aipapi.PartRefusal, Text: "  declined\n", ChatRefusalContent: aipapi.ChatRefusalContent(form)}
			require.Equal(t, want, view.Messages[0].Parts[len(content)-1])
			replayed, _, err := aipapi.ProjectLegacyToOrderedItems(aipapi.Call{Messages: view.Messages}, aipapi.DefaultOrderedItemProjectionTarget())
			require.NoError(t, err)
			require.Equal(t, content, replayed[0].Content)
			require.Equal(t, content, aipapi.NormalizedItems(aipapi.Call{Messages: view.Messages})[0].Content)
			require.Equal(t, form != "", slices.Contains(aipapi.RequiredCapabilities(call), aipapi.CapabilityAssistantRefusal))
		})
	}
}

func TestRefusalProjectionRejectsUnrepresentableShapesWithoutPartialOutput(t *testing.T) {
	top := func(form string) aipapi.ContentPart { return orderedRefusal(t, form) }
	text := aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "must not disappear"}
	native := top("")
	for _, tc := range []struct {
		name  string
		role  aipapi.Role
		parts []aipapi.ContentPart
		caps  aipapi.BackendCaps
	}{
		{"incapable", aipapi.RoleAssistant, []aipapi.ContentPart{top("null")}, nil},
		{"wrong role", aipapi.RoleUser, []aipapi.ContentPart{top("null")}, aipapi.NewBackendCaps(aipapi.CapabilityAssistantRefusal)},
		{"mixed content", aipapi.RoleAssistant, []aipapi.ContentPart{text, native}, aipapi.NewBackendCaps(aipapi.CapabilityAssistantRefusal)},
		{"duplicate content", aipapi.RoleAssistant, []aipapi.ContentPart{native, native}, aipapi.NewBackendCaps(aipapi.CapabilityAssistantRefusal)},
		{"duplicate top", aipapi.RoleAssistant, []aipapi.ContentPart{top("null"), top("null")}, aipapi.NewBackendCaps(aipapi.CapabilityAssistantRefusal)},
		{"null with text", aipapi.RoleAssistant, []aipapi.ContentPart{text, top("null")}, aipapi.NewBackendCaps(aipapi.CapabilityAssistantRefusal)},
		{"omitted with text", aipapi.RoleAssistant, []aipapi.ContentPart{text, top("omitted")}, aipapi.NewBackendCaps(aipapi.CapabilityAssistantRefusal)},
		{"text would merge", aipapi.RoleAssistant, []aipapi.ContentPart{text, text, top("text")}, aipapi.NewBackendCaps(aipapi.CapabilityAssistantRefusal)},
		{"empty array", aipapi.RoleAssistant, []aipapi.ContentPart{top("array")}, aipapi.NewBackendCaps(aipapi.CapabilityAssistantRefusal)},
		{"text with content refusal", aipapi.RoleAssistant, []aipapi.ContentPart{native, top("text")}, aipapi.NewBackendCaps(aipapi.CapabilityAssistantRefusal)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := aipapi.Call{Items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "valid prefix"}}},
				{Kind: aipapi.ItemKindMessage, Role: tc.role, Content: tc.parts},
			}}
			view, err := aipapi.ProjectItemsToLegacyView(call, aipapi.DefaultLegacyProjectionTarget(tc.caps, aipapi.ReasoningReplaySupport{}))
			var pe *aipapi.ProjectionError
			require.ErrorAs(t, err, &pe)
			require.Equal(t, aipapi.ProjectionReasonRefusal, pe.Reason)
			require.Empty(t, view.Messages)
			require.Empty(t, view.Instructions)
		})
	}
}

func TestRefusalProjectionValidatesTheRestoredMessageEnvelope(t *testing.T) {
	legacy := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
		{Kind: aipapi.PartRefusal, Text: "no", ChatRefusalContent: aipapi.ChatRefusalContentNull},
		{Kind: aipapi.PartJSON, ToolCallID: "c1", ToolName: "f", Content: []byte(`{}`)},
	}}}}
	ordered, err := aipapi.AdaptCallForCandidate(legacy, aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{}))
	require.NoError(t, err)
	require.Len(t, ordered.Items, 2)
	companion := &ordered.Items[1]
	companion.Kind, companion.Role, companion.ToolCall = aipapi.ItemKindMessage, aipapi.RoleAssistant, nil
	for _, replacement := range []aipapi.ContentPart{
		{Kind: aipapi.ContentPartText, Text: "must not disappear"},
		orderedRefusal(t, "null"),
	} {
		companion.Content = []aipapi.ContentPart{replacement}
		require.NoError(t, ordered.Validate(), "group provenance is not a content shape validator")
		view, err := aipapi.ProjectItemsToLegacyView(ordered, aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityAssistantRefusal), aipapi.ReasoningReplaySupport{}))
		var pe *aipapi.ProjectionError
		require.ErrorAs(t, err, &pe)
		require.Equal(t, aipapi.ProjectionReasonRefusal, pe.Reason)
		require.Empty(t, view.Messages)
	}
}

func TestRefusalFormValidationAndIdentity(t *testing.T) {
	callWith := func(part aipapi.ContentPart) aipapi.Call {
		return aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{part}}}}
	}
	for _, raw := range []string{
		`{"kind":"refusal","refusal":"no","chat_refusal_content":"unknown"}`,
		`{"kind":"text","text":"not refusal","chat_refusal_content":"null"}`,
	} {
		var part aipapi.ContentPart
		require.NoError(t, json.Unmarshal([]byte(raw), &part))
		var ve *aipapi.ValidationError
		require.ErrorAs(t, callWith(part).Validate(), &ve)
	}
	part := orderedRefusal(t, "null")
	call := callWith(part)
	base := callWith(orderedRefusal(t, ""))
	baseSum, ok := canonicaljson.SumCall(&base, false)
	require.True(t, ok)
	sum, ok := canonicaljson.SumCall(&call, false)
	require.True(t, ok)
	require.NotEqual(t, baseSum, sum, "canonical identity must not erase form")
	clone := aipapi.CloneCall(call)
	wire, err := json.Marshal(clone.Items[0].Content[0])
	require.NoError(t, err)
	require.Contains(t, string(wire), `"chat_refusal_content":"null"`)
	require.Equal(t, len("null"), call.Items[0].PayloadBytes()-base.Items[0].PayloadBytes())
}

func TestEmptyRefusalSurvivesBlobMaterializationAndReverse(t *testing.T) {
	for _, form := range []string{"", "null"} {
		t.Run(form, func(t *testing.T) {
			part := orderedRefusal(t, form)
			part.Refusal = ""
			part.RefusalBlob = contentBlob(t, blobString(""))
			call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{part}}}}
			require.NoError(t, call.Validate())
			inline, err := aipapi.MaterializeBlobs(aipapi.CloneCall(call))
			require.NoError(t, err)
			view, err := aipapi.ProjectItemsToLegacyView(inline, aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityAssistantRefusal), aipapi.ReasoningReplaySupport{}))
			require.NoError(t, err)
			require.Equal(t, []aipapi.Part{{Kind: aipapi.PartRefusal, ChatRefusalContent: aipapi.ChatRefusalContent(form)}}, view.Messages[0].Parts)
			replayed, _, err := aipapi.ProjectLegacyToOrderedItems(aipapi.Call{Messages: view.Messages}, aipapi.DefaultOrderedItemProjectionTarget())
			require.NoError(t, err)
			require.Equal(t, inline.Items[0].Content, replayed[0].Content)
		})
	}
}
