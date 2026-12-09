package runtime

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func spilledInstructionCalls(t *testing.T) []aipapi.Call {
	t.Helper()
	text := strings.Repeat("instruction\r\n<é>", spill.Threshold)
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	source, err := session.Store(strings.NewReader(text), int64(len(text)))
	require.NoError(t, err)
	blob, err := aipapi.NewContentBlob(source)
	require.NoError(t, err)
	message := aipapi.Message{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: blob}}}
	item := aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}
	return []aipapi.Call{{Instructions: []aipapi.Message{message}, Messages: []aipapi.Message{message}}, {Items: []aipapi.Item{item}}}
}

func TestOmitClientSystemPrompt_MaterializedContent(t *testing.T) {
	for _, client := range spilledInstructionCalls(t) {
		e := Executor{}
		e.Backends = map[string]execbackend.Backend{"agent": {OmitClientSystemPrompt: true}}
		captured := clientSystemPromptFrom(e.captureClientSystemPrompt(t.Context(), &client))
		attempt, err := aipapi.MaterializeBlobs(client)
		require.NoError(t, err)
		require.True(t, omitClientSystemPrompt(&attempt, captured))
		require.Empty(t, attempt.Instructions)
		require.Empty(t, attempt.Messages)
		require.Empty(t, attempt.Items)

		attempt, err = aipapi.MaterializeBlobs(client)
		require.NoError(t, err)
		if len(attempt.Items) != 0 {
			attempt.Items = append(attempt.Items, attempt.Items[0])
		} else {
			attempt.Instructions = append(attempt.Instructions, attempt.Instructions[0])
			attempt.Messages[0].Metadata = map[string]string{"proxy": "owned"}
		}
		want := aipapi.CloneCall(attempt)
		require.False(t, omitClientSystemPrompt(&attempt, captured))
		require.True(t, reflect.DeepEqual(want, attempt))
	}
}

func TestSystemPromptDigest_SpillMatchesInline(t *testing.T) {
	key := seamTestKey()
	for _, call := range spilledInstructionCalls(t) {
		inline, err := aipapi.MaterializeBlobs(call)
		require.NoError(t, err)
		var want [32]byte
		if len(inline.Items) != 0 {
			// Item authority uses the ordered frame: fixed-width effective
			// position plus the item's keyed semantic leaf.
			mac := hmac.New(sha256.New, key[:])
			mac.Write(systemPromptOrderedDigestDomain)
			leaf, ok := itemSemanticLeaf(inline.Items[0], key)
			require.True(t, ok)
			var record [systemPromptOrderedDigestRecordWidth]byte
			binary.BigEndian.PutUint64(record[:8], 0)
			copy(record[8:], leaf[:])
			mac.Write(record[:])
			mac.Sum(want[:0])
		} else {
			mac := hmac.New(sha256.New, key[:])
			mac.Write(systemPromptDigestDomain)
			write := func(region byte, position uint64, v any) {
				raw, err := json.Marshal(v)
				require.NoError(t, err)
				var prefix [9]byte
				prefix[0] = region
				binary.BigEndian.PutUint64(prefix[1:], position)
				mac.Write(prefix[:])
				mac.Write(raw)
				mac.Write([]byte{systemPromptDigestRecordTerminator})
			}
			write(0, 0, inline.Instructions[0])
			write(1, 1, inline.Messages[0])
			mac.Sum(want[:0])
		}
		inlineDigest, ok := systemPromptDigest(inline, nil, key)
		require.True(t, ok)
		require.Equal(t, want, inlineDigest)
		got, ok := systemPromptDigest(call, nil, seamTestKey())
		require.True(t, ok)
		require.Equal(t, want, got)
	}
}
