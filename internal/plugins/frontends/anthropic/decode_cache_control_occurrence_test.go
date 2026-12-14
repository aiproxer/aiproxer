package anthropic

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDecodeTopLevelCacheControlOccurrenceSemantics pins the historical
// custom-UnmarshalJSON occurrence semantics at the scan boundaries that
// previously regressed to last-wins acceptance: duplicate members (exact,
// escaped, and folded spellings) are rejected, the first occurrence is the
// validated one, and a single valid directive on a deeply nested or
// oversized-string body still decodes.
func TestDecodeTopLevelCacheControlOccurrenceSemantics(t *testing.T) {
	t.Parallel()
	prefix := `{"model":"test-model","max_tokens":8,"messages":[{"role":"user","content":"hello"}]`
	deep := `,"ignored":` + strings.Repeat("[", 130) + `0` + strings.Repeat("]", 130)
	hugeString := `,"ignored":"` + strings.Repeat("x", 2<<20) + `"`
	cases := []struct {
		name    string
		fields  string
		extra   string
		wantErr string
	}{
		{name: "ordinary duplicate", fields: `,"cache_control":null,"cache_control":null`, wantErr: "cache_control is duplicated"},
		{name: "escaped duplicate", fields: `,"cache_control":null,"cache\u005fcontrol":null`, wantErr: "cache_control is duplicated"},
		{name: "folded duplicate", fields: `,"cache_control":null,"Cache_Control":null`, wantErr: "cache_control is duplicated"},
		{name: "deep duplicate", fields: `,"cache_control":null,"cache_control":null`, extra: deep, wantErr: "cache_control is duplicated"},
		{name: "deep invalid first", fields: `,"cache_control":{"type":"persistent"},"cache_control":{"type":"ephemeral"}`, extra: deep, wantErr: "cache_control.type must be ephemeral"},
		{name: "huge string duplicate", fields: `,"cache_control":null,"cache_control":null`, extra: hugeString, wantErr: "cache_control is duplicated"},
		{name: "deep single valid", fields: `,"cache_control":{"type":"ephemeral"}`, extra: deep},
		{name: "huge string single valid", fields: `,"cache_control":{"type":"ephemeral","ttl":"1h"}`, extra: hugeString},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := prefix + tc.fields + tc.extra + `}`
			decoded, err := DecodeMessageRequest([]byte(body), DecodeOptions{RouteSelector: "backend:model"})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, decoded)
		})
	}
}
