package openresponses

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDecodeWireItemsExactKeySemantics pins the plain fast path to the
// historical exact-key extraction for encrypted_content/summary/content:
// folded spellings must not manufacture reasoning presence, while exact
// spellings (including explicit null) retain it.
func TestDecodeWireItemsExactKeySemantics(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		body       string
		wantReason []byte // nil means no reasoning encrypted content present.
		wantEncStr string
	}{
		{
			// Historical alias decode folded-matches Encrypted_Content into
			// the legacy string field, but never manufactures reasoning
			// encrypted-content presence (exact-key extraction only).
			name:       "folded encrypted_content reasoning",
			body:       `[{"type":"reasoning","id":"r","Encrypted_Content":"opaque"}]`,
			wantReason: nil,
			wantEncStr: "opaque",
		},
		{
			name:       "exact encrypted_content reasoning",
			body:       `[{"type":"reasoning","id":"r","encrypted_content":"opaque"}]`,
			wantReason: []byte(`"opaque"`),
		},
		{
			name:       "exact null encrypted_content reasoning",
			body:       `[{"type":"reasoning","id":"r","encrypted_content":null}]`,
			wantReason: []byte(`null`),
		},
		{
			name:       "folded encrypted_content compaction",
			body:       `[{"type":"compaction","id":"c","Encrypted_Content":"blob"}]`,
			wantEncStr: "blob",
		},
		{
			name:       "exact encrypted_content compaction",
			body:       `[{"type":"compaction","id":"c","encrypted_content":"blob"}]`,
			wantEncStr: "blob",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			items, err := decodeWireItems([]byte(tc.body), nil)
			require.NoError(t, err)
			require.Len(t, items, 1)
			if tc.wantReason == nil {
				require.False(t, items[0].ReasoningEncryptedContentPresent)
				require.Empty(t, items[0].ReasoningEncryptedContent)
			} else {
				require.True(t, items[0].ReasoningEncryptedContentPresent)
				require.Equal(t, tc.wantReason, []byte(items[0].ReasoningEncryptedContent))
			}
			require.Equal(t, tc.wantEncStr, items[0].EncryptedContent)
		})
	}

	t.Run("folded summary does not set presence", func(t *testing.T) {
		t.Parallel()
		items, err := decodeWireItems([]byte(`[{"type":"reasoning","id":"r","Summary":[{"type":"summary_text","text":"s"}]}]`), nil)
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.False(t, items[0].SummaryPresent)
	})
	t.Run("exact summary sets presence", func(t *testing.T) {
		t.Parallel()
		items, err := decodeWireItems([]byte(`[{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"s"}]}]`), nil)
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.True(t, items[0].SummaryPresent)
	})
}
