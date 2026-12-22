package anthropicmessages_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func unsignedThinkingCall(parts ...aipapi.ContentPart) aipapi.Call {
	return aipapi.Call{
		ID: "anthropic-unsigned-thinking",
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: parts},
		},
	}
}

func textContentPart(text string) aipapi.ContentPart {
	return aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: text}
}

func hasDialect(support aipapi.ReasoningReplaySupport, d aipapi.ReasoningDialect) bool {
	return slices.ContainsFunc(support.Dialects, func(x aipapi.ReasoningDialect) bool {
		return aipapi.NormalizeReasoningDialect(x) == d
	})
}

func newAnthropicTestBackend() execbackend.Backend {
	return anthropicmessages.NewBackend(anthropicmessages.Config{BaseURL: "https://provider.invalid", APIKey: "test-key"})
}

func TestEffectiveReplaySupport_UnsignedThinkingWithheld3402(t *testing.T) {
	t.Parallel()
	be := newAnthropicTestBackend()
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "claude-sonnet-5"}}
	ctx := context.Background()

	standaloneUnsigned := aipapi.Call{
		ID: "anthropic-unsigned-standalone",
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindReasoning, ID: "rs1", Status: aipapi.ItemStatusCompleted, Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "plan"}}},
			{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}}},
		},
	}
	legacyUnsigned := aipapi.Call{
		ID: "anthropic-unsigned-legacy",
		Instructions: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: "hi"}}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
				{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "plan"}},
				{Kind: aipapi.PartText, Text: "answer"},
			}},
		},
	}
	messyDialectPart := thinkingContentPart("plan", "")
	messyDialectPart.Reasoning.Dialect = " Anthropic.Thinking.V1 "
	toolResultUnsigned := aipapi.Call{
		ID: "anthropic-unsigned-tool-result",
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindToolCall, ID: "tc1", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "lookup", Arguments: `{}`}},
			{Kind: aipapi.ItemKindToolResult, ID: "tr1", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "c1", Parts: []aipapi.ContentPart{thinkingContentPart("plan", ""), textContentPart("kept")}}},
		},
	}

	cases := []struct {
		name         string
		call         aipapi.Call
		wantThinking bool
		wantRedacted bool
	}{
		{name: "signed thinking", call: unsignedThinkingCall(thinkingContentPart("plan", "sig-a"), textContentPart("answer")), wantThinking: true, wantRedacted: true},
		{name: "signed empty-text thinking", call: unsignedThinkingCall(thinkingContentPart("", "sig-a"), textContentPart("answer")), wantThinking: true, wantRedacted: true},
		{name: "unsigned thinking", call: unsignedThinkingCall(thinkingContentPart("plan", ""), textContentPart("answer")), wantThinking: false, wantRedacted: true},
		{name: "whitespace-only signature", call: unsignedThinkingCall(thinkingContentPart("plan", "   "), textContentPart("answer")), wantThinking: false, wantRedacted: true},
		{name: "mixed signed and unsigned thinking", call: unsignedThinkingCall(thinkingContentPart("plan", "sig-a"), thinkingContentPart("other", ""), textContentPart("answer")), wantThinking: false, wantRedacted: true},
		{name: "unsigned thinking with messy dialect casing", call: unsignedThinkingCall(messyDialectPart, textContentPart("answer")), wantThinking: false, wantRedacted: true},
		{name: "redacted only", call: unsignedThinkingCall(redactedContentPart("opaque-blob"), textContentPart("answer")), wantThinking: true, wantRedacted: true},
		{name: "unsigned thinking plus redacted", call: unsignedThinkingCall(thinkingContentPart("plan", ""), redactedContentPart("opaque-blob"), textContentPart("answer")), wantThinking: false, wantRedacted: true},
		{name: "standalone unsigned reasoning item", call: standaloneUnsigned, wantThinking: false, wantRedacted: true},
		{name: "legacy unsigned thinking part", call: legacyUnsigned, wantThinking: false, wantRedacted: true},
		{name: "unsigned thinking in tool-result parts", call: toolResultUnsigned, wantThinking: false, wantRedacted: true},
		{name: "no reasoning", call: unsignedThinkingCall(textContentPart("answer")), wantThinking: true, wantRedacted: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := execbackend.EffectiveReplaySupport(ctx, be, tc.call, cand)
			if hasDialect(got, aipapi.ReasoningDialectAnthropicThinkingV1) != tc.wantThinking {
				t.Fatalf("thinking dialect claim = %v, want present=%v (dialects %v)", got.Dialects, tc.wantThinking, got.Dialects)
			}
			if hasDialect(got, aipapi.ReasoningDialectAnthropicRedactedThinkingV1) != tc.wantRedacted {
				t.Fatalf("redacted dialect claim = %v, want present=%v (dialects %v)", got.Dialects, tc.wantRedacted, got.Dialects)
			}
		})
	}
}

// admitAnthropic3402 mirrors the executor admission wiring
// (executor_admission.go): effective caps, replay and dialect support for
// the backend, a legacy projection target from those facts, and the frozen
// baseline derived from the call.
func admitAnthropic3402(t *testing.T, call aipapi.Call, policy aipapi.AttemptPolicy) aipapi.CandidateAdmissionResult {
	t.Helper()
	be := newAnthropicTestBackend()
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "claude-sonnet-5"}}
	ctx := context.Background()
	caps := execbackend.EffectiveCaps(ctx, be, call, cand)
	if _, ok := caps[aipapi.CapabilityReasoningReplay]; !ok {
		t.Fatal("fixture backend caps must statically claim reasoning_replay")
	}
	replay, dialect := execbackend.EffectiveReplayDialectSupport(ctx, be, call, cand)
	frozen := aipapi.DeriveProtocolRequirements(call)
	return aipapi.AdmitCandidate(aipapi.CandidateAdmissionInput{
		Call:               call,
		BackendCaps:        caps,
		ReplaySupport:      replay,
		DialectSupport:     dialect,
		ProjectionTarget:   aipapi.LegacyProjectionTargetFromCaps(caps, replay),
		FrozenRequirements: &frozen,
		AttemptPolicy:      policy,
	})
}

func TestAdmission_UnsignedThinking3402(t *testing.T) {
	t.Parallel()
	signed := unsignedThinkingCall(thinkingContentPart("plan", "sig-a"), textContentPart("answer"))
	signedEmptyText := unsignedThinkingCall(thinkingContentPart("", "sig-a"), textContentPart("answer"))
	redactedOnly := unsignedThinkingCall(redactedContentPart("opaque-blob"), textContentPart("answer"))
	unsigned := unsignedThinkingCall(thinkingContentPart("plan", ""), textContentPart("answer"))
	mixed := unsignedThinkingCall(thinkingContentPart("plan", "sig-a"), thinkingContentPart("other", ""), textContentPart("answer"))
	unsignedToolResult := aipapi.Call{
		ID: "anthropic-unsigned-tool-result",
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindToolCall, ID: "tc1", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "lookup", Arguments: `{}`}},
			{Kind: aipapi.ItemKindToolResult, ID: "tr1", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "c1", Parts: []aipapi.ContentPart{thinkingContentPart("plan", ""), textContentPart("kept")}}},
		},
	}

	for _, tc := range []struct {
		name string
		call aipapi.Call
	}{
		{name: "signed", call: signed},
		{name: "signed empty text", call: signedEmptyText},
		{name: "redacted only", call: redactedOnly},
	} {
		for _, policy := range []aipapi.AttemptPolicy{aipapi.AttemptLogSkip, aipapi.AttemptReject} {
			t.Run(tc.name+" lossless under "+string(policy), func(t *testing.T) {
				t.Parallel()
				got := admitAnthropic3402(t, tc.call, policy)
				if got.Kind != aipapi.NegotiationLossless {
					t.Fatalf("policy %s must stay lossless, got kind=%s err=%v", policy, got.Kind, got.Err())
				}
			})
		}
	}

	for _, tc := range []struct {
		name string
		call aipapi.Call
	}{
		{name: "unsigned", call: unsigned},
		{name: "mixed signed and unsigned", call: mixed},
		{name: "unsigned in tool-result parts", call: unsignedToolResult},
	} {
		t.Run(tc.name+" rejects under reject", func(t *testing.T) {
			t.Parallel()
			got := admitAnthropic3402(t, tc.call, aipapi.AttemptReject)
			if got.Kind != aipapi.NegotiationReject {
				t.Fatalf("reject policy must exclude the candidate, got kind=%s err=%v", got.Kind, got.Err())
			}
		})
		t.Run(tc.name+" downgrades under log_skip", func(t *testing.T) {
			t.Parallel()
			got := admitAnthropic3402(t, tc.call, aipapi.AttemptLogSkip)
			if got.Kind != aipapi.NegotiationDowngrade {
				t.Fatalf("log_skip must downgrade to a per-attempt strip, got kind=%s err=%v", got.Kind, got.Err())
			}
			if !slices.Contains(got.Capability.Downgraded, aipapi.CapabilityReasoningReplay) {
				t.Fatalf("downgrade must name reasoning_replay, got %+v", got.Capability)
			}
			clone := aipapi.CloneCall(tc.call)
			if !aipapi.StripReasoningForAttempt(&clone) {
				t.Fatal("downgraded attempt clone must strip reasoning")
			}
			if err := clone.Validate(); err != nil {
				t.Fatalf("stripped clone must stay valid: %v", err)
			}
		})
	}
}

func TestParamsForCall_UnsignedThinkingFailsClosed3402(t *testing.T) {
	t.Parallel()
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "claude-sonnet-5"}}

	t.Run("unsigned fails closed beside signed and redacted", func(t *testing.T) {
		t.Parallel()
		call := unsignedThinkingCall(
			thinkingContentPart("secret-plan", ""),
			thinkingContentPart("signed-plan", "sig-a"),
			redactedContentPart("opaque-blob"),
			textContentPart("answer"),
		)
		_, err := anthropicmessages.ParamsForCall(&call, cand)
		if err == nil {
			t.Fatalf("unsigned thinking bypassing admission must fail closed, never be silently dropped")
		}
		if strings.Contains(err.Error(), "secret-plan") {
			t.Fatalf("error must not leak thinking content, got %v", err)
		}
	})

	t.Run("whitespace signature fails closed", func(t *testing.T) {
		t.Parallel()
		call := unsignedThinkingCall(thinkingContentPart("secret-plan", "  \t"), textContentPart("answer"))
		_, err := anthropicmessages.ParamsForCall(&call, cand)
		if err == nil {
			t.Fatalf("whitespace-signed thinking must fail closed, never be silently dropped")
		}
		if strings.Contains(err.Error(), "secret-plan") {
			t.Fatalf("error must not leak thinking content, got %v", err)
		}
	})

	t.Run("signed empty text kept", func(t *testing.T) {
		t.Parallel()
		call := unsignedThinkingCall(thinkingContentPart("", "sig-empty"), textContentPart("answer"))
		p, err := anthropicmessages.ParamsForCall(&call, cand)
		if err != nil {
			t.Fatalf("ParamsForCall: %v", err)
		}
		raw, _ := json.Marshal(p)
		s := string(raw)
		if !strings.Contains(s, `"type":"thinking"`) || !strings.Contains(s, `"thinking":""`) || !strings.Contains(s, `"signature":"sig-empty"`) {
			t.Fatalf("signed empty-text thinking (display: omitted) must encode, got %s", s)
		}
	})

	t.Run("only unsigned thinking errors without leaking content", func(t *testing.T) {
		t.Parallel()
		call := unsignedThinkingCall(thinkingContentPart("secret-plan-only", ""))
		_, err := anthropicmessages.ParamsForCall(&call, cand)
		if err == nil {
			t.Fatal("only-unsigned thinking must fail closed, not emit an empty or unsigned block")
		}
		if strings.Contains(err.Error(), "secret-plan-only") {
			t.Fatalf("error must not leak thinking content, got %v", err)
		}
	})
}
