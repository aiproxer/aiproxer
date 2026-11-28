package runtime

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestExecutor_executeSpan_recordsErrorWhenOpenPanicExhaustsCandidates(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ex := TestExecutor()
	ex.Store = st
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(7)
	ex.Backends = map[string]execbackend.Backend{
		"only": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				panic("open boom")
			},
		},
	}
	call := &aipapi.Call{
		Session: aipapi.SessionRef{ContinuityKey: "span-panic-open"},
		Route:   aipapi.RouteIntent{Selector: "only:model-x"},
		Messages: []aipapi.Message{{
			Role:  aipapi.RoleUser,
			Parts: []aipapi.Part{aipapi.TextPart("hi")},
		}},
	}
	_, err = ex.Execute(context.Background(), call)
	if err == nil {
		t.Fatal("expected Execute error after sole candidate open panic exhausts routing")
	}

	var execSpan sdktrace.ReadOnlySpan
	ended := rec.Ended()
	for _, s := range slices.Backward(ended) {
		if s.Name() == "aip.executor.execute" && s.Status().Code == codes.Error {
			execSpan = s
			break
		}
	}
	if execSpan == nil {
		t.Fatalf("missing failed aip.executor.execute span; ended=%d", len(ended))
	}
}

type panicExecuteSpanEnd struct{ *tracetest.SpanRecorder }

func (p panicExecuteSpanEnd) OnEnd(span sdktrace.ReadOnlySpan) {
	if span.Name() == "aip.executor.execute" {
		panic("execute span end callback failed")
	}
}

func TestExecuteClosesUnreturnedStreamWhenSpanEndPanics(t *testing.T) {
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(panicExecuteSpanEnd{tracetest.NewSpanRecorder()}))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	upstream := &countedPanicRollbackStream{ManagedEventStream: makeStreamWithEvents(aipapi.Event{Kind: aipapi.EventResponseFinished})}
	ex := TestExecutor()
	sink := &abortJoinCapture{}
	wireAbortBilling(ex, sink)
	ex.Store = st
	ex.Bus = hooks.New(hooks.Config{})
	ex.Backends = map[string]execbackend.Backend{"only": {
		Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
		Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			return upstream, nil
		},
	}}
	call := &aipapi.Call{
		Session:  aipapi.SessionRef{AuthoritativeSessionID: "span-panic-handoff", ContinuityKey: "span-panic-handoff"},
		Route:    aipapi.RouteIntent{Selector: "only:model-x"},
		Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}}},
	}
	got, err := safety.CallValue(safety.BoundaryWorker, "test_execute", func() (aipapi.EventStream, error) {
		return ex.Execute(context.Background(), call)
	})
	var panicErr *safety.PanicError
	if !errors.As(err, &panicErr) || got != nil {
		t.Fatalf("Execute = (%v, %v), want no stream and a producer panic", got, err)
	}
	if closes := upstream.closes.Load(); closes != 1 {
		t.Fatalf("upstream closes = %d, want 1", closes)
	}
	calls, legs := sink.snapshot()
	assertJoinableAbort(t, calls, legs)
	if len(legs) != 1 || legs[0].Outcome != usageevidence.LegOutcomeFailed {
		t.Fatalf("want one failed leg, got %+v", legs)
	}
	if calls[0].Outcome != usageevidence.TurnOutcomeFailed {
		t.Fatalf("call outcome = %s, want failed", calls[0].Outcome)
	}
}
