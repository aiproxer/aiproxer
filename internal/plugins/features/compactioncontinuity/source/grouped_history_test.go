package source

import (
	"encoding/json"
	"fmt"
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
		Call struct {
			Instructions []aipapi.Message `json:"Instructions"`
			Messages     []aipapi.Message `json:"Messages"`
		} `json:"call"`
		Envelope Envelope `json:"envelope"`
	}
	require.NoError(t, json.Unmarshal(b, &pin))
	contentParts := func(parts []aipapi.Part) []aipapi.ContentPart {
		out := make([]aipapi.ContentPart, 0, len(parts))
		for _, part := range parts {
			switch part.Kind {
			case aipapi.PartText:
				out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: part.Text})
			case aipapi.PartJSON:
				out = append(out, aipapi.ContentPart{
					Kind: aipapi.ContentPartJSON, Text: string(part.Content),
					Annotation: &aipapi.AnnotationPart{Type: "json_content", Data: part.Content},
				})
			case aipapi.PartToolResult:
				out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, Text: part.Text})
			}
		}
		return out
	}
	var predecessorItems []aipapi.Item
	for i, inst := range pin.Call.Instructions {
		predecessorItems = append(predecessorItems, aipapi.Item{
			Kind: aipapi.ItemKindMessage, ID: fmt.Sprintf("inst-%d", i), Status: aipapi.ItemStatusCompleted, Role: inst.Role,
			Content: contentParts(inst.Parts),
		})
	}
	for i, msg := range pin.Call.Messages {
		predecessorItems = append(predecessorItems, aipapi.Item{
			Kind: aipapi.ItemKindMessage, ID: fmt.Sprintf("msg-%d", i), Status: aipapi.ItemStatusCompleted, Role: msg.Role,
			Content: contentParts(msg.Parts),
		})
	}
	digest, err := digestItems(predecessorItems)
	require.NoError(t, err)
	require.Equal(t, pin.Envelope.HighWatermark, HighWatermark{ItemCount: len(predecessorItems), Digest: digest})
	require.Equal(t, HighWatermark{ItemCount: 6, Digest: "3c2bb93df3852a1f7f1c5cd101bf4f66654cdb396498730918133e2affb39fc9"}, pin.Envelope.HighWatermark)
	seq := 0
	nextID := func(prefix string) string {
		id := fmt.Sprintf("%s-%d", prefix, seq)
		seq++
		return id
	}
	var items []aipapi.Item
	instItems := make([]aipapi.Item, 0, len(pin.Call.Instructions))
	for _, inst := range pin.Call.Instructions {
		instItems = append(instItems, aipapi.Item{
			Kind: aipapi.ItemKindMessage, ID: nextID("msg"), Status: aipapi.ItemStatusCompleted, Role: inst.Role,
			Content: contentParts(inst.Parts),
		})
		aipapi.SetMessageEnvelopes(instItems[len(instItems)-1:], inst, aipapi.MessageOriginInstructions)
	}
	items = append(items, instItems...)
	for _, msg := range pin.Call.Messages {
		start := len(items)
		switch msg.Role {
		case aipapi.RoleTool:
			for _, part := range msg.Parts {
				items = append(items, aipapi.Item{
					Kind: aipapi.ItemKindToolResult, ID: nextID("tool-result"), Status: aipapi.ItemStatusCompleted,
					ToolResult: &aipapi.ToolResultItem{CallID: part.ToolCallID, Name: part.ToolName, Output: part.Text},
				})
			}
		case aipapi.RoleAssistant:
			var pending []aipapi.ContentPart
			flush := func() {
				if len(pending) == 0 {
					return
				}
				items = append(items, aipapi.Item{
					Kind: aipapi.ItemKindMessage, ID: nextID("msg"), Status: aipapi.ItemStatusCompleted, Role: msg.Role, Content: pending,
				})
				pending = nil
			}
			for _, part := range msg.Parts {
				if part.Kind == aipapi.PartJSON {
					flush()
					items = append(items, aipapi.Item{
						Kind: aipapi.ItemKindToolCall, ID: nextID("tool-call"), Status: aipapi.ItemStatusCompleted,
						ToolCall: &aipapi.ToolCallItem{CallID: part.ToolCallID, Name: part.ToolName, Arguments: string(part.Content)},
					})
					continue
				}
				pending = append(pending, contentParts([]aipapi.Part{part})...)
			}
			flush()
		default:
			items = append(items, aipapi.Item{
				Kind: aipapi.ItemKindMessage, ID: nextID("msg"), Status: aipapi.ItemStatusCompleted, Role: msg.Role,
				Content: contentParts(msg.Parts),
			})
		}
		aipapi.SetMessageEnvelopes(items[start:], msg, aipapi.MessageOriginMessages)
	}
	ordered := aipapi.Call{Items: items}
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
	require.Equal(t, HighWatermark{ItemCount: 9, Digest: "a4f23fe7f7a129c261958e5aa1b039efc57ecf86ba36186d8a7a4c1cc2abe775"}, first.HighWatermark)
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
