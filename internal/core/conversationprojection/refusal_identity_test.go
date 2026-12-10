package conversationprojection

import (
	"encoding/json"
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
	var ordered aipapi.ContentPart
	require.NoError(t, json.Unmarshal([]byte(`{"kind":"refusal","refusal":"declined","chat_refusal_content":"null"}`), &ordered))
	orderedAtom, err := AtomOfItem(aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{ordered}})
	require.NoError(t, err)
	orderedID, err := HashAtom(orderedAtom)
	require.NoError(t, err)
	require.Equal(t, topID, orderedID, "ordered and legacy refusal atoms must agree on form")
}
