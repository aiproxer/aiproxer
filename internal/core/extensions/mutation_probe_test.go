package extensions_test

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/state"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcatalog"
)

// The request-wide and tool-catalog stage runners probe whether each provider
// mutated the canonical call. That flag exists only inside the policy decision
// evidence record, and both evidence projections are no-ops without a seam, so a
// deployment with no policy observer must not pay for the probe. The fixtures
// below use a production-shaped trajectory (100 messages) and no-op providers,
// where the ungated probe deep-cloned the whole call once per provider (~1
// allocation per message). The ratchets measure the INCREMENTAL cost of the
// providers so the result is independent of the fixture's own clone.

const (
	mutationProbeTrajectoryMessages = 100
	mutationProbeProviders          = 3
	// mutationProbeAllocPerProvider covers the runner's own per-provider work
	// (sorted copy, bounded-call result, evidence projection). Measured 4 per
	// provider after the probe was gated; the ungated whole-trajectory deep clone
	// measured 116 per provider on the same fixture, so this budget keeps headroom
	// on both sides.
	mutationProbeAllocPerProvider = 12
)

func mutationProbeCall() aipapi.Call {
	instructions := []aipapi.Message{{
		Role:  aipapi.RoleUser,
		Parts: []aipapi.Part{aipapi.TextPart("hello world message body")},
	}}
	items := make([]aipapi.Item, 0, mutationProbeTrajectoryMessages)
	for range mutationProbeTrajectoryMessages {
		items = append(items, aipapi.Item{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello world message body"}},
		})
	}
	return aipapi.Call{ID: "mutation-probe-call", Instructions: instructions, Items: items}
}

type mutationProbeTransform struct{ id string }

func (p mutationProbeTransform) ID() string                      { return p.id }
func (mutationProbeTransform) Order() int                        { return 0 }
func (mutationProbeTransform) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailOpen }

func (mutationProbeTransform) Handle(context.Context, *aipapi.Call, request.RequestMeta, request.Services) error {
	return nil
}

type mutationProbeFilter struct{ id string }

func (f mutationProbeFilter) ID() string                      { return f.id }
func (mutationProbeFilter) Order() int                        { return 0 }
func (mutationProbeFilter) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailOpen }

func (mutationProbeFilter) Handle(context.Context, *aipapi.Call, toolcatalog.CatalogMeta, toolcatalog.Services) error {
	return nil
}

func mutationProbeTransforms(n int) []request.Transform {
	out := make([]request.Transform, 0, n)
	for i := range n {
		out = append(out, mutationProbeTransform{id: "transform-" + string(rune('a'+i))})
	}
	return out
}

func mutationProbeFilters(n int) []toolcatalog.Filter {
	out := make([]toolcatalog.Filter, 0, n)
	for i := range n {
		out = append(out, mutationProbeFilter{id: "filter-" + string(rune('a'+i))})
	}
	return out
}

type mutationProbeRunner func(ctx context.Context, call *aipapi.Call, providers int) error

func runMutationProbeTransforms(ctx context.Context, call *aipapi.Call, providers int) error {
	return extensions.RunRequestTransformStage(ctx, nil, nil, mutationProbeTransforms(providers), call, request.RequestMeta{}, request.Services{State: state.DisabledStore{}})
}

func runMutationProbeFilters(ctx context.Context, call *aipapi.Call, providers int) error {
	return extensions.RunToolCatalogFilterStage(ctx, nil, nil, mutationProbeFilters(providers), call, toolcatalog.CatalogMeta{}, toolcatalog.Services{State: state.DisabledStore{}})
}

func measureMutationProbeAllocs(ctx context.Context, run mutationProbeRunner, providers int) float64 {
	call := mutationProbeCall()
	return testing.AllocsPerRun(20, func() {
		if err := run(ctx, &call, providers); err != nil {
			panic(err)
		}
	})
}

// mutationProbeNilEmitterCtx is the production default: a DecisionEvidence value
// is attached for its timeout budget, but no policy observer is configured, so
// the emitter is nil.
func mutationProbeNilEmitterCtx() context.Context {
	return extensions.WithDecisionEvidence(context.Background(), &extensions.DecisionEvidence{
		TimeoutBudget: extensions.DefaultTimeoutBudgetSource{},
	})
}

// mutationProbeUnobservableCase is one configuration in which the mutation flag
// cannot be observed, so the probe must be skipped.
type mutationProbeUnobservableCase struct {
	name string
	ctx  context.Context
}

// mutationProbeUnobservableCases returns the configurations the ratchets cover.
// The nil-emitter case is the production default; gating the probe on the seam
// alone would reintroduce the whole-trajectory clone where nobody could observe
// its result.
func mutationProbeUnobservableCases() []mutationProbeUnobservableCase {
	return []mutationProbeUnobservableCase{
		{name: "no_evidence_seam", ctx: context.Background()},
		{name: "nil_emitter", ctx: mutationProbeNilEmitterCtx()},
	}
}

func assertMutationProbeGated(t *testing.T, run mutationProbeRunner, providerNoun string) {
	t.Helper()
	for _, c := range mutationProbeUnobservableCases() {
		t.Run(c.name, func(t *testing.T) {
			baseline := measureMutationProbeAllocs(c.ctx, run, 0)
			withProviders := measureMutationProbeAllocs(c.ctx, run, mutationProbeProviders)
			perProvider := (withProviders - baseline) / mutationProbeProviders
			if perProvider > mutationProbeAllocPerProvider {
				t.Fatalf("a no-op %s added %.1f allocations per provider with %s (%.1f -> %.1f for %d providers), want <= %d: the mutation probe must stay gated on the evidence emitter",
					providerNoun, perProvider, c.name, baseline, withProviders, mutationProbeProviders, mutationProbeAllocPerProvider)
			}
		})
	}
}

//nolint:paralleltest // AllocsPerRun reads process-wide allocation counters.
func TestRunRequestTransformStage_NoSeamSkipsMutationProbe(t *testing.T) {
	assertMutationProbeGated(t, runMutationProbeTransforms, "transform")
}

//nolint:paralleltest // AllocsPerRun reads process-wide allocation counters.
func TestRunToolCatalogFilterStage_NoSeamSkipsMutationProbe(t *testing.T) {
	assertMutationProbeGated(t, runMutationProbeFilters, "filter")
}

// mutationProbeSeamCtx attaches an evidence emitter, the configuration in which
// the mutation flag is observable and therefore must still be computed.
func mutationProbeSeamCtx() context.Context {
	return extensions.WithDecisionEvidence(context.Background(), &extensions.DecisionEvidence{
		Emitter: extensions.NewEvidenceEmitter(policydecision.NoopObserver{}, nil, false),
	})
}

func benchmarkMutationProbe(b *testing.B, run mutationProbeRunner) {
	b.Helper()
	cases := []struct {
		name string
		ctx  context.Context
		n    int
	}{
		{name: "no_seam/no_providers", ctx: context.Background()},
		{name: "no_seam/providers", ctx: context.Background(), n: mutationProbeProviders},
		{name: "nil_emitter/providers", ctx: mutationProbeNilEmitterCtx(), n: mutationProbeProviders},
		{name: "evidence_seam/providers", ctx: mutationProbeSeamCtx(), n: mutationProbeProviders},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			call := mutationProbeCall()
			b.ReportAllocs()
			for b.Loop() {
				if err := run(c.ctx, &call, c.n); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkRequestTransformStage_mutationProbe(b *testing.B) {
	benchmarkMutationProbe(b, runMutationProbeTransforms)
}

func BenchmarkToolCatalogFilterStage_mutationProbe(b *testing.B) {
	benchmarkMutationProbe(b, runMutationProbeFilters)
}
