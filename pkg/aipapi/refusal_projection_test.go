package aipapi_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestAssistantRefusalProjectionUsesTheRichContentFormLosslessly(t *testing.T) {
	t.Parallel()
	const refusal = "  declined\n"
	items := []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartRefusal, Refusal: refusal}},
	}}
	target := aipapi.LegacyProjectionTargetFromCaps(aipapi.NewBackendCaps(aipapi.CapabilityAssistantRefusal), aipapi.ReasoningReplaySupport{})
	view, err := aipapi.ProjectItemsToLegacyView(aipapi.Call{Items: items}, target)
	require.NoError(t, err)
	require.Equal(t, []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartRefusal, Text: refusal}}}}, view.Messages)
	replayed, _, err := aipapi.ProjectLegacyToOrderedItems(aipapi.Call{Messages: view.Messages}, aipapi.DefaultOrderedItemProjectionTarget())
	require.NoError(t, err)
	require.Equal(t, items[0].Content, replayed[0].Content)

	view.Messages[0].Parts[0].ChatRefusalContent = aipapi.ChatRefusalContentNull
	_, _, err = aipapi.ProjectLegacyToOrderedItems(aipapi.Call{Messages: view.Messages}, aipapi.DefaultOrderedItemProjectionTarget())
	require.ErrorContains(t, err, "top-level assistant refusal requires Chat wire support")
}
