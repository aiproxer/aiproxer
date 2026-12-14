package openailegacy_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	frontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestOrderedChatDecodeResumeCarriesNoMessageMirror(t *testing.T) {
	const first = `{"role":"assistant","function_call":{"name":"work","arguments":"not JSON {"}}`
	const second = `{"role":"assistant","function_call":{"id":"supplied","name":"next","arguments":" \t "}}`
	body := []byte(`{"model":"m","messages":[` + first + `]}`)
	d, records, err := frontend.DecodeChatRequestResume(body, resumeOpts(), prefixreuse.VerifiedPrefix{})
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, prefixreuse.DecodedItems, records[0].Outcome)
	require.Equal(t, aipapi.Message{}, records[0].Message)
	require.Equal(t, d.Call.Items, records[0].Items)
	snapshot := aipapi.CloneCall(*d.Call)
	resumed, staged, err := frontend.DecodeChatRequestResume([]byte(`{"model":"m","messages":[`+first+`,`+second+`]}`), resumeOpts(), prefixreuse.VerifiedPrefix{Present: true, SourceCount: 2, Items: records})
	require.NoError(t, err)
	cold := mustColdDecode(t, `{"model":"m","messages":[`+first+`,`+second+`]}`)
	assertDecodedChatEqual(t, cold, resumed)
	require.Equal(t, snapshot, *d.Call, "suffix decode must not mutate the verified prefix")
	require.Equal(t, "chat-function-0", resumed.Call.Items[0].ToolCall.CallID)
	require.Equal(t, "supplied", resumed.Call.Items[1].ToolCall.CallID)
	require.Equal(t, " \t ", resumed.Call.Items[1].ToolCall.Arguments)
	for _, record := range staged {
		require.Equal(t, aipapi.Message{}, record.Message)
		require.Equal(t, prefixreuse.DecodedItems, record.Outcome)
	}
}

func TestOrderedChatPartialMalformedCallKeepsUnavailableCoverage(t *testing.T) {
	t.Parallel()
	const body = `{"model":"m","messages":[{"role":"system","content":"policy"},{"role":"assistant","content":"kept","tool_calls":[{"id":"dropped","type":"function","function":{"name":"","arguments":"{}"}}]},{"role":"user","content":"continue"}]}`
	cold := mustColdDecode(t, body)
	staged, records := mustResumeDecode(t, body, emptyPrefix())
	require.Len(t, records, 3)
	for i, record := range records {
		require.Equal(t, i, record.SourceIndex)
		require.Equal(t, prefixreuse.DecodedItems, record.Outcome)
		require.Equal(t, aipapi.Message{}, record.Message)
		require.Len(t, record.Items, 1)
		require.Equal(t, staged.Call.Items[i], record.Items[0])
	}
	prefixSnapshot := aipapi.CloneCall(*staged.Call)
	replayed, replayedRecords := mustResumeDecode(t, body, prefixreuse.VerifiedPrefix{Present: true, SourceCount: 3, RetainedSourceCount: 3, Items: records})
	reused, reusedRecords := mustResumeDecode(t, body, prefixreuse.VerifiedPrefix{Present: true, SourceCount: 3, RetainedSourceCount: 2, Items: records[:2]})
	require.Equal(t, records, replayedRecords)
	require.Equal(t, records, reusedRecords)
	require.Equal(t, prefixSnapshot, *staged.Call, "replay and suffix decoding must not mutate staged items")
	for _, path := range []struct {
		name    string
		decoded *frontend.DecodedChat
	}{
		{"cold", cold},
		{"staged", staged},
		{"replayed", replayed},
		{"reused_prefix_with_suffix", reused},
	} {
		t.Run(path.name, func(t *testing.T) {
			d := path.decoded
			require.NoError(t, d.Call.Validate())
			require.True(t, d.Call.HasItemAuthority())
			require.Empty(t, d.Call.Instructions)
			require.Len(t, d.Call.Items, 3)
			for i, want := range []struct {
				role aipapi.Role
				text string
			}{{aipapi.RoleSystem, "policy"}, {aipapi.RoleAssistant, "kept"}, {aipapi.RoleUser, "continue"}} {
				item := d.Call.Items[i]
				require.Equal(t, aipapi.ItemKindMessage, item.Kind)
				require.Equal(t, want.role, item.Role)
				require.Len(t, item.Content, 1)
				require.Equal(t, want.text, item.Content[0].Text)
				require.Nil(t, item.ToolCall)
				require.Nil(t, item.ToolResult)
				require.NotNil(t, item.MessageEnvelope)
				require.Equal(t, i == 1, item.MessageEnvelope.ToolCorrelationUnavailable)
			}
			require.False(t, d.DirectiveSourceMappingComplete, "a partial malformed-call omission must disable source coverage")
			assertDecodedChatEqual(t, cold, d)
		})
	}
}

func TestOrderedChatPartialMalformedCallMarksSurvivingCalls(t *testing.T) {
	t.Parallel()
	body := `{"model":"m","messages":[{"role":"assistant","content":"kept","tool_calls":[{"id":"dropped","type":"function","function":{"name":"","arguments":"{}"}},{"id":"survived","type":"function","function":{"name":"work","arguments":" { \"x\" : 1 } "}}]}]}`
	d := mustColdDecode(t, body)
	require.NoError(t, d.Call.Validate())
	require.Len(t, d.Call.Items, 2)
	require.Equal(t, "kept", d.Call.Items[0].Content[0].Text)
	require.Equal(t, &aipapi.ToolCallItem{CallID: "survived", Name: "work", Arguments: ` { "x" : 1 } `}, d.Call.Items[1].ToolCall)
	for _, item := range d.Call.Items {
		require.NotNil(t, item.MessageEnvelope)
		require.True(t, item.MessageEnvelope.ToolCorrelationUnavailable)
	}
	require.False(t, d.DirectiveSourceMappingComplete)
}

func TestOrderedChatUnavailableCorrelationIsExplicitAndNarrow(t *testing.T) {
	d, err := frontend.DecodeChatRequest([]byte(`{"model":"m","messages":[{"role":"tool","tool_call_id":"past","content":"answer"}]}`), resumeOpts())
	require.NoError(t, err)
	require.NoError(t, d.Call.Validate())
	require.True(t, d.Call.Items[0].MessageEnvelope.ToolCorrelationUnavailable)
	strict := aipapi.CloneCall(*d.Call)
	strict.Items[0].MessageEnvelope.ToolCorrelationUnavailable = false
	require.ErrorContains(t, strict.Validate(), "orphan tool result")
	mixed := aipapi.CloneCall(*d.Call)
	mixed.Items = append(mixed.Items, aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "other", Output: "native"}})
	require.ErrorContains(t, mixed.Validate(), "orphan tool result", "a source compatibility marker must not loosen native siblings")
	broken := aipapi.CloneCall(*d.Call)
	broken.Items[0].MessageEnvelope.Count = 2
	require.ErrorContains(t, broken.Validate(), "original message group")
}

func TestOrderedChatExpansionRetainsMessageAndPartBounds(t *testing.T) {
	calls := make([]string, aipapi.MaxPartsPerMessage)
	for i := range calls {
		calls[i] = fmt.Sprintf(`{"id":"c%d","type":"function","function":{"name":"f","arguments":"{}"}}`, i)
	}
	for _, text := range []string{"", `"content":"one extra part",`} {
		d, err := frontend.DecodeChatRequest([]byte(`{"model":"m","messages":[{"role":"assistant",`+text+`"tool_calls":[`+strings.Join(calls, ",")+`]}]}`), resumeOpts())
		require.NoError(t, err)
		if text == "" {
			require.NoError(t, d.Call.Validate())
			require.Len(t, aipapi.AuthorityOccurrences(*d.Call), aipapi.MaxPartsPerMessage)
		} else {
			require.ErrorContains(t, d.Call.Validate(), "parts per message")
		}
	}
	messages := strings.TrimSuffix(strings.Repeat(`{"role":"user","content":"x"},`, 4097), ",")
	_, err := frontend.DecodeChatRequest([]byte(`{"model":"m","messages":[`+messages+`]}`), resumeOpts())
	require.Error(t, err, "expansion is not permission for more source messages")
}

func TestOrderedChatRawResultsPreserveWireValues(t *testing.T) {
	for _, raw := range []string{`"{\"x\":1}"`, ` { "x" : [1,true] } `, `false`, `1.20e+3`, `["a",null]`} {
		d, err := frontend.DecodeChatRequest([]byte(`{"model":"m","messages":[{"role":"tool","tool_call_id":"past","content":`+raw+`}]}`), resumeOpts())
		require.NoError(t, err)
		// RawMessage excludes separator whitespace but retains the value's exact bytes.
		require.Equal(t, strings.TrimSpace(raw), d.Call.Items[0].ToolResult.Output)
		require.True(t, d.Call.Items[0].ToolResult.RawOutput)
		encoded, err := json.Marshal(d.Call.Items)
		require.NoError(t, err)
		var items []aipapi.Item
		require.NoError(t, json.Unmarshal(encoded, &items))
		require.Equal(t, d.Call.Items, items)
	}
}
