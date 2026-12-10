package runtime

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

// parallelWinnerObservedUsage is the provider-reported money a winner arm reads
// before the race is decided: 1M input and 1M output tokens at the coverage
// matrix's provider rate, 125 nano.
func parallelWinnerObservedUsage() aipapi.Event {
	return aipapi.Event{
		Kind:          aipapi.EventUsageDelta,
		InputTokens:   1_000_000,
		OutputTokens:  1_000_000,
		TotalTokens:   2_000_000,
		UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true, TotalTokens: true},
		CostPresent:   true,
		CostNanoUnits: 125,
		Currency:      "USD",
		CostSource:    string(aipapi.UsageSourceProviderReported),
	}
}

func parallelWinnerSession(
	t *testing.T,
	cand routing.AttemptCandidate,
	blegID string,
	legs *[]usageevidence.CallLegUsageRecord,
) *attemptSession {
	t.Helper()
	session := &attemptSession{
		terminal: newStreamTerminal(sdkterminal.ScopeAttempt),
		bleg:     b2bua.BLegRecord{BLegID: blegID},
		cand:     cand,
	}
	session.observeBillingLeg = func(_ context.Context, record usageevidence.CallLegUsageRecord) {
		*legs = append(*legs, record.Clone())
	}
	return session
}

// TestParallelRoundReducer_CanceledWinnerKeepsObservedProviderCost pins the
// race reducer's cancellation cleanup: the winner arm read provider usage
// before the race decided, and the caller then canceled the request. The
// reducer disposes the unserved winner, and its terminal leg is the only record
// of the money the provider already charged for that arm. Losing that evidence
// understates COGS and leaves the provider cost unreconciled.
func TestParallelRoundReducer_CanceledWinnerKeepsObservedProviderCost(t *testing.T) {
	t.Parallel()

	ex := TestExecutor()
	winnerCand := routing.AttemptCandidate{Key: "cand-winner", Primary: routing.Primary{Backend: "backend-winner", Model: "model"}}
	entries := []legEntry{{cand: winnerCand}}
	candidates := []routing.AttemptCandidate{winnerCand}
	req := openNextRequest{
		reqFacts: requestFacts{
			recvTurnFacts: recvTurnFacts{traceID: "trace-winner-cancel", aLegID: "aleg-winner-cancel"},
		},
		progress: &recoveryController{
			excluded: map[string]struct{}{},
			failures: &candidateFailureHistory{TransformExcludes: &transformExcludeTracker{}},
		},
	}

	var winnerLegs []usageevidence.CallLegUsageRecord
	winnerSession := parallelWinnerSession(t, winnerCand, "bleg-winner", &winnerLegs)
	winner := parallelArmOutcome{
		cand:      winnerCand,
		ready:     &readyAttempt{session: winnerSession},
		arrival:   1,
		observed:  parallelWinnerObservedUsage(),
		winnerBuf: []aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "won"}},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	reducer := newParallelRoundReducer(ex, req, entries, candidates, nil)
	opened, err := reducer.Reduce(ctx, nil, []parallelArmOutcome{winner})
	require.ErrorIs(t, err, context.Canceled, "a canceled request must not publish the unserved winner")
	require.Nil(t, opened.ready)

	require.Len(t, winnerLegs, 1, "the canceled winner attempt must be terminalized exactly once")
	leg := winnerLegs[0]
	require.Equal(t, "bleg-winner", leg.BLegID)
	require.True(t, leg.Evidence.Cost.Present, "canceled winner leg dropped the provider cost the provider already charged: %+v", leg.Evidence)
	require.Equal(t, int64(125), leg.Evidence.Cost.NanoUnits)
	require.True(t, leg.Evidence.InputTokens.Present, "canceled winner leg dropped its provider input usage: %+v", leg.Evidence)
	require.Equal(t, int64(1_000_000), leg.Evidence.InputTokens.Value)
	require.True(t, leg.Evidence.OutputTokens.Present, "canceled winner leg dropped its provider output usage: %+v", leg.Evidence)
	require.Equal(t, int64(1_000_000), leg.Evidence.OutputTokens.Value)
}

// TestParallelRoundReducer_PostDecisionFailureKeepsWinnerObservedCost pins the
// same rule on the reducer's post-decision failure cleanup: the winner was
// accepted, its provider usage was already observed, and a later open step
// failed before publication. The failed winner's leg must still carry that
// provider cost; dropping it understates COGS and leaves the charge
// unreconciled.
func TestParallelRoundReducer_PostDecisionFailureKeepsWinnerObservedCost(t *testing.T) {
	t.Parallel()

	ex := TestExecutor()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	require.NoError(t, err)
	// The A-leg was never created in this store, so the post-decision
	// first-request state write fails deterministically after the winner is
	// accepted.
	ex.Store = store

	winnerCand := routing.AttemptCandidate{
		Key:         "cand-winner",
		Primary:     routing.Primary{Backend: "backend-winner", Model: "model"},
		MarkedFirst: true,
	}
	entries := []legEntry{{cand: winnerCand}}
	candidates := []routing.AttemptCandidate{winnerCand}
	req := openNextRequest{
		reqFacts: requestFacts{
			recvTurnFacts: recvTurnFacts{traceID: "trace-winner-post-decision", aLegID: "aleg-winner-post-decision"},
		},
		progress: &recoveryController{
			excluded: map[string]struct{}{},
			failures: &candidateFailureHistory{TransformExcludes: &transformExcludeTracker{}},
		},
	}

	var winnerLegs []usageevidence.CallLegUsageRecord
	winnerSession := parallelWinnerSession(t, winnerCand, "bleg-winner", &winnerLegs)
	winner := parallelArmOutcome{
		cand:      winnerCand,
		ready:     &readyAttempt{session: winnerSession},
		arrival:   1,
		observed:  parallelWinnerObservedUsage(),
		winnerBuf: []aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "won"}},
	}

	reducer := newParallelRoundReducer(ex, req, entries, candidates, nil)
	opened, err := reducer.Reduce(context.Background(), nil, []parallelArmOutcome{winner})
	require.Error(t, err, "the post-decision state write must fail")
	require.Nil(t, opened.ready)

	require.Len(t, winnerLegs, 1, "the failed winner attempt must be terminalized exactly once")
	leg := winnerLegs[0]
	require.Equal(t, "bleg-winner", leg.BLegID)
	require.True(t, leg.Evidence.Cost.Present, "failed winner leg dropped the provider cost the provider already charged: %+v", leg.Evidence)
	require.Equal(t, int64(125), leg.Evidence.Cost.NanoUnits)
	require.True(t, leg.Evidence.InputTokens.Present, "failed winner leg dropped its provider input usage: %+v", leg.Evidence)
	require.Equal(t, int64(1_000_000), leg.Evidence.InputTokens.Value)
	require.True(t, leg.Evidence.OutputTokens.Present, "failed winner leg dropped its provider output usage: %+v", leg.Evidence)
	require.Equal(t, int64(1_000_000), leg.Evidence.OutputTokens.Value)
}
