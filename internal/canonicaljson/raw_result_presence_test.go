package canonicaljson_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestRawResultPresence_IdentityAndAccounting(t *testing.T) {
	for _, raw := range []string{"", "null", "\"contents\"", "true", " { \"x\": 1 } "} {
		for _, metering := range []bool{false, true} {
			inline := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c", Output: raw, RawOutput: true}}}}
			text := aipapi.CloneCall(inline)
			text.Items[0].ToolResult.RawOutput = false
			blob, err := aipapi.NewContentBlob(&countingSource{data: raw})
			require.NoError(t, err)
			spilled := aipapi.CloneCall(inline)
			spilled.Items[0].ToolResult.Output, spilled.Items[0].ToolResult.OutputBlob = "", blob
			a, ok := canonicaljson.SumCall(&inline, metering)
			require.True(t, ok)
			b, ok := canonicaljson.SumCall(&spilled, metering)
			require.True(t, ok)
			c, ok := canonicaljson.SumCall(&text, metering)
			require.True(t, ok)
			require.Equal(t, a, b, "physical storage must not change semantic identity")
			require.NotEqual(t, a, c, "raw and equal-looking text must remain distinct")
			require.Equal(t, inline.Items[0].PayloadBytes(), spilled.Items[0].PayloadBytes())
			empty := aipapi.CloneCall(inline)
			empty.Items[0].ToolResult.Output = ""
			require.Equal(t, len(raw), inline.Items[0].PayloadBytes()-empty.Items[0].PayloadBytes(), "count exact logical payload once")
		}
	}
}
