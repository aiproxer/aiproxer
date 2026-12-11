package source

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func groupedHistoryFixture(t *testing.T) (aipapi.Call, Envelope) {
	t.Helper()
	b, err := os.ReadFile("testdata/grouped_predecessor.json")
	require.NoError(t, err)
	var pin struct {
		Call     aipapi.Call `json:"call"`
		Envelope Envelope    `json:"envelope"`
	}
	require.NoError(t, json.Unmarshal(b, &pin))
	predecessorItems := aipapi.NormalizedItems(pin.Call)
	digest, err := digestItems(predecessorItems)
	require.NoError(t, err)
	require.Equal(t, pin.Envelope.HighWatermark, HighWatermark{ItemCount: len(predecessorItems), Digest: digest})
	require.Equal(t, HighWatermark{ItemCount: 6, Digest: "3c2bb93df3852a1f7f1c5cd101bf4f66654cdb396498730918133e2affb39fc9"}, pin.Envelope.HighWatermark)
	ordered, err := aipapi.AdaptCallForCandidate(pin.Call, aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{}))
	require.NoError(t, err)
	require.Len(t, ordered.Items, 9)
	return ordered, pin.Envelope
}

func TestGroupedHistory_PredecessorPrefixReusesRestoredDomain(t *testing.T) {
	ordered, previous := groupedHistoryFixture(t)
	for _, appended := range []bool{false, true} {
		t.Run(map[bool]string{false: "identical", true: "appended"}[appended], func(t *testing.T) {
			call := aipapi.CloneCall(ordered)
			wantNew, wantCount := 0, 6
			if appended {
				call.Items = append(call.Items, textItem("suffix", aipapi.RoleUser, "Decision: append only this suffix."))
				wantNew, wantCount = 1, 7
			}
			prefix, err := digestItems(aipapi.NormalizedItems(call)[:previous.HighWatermark.ItemCount])
			require.NoError(t, err)
			require.NotEqual(t, previous.HighWatermark.Digest, prefix)
			before := aipapi.CloneCall(call)
			got, err := Prepare(t.Context(), Input{Call: call, Existing: previous, Previous: previous.HighWatermark})
			require.NoError(t, err)
			require.Len(t, got.NewEntries, wantNew)
			require.Equal(t, wantCount, got.HighWatermark.ItemCount)
			require.Equal(t, before, call, "the restored view must not mutate candidate authority")
			retained := cloneEntries(previous.Entries)
			for i := range retained {
				retained[i].New = false
			}
			require.Equal(t, retained, got.Envelope.Entries[:len(retained)])
			if appended {
				require.Equal(t, 6, got.NewEntries[0].ItemIndex)
				require.Equal(t, "msg-5", got.NewEntries[0].ItemID)
				require.Equal(t, "Decision: append only this suffix.", got.NewEntries[0].Text)
			} else {
				require.Equal(t, previous.HighWatermark, got.HighWatermark)
			}
			repeated, err := Prepare(t.Context(), Input{Call: call, Existing: got.Envelope})
			require.NoError(t, err)
			require.Empty(t, repeated.NewEntries)
			require.Equal(t, got.HighWatermark, repeated.HighWatermark)
			call.Items = append(call.Items, textItem("next", aipapi.RoleUser, "Decision: next suffix."))
			next, err := Prepare(t.Context(), Input{Call: call, Existing: repeated.Envelope})
			require.NoError(t, err)
			require.Len(t, next.NewEntries, 1)
			require.Equal(t, wantCount, next.NewEntries[0].ItemIndex)
			require.Equal(t, wantCount+1, next.HighWatermark.ItemCount)
		})
	}
}

func TestGroupedHistory_UnavailablePrefixKeepsMarkedDomain(t *testing.T) {
	ordered, previous := groupedHistoryFixture(t)
	for _, name := range []string{"incomplete", "inconsistent", "unmarked", "changed", "custom", "custom-result"} {
		t.Run(name, func(t *testing.T) {
			call := aipapi.CloneCall(ordered)
			switch name {
			case "incomplete":
				call.Items[len(call.Items)-1].MessageEnvelope.Count++
			case "inconsistent":
				call.Items[2].MessageEnvelope.Index++
			case "unmarked":
				for i := range call.Items {
					call.Items[i].MessageEnvelope = nil
				}
			case "changed":
				call.Items[0].Content[0].Text = "Decision: changed prefix."
			case "custom":
				call.Items = append(call.Items, aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "custom-suffix", Name: "custom", Arguments: "freeform", CustomTool: true}})
			case "custom-result":
				call.Items = append(call.Items, aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "custom-suffix", CustomOutput: []byte(`"freeform"`)}})
			}
			got, err := Prepare(t.Context(), Input{Call: call, Existing: previous, Previous: previous.HighWatermark})
			require.NoError(t, err)
			fresh, err := Prepare(t.Context(), Input{Call: call})
			require.NoError(t, err)
			require.Equal(t, fresh, got, "unavailable proof must preserve full marked-domain reclassification")
			require.Len(t, got.NewEntries, 2)
			require.Equal(t, len(call.Items), got.HighWatermark.ItemCount)
		})
	}
}

func TestGroupedHistory_MarkedWatermarkKeepsItsDomain(t *testing.T) {
	ordered, _ := groupedHistoryFixture(t)
	first, err := Prepare(t.Context(), Input{Call: ordered})
	require.NoError(t, err)
	require.Equal(t, HighWatermark{ItemCount: 9, Digest: "153a91aab6d3a79445706bd9b0bc7f828ce122ab876acb6aaf73de7a36b08827"}, first.HighWatermark)
	ordered.Items = append(ordered.Items, textItem("suffix", aipapi.RoleUser, "Decision: append only this suffix."))
	got, err := Prepare(t.Context(), Input{Call: ordered, Existing: first.Envelope})
	require.NoError(t, err)
	require.Len(t, got.NewEntries, 1)
	require.Equal(t, 9, got.NewEntries[0].ItemIndex)
	require.Equal(t, "suffix", got.NewEntries[0].ItemID)
	require.Equal(t, 10, got.HighWatermark.ItemCount)
	fresh, err := Prepare(t.Context(), Input{Call: ordered})
	require.NoError(t, err)
	require.Equal(t, fresh.HighWatermark, got.HighWatermark)
}
