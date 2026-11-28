package runtime

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/largebody"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

type panicOpenDurationSink struct{ openDurationRecordingSink }

func (*panicOpenDurationSink) OnBackendOpenDuration(string, float64) {
	panic("post-acquisition observation failed")
}

type countedWireSource struct {
	*testSource
	opens, readerCloses, rootCloses atomic.Int32
}

func (s *countedWireSource) Open() (io.ReadCloser, error) {
	rc, err := s.testSource.Open()
	if err != nil {
		return nil, err
	}
	s.opens.Add(1)
	return &countedWireReader{ReadCloser: rc, closes: &s.readerCloses}, nil
}

func (s *countedWireSource) Close() error {
	s.rootCloses.Add(1)
	return s.testSource.Close()
}

type countedWireReader struct {
	io.ReadCloser
	closes *atomic.Int32
}

func (r *countedWireReader) Close() error {
	r.closes.Add(1)
	return r.ReadCloser.Close()
}

type countedPanicRollbackStream struct {
	aipapi.ManagedEventStream
	closes atomic.Int32
}

func (s *countedPanicRollbackStream) Close() error {
	s.closes.Add(1)
	return s.ManagedEventStream.Close()
}

func TestExecuteLargeBodyRollsBackWhenOpenObservationPanics(t *testing.T) {
	t.Parallel()
	for _, acquired := range []bool{false, true} {
		name := "open_error"
		if acquired {
			name = "acquired"
		}
		t.Run(name, func(t *testing.T) { testWireObservationPanic(t, acquired) })
	}
}

func testWireObservationPanic(t *testing.T, acquired bool) {
	t.Helper()
	ex, sink := task7SetupServing(t, "wire-rollback-store", nil)
	ex.Metrics = &panicOpenDurationSink{}
	src := &countedWireSource{testSource: newTestSource(`{"model":"gpt-4o","messages":[{"role":"user","content":"rollback"}]}`)}
	acc := makeTestAcceptedAssessment(t, "gen-1", "openai-chat", src.testSource, true)
	stream := &countedPanicRollbackStream{ManagedEventStream: makeStreamWithEvents(aipapi.Event{Kind: aipapi.EventResponseFinished})}
	ex.Backends = map[string]execbackend.Backend{"default": {
		OpenWire: func(context.Context, largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
			if !acquired {
				return nil, errors.New("provider failed after dispatch")
			}
			return stream, nil
		},
	}}
	ctx := task7ServingContext("req-wire-rollback", "trace-wire-rollback")
	got, err := safety.CallValue(safety.BoundaryWorker, "test_execute", func() (largebody.ExecutionResult, error) {
		return ex.ExecuteLargeBody(ctx, acc, src)
	})
	var panicErr *safety.PanicError
	if !errors.As(err, &panicErr) || got.Stream != nil {
		t.Fatalf("ExecuteLargeBody = (%+v, %v), want no result and panic", got, err)
	}
	var wantCloses int32
	if acquired {
		wantCloses = 1
	}
	if closes := stream.closes.Load(); closes != wantCloses {
		t.Errorf("stream closes = %d, want %d", closes, wantCloses)
	}
	if opened, closed := src.opens.Load(), src.readerCloses.Load(); opened == 0 || closed != opened {
		t.Errorf("replay readers opened=%d closed=%d, want all closed", opened, closed)
	}
	if closes := src.rootCloses.Load(); closes != 1 {
		t.Errorf("source root closes = %d, want 1", closes)
	}
	legs := task7SinkLegs(sink)
	if len(legs) != 1 || legs[0].Outcome != usageevidence.LegOutcomeFailed {
		t.Fatalf("want exactly one failed wire leg, got %+v", legs)
	}
}

type panicBeforeWireOpenSource struct{ *countedWireSource }

func (*panicBeforeWireOpenSource) Open() (io.ReadCloser, error) {
	panic("before provider invocation")
}

func TestExecuteLargeBodyPreservesNeverStartedBeforeAdapterEntry(t *testing.T) {
	t.Parallel()
	ex, sink := task7SetupServing(t, "wire-predispatch-store", nil)
	base := newTestSource(`{"model":"gpt-4o","messages":[{"role":"user","content":"rollback"}]}`)
	src := &panicBeforeWireOpenSource{&countedWireSource{testSource: base}}
	acc := makeTestAcceptedAssessment(t, "gen-1", "openai-chat", base, true)
	var invoked atomic.Bool
	ex.Backends = map[string]execbackend.Backend{"default": {
		OpenWire: func(context.Context, largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
			invoked.Store(true)
			return nil, errors.New("unexpected adapter invocation")
		},
	}}
	_, err := safety.CallValue(safety.BoundaryWorker, "test_execute", func() (largebody.ExecutionResult, error) {
		return ex.ExecuteLargeBody(task7ServingContext("predispatch", "trace-predispatch"), acc, src)
	})
	var panicErr *safety.PanicError
	if !errors.As(err, &panicErr) || invoked.Load() || src.rootCloses.Load() != 1 {
		t.Fatalf("want pre-dispatch panic and one source close; err=%v invoked=%v closes=%d", err, invoked.Load(), src.rootCloses.Load())
	}
	legs := task7SinkLegs(sink)
	if len(legs) != 1 || legs[0].Outcome != usageevidence.LegOutcomeNeverStarted {
		t.Fatalf("want exactly one never-started leg, got %+v", legs)
	}
}

func TestExecuteRecordsFailedLegWhenOpenErrorObservationPanics(t *testing.T) {
	t.Parallel()
	t.Run("dispatch_unknown", func(t *testing.T) {
		testCanonicalOpenObservationPanic(t, errors.New("provider failed after dispatch"), 1)
	})
	t.Run("verified_no_dispatch", func(t *testing.T) {
		testCanonicalOpenObservationPanic(t, sdkbilling.ErrPreparedSendNotDispatched, 0)
	})
}

func testCanonicalOpenObservationPanic(t *testing.T, openErr error, dispatches int) {
	t.Helper()
	ex, _ := task7SetupServing(t, "canonical-rollback-store", nil)
	wireAbortBilling(ex, &abortJoinCapture{})
	ex.BillingIdentity.StoreID = func(context.Context) string { return "canonical-rollback-store" }
	sink := &bf704CarrierSink{}
	ex.TerminalUsageSink = sink
	ex.Metrics = &panicOpenDurationSink{}
	ex.Backends = map[string]execbackend.Backend{"default": {
		Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
		Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			return nil, openErr
		},
	}}
	call := &aipapi.Call{
		Session:  aipapi.SessionRef{AuthoritativeSessionID: "canonical-rollback", ContinuityKey: "canonical-rollback"},
		Route:    aipapi.RouteIntent{Selector: "default:model-x"},
		Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}}},
	}
	got, err := safety.CallValue(safety.BoundaryWorker, "test_execute", func() (aipapi.EventStream, error) {
		return ex.Execute(task7ServingContext("canonical-rollback", "trace-canonical-rollback"), call)
	})
	var panicErr *safety.PanicError
	if !errors.As(err, &panicErr) || got != nil {
		t.Fatalf("Execute = (%v, %v), want no stream and panic", got, err)
	}
	legs := task7SinkLegs(&sink.capturingTerminalUsageSink)
	if len(legs) != 1 || legs[0].Outcome != usageevidence.LegOutcomeFailed {
		t.Fatalf("want exactly one failed canonical leg, got %+v", legs)
	}
	if proof := sink.captured(); len(proof) != 1-dispatches {
		t.Fatalf("no-dispatch records = %d, want %d", len(proof), 1-dispatches)
	}
	sink.capturingTerminalUsageSink.mu.Lock()
	defer sink.capturingTerminalUsageSink.mu.Unlock()
	calls := sink.calls
	if len(calls) != 1 || calls[0].DispatchAttestation == nil ||
		calls[0].DispatchAttestation.Attempts != 1 || calls[0].DispatchAttestation.Dispatches != dispatches {
		t.Fatalf("want one closure with one entry and %d dispatches, got %+v", dispatches, calls)
	}
}
