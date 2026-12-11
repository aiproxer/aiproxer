package runtime

import (
	"context"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/interleavedstate"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingstream "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/streamusage"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/completion"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/terminaldecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
)

// TestInterleavedAbortExecutorHandoff_ReleasesExecutorLegAuthority reproduces L1b: the L1
// fix populated the executor attemptSession on the retryRecvStream returned by
// openInterleavedExecutorContinuation, which correctly handles the normal Recv-to-EOF and
// error paths but exposed a leak on the abort path. In beginExecutorContinuation, when
// handoffAborted returns non-nil AFTER the executor open succeeded (so executor authority is
// reserved) but BEFORE the first Recv, abortExecutorHandoff is invoked while s.executor is
// still nil (it is only assigned on the success path), so the normal
// closeActiveInner/finishWithCleanup executor cleanup never runs for this exec stream.
// abortExecutorHandoff closed the inner and marked the stream finished but never released
// exec attempt authority, leaking the freshly admitted executor-leg reservation.
//
// This stages that exact window: the executor open succeeds and reserves
// "reservation-executor-abort", then handoffAborted returns io.EOF (the combined stream is
// marked finished) before any Recv, routing into the abort branch. The executor-leg
// reservation must be released with ReleaseKindSwallowed (no client-facing output was
// produced before the abort), matching the sibling L1/L8 release sites.
func TestInterleavedAbortExecutorHandoff_ReleasesExecutorLegAuthority(t *testing.T) {
	t.Parallel()

	auth := &recordingAuthorityService{
		admitResult: usagelimit.AdmissionResult{
			Allowed:        true,
			Reserved:       true,
			ReservationID:  "reservation-executor-abort",
			ReservedAmount: authorityInputAmount(9),
			PolicyRecord:   policydecision.Record{ReasonCode: "reserved"},
		},
		status: controlplane.AccountingAuthorityStatus{State: controlplane.AccountingAuthorityReady},
	}
	ex, from := setupInterleavedAuthorityContinuation(t, auth, "hidden")
	_ = ex

	// Wrap the thinker leg in the hidden interleaved stream. A nil recorder makes
	// captureAndPersistThinkerMemo return early, so the handoff reaches
	// openInterleavedExecutorContinuation without requiring a captured memo.
	s := newHiddenInterleavedStream(from, nil, interleavedstate.State{})

	// Mark the combined stream finished so handoffAborted returns io.EOF AFTER the
	// executor open succeeds (populating the executor attemptSession) but BEFORE the first Recv,
	// routing beginExecutorContinuation into the abort branch. s.executor is still nil
	// at this point, so the normal executor cleanup path cannot release the reservation.
	s.mu.Lock()
	s.finished = true
	s.mu.Unlock()

	_, err := s.beginExecutorContinuation(context.Background())
	if !errors.Is(err, io.EOF) {
		t.Fatalf("beginExecutorContinuation error = %v, want io.EOF (handoff aborted)", err)
	}

	if got, want := auth.releaseCalls.Load(), int64(0); got != want {
		t.Fatalf("release calls = %d, want %d (incurred executor-leg must settle on abort)", got, want)
	}
	if got, want := auth.settleCalls.Load(), int64(1); got != want {
		t.Fatalf("settle calls = %d, want %d (executor-leg reservation must settle on abort, not leak)", got, want)
	}
	settle := auth.lastSettle()
	if settle.ReservationID != "reservation-executor-abort" {
		t.Fatalf("settled reservation ID = %q, want reservation-executor-abort (the executor-leg reservation)", settle.ReservationID)
	}
	if settle.Kind != usagelimit.SettlementKindSwallowed {
		t.Fatalf("settle kind = %q, want swallowed (no client-facing output was produced before the abort)", settle.Kind)
	}
}

func TestInterleavedThinkerError_FinalizesAuthority(t *testing.T) {
	t.Parallel()

	auth := &recordingAuthorityService{
		admitResult: usagelimit.AdmissionResult{
			Allowed:        true,
			Reserved:       true,
			ReservationID:  "reservation-thinker-error",
			ReservedAmount: authorityInputAmount(5),
			PolicyRecord:   policydecision.Record{ReasonCode: "reserved"},
		},
		status: controlplane.AccountingAuthorityStatus{State: controlplane.AccountingAuthorityReady},
	}
	ex, from := setupInterleavedAuthorityContinuation(t, auth, "hidden")
	installTestTurnTerminal(from)
	from.terminal.setInterleavedThinker()
	testAttemptSession(from).authority = ex.newAttemptAuthorityLifecycle(attemptAuthorityState{
		admissionInput:  testAuthorityAdmissionInput(5),
		admissionResult: auth.admitResult,
	}, testAttemptSession(from).cand)

	testStoreInner(from, aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventError, ErrorCode: "thinker_failed", ErrorMessage: "thinker-failed"},
	}))

	s := newHiddenInterleavedStream(from, nil, interleavedstate.State{})

	_, err := s.Recv(context.Background())
	if err != nil {
		t.Fatalf("expected nil error on EventError return, got %v", err)
	}

	if got, want := auth.releaseCalls.Load()+auth.settleCalls.Load(), int64(1); got != want {
		t.Fatalf("release+settle calls = %d, want %d (thinker authority reservation must be finalized)", got, want)
	}
}

func TestInterleavedThinkerEOF_Truncated_NoContinuation(t *testing.T) {
	t.Parallel()

	auth := &recordingAuthorityService{
		admitResult: usagelimit.AdmissionResult{
			Allowed:        true,
			Reserved:       true,
			ReservationID:  "reservation-thinker-truncated",
			ReservedAmount: authorityInputAmount(5),
			PolicyRecord:   policydecision.Record{ReasonCode: "reserved"},
		},
		status: controlplane.AccountingAuthorityStatus{State: controlplane.AccountingAuthorityReady},
	}
	ex, from := setupInterleavedAuthorityContinuation(t, auth, "hidden")
	installTestTurnTerminal(from)
	from.terminal.setInterleavedThinker()
	testAttemptSession(from).authority = ex.newAttemptAuthorityLifecycle(attemptAuthorityState{
		admissionInput:  testAuthorityAdmissionInput(5),
		admissionResult: auth.admitResult,
	}, testAttemptSession(from).cand)

	// Truncated thinker EOF: no response_finished, so the request accounting claim stays false.
	testStoreInner(from, aipapi.NewFixedEventStream(nil))

	s := newHiddenInterleavedStream(from, nil, interleavedstate.State{})

	_, err := s.Recv(context.Background())
	if !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF on truncated thinker, got %v", err)
	}

	s.mu.Lock()
	execStream := s.executor
	s.mu.Unlock()
	if execStream != nil {
		t.Fatal("expected executor continuation to not be opened for truncated thinker EOF")
	}

	reqTerm, _ := testTerminalOwners(from)
	if reqTerm.Owner().State() == sdkterminal.StateOpen {
		t.Fatal("expected request terminal to be terminalized (not StateOpen) due to truncated EOF")
	}

	if got, want := auth.releaseCalls.Load()+auth.settleCalls.Load(), int64(1); got != want {
		t.Fatalf("release+settle calls = %d, want %d (thinker authority reservation must be finalized)", got, want)
	}
}

func TestInterleavedThinkerCancel_FinalizesAuthority(t *testing.T) {
	t.Parallel()

	auth := &recordingAuthorityService{
		admitResult: usagelimit.AdmissionResult{
			Allowed:        true,
			Reserved:       true,
			ReservationID:  "reservation-thinker-cancel",
			ReservedAmount: authorityInputAmount(5),
			PolicyRecord:   policydecision.Record{ReasonCode: "reserved"},
		},
		status: controlplane.AccountingAuthorityStatus{State: controlplane.AccountingAuthorityReady},
	}
	ex, from := setupInterleavedAuthorityContinuation(t, auth, "hidden")
	installTestTurnTerminal(from)
	from.terminal.setInterleavedThinker()
	testAttemptSession(from).authority = ex.newAttemptAuthorityLifecycle(attemptAuthorityState{
		admissionInput:  testAuthorityAdmissionInput(5),
		admissionResult: auth.admitResult,
	}, testAttemptSession(from).cand)
	testStoreInner(from, aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
	}))

	s := newHiddenInterleavedStream(from, nil, interleavedstate.State{})
	_ = s.Cancel(context.Background(), aipapi.CancelCause{Kind: aipapi.CancelClientGone})

	if got, want := auth.releaseCalls.Load()+auth.settleCalls.Load(), int64(1); got != want {
		t.Fatalf("release+settle calls = %d, want %d (thinker cancel must finalize authority)", got, want)
	}
}

func TestInterleavedThinkerResponseFinished_OpensContinuation(t *testing.T) {
	t.Parallel()

	auth := &recordingAuthorityService{
		admitResult: usagelimit.AdmissionResult{
			Allowed:        true,
			Reserved:       true,
			ReservationID:  "reservation-executor-continue",
			ReservedAmount: authorityInputAmount(9),
			PolicyRecord:   policydecision.Record{ReasonCode: "reserved"},
		},
		status: controlplane.AccountingAuthorityStatus{State: controlplane.AccountingAuthorityReady},
	}
	ex, from := setupInterleavedAuthorityContinuation(t, auth, "hidden")
	installTestTurnTerminal(from)
	from.terminal.setInterleavedThinker()
	testAttemptSession(from).authority = ex.newAttemptAuthorityLifecycle(attemptAuthorityState{
		admissionInput: testAuthorityAdmissionInput(5),
		admissionResult: usagelimit.AdmissionResult{
			Allowed:        true,
			Reserved:       true,
			ReservationID:  "reservation-thinker-ok",
			ReservedAmount: authorityInputAmount(5),
			PolicyRecord:   policydecision.Record{ReasonCode: "reserved"},
		},
	}, testAttemptSession(from).cand)
	testStoreInner(from, aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseFinished},
	}))

	s := newHiddenInterleavedStream(from, nil, interleavedstate.State{})

	// First Recv consumes response_finished (attempt-only) and may hand off; drain until EOF.
	for {
		_, err := s.Recv(context.Background())
		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("Recv: %v", err)
			}
			break
		}
	}

	s.mu.Lock()
	phase := s.phase
	s.mu.Unlock()
	if phase != interleavedPhaseExecutor {
		t.Fatalf("phase = %v, want executor (response_finished must open continuation)", phase)
	}
	_ = ex
}

// gateEnteredBlockStream signals when Recv is entered, then blocks until Cancel/Close
// or the caller context ends. Used to park the first executor Recv after assignment.
type gateEnteredBlockStream struct {
	entered     chan struct{}
	enteredOnce sync.Once
	done        chan struct{}
	doneOnce    sync.Once
}

func (g *gateEnteredBlockStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if ctx == nil {
		return aipapi.Event{}, aipapi.ErrNilContext
	}
	g.enteredOnce.Do(func() { close(g.entered) })
	select {
	case <-ctx.Done():
		return aipapi.Event{}, ctx.Err()
	case <-g.done:
		return aipapi.Event{}, context.Canceled
	}
}

func (g *gateEnteredBlockStream) wake() {
	g.doneOnce.Do(func() { close(g.done) })
}

func (g *gateEnteredBlockStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	g.wake()
	return aipapi.CancelResult{Mode: aipapi.CancelModeCloseOnly}
}

func (g *gateEnteredBlockStream) Close() error {
	g.wake()
	return nil
}

func setupInterleavedAssignedExecutorGate(t *testing.T) (
	*interleavedContinuationStream,
	*recordingAuthorityService,
	*abortJoinCapture,
	<-chan struct{},
) {
	t.Helper()

	auth := &recordingAuthorityService{
		admitResult: usagelimit.AdmissionResult{
			Allowed:        true,
			Reserved:       true,
			ReservationID:  "reservation-executor-assigned",
			ReservedAmount: authorityInputAmount(9),
			PolicyRecord:   policydecision.Record{ReasonCode: "reserved"},
		},
		status: controlplane.AccountingAuthorityStatus{State: controlplane.AccountingAuthorityReady},
	}
	capture := &abortJoinCapture{}
	ex, from := setupInterleavedAuthorityContinuation(t, auth, "hidden")
	wireAbortBilling(ex, capture)

	entered := make(chan struct{})
	gate := &gateEnteredBlockStream{entered: entered, done: make(chan struct{})}
	ex.Backends = map[string]execbackend.Backend{
		"backend-1": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			TransportCaps: aipapi.NewBackendTransportCaps(aipapi.OperationTransportSupport{
				Operation: aipapi.OperationOpenAIChatCompletions,
				Modes:     []aipapi.TransportMode{aipapi.TransportModeStreaming},
			}),
			EnforcesMaxOutputTokens: true,
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return gate, nil
			},
		},
	}

	callID, err := usageevidence.NewBillingCallID()
	if err != nil {
		t.Fatal(err)
	}
	from = withTestRecvFacts(from, func(f recvTurnFacts) recvTurnFacts {
		f.billingCallID = callID
		return f
	})
	from = stampStreamIdentity(from)
	installTestTurnTerminal(from)
	from.terminal.setInterleavedThinker()
	installTestTurnTerminal(from)
	testAttemptSession(from).authority = ex.newAttemptAuthorityLifecycle(attemptAuthorityState{
		admissionInput: testAuthorityAdmissionInput(5),
		admissionResult: usagelimit.AdmissionResult{
			Allowed:        true,
			Reserved:       true,
			ReservationID:  "reservation-thinker-assigned",
			ReservedAmount: authorityInputAmount(5),
			PolicyRecord:   policydecision.Record{ReasonCode: "reserved"},
		},
	}, testAttemptSession(from).cand)
	testStoreInner(from, aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseFinished},
	}))

	s := newHiddenInterleavedStream(from, nil, interleavedstate.State{})
	return s, auth, capture, entered
}

func drainInterleavedUntilErr(s *interleavedContinuationStream) error {
	for {
		_, err := s.Recv(context.Background())
		if err != nil {
			return err
		}
	}
}

func waitAssignedExecutorRecv(t *testing.T, s *interleavedContinuationStream, entered <-chan struct{}, done <-chan error) (thinkerID, execID string) {
	t.Helper()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("Recv finished before first executor Recv: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first executor Recv after assignment")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.transitionInFlight {
		t.Fatal("transitionInFlight must be cleared before first executor Recv")
	}
	if s.phase != interleavedPhaseExecutor {
		t.Fatalf("phase = %v, want executor after assignment", s.phase)
	}
	if s.executor == nil {
		t.Fatal("executor continuation must be assigned before first Recv")
	}
	thinkerID = testAttemptSession(s.thinker).bleg.BLegID
	execID = testAttemptSession(s.executor).bleg.BLegID
	if thinkerID == "" || execID == "" {
		t.Fatalf("missing B-leg IDs thinker=%q executor=%q", thinkerID, execID)
	}
	return thinkerID, execID
}

func assertAssignedCancelCloseBilling(t *testing.T, auth *recordingAuthorityService, capture *abortJoinCapture, thinkerID, execID string) {
	t.Helper()

	calls, legs := capture.snapshot()
	if len(calls) != 1 {
		t.Fatalf("call-closure appends = %d, want exactly 1", len(calls))
	}
	wantIDs := map[string]bool{thinkerID: true, execID: true}
	gotIDs := map[string]bool{}
	for _, id := range calls[0].ExpectedBLegIDs {
		gotIDs[id] = true
	}
	for id := range wantIDs {
		if !gotIDs[id] {
			t.Fatalf("closure ExpectedBLegIDs = %#v, missing %q (thinker+executor required)", calls[0].ExpectedBLegIDs, id)
		}
	}
	if len(calls[0].ExpectedBLegIDs) < 2 {
		t.Fatalf("closure ExpectedBLegIDs = %#v, want at least thinker+executor", calls[0].ExpectedBLegIDs)
	}

	seen := map[string]bool{}
	for _, leg := range legs {
		seen[leg.BLegID] = true
	}
	for id := range wantIDs {
		if !seen[id] {
			t.Fatalf("terminal leg rows missing %q in %#v", id, legs)
		}
	}
	if _, err := usageevidence.JoinCompleteCall(calls[0], legs); err != nil {
		t.Fatalf("thinker+executor cancel/close path must remain joinable: %v", err)
	}

	if got := auth.releaseCalls.Load() + auth.settleCalls.Load(); got < 2 {
		t.Fatalf("release+settle calls = %d, want >= 2 (thinker and executor authority finalized)", got)
	}
}

// TestInterleavedCancel_AfterExecutorAssigned_BlocksFirstRecv proves Cancel after
// assignment (transitionInFlight already cleared) wakes the blocked first executor
// Recv and seals exactly one joinable call closure covering thinker+executor.
func TestInterleavedCancel_AfterExecutorAssigned_BlocksFirstRecv(t *testing.T) {
	t.Parallel()

	s, auth, capture, entered := setupInterleavedAssignedExecutorGate(t)

	done := make(chan error, 1)
	go func() { done <- drainInterleavedUntilErr(s) }()

	thinkerID, execID := waitAssignedExecutorRecv(t, s, entered, done)
	_ = s.Cancel(context.Background(), aipapi.CancelCause{Kind: aipapi.CancelClientGone})

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Recv must fail after Cancel during first executor Recv")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Recv did not return after Cancel during first executor Recv")
	}

	assertAssignedCancelCloseBilling(t, auth, capture, thinkerID, execID)
}

// TestInterleavedClose_AfterExecutorAssigned_BlocksFirstRecv proves Close after
// assignment seals exactly one joinable call closure covering thinker+executor.
func TestInterleavedClose_AfterExecutorAssigned_BlocksFirstRecv(t *testing.T) {
	t.Parallel()

	s, auth, capture, entered := setupInterleavedAssignedExecutorGate(t)

	done := make(chan error, 1)
	go func() { done <- drainInterleavedUntilErr(s) }()

	thinkerID, execID := waitAssignedExecutorRecv(t, s, entered, done)
	assertPayloadBaselinesReleased(t, s.thinker)
	facts := receiveRequestFacts(s.executor)
	if len(facts.baseline.Items)+len(facts.baseline.Messages) == 0 {
		t.Fatal("executor lost active request history before close")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Recv must fail after Close during first executor Recv")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Recv did not return after Close during first executor Recv")
	}

	assertPayloadBaselinesReleased(t, s.thinker)
	assertPayloadBaselinesReleased(t, s.executor)
	assertAssignedCancelCloseBilling(t, auth, capture, thinkerID, execID)
}

func TestInterleavedLifecycle_ExactSingleExecution_AbortCancelClose(t *testing.T) {
	t.Parallel()

	t.Run("thinker_close_exact_once", func(t *testing.T) {
		t.Parallel()
		auth := &recordingAuthorityService{
			admitResult: usagelimit.AdmissionResult{
				Allowed:        true,
				Reserved:       true,
				ReservationID:  "res-thinker-close",
				ReservedAmount: authorityInputAmount(5),
			},
			status: controlplane.AccountingAuthorityStatus{State: controlplane.AccountingAuthorityReady},
		}
		capture := &abortJoinCapture{}
		ex, from := setupInterleavedAuthorityContinuation(t, auth, "hidden")
		wireAbortBilling(ex, capture)
		callID, err := usageevidence.NewBillingCallID()
		if err != nil {
			t.Fatal(err)
		}
		from = withTestRecvFacts(from, func(f recvTurnFacts) recvTurnFacts {
			f.billingCallID = callID
			return f
		})
		from = stampStreamIdentity(from)
		installTestTurnTerminal(from)
		from.terminal.setInterleavedThinker()
		bindTurnTerminalRuntime(from.terminal, ex)
		testAttemptSession(from).authority = ex.newAttemptAuthorityLifecycle(attemptAuthorityState{
			admissionInput:  testAuthorityAdmissionInput(5),
			admissionResult: auth.admitResult,
		}, testAttemptSession(from).cand)

		s := newHiddenInterleavedStream(from, nil, interleavedstate.State{})
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		if got := auth.releaseCalls.Load() + auth.settleCalls.Load(); got != 1 {
			t.Fatalf("authority finalized count = %d, want 1", got)
		}
		calls, legs := capture.snapshot()
		if len(calls) != 1 {
			t.Fatalf("call closures = %d, want 1", len(calls))
		}
		if len(legs) != 1 {
			t.Fatalf("terminal legs = %d, want 1", len(legs))
		}
	})

	t.Run("thinker_cancel_exact_once", func(t *testing.T) {
		t.Parallel()
		auth := &recordingAuthorityService{
			admitResult: usagelimit.AdmissionResult{
				Allowed:        true,
				Reserved:       true,
				ReservationID:  "res-thinker-cancel",
				ReservedAmount: authorityInputAmount(5),
			},
			status: controlplane.AccountingAuthorityStatus{State: controlplane.AccountingAuthorityReady},
		}
		capture := &abortJoinCapture{}
		ex, from := setupInterleavedAuthorityContinuation(t, auth, "hidden")
		wireAbortBilling(ex, capture)
		callID, err := usageevidence.NewBillingCallID()
		if err != nil {
			t.Fatal(err)
		}
		from = withTestRecvFacts(from, func(f recvTurnFacts) recvTurnFacts {
			f.billingCallID = callID
			return f
		})
		from = stampStreamIdentity(from)
		installTestTurnTerminal(from)
		from.terminal.setInterleavedThinker()
		bindTurnTerminalRuntime(from.terminal, ex)
		testAttemptSession(from).authority = ex.newAttemptAuthorityLifecycle(attemptAuthorityState{
			admissionInput:  testAuthorityAdmissionInput(5),
			admissionResult: auth.admitResult,
		}, testAttemptSession(from).cand)

		s := newHiddenInterleavedStream(from, nil, interleavedstate.State{})
		_ = s.Cancel(context.Background(), aipapi.CancelCause{Kind: aipapi.CancelClientGone})

		if got := auth.releaseCalls.Load() + auth.settleCalls.Load(); got != 1 {
			t.Fatalf("authority finalized count = %d, want 1", got)
		}
		calls, legs := capture.snapshot()
		if len(calls) != 1 {
			t.Fatalf("call closures = %d, want 1", len(calls))
		}
		if len(legs) != 1 {
			t.Fatalf("terminal legs = %d, want 1", len(legs))
		}
	})

	t.Run("abort_executor_handoff_exact_once", func(t *testing.T) {
		t.Parallel()
		auth := &recordingAuthorityService{
			admitResult: usagelimit.AdmissionResult{
				Allowed:        true,
				Reserved:       true,
				ReservationID:  "res-exec-abort",
				ReservedAmount: authorityInputAmount(9),
			},
			status: controlplane.AccountingAuthorityStatus{State: controlplane.AccountingAuthorityReady},
		}
		capture := &abortJoinCapture{}
		ex, from := setupInterleavedAuthorityContinuation(t, auth, "hidden")
		wireAbortBilling(ex, capture)
		callID, err := usageevidence.NewBillingCallID()
		if err != nil {
			t.Fatal(err)
		}
		from = withTestRecvFacts(from, func(f recvTurnFacts) recvTurnFacts {
			f.billingCallID = callID
			return f
		})
		from = stampStreamIdentity(from)
		installTestTurnTerminal(from)
		from.terminal.setInterleavedThinker()
		bindTurnTerminalRuntime(from.terminal, ex)
		testAttemptSession(from).authority = ex.newAttemptAuthorityLifecycle(attemptAuthorityState{
			admissionInput: testAuthorityAdmissionInput(5),
			admissionResult: usagelimit.AdmissionResult{
				Allowed:        true,
				Reserved:       true,
				ReservationID:  "res-thinker-ok",
				ReservedAmount: authorityInputAmount(5),
			},
		}, testAttemptSession(from).cand)
		testStoreInner(from, aipapi.NewFixedEventStream([]aipapi.Event{
			{Kind: aipapi.EventResponseFinished},
		}))

		s := newHiddenInterleavedStream(from, nil, interleavedstate.State{})
		s.mu.Lock()
		s.finished = true
		s.mu.Unlock()

		_, err = s.beginExecutorContinuation(context.Background())
		if !errors.Is(err, io.EOF) {
			t.Fatalf("beginExecutorContinuation error = %v, want io.EOF", err)
		}

		thinkerID := testAttemptSession(s.thinker).bleg.BLegID
		if thinkerID == "" {
			t.Fatal("missing thinker B-leg ID")
		}

		calls, legs := capture.snapshot()
		if len(calls) != 1 {
			t.Fatalf("call closures = %d, want 1", len(calls))
		}
		if len(legs) != 2 {
			t.Fatalf("terminal legs = %d, want 2 (thinker+executor)", len(legs))
		}
		if _, err := usageevidence.JoinCompleteCall(calls[0], legs); err != nil {
			t.Fatalf("aborted handoff must yield joinable call closure: %v", err)
		}
		if got := auth.releaseCalls.Load() + auth.settleCalls.Load(); got < 2 {
			t.Fatalf("authority finalized = %d, want >= 2", got)
		}
	})
}

func TestExecutorReleasesRequestPayloadAtFirstVisibleCommit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ex, _, _ := newAuthorityRuntimeTestExecutor(t, nil)
	backend := ex.Backends["backend-1"]
	backend.Caps = aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools)
	backend.Open = func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
		return testExecutorTextStream("answer"), nil
	}
	ex.Backends["backend-1"] = backend
	call := &aipapi.Call{
		ID:         "runtime-payload-lifetime",
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions, DeliveryMode: aipapi.DeliveryModeStreaming},
		Route:      aipapi.RouteIntent{Selector: "backend-1:model-1"},
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "past-tool", Name: "lookup", Arguments: `{"query":"history"}`}},
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "next question"}}},
		},
	}
	stream, err := ex.Execute(ctx, call)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	rs, ok := stream.(*retryRecvStream)
	if !ok {
		t.Fatalf("expected a canonical receive stream, got %T", stream)
	}
	first, err := rs.Recv(ctx)
	if err != nil || first.Kind != aipapi.EventResponseStarted {
		t.Fatalf("first Recv = %s, %v; want response start", first.Kind, err)
	}
	if len(rs.facts.baseline.Items) == 0 {
		t.Fatal("response start must not release the replay baseline")
	}
	for {
		ev, err := rs.Recv(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if aipapi.OutputCommitted(ev) {
			if ev.Kind != aipapi.EventTextDelta || ev.Delta != "answer" {
				t.Fatalf("unexpected commitment: %+v", ev)
			}
			break
		}
	}
	facts := receiveRequestFacts(rs)
	if len(facts.baseline.Items) != 0 || len(facts.ingressCall.Items) != 0 || len(facts.conversationFilteredBaseline.Items) != 0 {
		t.Fatal("runtime retained request items after first visible content")
	}
	if facts.baseline.ID != call.ID || facts.baseline.Session.CorrelationID() != call.Session.CorrelationID() {
		t.Fatal("payload release dropped request or session correlation")
	}
	if !facts.hasIngressToolName("lookup") || facts.hasIngressToolName("query") {
		t.Fatal("tool correction lost its exact ingress-history lookup")
	}
	if got := rs.responsePipeline.pendingActionNameIndex(facts, nil)["past-tool"]; got != "lookup" {
		t.Fatalf("completion evidence resolved past-tool to %q; want lookup", got)
	}
}

type inlinePayloadSubmitHook struct{ mutateSubmitHook }

func (inlinePayloadSubmitHook) AcceptsContentBlobs() bool { return false }

func TestExecutorConfiguredUsageRetainsSharedBaselines(t *testing.T) {
	t.Parallel()
	for _, closeEarly := range []bool{false, true} {
		name := "finish"
		if closeEarly {
			name = "close"
		}
		t.Run(name, func(t *testing.T) {
			ctx := execctx.WithDetachedSession(t.Context(), execctx.DetachedSession{})
			spillSession := spill.NewSession(spill.NewLedger(), nil)
			t.Cleanup(spillSession.Close)
			prompt := strings.Repeat("q", spill.Threshold)
			source, err := spillSession.Store(strings.NewReader(prompt), int64(len(prompt)))
			if err != nil {
				t.Fatal(err)
			}
			blob, err := aipapi.NewContentBlob(source)
			if err != nil {
				t.Fatal(err)
			}
			counter := &payloadLifetimeCounter{blob: blob}
			ex, _, _ := newAuthorityRuntimeTestExecutor(t, nil)
			ex.Bus = hooks.New(hooks.Config{SubmitHooks: []sdkhooks.SubmitHook{inlinePayloadSubmitHook{}}})
			ex.StreamUsage = accountingstream.New(counter, accountingstream.Config{})
			backend := ex.Backends["backend-1"]
			backend.Open = func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return testExecutorTextStream("answer"), nil
			}
			ex.Backends["backend-1"] = backend
			call := &aipapi.Call{
				ID:         "configured-usage-lifetime",
				Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions, DeliveryMode: aipapi.DeliveryModeStreaming},
				Route:      aipapi.RouteIntent{Selector: "backend-1:model-1"},
				Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted, Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartText, Text: "before-submit"}, {Kind: aipapi.ContentPartText, TextBlob: blob},
				}}},
			}
			stream, err := ex.Execute(ctx, call)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = stream.Close() })
			rs, ok := stream.(*retryRecvStream)
			if !ok {
				t.Fatalf("expected canonical receive stream, got %T", stream)
			}
			before := receiveRequestFacts(rs)
			recvPayloadCommit(ctx, t, rs)
			if counter.calls != 0 {
				t.Fatal("CountCall ran before terminal accounting")
			}
			facts := receiveRequestFacts(rs)
			if len(facts.baseline.Items) != 1 || facts.detachedCustomerIngress == nil || len(facts.detachedCustomerIngress.Items) != 1 {
				t.Fatal("configured reconstruction lost its two input perspectives at commitment")
			}
			prepared := facts.baseline.Items[0].Content
			customer := facts.detachedCustomerIngress.Items[0].Content
			terminalFacts := facts.terminalFacts()
			if &prepared[0] != &before.baseline.Items[0].Content[0] || &prepared[0] != &terminalFacts.call.Items[0].Content[0] ||
				facts.detachedCustomerIngress != before.detachedCustomerIngress ||
				prepared[0].Text != "after-submit" || customer[0].Text != "before-submit" || prepared[1].TextBlob != blob || customer[1].TextBlob != blob {
				t.Fatal("runtime replaced the exact shared spill-backed perspectives at commitment")
			}
			if len(facts.ingressCall.Items) != 0 || len(facts.conversationFilteredBaseline.Items) != 0 {
				t.Fatal("runtime kept retry/continuation views with only configured accounting armed")
			}
			if closeEarly {
				if err := rs.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				for {
					ev, err := rs.Recv(ctx)
					if err != nil {
						t.Fatal(err)
					}
					if ev.Kind == aipapi.EventResponseFinished {
						break
					}
				}
				if !counter.prepared || !counter.customer || counter.invalid {
					t.Fatalf("terminal CountCall: prepared=%v customer=%v invalid=%v", counter.prepared, counter.customer, counter.invalid)
				}
			}
			assertPayloadBaselinesReleased(t, rs)
			reader, err := blob.Open()
			if err != nil {
				t.Fatalf("runtime must not withdraw the caller's blob: %v", err)
			}
			t.Cleanup(func() { _ = reader.Close() })
			data, err := io.ReadAll(reader)
			if err != nil || string(data) != prompt {
				t.Fatalf("caller blob not intact after turn withdrawal: length=%d err=%v", len(data), err)
			}
		})
	}
}

type payloadLifetimeCounter struct {
	stubStreamCounter
	blob                        *aipapi.ContentBlob
	calls                       int
	prepared, customer, invalid bool
}

func (c *payloadLifetimeCounter) CountCall(_ context.Context, in accountingapp.CountCallInput) (accountingapp.CountResult, error) {
	c.calls++
	var text *string
	if in.Call.HasItemAuthority() {
		if len(in.Call.Items) == 1 && len(in.Call.Items[0].Content) == 2 && in.Call.Items[0].Content[1].TextBlob == c.blob {
			text = &in.Call.Items[0].Content[0].Text
		}
	} else if len(in.Call.Messages) == 1 && len(in.Call.Messages[0].Parts) == 2 && in.Call.Messages[0].Parts[1].TextBlob == c.blob {
		text = &in.Call.Messages[0].Parts[0].Text
	}
	if text == nil {
		c.invalid = true
		return accountingapp.CountResult{}, nil
	}
	switch *text {
	case "after-submit":
		c.prepared = true
	case "before-submit":
		c.customer = true
	default:
		c.invalid = true
	}
	*text = "counter mutation"
	return accountingapp.CountResult{InputTokens: 4}, nil
}

func TestExecutorRetainsOnlyArmedDecisionEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		registered bool
		attempt    uint8
		wantCalled bool
	}{
		{name: "in budget", registered: true, attempt: 1, wantCalled: true},
		{name: "exhausted", registered: true, attempt: 2},
		{name: "unregistered", attempt: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			terminal, rs, _, _, _, _ := newTask91TerminalPathHarness(t, 0)
			terminal.supportsContinuation = false // Provider may use evidence independently of core continuation.
			var inputs []terminaldecision.Input
			terminal.terminalDecisionProvider = terminalDecisionProviderFunc{fn: func(_ context.Context, in terminaldecision.Input) (terminaldecision.Decision, error) {
				inputs = append(inputs, in)
				return terminaldecision.Decision{Kind: terminaldecision.DecisionAllowStop, ReasonCode: "bounded-stop"}, nil
			}}
			terminal.terminalDecisionProviderHasID = tc.registered
			rs.facts.terminalDecisionPolicy.MaxContinuationAttempts = 2
			rs.facts.continuationIntent = continuationIntentFacts{trajectoryRef: "trajectory", attempt: tc.attempt, set: true}
			rs.facts.baseline = tccIngress()
			rs.facts.ingressCall = tccIngress()
			testStoreInner(rs, testExecutorTextStream("answer"))
			recvPayloadCommit(t.Context(), t, rs)
			facts := receiveRequestFacts(rs)
			if (len(facts.baseline.Items) != 0) != tc.wantCalled || len(facts.ingressCall.Items) != 0 {
				t.Errorf("unexpected retained payload at commitment: prepared items=%d ingress items=%d", len(facts.baseline.Items), len(facts.ingressCall.Items))
			}
			if _, err := tccDrain(t, rs); !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
			if tc.wantCalled {
				if len(inputs) != 1 || inputs[0].Evidence.Objective != "fix the failing test" {
					t.Fatalf("provider lost original terminal evidence: %+v", inputs)
				}
			} else if len(inputs) != 0 {
				t.Fatal("provider evaluated outside its admission/budget")
			}
			assertPayloadBaselinesReleased(t, rs)
		})
	}
}

func TestExecutorReleasesExhaustedToolCorrection(t *testing.T) {
	t.Parallel()
	h := newTCCHarness(t, tccB1Script())
	for range toolcall.MaxSteerTurnBudget {
		h.stream.terminal.acceptToolCorrection()
	}
	recvPayloadCommit(t.Context(), t, h.stream)
	assertPayloadBaselinesReleased(t, h.stream)
}

func TestVisibleInterleavedKeepsOnlyNeededBaselines(t *testing.T) {
	t.Parallel()
	events := append(barrierThinkerPrefix(), aipapi.Event{Kind: aipapi.EventResponseFinished})
	rig := newBarrierRig(t, "visible", &barrierInnerStream{events: events})
	thinker := rig.stream.thinker
	thinker.facts.conversationFilteredBaseline = aipapi.CloneCall(thinker.facts.baseline)
	before := receiveRequestFacts(thinker)
	recvPayloadCommit(t.Context(), t, rig.stream)
	after := receiveRequestFacts(thinker)
	if len(after.conversationFilteredBaseline.Messages)+len(after.conversationFilteredBaseline.Items) != 0 {
		t.Error("thinker kept the filtered replay view despite having no projection to reassert")
	}
	if !reflect.DeepEqual(before.baseline, after.baseline) || !reflect.DeepEqual(before.ingressCall, after.ingressCall) {
		t.Error("active interleaved thinking lost its continuation inputs at commitment")
	}
	receivedAnswer := false
	for range barrierDriveBudget {
		ev, err := rig.stream.Recv(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if ev.Kind == aipapi.EventTextDelta && ev.Delta == barrierExecutorAnswer {
			receivedAnswer = true
			break
		}
	}
	if !receivedAnswer {
		t.Fatal("executor never returned its answer")
	}
	assertPayloadBaselinesReleased(t, thinker)
	if recv := rig.drive(t.Context()); !errors.Is(recv.err, io.EOF) {
		t.Fatal(recv.err)
	}
	if rig.execOpens.Load() != 1 {
		t.Fatal("thinker did not hand off to the executor")
	}
	assertPayloadBaselinesReleased(t, thinker)
	assertPayloadBaselinesReleased(t, rig.stream.executor)
}

func TestInterleavedCloseDuringHandoffAfterEmptyMemoReleasesBaselines(t *testing.T) {
	t.Parallel()
	events := append(barrierThinkerNoMemoPrefix(), aipapi.Event{Kind: aipapi.EventResponseFinished})
	rig := newBarrierRig(t, "hidden", &barrierInnerStream{events: events})
	store := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(store.Close)
	prompt := strings.Repeat("q", spill.Threshold)
	source, err := store.Store(strings.NewReader(prompt), int64(len(prompt)))
	requireNoError(t, err, "spill caller prompt")
	blob, err := aipapi.NewContentBlob(source)
	requireNoError(t, err, "bind spilled prompt")
	facts := &rig.from.facts
	facts.baseline.Items = []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}}
	facts.ingressCall = facts.baseline

	rig.execOpenGate.arm()
	t.Cleanup(rig.execOpenGate.releaseAll)
	recvDone := make(chan recvResult, 1)
	go func() { recvDone <- rig.drive(t.Context()) }()
	awaitParked(t, "executor backend Open after normal empty memo", rig.execOpenGate)
	if got := rig.turn.finalizeCalls.Load(); got != 1 {
		t.Errorf("Finalize calls before Close = %d, want 1", got)
	}
	closeErr := rig.stream.Close()
	rig.execOpenGate.releaseAll()
	recv := awaitClosed(t, "withdrawn handoff", recvDone)
	requireNoError(t, closeErr, "close during executor Open")
	if recv.err == nil || errors.Is(recv.err, io.EOF) || errors.Is(recv.err, errBarrierDriveExhausted) || assistantText(recv.events) != "" {
		t.Fatalf("Close must withdraw the handoff without executor output: Recv error = %v", recv.err)
	}
	if got := rig.turn.finalizeCalls.Load(); got != 1 {
		t.Errorf("Finalize calls after Close = %d, want 1", got)
	}

	reader, err := blob.Open()
	requireNoError(t, err, "open caller-owned blob after Close")
	data, readErr := io.ReadAll(reader)
	requireNoError(t, errors.Join(readErr, reader.Close()), "read and close caller-owned blob after Close")
	if string(data) != prompt {
		t.Error("caller-owned spill payload changed after Close")
	}
	assertPayloadBaselinesReleased(t, rig.from)
}

func TestInterleavedCloseDuringHandoffBeforeMemoClaimReleasesBaselines(t *testing.T) {
	t.Parallel()
	rig := newBarrierRig(t, "hidden", nil)
	store := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(store.Close)
	prompt := strings.Repeat("q", spill.Threshold)
	source, err := store.Store(strings.NewReader(prompt), int64(len(prompt)))
	requireNoError(t, err, "spill caller prompt")
	blob, err := aipapi.NewContentBlob(source)
	requireNoError(t, err, "bind spilled prompt")
	facts := &rig.from.facts
	facts.baseline.Items = []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}}
	facts.ingressCall = facts.baseline
	for _, ev := range barrierThinkerPrefix() {
		_, err := rig.stream.observeThinkerEvent(t.Context(), ev)
		requireNoError(t, err, "record thinker prefix")
	}

	// Model the handoff announcement before normal Finalize admission; Close
	// itself arms withdrawal, and the Recv-owned cleanup must discharge it.
	rig.stream.transitionInFlight = true
	requireNoError(t, rig.stream.Close(), "withdraw announced handoff")
	rig.stream.finishWithCleanup(t.Context())
	rig.assertNoExecutor(t, "pre-claim handoff withdrawal")
	if total, interrupted := rig.turn.finalizeCalls.Load(), rig.turn.finalizeInterup.Load(); total != 1 || interrupted != 1 {
		t.Errorf("Finalize calls = %d (%d interrupted), want one interrupted Finalize", total, interrupted)
	}
	assertPayloadBaselinesReleased(t, rig.from)

	reader, err := blob.Open()
	requireNoError(t, err, "open caller-owned blob after Close")
	data, readErr := io.ReadAll(reader)
	requireNoError(t, errors.Join(readErr, reader.Close()), "read and close caller-owned blob after Close")
	if string(data) != prompt {
		t.Error("caller-owned spill payload changed after Close")
	}
}

func recvPayloadCommit(ctx context.Context, t *testing.T, rs aipapi.EventStream) {
	t.Helper()
	for {
		ev, err := rs.Recv(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if aipapi.OutputCommitted(ev) {
			return
		}
	}
}

func assertPayloadBaselinesReleased(t *testing.T, rs *retryRecvStream) {
	t.Helper()
	f := receiveRequestFacts(rs)
	for _, call := range []aipapi.Call{f.baseline, f.ingressCall, f.conversationFilteredBaseline} {
		if len(call.Items)+len(call.Messages)+len(call.Instructions)+len(call.Tools) != 0 {
			t.Fatal("runtime still owns a request baseline after withdrawal")
		}
	}
	if f.detachedCustomerIngress != nil {
		t.Fatal("runtime still owns detached customer ingress after withdrawal")
	}
}

func TestToolNameCorrectionContinuation_RetainsIngressAcrossRecvGateChange(t *testing.T) {
	t.Parallel()
	h := newTCCHarness(t, tccB1Script())
	h.b2Events = tccB2Script()
	h.stream.responsePipeline.completionBufferLimits.MaxEvents = 2
	snapshot := extensions.NewRequestRuntimeSnapshot(nil, extensions.SnapshotOptions{
		FeaturePlanes: freezeBundle(testFeatureBundle{CompletionGates: []completion.Gate{emptyVisibleTurnRetryDecisionGate{}}}),
	})
	gated := extensions.WithRequestRuntimeSnapshot(t.Context(), snapshot)
	for _, want := range []aipapi.EventKind{aipapi.EventResponseStarted, aipapi.EventMessageStarted, aipapi.EventReasoningDelta} {
		ev, err := h.stream.Recv(gated)
		if err != nil || ev.Kind != want {
			t.Fatalf("gated Recv = %s, %v; want %s", ev.Kind, err, want)
		}
	}
	if !h.stream.terminal.committed() {
		t.Fatal("reasoning released on gate buffer overflow did not commit the response")
	}

	events, err := tccDrain(t, h.stream)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("gate-free drain = %v; want io.EOF", err)
	}
	if names := tccDeliveredToolNames(events); !slices.Equal(names, []string{steerToolName}) {
		t.Fatalf("delivered tool calls = %v; want only %q (follow-up opens: %d)", names, steerToolName, h.opens.Load())
	}
	if opens := h.opens.Load(); opens != 1 {
		t.Fatalf("follow-up opens = %d; want one", opens)
	}
	items := aipapi.NormalizedItems(h.openReq.pinnedFacts.baseline)
	if len(items) == 0 || !reflect.DeepEqual(items[0], tccIngress().Items[0]) {
		t.Fatal("follow-up did not preserve the exact original user item before steering")
	}
}
