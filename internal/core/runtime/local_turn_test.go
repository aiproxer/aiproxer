package runtime

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestLocalTurn_ItemInstructionEnvelopeMessageIndexes(t *testing.T) {
	t.Parallel()
	call := instructionCall("directive", "hello")
	call.Items = aipapi.NormalizedItems(aipapi.Call{Messages: call.Messages})
	call.Messages = nil
	require.Equal(t, 2, normalizedMessageCount(call))
	instructionID, err := conversationprojection.MessageIdentityOf(call.Instructions[0])
	require.NoError(t, err)
	userID, err := conversationprojection.ItemIdentityOf(call.Items[0])
	require.NoError(t, err)
	for idx, want := range []conversationprojection.MessageIdentity{instructionID, userID} {
		got, err := messageIdentityAt(call, idx)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	_, err = messageIdentityAt(call, -1)
	require.Error(t, err)
	_, err = messageIdentityAt(call, 2)
	require.Error(t, err)
}
