package anthropic

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// judge/F2 pins established hybrid proxy compatibility, not native Anthropic
// acceptance of nonleading tool_result blocks. Chat tool messages use the shape
// documented at https://platform.openai.com/docs/api-reference/chat/create.
func TestHybridExternal_OrderedResultsSerializeInOriginalOrder(t *testing.T) {
	for _, tt := range []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "text before result",
			content: `[{"type":"text","text":"first"},{"type":"tool_result","tool_use_id":"c","content":"done"}]`,
			want:    `[{"role":"user","content":"first"},{"role":"tool","tool_call_id":"c","content":"done"}]`,
		},
		{
			name:    "alternating text and results",
			content: `[{"type":"text","text":"first"},{"type":"tool_result","tool_use_id":"c","content":[{"type":"text","text":"done\n"},{"type":"text","text":"exact"}]},{"type":"text","text":"middle"},{"type":"tool_result","tool_use_id":"c","content":"again"},{"type":"text","text":"last"}]`,
			want:    `[{"role":"user","content":"first"},{"role":"tool","tool_call_id":"c","content":"done\nexact"},{"role":"user","content":"middle"},{"role":"tool","tool_call_id":"c","content":"again"},{"role":"user","content":"last"}]`,
		},
		{
			name:    "leading empty result",
			content: `[{"type":"tool_result","tool_use_id":"c","content":null},{"type":"text","text":"last"}]`,
			want:    `[{"role":"tool","tool_call_id":"c","content":""},{"role":"user","content":"last"}]`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(`{"model":"fixture","max_tokens":64,"messages":[{"role":"user","content":"q"},{"role":"assistant","content":[{"type":"text","text":"checking"},{"type":"tool_use","id":"c","name":"work","input":{"x":1}}]},{"role":"user","content":` + tt.content + `},{"role":"user","content":"next source message"}]}`)
			h := Handler{hybridExternal: true}
			d, err := h.spec().Decode(frontendpipe.DecodeContext{Ctx: t.Context(), Body: body, RouteSelector: "external:model"})
			require.NoError(t, err)
			require.True(t, d.Call.HasItemAuthority())
			require.NotEmpty(t, d.Call.Items)
			require.NoError(t, d.Call.Validate())
			adapted, err := aipapi.AdaptCallForCandidate(*d.Call, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
			require.NoError(t, err)
			params, err := openailegacy.ParamsForCall(&adapted, routing.AttemptCandidate{Primary: routing.Primary{Model: "fixture"}})
			require.NoError(t, err)
			wire, err := json.Marshal(params.Messages)
			require.NoError(t, err)
			want := `[{"role":"user","content":"q"},{"role":"assistant","content":"checking","tool_calls":[{"id":"c","type":"function","function":{"name":"work","arguments":"{\"x\":1}"}}]},` + tt.want[1:len(tt.want)-1] + `,{"role":"user","content":"next source message"}]`
			require.JSONEq(t, want, string(wire))
			require.True(t, d.Call.HasItemAuthority())
		})
	}
}
