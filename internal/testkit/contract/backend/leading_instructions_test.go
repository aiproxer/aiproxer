package backend_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backchat "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	backresponses "github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	anthropic "github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	gemini "github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/geminigenerate"
	frontchat "github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	frontresponses "github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOpenAILeadingInstructions_Chat(t *testing.T) {
	t.Parallel()

	decoded, err := frontchat.DecodeChatRequest([]byte(`{
		"model":"fixture","messages":[
			{"role":"system","content":[{"type":"text","text":" First\n"}]},
			{"role":"developer","content":"second"},
			{"role":"user","content":"question"}
		]
	}`), frontchat.DecodeOptions{RouteSelector: "backend:fixture"})
	require.NoError(t, err)
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "fixture"}}

	t.Run("Anthropic", func(t *testing.T) {
		legacy, err := aipapi.AdaptCallForCandidate(*decoded.Call, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
		require.NoError(t, err)
		params, err := anthropic.ParamsForCall(&legacy, cand)
		require.NoError(t, err)
		require.Len(t, params.System, 2)
		assert.Equal(t, " First\n", params.System[0].Text)
		assert.Equal(t, "second", params.System[1].Text)
		require.Len(t, params.Messages, 1)
		assert.Equal(t, "user", string(params.Messages[0].Role))
		require.Len(t, params.Messages[0].Content, 1)
		require.NotNil(t, params.Messages[0].Content[0].OfText)
		assert.Equal(t, "question", params.Messages[0].Content[0].OfText.Text)
	})

	t.Run("Gemini", func(t *testing.T) {
		legacy, err := aipapi.AdaptCallForCandidate(*decoded.Call, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
		require.NoError(t, err)
		params, err := gemini.StreamParamsForCall(&legacy, cand)
		require.NoError(t, err)
		require.NotNil(t, params.Config.SystemInstruction)
		require.Len(t, params.Config.SystemInstruction.Parts, 2)
		assert.Equal(t, " First\n", params.Config.SystemInstruction.Parts[0].Text)
		assert.Equal(t, "second", params.Config.SystemInstruction.Parts[1].Text)
		require.Len(t, params.Contents, 1)
		assert.Equal(t, "user", params.Contents[0].Role)
		require.Len(t, params.Contents[0].Parts, 1)
		assert.Equal(t, "question", params.Contents[0].Parts[0].Text)
	})

	t.Run("OpenAI", func(t *testing.T) {
		params, err := backchat.ParamsForCall(decoded.Call, cand)
		require.NoError(t, err)
		raw, err := json.Marshal(params)
		require.NoError(t, err)
		assert.Equal(t, `{"messages":[{"content":" First\n","role":"system"},{"content":"second","role":"system"},{"content":"question","role":"user"}],"model":"fixture","stream_options":{"include_usage":true}}`, string(raw))
	})
}

func TestOpenAILeadingInstructions_Responses(t *testing.T) {
	t.Parallel()

	decoded, err := frontresponses.DecodeCreateRequest([]byte(`{
		"model":"fixture","instructions":"already present","input":[
			{"type":"message","role":"developer","content":[{"type":"input_text","text":" start\n"}]},
			{"type":"message","role":"user","content":"first"},
			{"type":"message","role":"system","content":"mid-history"},
			{"type":"message","role":"assistant","content":"reply"},
			{"type":"message","role":"user","content":"last"}
		]
	}`), frontresponses.DecodeOptions{RouteSelector: "backend:fixture"})
	require.NoError(t, err)
	view, err := aipapi.ProjectItemsToLegacyView(*decoded.Call, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
	require.NoError(t, err)
	legacy := *decoded.Call
	legacy.Items, legacy.Instructions, legacy.Messages = nil, view.Instructions, view.Messages
	decoded.Call = &legacy
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "fixture"}}

	t.Run("Anthropic", func(t *testing.T) {
		params, err := anthropic.ParamsForCall(decoded.Call, cand)
		require.NoError(t, err)
		require.Len(t, params.System, 2)
		assert.Equal(t, "already present", params.System[0].Text)
		assert.Equal(t, " start\n", params.System[1].Text)
		raw, err := json.Marshal(params.Messages)
		require.NoError(t, err)
		assert.JSONEq(t, `[
			{"content":[{"text":"first","type":"text"}],"role":"user"},
			{"content":[{"text":"mid-history","type":"text"}],"role":"system"},
			{"content":[{"text":"reply","type":"text"}],"role":"assistant"},
			{"content":[{"text":"last","type":"text"}],"role":"user"}
		]`, string(raw))
	})

	t.Run("OpenAI", func(t *testing.T) {
		params, err := backresponses.ParamsForCall(decoded.Call, cand)
		require.NoError(t, err)
		raw, err := json.Marshal(params)
		require.NoError(t, err)
		assert.Equal(t, `{"instructions":"already present","input":[{"content":" start\n","role":"system"},{"content":"first","role":"user"},{"content":"mid-history","role":"system"},{"content":"reply","role":"assistant"},{"content":"last","role":"user"}],"model":"fixture"}`, string(raw))
	})

	t.Run("Gemini refuses mid-history", func(t *testing.T) {
		_, err := gemini.StreamParamsForCall(decoded.Call, cand)
		require.ErrorIs(t, err, aipapi.ErrCapabilityReject)
		assert.ErrorContains(t, err, `unsupported message role "system"`)
		assert.NotContains(t, err.Error(), "mid-history")
	})
}
