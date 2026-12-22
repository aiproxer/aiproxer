package gemini

import (
	"bytes"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/stretchr/testify/require"
)

// Retained part content must not alias the request body: the byte-scan
// paths borrow spans synchronously, so every value stored into the
// resulting Part has to be a copy, exactly as the historical
// RawMessage unmarshal produced.
func TestDecodeScanRetainedCopiesSurviveBodyMutation(t *testing.T) {
	t.Parallel()
	body := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"id":"c1","name":"f","args":{"a":"AAAA"}}}]},{"role":"user","parts":[{"functionResponse":{"id":"c1","name":"f","response":{"b":"BBBB"}}}]},{"role":"user","parts":[{"text":"CCCC"}]}]}`)
	decoded, err := DecodeGenerateContentRequest(body, DecodeOptions{RouteSelector: "stub:m", Model: "m"})
	require.NoError(t, err)

	for _, marker := range []string{"AAAA", "BBBB", "CCCC"} {
		i := bytes.Index(body, []byte(marker))
		require.GreaterOrEqual(t, i, 0)
		for j := range marker {
			body[i+j] = 'Z'
		}
	}

	var args, result, text string
	for _, item := range decoded.Call.Items {
		switch item.Kind {
		case aipapi.ItemKindToolCall:
			args = item.ToolCall.Arguments
		case aipapi.ItemKindToolResult:
			result = item.ToolResult.Output
		case aipapi.ItemKindMessage:
			for _, c := range item.Content {
				text = c.Text
			}
		}
	}
	require.Contains(t, args, "AAAA")
	require.Contains(t, result, "BBBB")
	require.Equal(t, "CCCC", text)
}

func TestParsePartScanRetainedArgsSurviveSourceMutation(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"functionCall":{"name":"f","args":{"a":"AAAA"}}}`)
	parts, err := parsePart(jsoncodec.RawMessage(raw), aipapi.RoleAssistant)
	require.NoError(t, err)
	require.Len(t, parts, 1)
	part := parts[0]
	i := bytes.Index(raw, []byte("AAAA"))
	require.GreaterOrEqual(t, i, 0)
	for j := range 4 {
		raw[i+j] = 'Z'
	}
	require.Contains(t, string(part.Content), "AAAA")
}

// An invalid escape hiding in an unknown part member must decline to
// the authoritative unmarshal, which errors, instead of being skipped
// by the byte scan and silently accepted.
func TestParsePartScanUnknownInvalidEscapeDeclines(t *testing.T) {
	t.Parallel()
	_, err := parsePart(jsoncodec.RawMessage(`{"text":"hi","x":"\q"}`), aipapi.RoleAssistant)
	require.Error(t, err)
}

// Contents-envelope spellings the byte scan cannot decide exactly
// (folded or escaped keys, escaped role values, duplicate parts keys)
// must keep the wireContent unmarshal semantics.
func TestDecodeContentsScanDeclineSpellings(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
		role aipapi.Role
		text string
	}{
		{
			name: "folded ROLE key",
			body: `{"contents":[{"ROLE":"model","parts":[{"text":"hi"}]}]}`,
			role: aipapi.RoleAssistant, text: "hi",
		},
		{
			name: "escaped role key",
			body: `{"contents":[{"r\u006fle":"model","parts":[{"text":"hi"}]}]}`,
			role: aipapi.RoleAssistant, text: "hi",
		},
		{
			name: "escaped role value",
			body: `{"contents":[{"role":"mod\u0065l","parts":[{"text":"hi"}]}]}`,
			role: aipapi.RoleAssistant, text: "hi",
		},
		{
			name: "duplicate parts keys last wins",
			body: `{"contents":[{"role":"user","parts":[{"text":""}],"parts":[{"text":"hi"}]}]}`,
			role: aipapi.RoleUser, text: "hi",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			decoded, err := DecodeGenerateContentRequest([]byte(tc.body), DecodeOptions{RouteSelector: "stub:m", Model: "m"})
			require.NoError(t, err)
			require.Len(t, decoded.Call.Items, 1)
			require.Equal(t, tc.role, decoded.Call.Items[0].Role)
			require.Len(t, decoded.Call.Items[0].Content, 1)
			require.Equal(t, tc.text, decoded.Call.Items[0].Content[0].Text)
		})
	}
}

func TestDecodeContentsScanNonStringRoleError(t *testing.T) {
	t.Parallel()
	_, err := DecodeGenerateContentRequest(
		[]byte(`{"contents":[{"role":5,"parts":[{"text":"hi"}]}]}`),
		DecodeOptions{RouteSelector: "stub:m", Model: "m"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "contents[0]")
}
