package runtime

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

const attemptCleanupPrivatePayload = "private-attempt-cleanup-value"

type cleanupPanicStream struct {
	operation    string
	beforeCancel func()
	cancels      atomic.Int32
	closes       atomic.Int32
	reads        atomic.Int32
	drains       atomic.Int32
}

func (s *cleanupPanicStream) Recv(context.Context) (aipapi.Event, error) {
	if s.reads.Add(1) == 1 {
		return cancelProviderUsageEvent(), nil
	}
	if s.operation == "backend_recv" {
		panic(attemptCleanupPrivatePayload)
	}
	return aipapi.Event{}, io.EOF
}

func (s *cleanupPanicStream) DrainUsageEvidence() []aipapi.Event {
	if s.drains.Add(1) == 2 && s.operation == "backend_stream_drain_usage" {
		panic(attemptCleanupPrivatePayload)
	}
	return nil
}

func (s *cleanupPanicStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	s.cancels.Add(1)
	if s.beforeCancel != nil {
		s.beforeCancel()
	}
	if s.operation == "backend_stream_cancel" {
		panic(attemptCleanupPrivatePayload)
	}
	return aipapi.CancelResult{Mode: aipapi.CancelModeProvider}
}

func (s *cleanupPanicStream) Close() error {
	s.closes.Add(1)
	if s.operation == "backend_stream_close" {
		panic(attemptCleanupPrivatePayload)
	}
	return nil
}

func TestAttemptSession_CleanupPanicRetainsUsageAndTerminalOwner(t *testing.T) {
	for _, op := range []string{"backend_recv", "backend_stream_drain_usage", "backend_stream_cancel", "backend_stream_close", "attempt_financial_release"} {
		t.Run(op, func(t *testing.T) {
			stream := &cleanupPanicStream{operation: op}
			var released atomic.Int32
			var legs []usageevidence.CallLegUsageRecord
			sess := newAttemptSession(attemptSessionInput{
				inner: stream, bleg: b2bua.BLegRecord{ALegID: "a", BLegID: "b", Seq: 1},
				observeBillingLeg: func(_ context.Context, leg usageevidence.CallLegUsageRecord) {
					legs = append(legs, leg)
				},
			})
			releaseCtx, release := context.WithCancelCause(t.Context())
			financial := &financialAttempt{cancel: release, unregister: func() {
				released.Add(1)
				if op == "attempt_financial_release" {
					panic(attemptCleanupPrivatePayload)
				}
			}}
			sess.financial = financial
			result := sess.terminalizeForCancel(t.Context(), aipapi.CancelCause{Kind: aipapi.CancelClientGone}, sdkterminal.CommandClose, authorityDispositionUnset, "", aipapi.Event{})
			var isolated *safety.PanicError
			if !errors.As(result.Cancellation.Err, &isolated) || isolated.Operation() != op ||
				strings.Contains(result.Cancellation.Err.Error(), attemptCleanupPrivatePayload) {
				t.Fatalf("cancel result = %+v; want safe panic error for %s", result.Cancellation, op)
			}
			if op == "backend_stream_cancel" && result.Cancellation.Mode != aipapi.CancelModeNone {
				t.Fatalf("panic reported a physical cancel mode: %+v", result.Cancellation)
			}
			if stream.closes.Load() != 1 || stream.cancels.Load() != 1 || len(legs) != 1 || released.Load() != 1 || releaseCtx.Err() == nil {
				t.Fatalf("cleanup: cancels=%d closes=%d recorded=%d released=%d release context=%v",
					stream.cancels.Load(), stream.closes.Load(), len(legs), released.Load(), releaseCtx.Err())
			}
			usage := legs[0].Evidence
			if !usage.InputTokens.Present || usage.InputTokens.Value != 1_000_000 || !usage.Cost.Present || usage.Cost.NanoUnits != 125 {
				t.Fatalf("known provider usage was lost: %+v", usage)
			}
		})
	}
}

func TestAttemptSession_CompetingFinishesShareFailedCleanup(t *testing.T) {
	ctx, watchdog := context.WithTimeout(t.Context(), 5*time.Second)
	defer watchdog()
	cancelStarted, releaseCancel := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(releaseCancel) }) }
	defer unblock()
	stream := &cleanupPanicStream{operation: "backend_stream_cancel", beforeCancel: func() {
		close(cancelStarted)
		<-releaseCancel
	}}
	parent, clientGone := context.WithCancel(ctx)
	defer clientGone()
	aleg := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{}).StartALeg("a")
	var records, releases atomic.Int32
	sess := newAttemptSession(attemptSessionInput{
		inner: stream, bleg: b2bua.BLegRecord{ALegID: "a", BLegID: "b", Seq: 1},
		aScope: aleg,
		observeBillingLeg: func(_ context.Context, leg usageevidence.CallLegUsageRecord) {
			if leg.Evidence.Cost.Present && leg.Evidence.Cost.NanoUnits == 125 {
				records.Add(1)
			}
		},
	})
	sess.defaultCommand = sdkterminal.CommandClose
	sess.financial = &financialAttempt{unregister: func() { releases.Add(1) }}
	if err := aleg.RegisterBLeg(ctx, leglifecycle.BLegHandle{ID: "b", Attempt: sess.lifecycleHandle()}); err != nil {
		t.Fatal(err)
	}
	cancelDone := make(chan error, 1)
	go func() { cancelDone <- aleg.Cancel(ctx, leglifecycle.CancelCause{Kind: leglifecycle.CancelExplicit}) }()
	select {
	case <-cancelStarted:
	case <-ctx.Done():
		t.Fatal("explicit cancellation never reached the provider")
	}

	clientGone()
	contenders := make(chan error, 3)
	started := make(chan struct{}, cap(contenders))
	for _, tc := range []struct {
		ctx    context.Context
		intent attemptTerminalIntent
	}{
		{parent, IntentCancellation}, {ctx, IntentTimeout}, {ctx, IntentSuccess},
	} {
		go func() {
			started <- struct{}{}
			contenders <- sess.TerminalizeAttempt(tc.ctx, tc.intent, attemptEvidence{}).Cancellation.Err
		}()
	}
	for range cap(contenders) {
		<-started
	}
	unblock()
	for i := range cap(contenders) + 1 {
		done := contenders
		if i == cap(contenders) {
			done = cancelDone
		}
		select {
		case err := <-done:
			var isolated *safety.PanicError
			if !errors.As(err, &isolated) || isolated.Operation() != "backend_stream_cancel" {
				t.Fatalf("caller %d did not observe the winning failure: %v", i, err)
			}
		case <-ctx.Done():
			t.Fatalf("caller %d did not return", i)
		}
	}
	if got := []int32{stream.cancels.Load(), stream.closes.Load(), records.Load(), releases.Load()}; got[0] != 1 || got[1] != 1 || got[2] != 1 || got[3] != 1 {
		t.Fatalf("cancel, close, known-usage records, release counts = %v; want one each", got)
	}
}
