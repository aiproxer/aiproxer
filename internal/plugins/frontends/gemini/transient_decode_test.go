package gemini_test

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/gemini"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// Ordinary text is preserved exactly, including surrounding whitespace
// (#2819): " x " and "x" are different texts with different group identities.
func TestTransientDecode_PreservesTextWhitespace(t *testing.T) {
	for _, tc := range []struct {
		message string
		text    string
	}{
		{message: `{"role":"user","parts":[{"text":"x"}]}`, text: "x"},
		{message: `{ "parts": [ { "text": " x " } ], "role": "user" }`, text: " x "},
	} {
		decoded, err := gemini.DecodeGenerateContentRequest([]byte(`{"contents":[`+tc.message+`]}`), gemini.DecodeOptions{RouteSelector: "stub:m", Model: "m"})
		require.NoError(t, err)
		require.Len(t, decoded.Call.Items, 1)
		item := decoded.Call.Items[0]
		require.Equal(t, []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: tc.text}}, item.Content)
		require.NotNil(t, item.MessageEnvelope)
		require.Equal(t, 1, item.MessageEnvelope.Count)
		require.Equal(t, aipapi.MessageOriginMessages, item.MessageEnvelope.Origin)
		require.Equal(t, aipapi.RoleUser, item.MessageEnvelope.Role)
		if tc.text == "x" {
			require.Equal(t, "message-v1:24010930b788a4b681eb0de8bf0ed127db927d4eeeb2953059110a7276aee4f8", item.MessageEnvelope.GroupID)
		}
	}
}

func TestTransientDecode_WhitespaceOnlyTextRejected(t *testing.T) {
	_, err := gemini.DecodeGenerateContentRequest([]byte(`{"contents":[{"role":"user","parts":[{"text":"   "}]}]}`), gemini.DecodeOptions{RouteSelector: "stub:m", Model: "m"})
	require.Error(t, err)
}

// Proxy-parity goldens, not vendor-conformance oracles. Ordinary text
// whitespace is preserved exactly (#2819).
func TestTransientDecode_OrderedParity(t *testing.T) {
	for i, body := range []string{
		// Mixed history: orphan/non-object results and synthetic media are proxy-parity cases.
		`{"contents":[{"role":"model","parts":[{"text":" before "},{"functionCall":{"name":"f","args":{ "n": 1.20e+3 }}},{"text":"after"}]},{"role":"user","parts":[{"text":"prefix"},{"functionResponse":{"name":"f","response":{"ok":true}}},{"inlineData":{"mimeType":"image/png","data":"eA=="}},{"functionResponse":{"name":"orphan","response":null}},{"text":"suffix"}]},{"role":"model","parts":[{"functionResponse":{"name":"orphan","response":[]}},{"inlineData":{"mimeType":"application/pdf","data":"eA=="}}]}],"systemInstruction":{"parts":[{"text":"policy"}]}}`,
		// Malformed/permissive history: duplicate IDs and scalar arguments/results, not vendor-valid cases.
		`{"contents":[{"role":"model","parts":[{"functionCall":{"id":"c","name":"f","args":{}}},{"functionCall":{"id":"c","name":"f","args":{}}}]},{"role":"user","parts":[{"functionCall":{"name":"ordinary-json","args":false}},{"functionResponse":{"id":"c","name":"f","response":""}}]}]}`,
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			decoded, err := gemini.DecodeGenerateContentRequest([]byte(body), gemini.DecodeOptions{RouteSelector: "stub:m", Model: "m"})
			require.NoError(t, err)
			require.Nil(t, decoded.Call.Messages)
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
