package anthropic

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDecodeMessageRequestScannedModelEquivalence pins the scanned-model
// fast path (pipe-supplied raw model value) to the historical whole-body
// model read: same decoded model and same error text for exact, folded,
// duplicate, escaped, null, non-string, and absent model members.
func TestDecodeMessageRequestScannedModelEquivalence(t *testing.T) {
	t.Parallel()
	suffix := `,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	cases := []struct {
		name string
		body string
		raw  []byte // nil means the scan recorded the member as absent.
	}{
		{name: "exact", body: `{"model":"m"` + suffix, raw: []byte(`"m"`)},
		{name: "folded only", body: `{"Model":"m"` + suffix, raw: nil},
		{name: "duplicate exact", body: `{"model":"first","model":"second"` + suffix, raw: []byte(`"second"`)},
		{name: "duplicate mixed", body: `{"model":"m","model":123` + suffix, raw: []byte(`123`)},
		{name: "null", body: `{"model":null` + suffix, raw: []byte(`null`)},
		{name: "numeric", body: `{"model":123` + suffix, raw: []byte(`123`)},
		{name: "absent", body: `{` + suffix[1:], raw: nil},
		{name: "escaped key", body: `{"mod\u0065l":"m"` + suffix, raw: []byte(`"m"`)},
		{name: "object value", body: `{"model":{"x":1}` + suffix, raw: []byte(`{"x":1}`)},
		{name: "padded", body: `{"model":"  m  "` + suffix, raw: []byte(`"  m  "`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := []byte(tc.body)
			validCarrier := func() bool { return true }
			fallback, errFallback := decodeMessageRequest(body, DecodeOptions{RouteSelector: "stub:m"}, validCarrier)
			scanned, errScanned := decodeMessageRequest(body, DecodeOptions{
				RouteSelector:     "stub:m",
				scannedModelRaw:   tc.raw,
				scannedModelKnown: true,
			}, validCarrier)
			require.Equal(t, errText(errFallback), errText(errScanned))
			if errFallback != nil {
				return
			}
			require.Equal(t,
				string(fallback.Call.Extensions[extModelJSONKey]),
				string(scanned.Call.Extensions[extModelJSONKey]),
			)
		})
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
