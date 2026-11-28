package runtime

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// unclosedRecvLoserStream models a wire stream whose Recv blocks until Close,
// ignoring the request context exactly like the OpenAI SDK's sse reader. A
// losing arm stuck in that read must not hold the winner's close.
//
// closed and canceled are the test's release signals: both may fire after the
// winner's bridge close returns because terminalization is a separate owner.
// recvStarted closes when Recv is about to block, so the winner can wait for
// the loser to be genuinely in the unclosed receive before it wins.
type unclosedRecvLoserStream struct {
	events      []aipapi.Event
	idx         int
	closed      chan struct{}
	closeOnce   sync.Once
	canceled    chan struct{}
	cancelOnce  sync.Once
	recvStarted chan struct{}
	recvOnce    sync.Once
}

func newUnclosedRecvLoserStream(events []aipapi.Event) *unclosedRecvLoserStream {
	return &unclosedRecvLoserStream{
		events:      events,
		closed:      make(chan struct{}),
		canceled:    make(chan struct{}),
		recvStarted: make(chan struct{}),
	}
}

func (s *unclosedRecvLoserStream) Recv(context.Context) (aipapi.Event, error) {
	if s.idx < len(s.events) {
		ev := s.events[s.idx]
		s.idx++
		return ev, nil
	}
	s.recvOnce.Do(func() { close(s.recvStarted) })
	<-s.closed
	return aipapi.Event{}, io.EOF
}

func (s *unclosedRecvLoserStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	s.cancelOnce.Do(func() { close(s.canceled) })
	return aipapi.CancelResult{Mode: aipapi.CancelModeTransport, Err: s.Close()}
}

func (s *unclosedRecvLoserStream) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

// TestParallelLoser_UnclosedRecvDoesNotBlockWinnerClose is the focused
// regression for a race loser that reported usage and then stayed open: the
// winner's close must not wait for a receive that only Close can end, and the
// loser transport must be released.
func TestParallelLoser_UnclosedRecvDoesNotBlockWinnerClose(t *testing.T) {
	t.Parallel()

	ex, _, _, aLegID := newAuthorityRuntimeTestExecutorWithStore(t, nil)
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
	tcaps := parallelTransportCaps()

	loser := newUnclosedRecvLoserStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{
			Kind: aipapi.EventUsageDelta, InputTokens: 1_000_000, OutputTokens: 1_000_000,
			TotalTokens: 2_000_000, CostNanoUnits: 125, Currency: "USD", CostPresent: true,
			CostSource: string(aipapi.UsageSourceProviderReported),
		},
	})
	ex.Backends["winner"] = execbackend.Backend{
		Caps: caps, TransportCaps: tcaps,
		Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			// Win only after the loser is genuinely blocked in its unclosed
			// receive; otherwise the race can decide before the loser opens and
			// the test would have no loser transport to release.
			return &waitThenWinStream{
				waitCh: loser.recvStarted,
				events: []aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventTextDelta, Delta: "winner"},
					{Kind: aipapi.EventResponseFinished},
				},
			}, nil
		},
	}
	ex.Backends["loser"] = execbackend.Backend{
		Caps: caps, TransportCaps: tcaps,
		Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			return loser, nil
		},
	}

	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	aScope := coord.StartALeg(aLegID)
	req := authorityOpenRequest(t, aLegID, &attemptBudget{max: 10})
	req.reqFacts.aScope = aScope

	winnerCand := routing.AttemptCandidate{Primary: routing.Primary{Backend: "winner", Model: "m"}, Key: "winner:m"}
	loserCand := routing.AttemptCandidate{Primary: routing.Primary{Backend: "loser", Model: "m"}, Key: "loser:m"}

	out, err := ex.tryOpenParallelGroup(context.Background(), req, []routing.AttemptCandidate{winnerCand, loserCand}, nil, "", false)
	if err != nil {
		t.Fatalf("tryOpenParallelGroup: %v", err)
	}
	if out.ready == nil || out.ready.session == nil {
		t.Fatal("expected a winner attempt")
	}
	bridge, ok := out.ready.session.inner.(*parallelBridgeStream)
	if !ok || bridge == nil {
		t.Fatalf("winner inner = %T, want *parallelBridgeStream", out.ready.session.inner)
	}
	if bridge.losersDone == nil {
		t.Fatal("a race with a losing arm must report loser cleanup")
	}
	// Keep the focused test fast; the matrix drives the production 5s bound.
	bridge.loserCleanupWait = 300 * time.Millisecond

	start := time.Now()
	if err := bridge.Close(); err != nil {
		t.Fatalf("winner bridge close = %v; a stuck loser must not fail the winner", err)
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("winner bridge close took %s, want a bounded loser cleanup", elapsed)
	}
	// The owner may release the loser just after the winner's close returns:
	// the bridge's bound and the loser's terminalization are separate owners.
	// Await both signals instead of sampling counters synchronously.
	select {
	case <-loser.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("loser transport was never released")
	}
	select {
	case <-loser.canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("losing arm was never canceled")
	}
}
