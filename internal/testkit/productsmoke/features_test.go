//go:build productsmoke

package productsmoke

import (
	"strings"
	"testing"
)

const (
	featureSystemPromptRuleID = "smoke-product"
	featureSystemPromptText   = "Follow the product smoke steering instruction."
)

// TestProduct_Features proves opt-in feature behavior through the real binary:
// configuration reaches the shipped composition, and the client still gets an
// ordinary answer while the provider receives the feature's additions.
func TestProduct_Features(t *testing.T) {
	t.Run("model_system_prompt", testModelSystemPrompt)
	t.Run("tool_name_correction", testToolNameCorrection)
}

func testModelSystemPrompt(t *testing.T) {
	t.Parallel()
	canary := newCanary(t)
	provider := newOpenAILegacyProvider(t, canary, smokeScript())
	h := startSUT(t, sutConfig{
		Canary:    canary,
		Frontends: []string{"openai-legacy"},
		Backends: []backendWiring{{
			ID:      smokeBackendID,
			Kind:    kindOpenAILegacyCompatible,
			BaseURL: provider.OpenAILegacyBaseURL(),
			Models:  []modelWiring{{Canonical: smokeCanonical, Native: smokeNative}},
		}},
		ModelSystemPrompt: &modelSystemPromptFixture{
			RuleID:       featureSystemPromptRuleID,
			ModelPattern: "^" + smokeCanonical + "$",
			Append:       featureSystemPromptText,
		},
	})
	wire := h.doJSON(t.Context(), h.BaseURL()+openAIChatPath, smokeRequestBody(true))
	failures := failureContext{sut: h, provider: provider, wire: wire}
	if err := checkOpenAIStream(wire, smokeScript(), h.evidence.redact); err != nil {
		failf(t, failures, "model-system-prompt: %v", err)
	}
	if got := provider.RequestCount(); got != 1 {
		failf(t, failures, "model-system-prompt: provider received %d requests, want exactly 1 (no retries)", got)
	}
	// The configured instruction is a standalone system message in the stable
	// prefix: after the client's own system instruction, ahead of its
	// history. Neither message is edited nor merged. This is the documented
	// stable_prefix placement (docs/conversation-view.md), not overlay-first.
	wantMessages := []chatMessage{
		{Role: "system", Content: smokeSystemInstruction},
		{Role: "system", Content: featureSystemPromptText},
		{Role: "user", Content: smokeUserMessage},
	}
	if err := checkTranslatedChat(provider.Requests()[0], wantMessages, smokeTools(), h.evidence.redact); err != nil {
		failf(t, failures, "model-system-prompt: %v", err)
	}
	// The readiness probes exercise a different logical model through the same
	// binary. Exact message equality proves the rule selects rather than injects
	// everywhere: a non-matching model keeps only its own user message.
	ready := h.ReadyProvider().Requests()
	if len(ready) == 0 {
		failf(t, failures, "model-system-prompt: readiness provider recorded no requests")
	}
	readyFailures := failureContext{sut: h, provider: h.ReadyProvider(), wire: wire}
	wantReady := []chatMessage{{Role: "user", Content: readyProbeMessage}}
	for i, req := range ready {
		if err := checkTranslatedOpenAIChat(req, readyNative, openAIChatPath, wantReady, nil, h.evidence.redact); err != nil {
			failf(t, readyFailures, "model-system-prompt: readiness request %d: %v", i, err)
		}
	}
	t.Logf("model-system-prompt passed: %d provider request(s), %d readiness request(s), evidence %s",
		provider.RequestCount(), len(ready), h.evidence.dir)
}

// testToolNameCorrection proves the opt-in correction through the real
// binary: the provider first invents a tool name, the proxy hides a second
// upstream request carrying the correction behind one client exchange, and
// the client receives only the corrected call. This journey replaces the
// POSIX-only scripts/feature-stub-smoke.sh scenario of the same name.
func testToolNameCorrection(t *testing.T) {
	t.Parallel()
	const inventedName = "invented_tool"
	usage := fakeUsage{PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18}
	corrected := fakeScript{
		Model: smokeNative,
		ToolCall: &fakeToolCall{
			ID:        "call_b2",
			Name:      smokeToolName,
			Arguments: `{"location":"NYC"}`,
		},
		Usage: usage,
	}
	canary := newCanary(t)
	provider := newOpenAILegacyProvider(t, canary, fakeScript{
		Model: smokeNative,
		ToolCall: &fakeToolCall{
			ID:        "call_b1",
			Name:      inventedName,
			Arguments: `{"q":"x"}`,
		},
		Usage: usage,
	})
	provider.SetScripts([]fakeScript{{
		Model: smokeNative,
		ToolCall: &fakeToolCall{
			ID:        "call_b1",
			Name:      inventedName,
			Arguments: `{"q":"x"}`,
		},
		Usage: usage,
	}, corrected})
	h := startSUT(t, sutConfig{
		Canary:    canary,
		Frontends: []string{"openai-legacy"},
		Backends: []backendWiring{{
			ID:      smokeBackendID,
			Kind:    kindOpenAILegacyCompatible,
			BaseURL: provider.OpenAILegacyBaseURL(),
			Models:  []modelWiring{{Canonical: smokeCanonical, Native: smokeNative}},
		}},
		ToolNameCorrection: true,
	})
	wire := h.doJSON(t.Context(), h.BaseURL()+openAIChatPath, smokeRequestBody(true))
	failures := failureContext{sut: h, provider: provider, wire: wire}
	if err := checkOpenAIStream(wire, corrected, h.evidence.redact); err != nil {
		failf(t, failures, "tool-name-correction: %v", err)
	}
	if strings.Contains(string(wire.Body), inventedName) {
		failf(t, failures, "tool-name-correction: client wire contains the invented name %q", inventedName)
	}
	// The correction is a hidden second upstream request: exactly two
	// requests reach the provider, and only the follow-up carries the
	// correction message quoting the invented name and the available tools.
	if got := provider.RequestCount(); got != 2 {
		failf(t, failures, "tool-name-correction: provider received %d requests, want exactly 2 (original plus correction)", got)
	}
	requests := provider.Requests()
	if strings.Contains(string(requests[0].Body), "Available tools:") {
		failf(t, failures, "tool-name-correction: first provider request already carries the correction message")
	}
	followUp := string(requests[1].Body)
	if !strings.Contains(followUp, "Available tools:") || !strings.Contains(followUp, inventedName) {
		failf(t, failures, "tool-name-correction: correction request must quote %q and list the available tools; body: %s", inventedName, followUp)
	}
	h.logs.Flush()
	if got := strings.Count(h.logs.Tail(0), "outcome=corrected"); got != 1 {
		failf(t, failures, "tool-name-correction: proxy log carries outcome=corrected %d time(s), want exactly 1", got)
	}
	t.Logf("tool-name-correction passed: %d provider request(s), evidence %s", provider.RequestCount(), h.evidence.dir)
}
