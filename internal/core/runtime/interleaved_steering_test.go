package runtime

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestProviderInstructionsChanged_ItemInstructionEnvelope(t *testing.T) {
	t.Parallel()
	before := instructionCall("first", "hello")
	before.Items = aipapi.NormalizedItems(aipapi.Call{Messages: append([]aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("in-input directive")}}}, before.Messages...)})
	before.Messages = nil
	after := aipapi.CloneCall(before)
	after.Instructions[0].Parts[0].Text = "other"
	require.Len(t, providerInstructions(before), 2)
	require.True(t, providerInstructionsChanged(before, nil, conversationprojection.Snapshot{}, after, nil, conversationprojection.Snapshot{}))
	key := seamTestKey()
	first, ok := digestWithoutProjectionEvidence(before, key)
	require.True(t, ok)
	second, ok := digestWithoutProjectionEvidence(after, key)
	require.True(t, ok)
	require.NotEqual(t, first, second, "digest must include the explicit instruction envelope")
	grown := aipapi.CloneCall(before)
	grown.Items = append(grown.Items, aipapi.Item{Kind: aipapi.ItemKindMessage, ID: "u2", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "more"}}})
	third, ok := digestWithoutProjectionEvidence(grown, key)
	require.True(t, ok)
	require.Equal(t, first, third, "ordinary history growth must not change instruction identity")
	reused, ok := systemPromptDigestReusing(before, nil, key, odiSeamLeaves(before, key))
	require.True(t, ok)
	require.Equal(t, first, reused, "seam leaves are indexed after the normalized instruction envelope")
}
