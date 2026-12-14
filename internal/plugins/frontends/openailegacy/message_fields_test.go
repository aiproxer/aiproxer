package openailegacy

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/stretchr/testify/require"
)

func TestScanChatMessageFieldsEquivalence(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		role    aipapi.Role
		text    string
		wantErr bool
	}{
		{
			name: "plain",
			body: `{"role":"user","content":"hello"}`,
			role: aipapi.RoleUser,
			text: "hello",
		},
		{
			name: "duplicate role last wins",
			body: `{"role":"user","role":"assistant","content":"hello"}`,
			role: aipapi.RoleAssistant,
			text: "hello",
		},
		{
			name: "case variant keys",
			body: `{"Role":"user","Content":"hello"}`,
			role: aipapi.RoleUser,
			text: "hello",
		},
		{
			name: "escaped key falls back",
			body: `{"ro\u006ce":"user","content":"hello"}`,
			role: aipapi.RoleUser,
			text: "hello",
		},
		{
			name: "brackets and quotes in string",
			body: `{"role":"user","content":"a{b}c[d]e\"f"}`,
			role: aipapi.RoleUser,
			text: `a{b}c[d]e"f`,
		},
		{
			name: "unknown nested field skipped",
			body: `{"role":"user","meta":{"a":[1,2.5e3,true,null,{"b":"}"}]},"content":"hello"}`,
			role: aipapi.RoleUser,
			text: "hello",
		},
		{
			name: "array content",
			body: `{"role":"user","content":[{"type":"text","text":"hello"}]}`,
			role: aipapi.RoleUser,
			text: "hello",
		},
		{
			name:    "null content fields",
			body:    `{"role":"assistant","content":null,"refusal":null}`,
			role:    aipapi.RoleAssistant,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			items, err := parseChatMessageItemsArena(jsoncodec.RawMessage(tc.body), 0, nil)
			if tc.wantErr {
				require.ErrorIs(t, err, errEmptyAssistantMessage)
				return
			}
			require.NoError(t, err)
			require.NotEmpty(t, items)
			require.Equal(t, tc.role, items[0].Role)
			if tc.text != "" {
				require.NotEmpty(t, items[0].Content)
				require.Equal(t, tc.text, items[0].Content[0].Text)
			}
		})
	}
}

func TestScanChatMessageFieldsTrailingGarbageFallsBack(t *testing.T) {
	body := `{"role":"user","content":"hello"} garbage`
	if _, ok := scanChatMessageFields([]byte(body)); ok {
		t.Fatal("scanner must bail on trailing data so the wire decode owns the error")
	}
	_, err := parseChatMessageItemsArena(jsoncodec.RawMessage(body), 0, nil)
	require.Error(t, err)
}

func TestScanChatMessageFieldsNonObjectFallsBack(t *testing.T) {
	for _, body := range []string{`"hello"`, `[1,2]`, `42`, ``, `{"role":}`} {
		if _, ok := scanChatMessageFields([]byte(body)); ok {
			t.Fatalf("scanner must bail on %q", body)
		}
	}
}

// The scanned fast paths must agree with the fallback decoders they
// replace, whichever path a given payload happens to take.
func TestScannedPathsMatchFallbackSemantics(t *testing.T) {
	// Content-block dispatch keys are exact-match, as in the map
	// fallback's blk["type"] lookup; case variants are rejected.
	_, err := parseChatContentArena(jsoncodec.RawMessage(`[{"Type":"text","Text":"hi"}]`), nil)
	require.ErrorContains(t, err, "content.type is required")

	// Value fields reached the map fallback through struct decoding,
	// which is case-insensitive, so folded value keys stay accepted.
	parts, err := parseChatContentArena(jsoncodec.RawMessage(`[{"type":"text","TEXT":"hi"}]`), nil)
	require.NoError(t, err)
	require.Equal(t, "hi", parts[0].Text)

	// Object trailing commas are invalid JSON in both paths.
	_, err = parseChatContentArena(jsoncodec.RawMessage(`[{"type":"text","text":"hi",}]`), nil)
	require.Error(t, err)
	_, err = parseChatMessageItemsArena(jsoncodec.RawMessage(`{"role":"user","content":"hi",}`), 0, nil)
	require.Error(t, err)
	if _, ok := scanChatMessageFields([]byte(`{"role":"user","content":"hi",}`)); ok {
		t.Fatal("scanner must bail on an object trailing comma")
	}

	// A duplicate string field bails to the wire decode, which
	// type-checks every occurrence: a wrong-typed earlier role is an
	// error even though a later duplicate is a valid string.
	_, err = parseChatMessageItemsArena(jsoncodec.RawMessage(`{"role":42,"role":"user","content":"hi"}`), 0, nil)
	require.Error(t, err)
	if _, ok := scanChatMessageFields([]byte(`{"role":"user","role":"assistant","content":"hi"}`)); ok {
		t.Fatal("scanner must bail on a duplicate string field")
	}
}
