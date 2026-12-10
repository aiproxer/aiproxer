package gemini_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/geminigenerate"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/gemini"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func decodeGeminiToolHistory(t *testing.T) *aipapi.Call {
	t.Helper()
	body := []byte(`{
  "systemInstruction": {"parts": [{"text": "Be brief."}]},
  "contents": [
    {"role": "user", "parts": [{"text": "Weather?"}]},
    {"role": "model", "parts": [{"functionCall": {"name": "get_weather", "args": {"city": "NY"}}}]},
    {"role": "user", "parts": [{"functionResponse": {"name": "get_weather", "response": {"temperature": 22, "unit": "C"}}}]}
  ],
  "tools": [{"functionDeclarations": [{"name": "get_weather", "description": "Get weather", "parameters": {"type": "object", "properties": {"city": {"type": "string"}}}}]}]
}`)
	d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash",
		Model:         "gemini-2.0-flash",
	})
	require.NoError(t, err)
	require.NoError(t, d.Call.Validate())
	require.Empty(t, d.Call.Messages)
	require.Len(t, d.Call.Instructions, 1)
	require.Equal(t, aipapi.RoleSystem, d.Call.Instructions[0].Role)
	require.Equal(t, `"gemini-2.0-flash"`, string(d.Call.Extensions["gemini.model"]))
	require.Equal(t, `"gemini-call-"`, string(d.Call.Extensions[aipapi.GeminiSyntheticToolIDPrefixExtension]))
	require.Len(t, d.Call.Items, 3)
	require.Equal(t, aipapi.ItemKindMessage, d.Call.Items[0].Kind)
	require.Equal(t, aipapi.ItemKindToolCall, d.Call.Items[1].Kind)
	require.NotNil(t, d.Call.Items[1].ToolCall)
	require.Equal(t, "gemini-call-1", d.Call.Items[1].ToolCall.CallID)
	require.Equal(t, "get_weather", d.Call.Items[1].ToolCall.Name)
	require.Equal(t, aipapi.ItemKindToolResult, d.Call.Items[2].Kind)
	require.NotNil(t, d.Call.Items[2].ToolResult)
	require.Equal(t, "gemini-call-1", d.Call.Items[2].ToolResult.CallID)
	require.Equal(t, "get_weather", d.Call.Items[2].ToolResult.Name)
	require.Len(t, d.Call.Tools, 1)
	return d.Call
}

func adaptGeminiToolHistoryForLegacy(t *testing.T) aipapi.Call {
	t.Helper()
	adapted, err := aipapi.AdaptCallForCandidate(*decodeGeminiToolHistory(t),
		aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
	require.NoError(t, err)
	require.Empty(t, adapted.Items)
	require.Len(t, adapted.Messages, 3)
	require.Len(t, adapted.Instructions, 1)
	return adapted
}

func TestGeminiItemsRoundTrip_sameProviderGeminiGenerateWire(t *testing.T) {
	t.Parallel()
	adapted := adaptGeminiToolHistoryForLegacy(t)
	require.Equal(t, aipapi.RoleAssistant, adapted.Messages[1].Role)
	require.Equal(t, aipapi.PartJSON, adapted.Messages[1].Parts[0].Kind)
	require.Equal(t, "gemini-call-1", adapted.Messages[1].Parts[0].ToolCallID)
	require.Equal(t, "get_weather", adapted.Messages[1].Parts[0].ToolName)
	require.Equal(t, aipapi.PartToolResult, adapted.Messages[2].Parts[0].Kind)
	require.Equal(t, "gemini-call-1", adapted.Messages[2].Parts[0].ToolCallID)

	sp, err := geminigenerate.StreamParamsForCall(&adapted,
		routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}})
	require.NoError(t, err)
	contentsJSON, err := json.Marshal(sp.Contents)
	require.NoError(t, err)
	systemJSON, err := json.Marshal(sp.Config.SystemInstruction)
	require.NoError(t, err)
	wire := string(contentsJSON) + string(systemJSON)
	require.Contains(t, wire, "Weather?")
	require.Contains(t, wire, "Be brief.")
	require.Contains(t, wire, `"functionCall"`)
	require.Contains(t, wire, "get_weather")
	require.Contains(t, wire, "NY")
	require.Contains(t, wire, `"functionResponse"`)
	require.Contains(t, wire, "temperature")
}

func TestGeminiItemsRoundTrip_crossProviderAnthropicWire(t *testing.T) {
	t.Parallel()
	adapted := adaptGeminiToolHistoryForLegacy(t)
	params, err := anthropicmessages.ParamsForCall(&adapted,
		routing.AttemptCandidate{Primary: routing.Primary{Model: "claude-fixture"}})
	require.NoError(t, err)
	raw, err := json.Marshal(params)
	require.NoError(t, err)
	wire := string(raw)
	require.Contains(t, wire, "Be brief.")
	require.Contains(t, wire, `"tool_use"`)
	require.Contains(t, wire, "gemini-call-1")
	require.Contains(t, wire, "get_weather")
	require.Contains(t, wire, "NY")
	require.Contains(t, wire, `"tool_result"`)
	require.Contains(t, wire, "temperature")
}
