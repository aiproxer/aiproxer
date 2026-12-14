package anthropic_test

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestTransientDecode_PreservesTextBlockWhitespace(t *testing.T) {
	body := `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":" x "}]}]}`
	decoded, err := anthropic.DecodeMessageRequest([]byte(body), anthropic.DecodeOptions{RouteSelector: "stub:m"})
	require.NoError(t, err)
	items := decoded.Call.Items
	require.Len(t, items, 1)
	require.Len(t, items[0].Content, 1)
	require.Equal(t, " x ", items[0].Content[0].Text)
}

func TestTransientDecode_PreservesStringContentWhitespace(t *testing.T) {
	body := `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":" x "}]}`
	decoded, err := anthropic.DecodeMessageRequest([]byte(body), anthropic.DecodeOptions{RouteSelector: "stub:m"})
	require.NoError(t, err)
	items := decoded.Call.Items
	require.Len(t, items, 1)
	require.Len(t, items[0].Content, 1)
	require.Equal(t, " x ", items[0].Content[0].Text)
}

func TestTransientDecode_WhitespaceOnlyTextRejected(t *testing.T) {
	for name, body := range map[string]string{
		"text block":     `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"   "}]}]}`,
		"string content": `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"   "}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := anthropic.DecodeMessageRequest([]byte(body), anthropic.DecodeOptions{RouteSelector: "stub:m"})
			require.Error(t, err)
		})
	}
}

// Proxy-parity goldens, not vendor-conformance oracles.
func TestTransientDecode_OrderedParity(t *testing.T) {
	for i, body := range []string{
		// Synthetic signature/media pin representation only, not vendor replay acceptance.
		`{"model":"m","max_tokens":64,"system":"policy","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"think","signature":"sig"},{"type":"text","text":" before "},{"type":"tool_use","id":"c","name":"f","input":{ "n": 1.20e+3 }},{"type":"text","text":"after"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":[{"type":"text","text":" raw "}]},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"eA=="}},{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"eA=="}}]}]}`,
		// Malformed/permissive history: orphan result, duplicate IDs and synthetic opaque thinking.
		`{"model":"m","max_tokens":1,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"past","content":null},{"type":"text","text":"next"}]},{"role":"assistant","content":[{"type":"redacted_thinking","data":"opaque"},{"type":"tool_use","id":"c","name":"f","input":{}},{"type":"tool_use","id":"c","name":"f","input":{}}]}]}`,
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			decoded, err := anthropic.DecodeMessageRequest([]byte(body), anthropic.DecodeOptions{RouteSelector: "stub:m"})
			require.NoError(t, err)
			require.True(t, decoded.Call.HasItemAuthority())
			history := struct {
				Instructions []aipapi.Message
				Items        []aipapi.Item
			}{decoded.Call.Instructions, decoded.Call.Items}
			got, err := json.MarshalIndent(history, "", "  ")
			require.NoError(t, err)
			want, err := os.ReadFile(fmt.Sprintf("testdata/transient_parity_%d.json", i))
			require.NoError(t, err)
			require.Equal(t, string(want), string(got))
		})
	}
}
