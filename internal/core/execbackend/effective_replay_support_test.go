package execbackend_test

import (
	"context"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestEffectiveReplaySupport_normalizesDedupesSortsOmitsEmpty(t *testing.T) {
	t.Parallel()
	be := execbackend.Backend{
		ReplaySupport: aipapi.ReasoningReplaySupport{
			Dialects: []aipapi.ReasoningDialect{
				"  OpenAI.Chat.Reasoning_Text.V1 ",
				"",
				"   ",
				aipapi.ReasoningDialectAnthropicThinkingV1,
				aipapi.ReasoningDialectOpenAIChatTextV1,
				aipapi.ReasoningDialectAnthropicThinkingV1,
			},
		},
	}
	got := execbackend.EffectiveReplaySupport(context.Background(), be, aipapi.Call{}, routing.AttemptCandidate{})
	want := []aipapi.ReasoningDialect{
		aipapi.ReasoningDialectAnthropicThinkingV1,
		aipapi.ReasoningDialectOpenAIChatTextV1,
	}
	if !slices.Equal(got.Dialects, want) {
		t.Fatalf("got %#v want %#v", got.Dialects, want)
	}
}

func TestSupportObservation_DoesNotMutateDeclarationsOrWidenNarrowLookups(t *testing.T) {
	t.Parallel()
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
	buffer := []aipapi.DialectRequirement{{Kind: "reasoning", Dialect: "existing"}, {Kind: "sentinel"}}
	raw := aipapi.DialectSupport{ReasoningDialects: buffer[:1]}
	replay := aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{" Anthropic.Thinking.V1 ", ""}}
	var compoundCalls int
	be := execbackend.Backend{
		Caps: caps, ReplaySupport: replay, DialectSupport: raw,
		ResolveSupport: func(context.Context, aipapi.Call, routing.AttemptCandidate) execbackend.SupportObservation {
			compoundCalls++
			return execbackend.SupportObservation{Caps: caps, Replay: replay, Dialect: raw}
		},
	}
	call, cand := aipapi.Call{}, routing.AttemptCandidate{}
	ctx := t.Context()
	got := execbackend.EffectiveSupport(ctx, be, call, cand)
	if !slices.Equal(got.Replay.Dialects, []aipapi.ReasoningDialect{aipapi.ReasoningDialectAnthropicThinkingV1}) ||
		!slices.Contains(got.Dialect.ReasoningDialects, aipapi.DialectRequirement{Kind: "reasoning", Dialect: string(aipapi.ReasoningDialectAnthropicThinkingV1)}) {
		t.Errorf("normalization and augmentation = %+v", got)
	}
	delete(got.Caps, aipapi.CapabilityStreaming)
	_ = execbackend.EffectiveReplaySupport(ctx, be, call, cand)
	_ = execbackend.EffectiveDialectSupport(ctx, be, call, cand)
	if got := execbackend.EffectiveCaps(ctx, be, call, cand); len(got) != 1 {
		t.Errorf("observation mutated static caps: %v", got)
	}
	if compoundCalls != 1 || buffer[1].Kind != "sentinel" || replay.Dialects[0] != " Anthropic.Thinking.V1 " {
		t.Errorf("compound calls = %d, dialect buffer = %v, raw replay = %v", compoundCalls, buffer, replay)
	}
}

func TestEffectiveReplaySupport_resolvePathNormalized(t *testing.T) {
	t.Parallel()
	be := execbackend.Backend{
		ResolveReplaySupport: func(context.Context, aipapi.Call, routing.AttemptCandidate) aipapi.ReasoningReplaySupport {
			return aipapi.ReasoningReplaySupport{
				Dialects: []aipapi.ReasoningDialect{" Anthropic.Thinking.V1 ", ""},
			}
		},
	}
	got := execbackend.EffectiveReplaySupport(context.Background(), be, aipapi.Call{}, routing.AttemptCandidate{})
	if len(got.Dialects) != 1 || got.Dialects[0] != aipapi.ReasoningDialectAnthropicThinkingV1 {
		t.Fatalf("got %#v", got.Dialects)
	}
}
