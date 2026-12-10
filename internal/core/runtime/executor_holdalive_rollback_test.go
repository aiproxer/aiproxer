package runtime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
)

type panicOpenDurationSink struct{ openDurationRecordingSink }

func (*panicOpenDurationSink) OnBackendOpenDuration(string, float64) {
	panic("post-acquisition observation failed")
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
	ex, _, _ := setupTestExecutor(t)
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
		return ex.Execute(execview.WithPrincipal(t.Context(), execview.PrincipalView{ID: "usr-canonical-rollback"}), call)
	})
	var panicErr *safety.PanicError
	if !errors.As(err, &panicErr) || got != nil {
		t.Fatalf("Execute = (%v, %v), want no stream and panic", got, err)
	}
	legs := sink.legs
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

type countedPanicRollbackStream struct {
	aipapi.ManagedEventStream
	closes atomic.Int32
}

func (s *countedPanicRollbackStream) Close() error {
	s.closes.Add(1)
	return s.ManagedEventStream.Close()
}
