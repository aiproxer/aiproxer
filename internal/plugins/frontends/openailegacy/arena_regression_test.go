package openailegacy

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/stretchr/testify/require"
)

// Regression probes for the per-request chatFieldArena (PR #3020):
// decoded parts must never alias arena backing, so reusing the arena
// for a later message/content array (mark/restore) must not corrupt
// parts decoded earlier.
func TestArenaReuseDoesNotCorruptEarlierParts(t *testing.T) {
	t.Parallel()
	content := func(prefix string, n int) string {
		var b strings.Builder
		b.WriteByte('[')
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"type":"text","text":"%s-%d"}`, prefix, i)
		}
		b.WriteByte(']')
		return b.String()
	}

	arena := &chatFieldArena{}
	first, err := parseChatContentArena(jsoncodec.RawMessage(content("first", 64)), arena)
	require.NoError(t, err)
	require.Len(t, first, 64)

	// Second decode reuses (and grows beyond) the same arena backing.
	second, err := parseChatContentArena(jsoncodec.RawMessage(content("second", 96)), arena)
	require.NoError(t, err)
	require.Len(t, second, 96)

	for i, part := range first {
		require.Equal(t, fmt.Sprintf("first-%d", i), part.Text, "first[%d] corrupted by arena reuse", i)
	}
	for i, part := range second {
		require.Equal(t, fmt.Sprintf("second-%d", i), part.Text, "second[%d]", i)
	}
}

// Multi-message decode through parseChatItems with one shared arena:
// every message's text must survive decoding of the following messages.
func TestArenaSharedAcrossMessages(t *testing.T) {
	t.Parallel()
	var raw []jsoncodec.RawMessage
	for m := range 8 {
		body := fmt.Sprintf(`{"role":"user","content":[{"type":"text","text":"msg-%d-a"},{"type":"text","text":"msg-%d-b"}]}`, m, m)
		raw = append(raw, jsoncodec.RawMessage(body))
	}
	items, _, _, err := parseChatItems(raw, nil, &chatFieldArena{})
	require.NoError(t, err)
	require.Len(t, items, 8)
	for m, item := range items {
		require.Len(t, item.Content, 2)
		require.Equal(t, fmt.Sprintf("msg-%d-a", m), item.Content[0].Text)
		require.Equal(t, fmt.Sprintf("msg-%d-b", m), item.Content[1].Text)
	}
}

// decodeChatFieldString must keep the authoritative unmarshal's
// replacement semantics for invalid UTF-8 instead of returning raw
// bytes via the fast path.
func TestDecodeChatFieldStringInvalidUTF8(t *testing.T) {
	t.Parallel()
	raw := []byte(`"a` + "\xff" + ` b"`)
	s, err := decodeChatFieldString(raw)
	require.NoError(t, err)
	require.Equal(t, "a\uFFFD b", s)

	fast, ok := fastJSONString(raw)
	require.False(t, ok)
	require.Empty(t, fast)
}

// Escape-free valid UTF-8 takes the fast path and matches unmarshal.
func TestFastJSONStringEquivalence(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{`"plain"`, `"αβγ δεζ"`, `""`, `"with space"`} {
		var want string
		require.NoError(t, jsoncodec.UnmarshalValidated([]byte(raw), &want))
		got, ok := fastJSONString([]byte(raw))
		require.True(t, ok, raw)
		require.Equal(t, want, got)
	}
	for _, raw := range []string{`"esc\nape"`, `"quo\"te"`, "\"ctrl\x01\"", `123`, `"unterminated`} {
		_, ok := fastJSONString([]byte(raw))
		require.False(t, ok, raw)
	}
}
