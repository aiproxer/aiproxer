package anthropic_test

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/anthropic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestModelCapabilities_modernClaude(t *testing.T) {
	t.Parallel()
	c := anthropic.ModelCapabilities("claude-3-5-sonnet-20241022")
	if _, ok := c[aipapi.CapabilityParallelToolCalls]; !ok {
		t.Fatal("expected parallel tool calls for modern Claude")
	}
}

func TestModelCapabilities_legacyClaude2(t *testing.T) {
	t.Parallel()
	c := anthropic.ModelCapabilities("claude-2.1")
	if _, ok := c[aipapi.CapabilityParallelToolCalls]; ok {
		t.Fatal("did not expect parallel tool calls for claude-2.x")
	}
	if _, ok := c[aipapi.CapabilityStreaming]; !ok {
		t.Fatal("expected streaming")
	}
}

func TestModelCapabilities_claudeV2Alias(t *testing.T) {
	t.Parallel()
	c := anthropic.ModelCapabilities("claude-v2.0")
	if _, ok := c[aipapi.CapabilityParallelToolCalls]; ok {
		t.Fatal("did not expect parallel tool calls for claude-v2 alias")
	}
}

// Pre-thinking Claude ids (2.x, 3 Sonnet/Opus/Haiku, 3.5) predate
// extended thinking, which arrived with Claude 3.7 Sonnet. They must not
// claim reasoning replay: admission degrades history explicitly instead
// of sending thinking blocks the model cannot honor.
func TestModelCapabilities_preThinkingNoReasoningReplayClaim(t *testing.T) {
	t.Parallel()
	cases := []struct {
		model string
		want  bool
	}{
		{"claude-2.1", false},
		{"claude-v2.0", false},
		{"claude-instant-1.2", false},
		{"claude-3-sonnet-20240229", false},
		{"claude-3-opus-20240229", false},
		{"claude-3-haiku-20240307", false},
		{"claude-3-5-sonnet-20241022", false},
		{"claude-3-5-haiku-20241022", false},
		{"claude-3-7-sonnet-20250219", true},
		{"claude-sonnet-4-5-20250929", true},
		{"claude-opus-4-1-20250805", true},
		{"claude-haiku-4-5-20251001", true},
	}
	for _, tc := range cases {
		_, ok := anthropic.ModelCapabilities(tc.model)[aipapi.CapabilityReasoningReplay]
		if ok != tc.want {
			t.Errorf("ModelCapabilities(%q) reasoning_replay=%v want %v", tc.model, ok, tc.want)
		}
	}
	// Pre-thinking Claude 3 / 3.5 keep parallel tool calls; only the
	// replay claim is withheld (legacy 2.x narrowing is unchanged).
	if _, ok := anthropic.ModelCapabilities("claude-3-5-sonnet-20241022")[aipapi.CapabilityParallelToolCalls]; !ok {
		t.Fatal("claude-3-5 must keep parallel tool calls")
	}
}

// Effective replay support must be empty for a pre-thinking candidate even
// when the call carries signed history, so admission strips it explicitly
// instead of admitting it losslessly.
func TestEffectiveReplaySupport_preThinkingModelEmpty(t *testing.T) {
	t.Parallel()
	be := anthropic.New(anthropic.Config{BaseURL: "http://127.0.0.1:1", APIKey: "k"})
	call := aipapi.Call{
		ID: "anthropic-prethinking",
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "plan", Signature: "sig-a"}},
				{Kind: aipapi.ContentPartText, Text: "answer"},
			}},
		},
	}
	for _, tc := range []struct {
		model string
		want  int
	}{
		{"claude-3-5-haiku-20241022", 0},
		{"claude-2.1", 0},
		{"claude-sonnet-4-5-20250929", 2},
	} {
		cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: "anthropic", Model: tc.model}}
		got := execbackend.EffectiveReplaySupport(context.Background(), be, call, cand)
		if len(got.Dialects) != tc.want {
			t.Errorf("model %q: dialects = %v want %d entries", tc.model, got.Dialects, tc.want)
		}
	}
}

// TestNew_nativeAdvertisesReasoningEffort pins that the native backend keeps a
// canonical effort instead of letting capability negotiation strip it.
func TestNew_nativeAdvertisesReasoningEffort(t *testing.T) {
	t.Parallel()
	be := anthropic.New(anthropic.Config{BaseURL: "http://127.0.0.1:1", APIKey: "k"})
	if _, ok := be.Caps[aipapi.CapabilityReasoning]; !ok {
		t.Fatal("native backend must advertise reasoning")
	}
}

// TestNew_compatibleDoesNotAdvertiseReasoningEffort pins the explicit
// degradation for upstreams that are not guaranteed to accept the field.
func TestNew_compatibleDoesNotAdvertiseReasoningEffort(t *testing.T) {
	t.Parallel()
	be := anthropic.New(anthropic.Config{BaseURL: "http://127.0.0.1:1", APIKey: "k", CompatibleModeAuth: true})
	if _, ok := be.Caps[aipapi.CapabilityReasoning]; ok {
		t.Fatal("compatible backend must not advertise reasoning")
	}
}
