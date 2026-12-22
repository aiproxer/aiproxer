package runtime_test

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	refanthropic "github.com/aiproxer/aiproxer/internal/refbackend/anthropicmessages"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// #3402: exercise the executor's per-attempt strip, not just its admission decision.
// Messages content blocks: https://platform.claude.com/docs/en/api/messages/create
func TestExecute_AnthropicMixedThinkingReplay(t *testing.T) {
	t.Parallel()
	thinking := func(text, signature string) aipapi.ContentPart {
		return aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: text, Signature: signature,
		}}
	}
	for _, policy := range []aipapi.AttemptPolicy{aipapi.AttemptLogSkip, aipapi.AttemptReject} {
		t.Run(string(policy), func(t *testing.T) {
			handler := refanthropic.NewHandler(refanthropic.Config{})
			server := httptest.NewServer(handler)
			t.Cleanup(server.Close)
			be := anthropicmessages.NewBackend(anthropicmessages.Config{BaseURL: server.URL, APIKey: testkit.SyntheticAnthropicAPIKey})
			ex, _ := routePlanLifetimeExecutor(t, map[string]execbackend.Backend{"anthropic": be})
			ex.AttemptPolicy = policy
			call := &aipapi.Call{
				Route: aipapi.RouteIntent{Selector: "anthropic:claude-sonnet-4-6"},
				Items: []aipapi.Item{
					runtimeTextItem(aipapi.RoleUser, "start"),
					{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
						thinking("signed", "sig"), thinking("unsigned", ""), {Kind: aipapi.ContentPartText, Text: "answer"},
					}},
					runtimeTextItem(aipapi.RoleUser, "continue"),
				},
			}
			stream, err := ex.Execute(t.Context(), call)
			if policy == aipapi.AttemptReject {
				require.ErrorIs(t, err, aipapi.ErrCapabilityReject)
				require.Empty(t, handler.Requests())
				return
			}
			require.NoError(t, err)
			result, err := aipapi.Collect(t.Context(), stream)
			require.NoError(t, err)
			require.Nil(t, result.TerminalError)
			require.True(t, result.FinishReceived)
			requests := handler.Requests()
			require.Len(t, requests, 1)
			var wire struct{ Messages json.RawMessage }
			require.NoError(t, json.Unmarshal(requests[0].Body, &wire))
			require.JSONEq(t, `[
    {"role":"user","content":[{"type":"text","text":"start"}]},
    {"role":"assistant","content":[{"type":"text","text":"answer"}]},
    {"role":"user","content":[{"type":"text","text":"continue"}]}
   ]`, string(wire.Messages))
		})
	}
}
