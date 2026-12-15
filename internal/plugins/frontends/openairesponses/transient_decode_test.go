package openairesponses_test

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// Proxy-parity goldens, not vendor-conformance oracles.
func TestTransientDecode_OrderedParity(t *testing.T) {
	for i, body := range []string{
		// Permissive history: object-valued and repeated outputs are proxy parity, not stock-vendor acceptance.
		`{"model":"m","instructions":"policy","input":[{"role":"assistant","content":" before "},{"type":"function_call","call_id":"c","name":"f","arguments":" { \"n\": 1.20e+3 } "},{"type":"function_call_output","call_id":"c","output":{"ok":[true,null]}},{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"think"}],"encrypted_content":"opaque"},{"role":"user","content":[{"type":"input_image","image_url":"https://example.test/a.png"},{"type":"input_file","filename":"x.pdf","file_data":"eA=="}]},{"type":"function_call_output","call_id":"c","output":""}]}`,
		// Synthetic custom-tool history characterizes proxy replay; it is not a vendor/corpus oracle.
		`{"model":"m","input":[{"type":"custom_tool_call","id":"ct","call_id":"c","name":"code","input":"a\n b"},{"type":"custom_tool_call_output","id":"out","call_id":"c","output":[{"type":"text","text":"ok"}]},{"role":"system","content":"rules"}]}`,
		// Ordinary string input text is preserved exactly, including
		// surrounding whitespace (#2819).
		`{"model":"m","input":" x "}`,
		// String-form message content and instructions preserve surrounding
		// whitespace exactly, for every role (#2819).
		`{"model":"m","instructions":" policy ","input":[{"role":"user","content":" x "},{"role":"system","content":" rules "}]}`,
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			decoded, err := openairesponses.DecodeCreateRequest([]byte(body), openairesponses.DecodeOptions{RouteSelector: "stub:m"})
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

// Claim: an oversize reasoning item ID is rejected at the frontend
// ordered-decode guard with the Reasoning.ID field path, like every
// other reasoning field bound there.
// Source: validateInputMessage reasoning bounds (Dialect/Text/
// Signature/Opaque); ID bound added for ReasoningPart.ID (#2886).
// Mutant: omit the ID bound -> oversize ID surfaces late from call
// validation (or not at all on this path) -> FAIL.
func TestTransientDecode_OversizeReasoningIDRejected2886(t *testing.T) {
	body := fmt.Sprintf(`{"model":"m","input":[{"type":"reasoning","id":%q,"summary":[{"type":"summary_text","text":"t"}]}]}`, strings.Repeat("r", aipapi.MaxRefStringBytes+1))
	_, err := openairesponses.DecodeCreateRequest([]byte(body), openairesponses.DecodeOptions{RouteSelector: "stub:m"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "Reasoning.ID")
}

func TestTransientDecode_WhitespaceOnlyInputRejected(t *testing.T) {
	for _, body := range []string{
		`{"model":"m","input":"   "}`,
		`{"model":"m","input":[{"role":"user","content":"   "}]}`,
	} {
		_, err := openairesponses.DecodeCreateRequest([]byte(body), openairesponses.DecodeOptions{RouteSelector: "stub:m"})
		require.Error(t, err, body)
	}
}
