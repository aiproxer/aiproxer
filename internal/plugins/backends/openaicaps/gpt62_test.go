package openaicaps

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/openrouterwire"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestGPT62NativeModels(t *testing.T) {
	for _, model := range []string{"gpt-6.2-astra", "gpt-6.2-sol"} {
		require.True(t, IsGPT62(model))
	}
	for _, model := range []string{"gpt-5.5", "gpt-6.2", "custom-gpt-6.2-sol", "other/gpt-6.2-astra", "gpt-6.2-sol-preview"} {
		require.False(t, IsGPT62(model))
	}
	require.True(t, IsOfficialEndpoint(OfficialBaseURL+"/"))
	require.False(t, IsOfficialEndpoint("https://openrouter.ai/api/v1"))
	require.False(t, IsOfficialEndpoint("https://api.openai.com.example/v1"))
}

func TestGPT62ResponsesRouteEffortOverridesBody(t *testing.T) {
	call := aipapi.Call{
		Options: aipapi.GenerationOptions{ReasoningEffort: "high"},
		Extensions: map[string]json.RawMessage{
			openrouterwire.ExtReasoning: json.RawMessage(`{"effort":"none"}`),
		},
	}
	controls, err := ResolveGPT62Controls(call, FlavorResponses)
	require.NoError(t, err)
	require.Equal(t, "high", controls.Effort)
}

func TestGPT62ChatCapsDoNotMutateHostedCaps(t *testing.T) {
	caps := GPT62ChatCaps(HostedFull)
	require.NotContains(t, caps, aipapi.CapabilityTools)
	require.NotContains(t, caps, aipapi.CapabilityParallelToolCalls)
	require.Contains(t, caps, aipapi.CapabilityStreaming)
	require.Contains(t, HostedFull, aipapi.CapabilityTools)
	require.Contains(t, HostedFull, aipapi.CapabilityParallelToolCalls)
}

func TestGPT62ChatRejectsExplicitLogprobsControls(t *testing.T) {
	t.Parallel()
	for key, value := range map[string]string{
		openaicontrols.Logprobs:    "false",
		openaicontrols.TopLogprobs: "0",
	} {
		call := aipapi.Call{Extensions: map[string]json.RawMessage{key: json.RawMessage(value)}}
		_, err := ResolveGPT62Controls(call, FlavorChat)
		require.ErrorContains(t, err, "does not support the requested")
	}
}
