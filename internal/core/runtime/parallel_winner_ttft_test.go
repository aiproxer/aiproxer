package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestParallelWinnerTransportFollowsArmTTFTAfterRaceDecision pins the handed-off
// winner transport's pre-commit TTFT bound. The arm's own TTFT scope is
// canceled by the race decision, so the transport follows the arm's absolute
// bound from the request context; it must still stop at that bound after the
// handoff.
func TestParallelWinnerTransportFollowsArmTTFTAfterRaceDecision(t *testing.T) {
	t.Parallel()

	budget := &ttftBudget{start: time.Now(), global: 40 * time.Millisecond}
	raceCtx, raceCancel := context.WithCancel(context.Background())
	defer raceCancel()
	armCtx, cancelArm, deadline := budget.scopedContext(raceCtx, time.Now(), "cand", nil)
	require.NotEqual(t, ttftTimeoutNone, deadline.scope, "setup: no TTFT scope")
	defer cancelArm()

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	defer cancelRequest()
	transport := newAttemptTransport(requestCtx)
	transport.followTTFTDeadline(requestCtx, deadline.deadline, budget)
	defer transport.release()

	// The winner's acceptance cancels the sibling race context (and with it the
	// arm scope); the derived follow scope must survive that decision.
	raceCancel()
	require.Error(t, armCtx.Err(), "the arm TTFT scope must be canceled by the race decision")
	transport.Handoff(requestCtx)

	select {
	case <-transport.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("handed-off parallel transport never observed the arm TTFT expiry")
	}
}

// TestParallelWinnerTransportTTFTDisarmsOnCommit pins the other half of the
// #1914 contract for the raced winner: a request budget that commits its first
// output before the bound disarms the link, so a committed stream outlives it.
func TestParallelWinnerTransportTTFTDisarmsOnCommit(t *testing.T) {
	t.Parallel()

	budget := &ttftBudget{start: time.Now(), global: 60 * time.Millisecond}
	requestCtx := t.Context()
	transport := newAttemptTransport(requestCtx)
	transport.followTTFTDeadline(requestCtx, time.Now().Add(60*time.Millisecond), budget)
	defer transport.release()

	budget.markCommitted()
	transport.Handoff(requestCtx)

	select {
	case <-transport.Context().Done():
		t.Fatal("committed winner transport was canceled by the pre-commit TTFT bound")
	case <-time.After(120 * time.Millisecond):
	}
	require.NoError(t, transport.Context().Err())
}

// TestParallelWinnerUsageRevalidatesObservedFrame pins the acceptance checks
// applied to the usage a raced arm read before publication: only a usage delta
// with presence and no client-visible/proxy-policy plane becomes operator cost,
// and an authoritative cumulative snapshot supersedes the earlier partial
// instead of being summed with it.
func TestParallelWinnerUsageRevalidatesObservedFrame(t *testing.T) {
	t.Parallel()

	if got := parallelObservedUsage([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "not usage"}}); got.Kind != aipapi.EventUsageDelta || got.UsagePresence.Any() || got.CostPresent {
		t.Fatalf("a non-usage frame became operator usage: %+v", got)
	}

	clientVisible := aipapi.Event{
		Kind: aipapi.EventUsageDelta, InputTokens: 7, UsagePresence: aipapi.UsagePresence{InputTokens: true},
		Accounting: aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
	}
	if got := parallelObservedUsage([]aipapi.Event{clientVisible}); got.UsagePresence.Any() || got.CostPresent {
		t.Fatalf("client-visible usage became operator cost: %+v", got)
	}

	scopedClient := aipapi.Event{
		Kind: aipapi.EventUsageDelta,
		UsageScopes: []aipapi.ScopedUsageDelta{{
			InputTokens: 9, UsagePresence: aipapi.UsagePresence{InputTokens: true},
			Accounting: aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneClientVisible},
		}},
	}
	if got := parallelObservedUsage([]aipapi.Event{scopedClient}); got.UsagePresence.Any() || got.CostPresent {
		t.Fatalf("client-visible scoped usage became operator cost: %+v", got)
	}

	noPresence := aipapi.Event{Kind: aipapi.EventUsageDelta}
	if got := parallelObservedUsage([]aipapi.Event{noPresence}); got.UsagePresence.Any() || got.CostPresent {
		t.Fatalf("usage without presence became operator cost: %+v", got)
	}

	partial := aipapi.Event{
		Kind: aipapi.EventUsageDelta, InputTokens: 1_000_000,
		UsagePresence: aipapi.UsagePresence{InputTokens: true},
		Accounting: aipapi.UsageAccountingMetadata{
			Plane: aipapi.UsagePlaneProviderBillable, Source: aipapi.UsageSourceProviderReported,
			Authority: aipapi.UsageAuthorityAuthoritative, DedupeKey: "provider:stream",
		},
	}
	cumulative := aipapi.Event{
		Kind: aipapi.EventUsageDelta, InputTokens: 1_000_000, OutputTokens: 1_000_000, TotalTokens: 2_000_000,
		UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true, TotalTokens: true},
		CostPresent:   true, CostNanoUnits: 125, Currency: "USD",
		Accounting: aipapi.UsageAccountingMetadata{
			Plane: aipapi.UsagePlaneProviderBillable, Source: aipapi.UsageSourceProviderReported,
			Authority: aipapi.UsageAuthorityAuthoritative, DedupeKey: "provider:stream",
		},
	}
	got := parallelObservedUsage([]aipapi.Event{partial, cumulative})
	require.True(t, got.UsagePresence.InputTokens)
	require.Equal(t, 1_000_000, got.InputTokens, "supersession must not sum the same source key")
	require.True(t, got.UsagePresence.OutputTokens)
	require.Equal(t, 1_000_000, got.OutputTokens)
	require.True(t, got.CostPresent)
	require.Equal(t, int64(125), got.CostNanoUnits)
}

// TestTTFTContextDeadlineReached pins the winning-event bound check: a first
// output at or after the arm's absolute deadline is rejected, while a live
// parent and a future deadline keep it accepted.
func TestTTFTContextDeadlineReached(t *testing.T) {
	t.Parallel()

	parent, cancelParent := context.WithCancel(context.Background())
	past := ttftContextDeadline{scope: ttftTimeoutGlobal, deadline: time.Now().Add(-time.Millisecond), parent: parent}
	require.True(t, past.reached(context.Background()))

	future := ttftContextDeadline{scope: ttftTimeoutGlobal, deadline: time.Now().Add(time.Hour), parent: parent}
	require.False(t, future.reached(context.Background()))

	cancelParent()
	require.False(t, past.reached(context.Background()), "a canceled parent is not this scope's TTFT expiry")

	timedCtx, cancelTimed := context.WithCancelCause(context.Background())
	cancelTimed(errTTFTScopeExpired)
	defer cancelTimed(nil)
	expired := ttftContextDeadline{scope: ttftTimeoutLeaf, deadline: time.Now().Add(time.Hour), parent: context.Background()}
	require.True(t, expired.reached(timedCtx), "the scope's own expiry cause must reject the winning event")
}
