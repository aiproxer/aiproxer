package runtime_test

import (
	"context"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/plugins/features/interleavedthinking"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestExecutor_InterleavedContinuationSurfaceRemainsPortable proves that an
// interleaved turn, whose thinker and executor phases can run on different
// candidates, does not stamp a single-candidate provider-bound pin. A single
// Lineage pin would reject the other phase on the next continuation turn.
// Reasoning dialects still travel so the recorder can label streamed reasoning.
func TestExecutor_InterleavedContinuationSurfaceRemainsPortable(t *testing.T) {
	t.Parallel()
	const selector = "[thinker]thinker-be:m^exec-be:m"

	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	memoStore := interleavedthinking.NewMemoStore(4096)
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools, aipapi.CapabilityOrderedItems, aipapi.CapabilityReasoningReplay)
	backends := map[string]execbackend.Backend{
		"exec-be": *interleavedBackendWithStream(caps, nil, func() aipapi.ManagedEventStream {
			return executorTextStream("exec answer")
		}),
		"thinker-be": *interleavedBackendWithStream(caps, nil, func() aipapi.ManagedEventStream {
			return thinkerMemoStream("plan")
		}),
	}
	for id, be := range backends {
		be.ReplaySupport = aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenResponsesItemV1}}
		be.DialectSupport = aipapi.DialectSupport{
			ItemDialects:      []aipapi.DialectRequirement{{Kind: "item", Dialect: string(aipapi.ReasoningDialectOpenResponsesItemV1)}},
			ReasoningDialects: []aipapi.DialectRequirement{{Kind: "reasoning", Dialect: string(aipapi.ReasoningDialectOpenResponsesItemV1)}},
		}
		backends[id] = be
	}

	ex := runtime.TestExecutor()
	ex.Store = st
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(2)
	ex.Backends = backends
	ex.InterleavedProcessor = runtime.NewTestInterleavedProcessor(t, interleavedthinking.Config{
		Instructions:          "Think step by step.",
		StreamToClient:        "visible",
		MaxMemoBytes:          4096,
		RegularTurnsRemaining: 2,
	}, memoStore)
	runtime.RegisterTestMemoStore(ex, memoStore)
	ex.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(ex.Bus, extensions.SnapshotOptions{})
	wireInterleavedTestSteering(ex)

	first := interleavedBaseCall(selector)
	firstStream, err := ex.Execute(context.Background(), first)
	if err != nil {
		t.Fatalf("first execute: %v", err)
	}
	if _, err := aipapi.Collect(context.Background(), firstStream); err != nil {
		t.Fatalf("first collect: %v", err)
	}

	var mu sync.Mutex
	var surfaces []routing.ContinuationSurface
	ctx := routing.WithContinuationSurfaceObserver(context.Background(), func(surface routing.ContinuationSurface) {
		mu.Lock()
		surfaces = append(surfaces, surface)
		mu.Unlock()
	})
	second := interleavedBaseCall(selector)
	second.Items = append(second.Items, aipapi.Item{
		Kind: aipapi.ItemKindReasoning,
		Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenResponsesItemV1,
			Text:    "previous visible reasoning",
		}},
	})
	resumeInterleavedCall(first, second)
	stream, err := ex.Execute(ctx, second)
	if err != nil {
		t.Fatalf("second execute: %v", err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatalf("second collect: %v", err)
	}

	mu.Lock()
	got := append([]routing.ContinuationSurface(nil), surfaces...)
	mu.Unlock()
	if len(got) == 0 {
		t.Fatal("no continuation surfaces observed for interleaved turn")
	}
	for _, surface := range got {
		if surface.ProviderBound || len(surface.NativeRequirements) != 0 {
			t.Fatalf("interleaved turn emitted a provider-bound surface for one candidate: %+v (all=%+v)", surface, got)
		}
		if len(surface.ReasoningDialects) == 0 {
			t.Fatalf("interleaved surface lost reasoning dialects for recorder labeling: %+v", surface)
		}
	}
}
