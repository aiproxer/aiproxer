package compatmode

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestApplyCapabilityCeiling_LimitsCompoundCapsWithoutDroppingSupport(t *testing.T) {
	t.Parallel()
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools)
	ceiling := aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityVision)
	be := ApplyCapabilityCeiling(execbackend.Backend{
		ResolveSupport: func(context.Context, aipapi.Call, routing.AttemptCandidate) execbackend.SupportObservation {
			return execbackend.SupportObservation{
				Caps:    caps,
				Replay:  aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIResponsesItemV1}},
				Dialect: aipapi.DialectSupport{ItemDialects: []aipapi.DialectRequirement{{Kind: "item", Dialect: "item_reference"}}},
			}
		},
	}, ceiling)
	got := execbackend.EffectiveSupport(t.Context(), be, aipapi.Call{}, routing.AttemptCandidate{})
	if !maps.Equal(got.Caps, aipapi.NewBackendCaps(aipapi.CapabilityStreaming)) {
		t.Errorf("caps = %v, want only streaming", got.Caps)
	}
	if !slices.Equal(got.Replay.Dialects, []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIResponsesItemV1}) ||
		!slices.Equal(got.Dialect.ItemDialects, []aipapi.DialectRequirement{{Kind: "item", Dialect: "item_reference"}}) {
		t.Errorf("ceiling changed replay or dialect support: %+v", got)
	}
	if len(caps) != 2 || len(ceiling) != 2 {
		t.Fatalf("ceiling mutated input maps: caps=%v ceiling=%v", caps, ceiling)
	}
}
