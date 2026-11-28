package runtime

import (
	"context"
	"io"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type pausedLoserStream struct {
	*ctxRespectingLoserStream
	resume <-chan struct{}
	first  sync.Once
}

func (s *pausedLoserStream) Recv(ctx context.Context) (aipapi.Event, error) {
	s.first.Do(func() {
		s.startOnce.Do(func() { close(s.started) })
		<-s.resume
	})
	select {
	case <-s.closed:
		return aipapi.Event{}, io.EOF
	default:
		return s.ctxRespectingLoserStream.Recv(ctx)
	}
}

func TestPreAcceptanceCallerCancelPreservesUnreadLoserUsage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ex, _, _ := setupTestExecutor(t)
		ex.Now = time.Now

		available := make(chan struct{})
		close(available)
		resume := make(chan struct{})
		var resumeOnce sync.Once
		resumeRead := func() { resumeOnce.Do(func() { close(resume) }) }
		defer resumeRead()
		loser := &pausedLoserStream{ctxRespectingLoserStream: newCtxRespectingLoserStream(available), resume: resume}
		caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
		transport := parallelTransportCaps()
		ex.Backends = map[string]execbackend.Backend{
			"loser": {Caps: caps, TransportCaps: transport, Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return loser, nil
			}},
			"winner": {Caps: caps, TransportCaps: transport, Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return &waitThenWinStream{waitCh: loser.started, events: []aipapi.Event{
					{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventTextDelta, Delta: "winner"}, parallelWinnerObservedUsage(),
				}}, nil
			}},
		}
		loserRecords := make(chan usageevidence.CallLegUsageRecord, 4)
		ex.BillingLegObserver = BillingLegObserverFunc(func(_ context.Context, record usageevidence.CallLegUsageRecord) {
			if record.BackendID == "loser" {
				loserRecords <- record.Clone()
			}
		})
		caller, cancel := context.WithCancel(bf402PrincipalContext())
		defer cancel()
		parked := make(chan struct{}, 1)
		offer := make(chan struct{})
		ctx := withParallelPreAcceptanceGate(caller, parked, offer)
		type result struct {
			stream aipapi.EventStream
			err    error
		}
		done := make(chan result, 1)
		go func() {
			s, err := ex.Execute(ctx, canonicalPanicCall("unread-loser", "winner:m!loser:m"))
			done <- result{s, err}
		}()
		select {
		case <-parked:
		case r := <-done:
			t.Fatalf("execution returned before park: %v", r.err)
		case <-time.After(10 * time.Second):
			t.Fatal("winner did not park")
		}
		beforeCancel := time.Now()
		cancel()
		synctest.Wait()
		require.Equal(t, beforeCancel, time.Now(), "the existing evidence window has not expired")
		select {
		case <-loser.closed:
			t.Fatal("caller cleanup closed the losing stream before the evidence reader could resume")
		default:
		}
		resumeRead()
		r := <-done
		require.Nil(t, r.stream)
		require.ErrorIs(t, r.err, context.Canceled)
		select {
		case leg := <-loserRecords:
			require.Equal(t, usageevidence.LegOutcomeFailed, leg.Outcome)
			require.Equal(t, usageevidence.SurfacedNo, leg.Surfaced)
			require.True(t, leg.Evidence.Cost.Present, "already-available loser cost not recorded")
			require.EqualValues(t, 125, leg.Evidence.Cost.NanoUnits)
			require.True(t, leg.Evidence.InputTokens.Present)
			require.EqualValues(t, 1_000_000, leg.Evidence.InputTokens.Value)
			require.True(t, leg.Evidence.OutputTokens.Present)
			require.EqualValues(t, 1_000_000, leg.Evidence.OutputTokens.Value)
			require.Empty(t, loserRecords, "the losing leg must terminalize exactly once")
		case <-time.After(5 * time.Second):
			t.Fatal("loser terminal leg was not recorded")
		}
	})
}

func TestParallelEvidenceAdmission_RejectsWorkerAtAbandonedBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var readers parallelEvidenceReaders
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		permit := make(chan struct{})
		admitted := make(chan bool, 1)
		go func() {
			<-permit
			done := readers.track(true)
			if done != nil {
				done()
			}
			admitted <- done != nil
		}()
		synctest.Wait()
		cancel()
		readers.joinAbandoned(ctx, true)
		close(permit)
		require.False(t, <-admitted, "a worker at the registration boundary must not enter Recv after abandonment")
	})
}

func TestAbandonedParallelEvidenceJoinIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var readers parallelEvidenceReaders
		defer readers.track(true)()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		started := time.Now()
		readers.joinAbandoned(ctx, true)
		require.Equal(t, cancelProviderEvidenceBudget, time.Since(started))
	})
}
