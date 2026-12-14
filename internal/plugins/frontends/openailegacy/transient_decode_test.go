package openailegacy_test

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// Proxy-parity goldens, not vendor-conformance oracles.
func TestTransientDecode_OrderedParity(t *testing.T) {
	for i, body := range []string{
		// Permissive compatibility: reasoning_content and object-valued tool content are not stock Chat oracles.
		`{"model":"m","messages":[{"role":"developer","name":"policy","content":"rules"},{"role":"assistant","name":"helper","reasoning_content":"think","content":null,"refusal":"no","tool_calls":[{"id":"c","function":{"name":"f","arguments":" { \"n\": 1.20e+3 } "}}]},{"role":"tool","tool_call_id":"c","content":{"ok":[true,null]}},{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.test/a.png","detail":"low"}},{"type":"text","text":"next"}]}]}`,
		// Synthetic refusal/argument forms, including an empty function name, characterize proxy acceptance only.
		`{"model":"m","messages":[{"role":"assistant","content":[{"type":"refusal","refusal":""}]},{"role":"assistant","refusal":"no"},{"role":"assistant","content":"","refusal":""},{"role":"assistant","content":"kept","tool_calls":[{"id":"x","function":{"name":"","arguments":"{}"}},{"id":"c","function":{"name":"f","arguments":"broken {"}}]}]}`,
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			decoded, err := openailegacy.DecodeChatRequest([]byte(body), openailegacy.DecodeOptions{RouteSelector: "stub:m"})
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
