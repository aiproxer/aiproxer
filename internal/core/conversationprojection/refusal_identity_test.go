package conversationprojection

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestRefusalIdentityKeepsTopLevelChatPlacement(t *testing.T) {
	t.Parallel()
	part := aipapi.Part{Kind: aipapi.PartRefusal, Text: "declined"}
	message := aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{part}}
	content, err := AtomOfMessage(message)
	require.NoError(t, err)
	rich, err := AtomOfItem(aipapi.Item{
		Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartRefusal, Refusal: "declined"}},
	})
	require.NoError(t, err)
	require.Equal(t, content, rich)

	message.Parts[0].ChatRefusalContent = aipapi.ChatRefusalContentNull
	top, err := AtomOfMessage(message)
	require.NoError(t, err)
	contentID, err := HashAtom(content)
	require.NoError(t, err)
	topID, err := HashAtom(top)
	require.NoError(t, err)
	require.NotEqual(t, contentID, topID)
}
