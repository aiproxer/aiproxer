package gemini_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/gemini"
	"github.com/stretchr/testify/require"
)

func TestDecodeGenerateContent_StopSequences(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, field string
		want        []string
		invalid     bool
	}{
		{name: "omitted"},
		{name: "null", field: `"stopSequences":null`},
		{name: "explicit empty", field: `"stopSequences":[]`, want: []string{}},
		{name: "five strings", field: `"stopSequences":[" a ","β","a","C",""]`, want: []string{" a ", "β", "a", "C", ""}},
		{name: "scalar", field: `"stopSequences":"a"`, invalid: true},
		{name: "null entry", field: `"stopSequences":[null]`, invalid: true},
		{name: "six strings", field: `"stopSequences":["a","b","c","d","e","f"]`, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{` + tc.field + `}}`
			decoded, err := gemini.DecodeGenerateContentRequest([]byte(body), gemini.DecodeOptions{
				RouteSelector: "stub:gemini-2.5-flash", Model: "gemini-2.5-flash",
			})
			if tc.invalid {
				require.ErrorContains(t, err, "stopSequences")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, decoded.Call.Options.StopSequences)
		})
	}
}
