package runtime

// A losing arm whose provider reports usage only after the race is decided.
//
// The loser never publishes anything, but the provider charged the operator for
// its generation, so that late usage frame must still reach the loser's terminal
// leg. The arm's own receive is the provider stream's single consumer, so it owns
// the evidence read; the race cancellation owner grants it the existing bounded
// window and terminalizes afterwards.

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// ctxRespectingLoserStream models a canonical adapter's losing arm:
//   - its live receive observes the arm context, so the race cancellation ends
//     that read with ctx.Err() and the provider's accounting frame is not
//     delivered to it;
//   - the provider writes the frame only after the race decision;
//   - only a further read on the same consumer with the cancellation dropped
//     (the evidence-only tail read) can reach that frame.
type ctxRespectingLoserStream struct {
	mu        sync.Mutex
	usage     aipapi.Event
	delivered bool
	late      <-chan struct{}
	started   chan struct{}
	startOnce sync.Once
	closed    chan struct{}
	closeOnce sync.Once
}

func newCtxRespectingLoserStream(late <-chan struct{}) *ctxRespectingLoserStream {
	usage := parallelWinnerObservedUsage()
	usage.Accounting = aipapi.UsageAccountingMetadata{
		Plane:     aipapi.UsagePlaneProviderBillable,
		Source:    aipapi.UsageSourceProviderReported,
		Authority: aipapi.UsageAuthorityAuthoritative,
		DedupeKey: "test.late-tail:stream",
	}
	return &ctxRespectingLoserStream{
		usage:   usage,
		late:    late,
		started: make(chan struct{}),
		closed:  make(chan struct{}),
	}
}

func (s *ctxRespectingLoserStream) Recv(ctx context.Context) (aipapi.Event, error) {
	s.startOnce.Do(func() { close(s.started) })
	// The adapter contract checks the cancellation before every receive: the
	// arm's live read ends at the race decision without seeing the late frame.
	if err := ctx.Err(); err != nil {
		return aipapi.Event{}, err
	}
	s.mu.Lock()
	delivered := s.delivered
	s.mu.Unlock()
	if delivered {
		return aipapi.Event{}, io.EOF
	}
	select {
	case <-s.late:
	case <-s.closed:
		return aipapi.Event{}, io.EOF
	case <-ctx.Done():
		return aipapi.Event{}, ctx.Err()
	}
	s.mu.Lock()
	s.delivered = true
	s.mu.Unlock()
	return s.usage, nil
}

func (s *ctxRespectingLoserStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{Mode: aipapi.CancelModeTransport, Err: s.Close()}
}

func (s *ctxRespectingLoserStream) Close() error {
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

// TestParallelLoserLateUsageKeepsProviderCost proves the loser's evidence-only
// tail read: the loser's live receive respects its cancellation, so the frame the
// provider writes only after the race decision is reachable by no other read
// than the bounded tail on the arm's single consumer. Without that read the
// losing leg bills nothing and the operator's COGS understates the charge.
func TestParallelLoserLateUsageKeepsProviderCost(t *testing.T) {
	late := make(chan struct{})
	var lateOnce sync.Once
	releaseLate := func() { lateOnce.Do(func() { close(late) }) }
	t.Cleanup(releaseLate)

	loser := newCtxRespectingLoserStream(late)

	var mu sync.Mutex
	var legs []usageevidence.CallLegUsageRecord
	ex, _, _, aLegID := newAuthorityRuntimeTestExecutorWithStore(t, nil)
	ex.BillingLegObserver = BillingLegObserverFunc(func(_ context.Context, record usageevidence.CallLegUsageRecord) {
		mu.Lock()
		legs = append(legs, record.Clone())
		mu.Unlock()
	})

	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
	tcaps := parallelTransportCaps()
	ex.Backends["winner"] = execbackend.Backend{
		Caps: caps, TransportCaps: tcaps,
		Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			// Win only after the loser is genuinely parked in its provider read, so
			// the loser is reached and holds its open stream before the decision.
			return &waitThenWinStream{
				waitCh: loser.started,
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
	require.NoError(t, err)
	require.NotNil(t, out.ready)

	bridge, ok := out.ready.session.inner.(*parallelBridgeStream)
	require.True(t, ok, "winner inner = %T, want *parallelBridgeStream", out.ready.session.inner)
	bridge.loserCleanupWait = 5 * time.Second

	// The race is decided: the loser can never win or publish anything now. Its
	// provider reports the usage it already charged for the generation.
	releaseLate()

	loserCost := func() (int64, bool) {
		mu.Lock()
		defer mu.Unlock()
		for _, leg := range legs {
			if leg.BLegID == "" || leg.BLegID == out.ready.session.bleg.BLegID {
				continue
			}
			return leg.Evidence.Cost.NanoUnits, leg.Evidence.Cost.Present && leg.Evidence.InputTokens.Present
		}
		return 0, false
	}
	require.Eventually(t, func() bool {
		cost, present := loserCost()
		return present && cost == 125
	}, 5*time.Second, 10*time.Millisecond, "the losing arm's late provider usage never reached its terminal leg")

	// The winner is still the only served arm and its bridge close is bounded:
	// the loser's cleanup must not hold it past the existing bound.
	start := time.Now()
	require.NoError(t, bridge.Close())
	require.Less(t, time.Since(start), 2*time.Second)

	mu.Lock()
	var loserLeg *usageevidence.CallLegUsageRecord
	for i := range legs {
		if legs[i].BLegID != "" && legs[i].BLegID != out.ready.session.bleg.BLegID {
			loserLeg = &legs[i]
		}
	}
	mu.Unlock()
	require.NotNil(t, loserLeg, "the losing arm must terminalize exactly once")
	require.True(t, loserLeg.Evidence.Cost.Present, "losing leg dropped the provider cost the provider already charged: %+v", loserLeg.Evidence)
	require.Equal(t, int64(125), loserLeg.Evidence.Cost.NanoUnits)
	require.True(t, loserLeg.Evidence.InputTokens.Present, "losing leg dropped its provider input usage: %+v", loserLeg.Evidence)
	require.Equal(t, int64(1_000_000), loserLeg.Evidence.InputTokens.Value)
}
