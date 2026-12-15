package anthropic_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func decodeOrderedAnthropic(t *testing.T, messages string) *anthropic.DecodedMessage {
	t.Helper()
	d, err := anthropic.DecodeMessageRequest([]byte(`{"model":"fixture","max_tokens":64,"system":"request policy","messages":[`+messages+`]}`), anthropic.DecodeOptions{RouteSelector: "backend:fixture"})
	require.NoError(t, err)
	require.True(t, d.Call.HasItemAuthority())
	require.NoError(t, d.Call.Validate())
	return d
}

func TestOrderedAnthropic_RequestEnvelopeKeepsExistingBlockAcceptance(t *testing.T) {
	d, err := anthropic.DecodeMessageRequest([]byte(`{"model":"fixture","max_tokens":64,"system":[{"type":"tool_use","id":"c","name":"work","input":{"x":1}},{"type":"tool_result","tool_use_id":"c","content":"done"}],"messages":[{"role":"user","content":"question"}]}`), anthropic.DecodeOptions{RouteSelector: "backend:fixture"})
	require.NoError(t, err)
	require.NoError(t, d.Call.Validate())
	require.True(t, d.Call.HasItemAuthority())
	require.Len(t, d.Call.Instructions, 1)
	require.Equal(t, aipapi.PartJSON, d.Call.Instructions[0].Parts[0].Kind)
	require.Equal(t, `{"x":1}`, string(d.Call.Instructions[0].Parts[0].Content))
	require.Equal(t, aipapi.PartToolResult, d.Call.Instructions[0].Parts[1].Kind)
	require.Equal(t, "done", d.Call.Instructions[0].Parts[1].Text)
}

func TestOrderedAnthropic_DirectGroupsAndExactArguments(t *testing.T) {
	d := decodeOrderedAnthropic(t, `{"role":"user","content":"question"},
	{"role":"system","content":"inline policy"},
	{"role":"assistant","content":[{"type":"text","text":"before"},{"type":"tool_use","id":"c","name":"work","input":{ "b":2, "a":1 }},{"type":"text","text":"after"}]},
	{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":[{"type":"text","text":" first\n"},{"type":"text","text":"second "}]},{"type":"text","text":"continue"}]}`)
	require.Len(t, d.Call.Items, 7)
	require.Equal(t, "request policy", d.Call.Instructions[0].Parts[0].Text)
	require.Equal(t, aipapi.RoleSystem, d.Call.Items[1].Role)
	require.Equal(t, "inline policy", d.Call.Items[1].Content[0].Text)
	require.Equal(t, `{ "b":2, "a":1 }`, d.Call.Items[3].ToolCall.Arguments)
	require.Equal(t, "work", d.Call.Items[3].ToolCall.Name)
	require.Equal(t, " first\nsecond ", d.Call.Items[5].ToolResult.Output)
	for i := 2; i < 5; i++ {
		require.Equal(t, i-2, d.Call.Items[i].MessageEnvelope.Index)
		require.Equal(t, 3, d.Call.Items[i].MessageEnvelope.Count)
		require.Equal(t, d.Call.Items[2].MessageEnvelope.GroupID, d.Call.Items[i].MessageEnvelope.GroupID)
	}
	require.True(t, d.DirectiveSourceMappingComplete, "known expansion is complete source coverage")
}

func TestOrderedAnthropic_StringContentKeepsAuthoritativeDecoding(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{"plain multibyte", `"αβγ"`, "αβγ"},
		{"escaped", `"line1\nline2 \"q\""`, "line1\nline2 \"q\""},
		{"invalid utf8", "\"a\xff b\"", "a\uFFFD b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := decodeOrderedAnthropic(t, `{"role":"user","content":`+tc.content+`}`)
			require.Len(t, d.Call.Items, 1)
			require.Len(t, d.Call.Items[0].Content, 1)
			require.Equal(t, tc.want, d.Call.Items[0].Content[0].Text)
		})
	}
}

func TestOrderedAnthropic_UnavailableCorrelationIsExplicitAndNarrow(t *testing.T) {
	for _, messages := range []string{
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"past","content":null}]}`,
		`{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"work","input":{}},{"type":"tool_use","id":"c","name":"work","input":{}}]}`,
	} {
		d := decodeOrderedAnthropic(t, messages)
		require.False(t, d.DirectiveSourceMappingComplete)
		for _, item := range d.Call.Items {
			require.True(t, item.MessageEnvelope.ToolCorrelationUnavailable)
		}
		strict := aipapi.CloneCall(*d.Call)
		for i := range strict.Items {
			strict.Items[i].MessageEnvelope.ToolCorrelationUnavailable = false
		}
		require.Error(t, strict.Validate())
		native := aipapi.CloneCall(*d.Call)
		native.Items = append(native.Items, aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "another-orphan"}})
		require.Error(t, native.Validate())
	}
}

func TestOrderedAnthropic_ExpansionAndArgumentBounds(t *testing.T) {
	call := `{"role":"assistant","content":[{"type":"text","text":"before"},{"type":"tool_use","id":"c","name":"work","input":{"patch":"` + strings.Repeat("x", 300*1024) + `"}}]}`
	messages := call + strings.Repeat(`,{"role":"user","content":"next"}`, aipapi.MaxItems-1)
	d := decodeOrderedAnthropic(t, messages)
	require.Len(t, d.Call.Items, aipapi.MaxItems+1)
	require.Greater(t, len(d.Call.Items[1].ToolCall.Arguments), aipapi.MaxToolParametersBytes)
	require.True(t, d.DirectiveSourceMappingComplete)
	native := aipapi.CloneCall(*d.Call)
	native.Items = []aipapi.Item{native.Items[1]}
	native.Items[0].MessageEnvelope = nil
	require.Error(t, native.Validate(), "native arguments retain the smaller bound")
}

func TestOrderedAnthropic_OriginalCacheCoordinatesAfterExpansion(t *testing.T) {
	body := []byte(`{"model":"fixture","max_tokens":64,"messages":[
	{"role":"system","content":[]},
	{"role":"assistant","content":[{"type":"text","text":"before"},{"type":"tool_use","id":"c","name":"work","input":{}},{"type":"text","text":"after","cache_control":{"type":"ephemeral"}}]},
	{"role":"user","content":[{"type":"tool_result","tool_use_id":"c"},{"type":"text","text":"continue","cache_control":{"type":"ephemeral"}}]}]}`)
	d, err := anthropic.DecodeMessageRequest(body, anthropic.DecodeOptions{RouteSelector: "backend:fixture"})
	require.NoError(t, err)
	require.True(t, d.Call.HasItemAuthority())
	require.Len(t, d.Call.Items, 5)
	anchors, present, err := d.Call.OrderedCacheBreakpoints()
	require.NoError(t, err)
	require.True(t, present)
	require.Len(t, anchors, 2)
	require.Equal(t, "message:0:2", fmt.Sprintf("%s:%d:%d", anchors[0].Scope, anchors[0].Index, anchors[0].PartIndex))
	require.Equal(t, "message:1:1", fmt.Sprintf("%s:%d:%d", anchors[1].Scope, anchors[1].Index, anchors[1].PartIndex))
	require.NoError(t, aipapi.ResolveOrderedCacheBreakpoints(*d.Call))
	require.False(t, d.DirectiveSourceMappingComplete, "dropped source must remain unavailable")
}
