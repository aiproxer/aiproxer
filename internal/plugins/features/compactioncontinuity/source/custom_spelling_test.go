package source

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func customSpellingFixture(t *testing.T) (aipapi.Call, Envelope) {
	t.Helper()
	b, err := os.ReadFile("testdata/custom_spelling_predecessor.json")
	require.NoError(t, err)
	var pin struct {
		Producer string      `json:"producer_revision"`
		Call     aipapi.Call `json:"call"`
		Envelope Envelope    `json:"envelope"`
	}
	require.NoError(t, json.Unmarshal(b, &pin))
	require.Equal(t, "9edd064d304de711c3f159632a584253c446b0f9", pin.Producer)
	require.Equal(t, `"\u0061"`, string(pin.Call.Messages[1].Parts[1].Content))
	require.Equal(t, HighWatermark{ItemCount: 3, Digest: "ccfd2f64929c9a9a88ce8f7deb4c37fbe0007511d3025e37adc9822f4177d006"}, pin.Envelope.HighWatermark)
	predecessorItems := aipapi.NormalizedItems(pin.Call)
	digest, err := digestItems(predecessorItems)
	require.NoError(t, err)
	require.Equal(t, pin.Envelope.HighWatermark, HighWatermark{ItemCount: len(predecessorItems), Digest: digest})
	ordered, err := aipapi.AdaptCallForCandidate(pin.Call, aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems, aipapi.CapabilityCustomTools), aipapi.ReasoningReplaySupport{}))
	require.NoError(t, err)
	require.Len(t, ordered.Items, 5)
	require.Equal(t, "a", ordered.Items[3].ToolCall.Arguments)
	return ordered, pin.Envelope
}

func TestCustomSpelling_UnprovenPrefixKeepsMarkedDomain(t *testing.T) {
	ordered, previous := customSpellingFixture(t)
	for _, shape := range []string{"missing", "different-spelling", "changed", "unmarked", "incomplete", "disagreeing"} {
		t.Run(shape, func(t *testing.T) {
			call := aipapi.CloneCall(ordered)
			switch shape {
			case "missing":
				call.Items[3].ToolCall.CustomArgumentJSON = ""
			case "different-spelling":
				call.Items[3].ToolCall.CustomArgumentJSON = `"a"`
			case "changed":
				call.Items[1].Content[0].Text = "Decision: changed prefix."
			case "unmarked":
				for i := range call.Items {
					call.Items[i].MessageEnvelope = nil
				}
			case "incomplete":
				call.Items[4].MessageEnvelope.Count++
			case "disagreeing":
				call.Items[3].ToolCall.Arguments = "changed"
			}
			got, err := Prepare(t.Context(), Input{Call: call, Existing: previous, Previous: previous.HighWatermark})
			require.NoError(t, err)
			fresh, err := Prepare(t.Context(), Input{Call: call})
			require.NoError(t, err)
			require.Equal(t, fresh, got, "no failed proof may become prefix reuse")
			require.Equal(t, 5, got.HighWatermark.ItemCount)
			require.NotEmpty(t, got.HighWatermark.Digest)
			require.Len(t, got.NewEntries, 1)
		})
	}
}

func TestCustomSpelling_PredecessorPrefixReusesExactly(t *testing.T) {
	ordered, previous := customSpellingFixture(t)
	for _, appended := range []bool{false, true} {
		t.Run(map[bool]string{false: "identical", true: "appended"}[appended], func(t *testing.T) {
			call := aipapi.CloneCall(ordered)
			count, added := 3, 0
			if appended {
				call.Items = append(call.Items, textItem("suffix", aipapi.RoleUser, "Decision: append only this suffix."))
				count, added = 4, 1
			}
			before := aipapi.CloneCall(call)
			got, err := Prepare(t.Context(), Input{Call: call, Existing: previous, Previous: previous.HighWatermark})
			require.NoError(t, err)
			require.Len(t, got.NewEntries, added, "old custom prefix must not be re-observed")
			require.Equal(t, count, got.HighWatermark.ItemCount)
			require.Equal(t, before, call)
			retained := cloneEntries(previous.Entries)
			for i := range retained {
				retained[i].New = false
			}
			require.Equal(t, retained, got.Envelope.Entries[:len(retained)])
			if appended {
				require.Equal(t, 3, got.NewEntries[0].ItemIndex)
				require.Equal(t, "Decision: append only this suffix.", got.NewEntries[0].Text)
			} else {
				require.Equal(t, previous.HighWatermark, got.HighWatermark)
			}
			repeated, err := Prepare(t.Context(), Input{Call: call, Existing: got.Envelope})
			require.NoError(t, err)
			require.Empty(t, repeated.NewEntries)
			require.Equal(t, got.HighWatermark, repeated.HighWatermark)
		})
	}
}
