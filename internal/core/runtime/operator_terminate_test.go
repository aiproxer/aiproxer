package runtime_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type operatorLateOpenStream struct {
	openTrackingStream
	causes chan aipapi.CancelCause
}

func (s *operatorLateOpenStream) Cancel(ctx context.Context, cause aipapi.CancelCause) aipapi.CancelResult {
	s.causes <- cause
	return s.openTrackingStream.Cancel(ctx, cause)
}

func TestOperatorTerminate_LateOpenDisposedWithFixedCause(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ex := runtime.TestExecutor()
	ex.Store = parallelStore(t)
	ex.Bus = hooks.New(hooks.Config{})
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{CancelTimeout: time.Second})
	ex.ALegLifecycle = coord
	entered, release := make(chan struct{}), make(chan struct{}, 1)
	defer close(release)
	stream := &operatorLateOpenStream{causes: make(chan aipapi.CancelCause, 2)}
	ex.Backends = map[string]execbackend.Backend{"primary": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			<-release
		}
		return stream, nil
	}}}
	done := make(chan error, 1)
	go func() {
		s, err := ex.Execute(ctx, parallelCall("primary:model"))
		if s != nil {
			_ = s.Close()
		}
		done <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("Open not entered")
	}
	result, err := terminateLiveLineage(t, coord)
	release <- struct{}{}
	if err != nil || !result.Partial || result.Scopes != 1 {
		t.Fatalf("terminate: %+v %v", result, err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, leglifecycle.ErrOperatorTerminated) {
			t.Fatalf("execute: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("late Open did not complete")
	}
	if stream.cancelCalls.Load() != 1 || stream.closeCalls.Load() != 1 {
		t.Fatalf("cleanup cancel=%d close=%d", stream.cancelCalls.Load(), stream.closeCalls.Load())
	}
	select {
	case cause := <-stream.causes:
		if cause.Kind != aipapi.CancelExplicit || cause.Detail != "operator_terminate" {
			t.Fatalf("cause: %+v", cause)
		}
	default:
		t.Fatal("missing provider cause")
	}
}

type operatorBlockedRecvStream struct {
	operatorLateOpenStream
	entered chan struct{}
}

func (s *operatorBlockedRecvStream) Recv(ctx context.Context) (aipapi.Event, error) {
	close(s.entered)
	<-ctx.Done()
	return aipapi.Event{}, ctx.Err()
}

func TestOperatorTerminate_WakesBlockedRecvWithoutFailover(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ex := runtime.TestExecutor()
	ex.Store = parallelStore(t)
	ex.Bus = hooks.New(hooks.Config{})
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{CancelTimeout: time.Second})
	ex.ALegLifecycle = coord
	stream := &operatorBlockedRecvStream{operatorLateOpenStream: operatorLateOpenStream{causes: make(chan aipapi.CancelCause, 2)}, entered: make(chan struct{})}
	var fallback atomic.Int64
	ex.Backends = map[string]execbackend.Backend{
		"primary": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			return stream, nil
		}},
		"fallback": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			fallback.Add(1)
			return &openTrackingStream{}, nil
		}},
	}
	es, err := ex.Execute(ctx, parallelCall("primary:model|fallback:model"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = es.Close() }()
	done := make(chan error, 1)
	go func() { _, err := es.Recv(ctx); done <- err }()
	select {
	case <-stream.entered:
	case <-ctx.Done():
		t.Fatal("Recv not entered")
	}
	result, err := terminateLiveLineage(t, coord)
	if err != nil || result.Partial || result.Scopes != 1 {
		t.Fatalf("terminate: %+v %v", result, err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, leglifecycle.ErrOperatorTerminated) {
			t.Fatalf("Recv: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("Recv did not wake")
	}
	if fallback.Load() != 0 || stream.cancelCalls.Load() != 1 || stream.closeCalls.Load() != 1 || ctx.Err() != nil {
		t.Fatalf("fallback=%d cancel=%d close=%d context=%v", fallback.Load(), stream.cancelCalls.Load(), stream.closeCalls.Load(), ctx.Err())
	}
	select {
	case cause := <-stream.causes:
		if cause.Kind != aipapi.CancelExplicit || cause.Detail != "operator_terminate" {
			t.Fatalf("provider cause: %+v", cause)
		}
	default:
		t.Fatal("missing provider cause")
	}
}

func TestOperatorTerminate_BlockedOpenNeverRetries(t *testing.T) {
	for _, route := range []string{"primary:model|fallback:model", "[handicap=100]primary:model!fallback:model"} {
		t.Run(route, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ex := runtime.TestExecutor()
			ex.Store = parallelStore(t)
			ex.Bus = hooks.New(hooks.Config{})
			ex.Rand = routing.NewSeededRng(1)
			coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{CancelTimeout: time.Second})
			ex.ALegLifecycle = coord
			entered := make(chan struct{})
			var fallback atomic.Int64
			ex.Backends = map[string]execbackend.Backend{
				"primary": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					close(entered)
					<-ctx.Done()
					return nil, ctx.Err()
				}},
				"fallback": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					fallback.Add(1)
					return &openTrackingStream{}, nil
				}},
			}
			done := make(chan error, 1)
			go func() {
				s, err := ex.Execute(ctx, parallelCall(route))
				if s != nil {
					_ = s.Close()
				}
				done <- err
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("primary not opened")
			}
			result, err := terminateLiveLineage(t, coord)
			if err != nil || result.Scopes != 1 {
				t.Fatalf("terminate: %+v %v", result, err)
			}
			select {
			case err := <-done:
				if !errors.Is(err, leglifecycle.ErrOperatorTerminated) {
					t.Fatalf("execute: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("execute did not wake")
			}
			if fallback.Load() != 0 {
				t.Fatalf("opened fallback %d times", fallback.Load())
			}
		})
	}
}

func TestSelectedWithdrawal_LateOpenRecoversWithoutResurrection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ex := runtime.TestExecutor()
	ex.Store = parallelStore(t)
	ex.Bus = hooks.New(hooks.Config{})
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	ex.ALegLifecycle = coord
	entered, release := make(chan struct{}), make(chan struct{})
	late := &operatorLateOpenStream{causes: make(chan aipapi.CancelCause, 2)}
	var fallback atomic.Int64
	ex.Backends = map[string]execbackend.Backend{
		"primary": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			close(entered)
			<-release
			return late, nil
		}},
		"fallback": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			fallback.Add(1)
			return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "survivor"}, {Kind: aipapi.EventResponseFinished}}), nil
		}},
	}
	type outcome struct {
		stream aipapi.EventStream
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		s, err := ex.Execute(ctx, parallelCall("primary:model|fallback:model"))
		done <- outcome{s, err}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("Open not entered")
	}
	rows := coord.Snapshot()
	if len(rows) != 1 || len(rows[0].BLegs) != 1 {
		close(release)
		t.Fatalf("inventory: %+v", rows)
	}
	result, err := coord.TerminateBLeg(ctx, rows[0].ALegID, rows[0].BLegs[0].ID)
	close(release)
	if err != nil || !result.Accepted || !result.Partial {
		t.Fatalf("withdraw: %+v %v", result, err)
	}
	select {
	case got := <-done:
		if got.err != nil || got.stream == nil {
			t.Fatalf("ordinary preoutput recovery: %v", got.err)
		}
		defer func() { _ = got.stream.Close() }()
		ev, err := got.stream.Recv(ctx)
		if err != nil || ev.Delta != "survivor" {
			t.Fatalf("survivor: %+v %v", ev, err)
		}
	case <-ctx.Done():
		t.Fatal("late Open did not finish")
	}
	if fallback.Load() != 1 || late.cancelCalls.Load() != 1 || late.closeCalls.Load() != 1 {
		t.Fatalf("fallback=%d cleanup=%d/%d", fallback.Load(), late.cancelCalls.Load(), late.closeCalls.Load())
	}
	if cause := <-late.causes; cause != leglifecycle.OperatorCancelCause() {
		t.Fatalf("late cleanup cause: %+v", cause)
	}
}

func TestSelectedWithdrawal_WakesOnlyCurrentExecution(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ex := runtime.TestExecutor()
	ex.Store = parallelStore(t)
	ex.Bus = hooks.New(hooks.Config{})
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{CancelTimeout: time.Second})
	ex.ALegLifecycle = coord
	stream := &operatorBlockedRecvStream{operatorLateOpenStream: operatorLateOpenStream{causes: make(chan aipapi.CancelCause, 2)}, entered: make(chan struct{})}
	var opens atomic.Int64
	ex.Backends = map[string]execbackend.Backend{
		"primary": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			if opens.Add(1) == 1 {
				return stream, nil
			}
			return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "later"}, {Kind: aipapi.EventResponseFinished}}), nil
		}},
		"fallback": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			opens.Add(1)
			return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "sibling"}, {Kind: aipapi.EventResponseFinished}}), nil
		}},
	}
	call := parallelCall("primary:model|fallback:model")
	call.Session.ContinuityKey = "selected-lineage"
	es, err := ex.Execute(ctx, call)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = es.Close() }()
	rows := coord.Snapshot()
	if len(rows) != 1 || len(rows[0].BLegs) != 1 {
		t.Fatalf("inventory: %+v", rows)
	}
	siblingCall := parallelCall("fallback:model")
	siblingCall.Session = call.Session
	sibling, err := ex.Execute(ctx, siblingCall)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sibling.Close() }()
	if siblingCall.Session.ALegID != call.Session.ALegID {
		t.Fatal("fixture did not share the A-leg")
	}
	done := make(chan error, 1)
	go func() { _, err := es.Recv(ctx); done <- err }()
	select {
	case <-stream.entered:
	case <-ctx.Done():
		t.Fatal("Recv not entered")
	}
	result, err := coord.TerminateBLeg(ctx, rows[0].ALegID, rows[0].BLegs[0].ID)
	if err != nil || !result.Accepted || result.Partial {
		t.Fatalf("withdraw: %+v %v", result, err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, leglifecycle.ErrOperatorTerminated) {
			t.Fatalf("Recv = %v", err)
		}
	case <-ctx.Done():
		t.Fatal("selected bridge did not wake receive")
	}
	if ctx.Err() != nil || opens.Load() != 2 {
		t.Fatalf("ctx=%v opens=%d; selected request must not retry", ctx.Err(), opens.Load())
	}
	if ev, err := sibling.Recv(ctx); err != nil || ev.Delta != "sibling" {
		t.Fatalf("unaffected sibling: %+v %v", ev, err)
	}
	if stream.cancelCalls.Load() != 1 || stream.closeCalls.Load() != 1 {
		t.Fatalf("cleanup = %d/%d", stream.cancelCalls.Load(), stream.closeCalls.Load())
	}
	if cause := <-stream.causes; cause != leglifecycle.OperatorCancelCause() {
		t.Fatalf("cause = %+v", cause)
	}
	laterCall := parallelCall("primary:model")
	laterCall.Session = call.Session
	later, err := ex.Execute(ctx, laterCall)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = later.Close() }()
	if laterCall.Session.ALegID != call.Session.ALegID {
		t.Fatal("later turn did not retain lineage")
	}
	if ev, err := later.Recv(ctx); err != nil || ev.Delta != "later" {
		t.Fatalf("later turn: %+v %v", ev, err)
	}
	if opens.Load() != 3 {
		t.Fatalf("provider opens=%d", opens.Load())
	}
}

// terminateLiveLineage withdraws the one live call the scenario holds, using
// the A-leg ID the coordinator actually issued.
func terminateLiveLineage(t *testing.T, coord *leglifecycle.Coordinator) (leglifecycle.TerminationResult, error) {
	t.Helper()
	rows := coord.Snapshot()
	if len(rows) != 1 || rows[0].ALegID == "" {
		t.Fatalf("live call inventory: %+v", rows)
	}
	return coord.TerminateLineage(t.Context(), rows[0].ALegID, nil)
}
