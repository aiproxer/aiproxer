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

// TestParallelRoundReducer_ReadyLoserKeepsObservedProviderCost pins the
// reducer's step-1 disposal of a non-winning ready attempt: the loser's
// observed provider usage is the only record of the money the provider already
// charged for it, so its terminal leg must carry that evidence. The reducer is
// the owner of every loser it is handed; disposing a ready loser without its
// evidence understates COGS and leaves the provider cost unreconciled.
func TestParallelRoundReducer_ReadyLoserKeepsObservedProviderCost(t *testing.T) {
	t.Parallel()

	ex := TestExecutor()
	winnerCand := routing.AttemptCandidate{Key: "cand-winner", Primary: routing.Primary{Backend: "backend-winner", Model: "model"}}
	loserCand := routing.AttemptCandidate{Key: "cand-loser", Primary: routing.Primary{Backend: "backend-loser", Model: "model"}}
	entries := []legEntry{{cand: winnerCand, delay: 0}, {cand: loserCand, delay: 0}}
	candidates := []routing.AttemptCandidate{winnerCand, loserCand}

	req := openNextRequest{
		reqFacts: requestFacts{
			recvTurnFacts: recvTurnFacts{traceID: "trace-loser-evidence", aLegID: "aleg-loser-evidence"},
		},
		progress: &recoveryController{
			excluded: map[string]struct{}{},
			failures: &candidateFailureHistory{TransformExcludes: &transformExcludeTracker{}},
		},
	}

	winnerSession := &attemptSession{
		terminal: newStreamTerminal(sdkterminal.ScopeAttempt),
		bleg:     b2bua.BLegRecord{BLegID: "bleg-winner"},
		cand:     winnerCand,
	}
	loserSession := &attemptSession{
		terminal: newStreamTerminal(sdkterminal.ScopeAttempt),
		bleg:     b2bua.BLegRecord{BLegID: "bleg-loser"},
		cand:     loserCand,
	}
	var loserLegs []usageevidence.CallLegUsageRecord
	loserSession.observeBillingLeg = func(_ context.Context, record usageevidence.CallLegUsageRecord) {
		loserLegs = append(loserLegs, record.Clone())
	}

	observed := aipapi.Event{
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

	winner := parallelArmOutcome{
		cand: winnerCand, ready: &readyAttempt{session: winnerSession}, arrival: 1,
		winnerBuf: []aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "won"}},
	}
	loser := parallelArmOutcome{
		cand: loserCand, ready: &readyAttempt{session: loserSession}, arrival: 2,
		observed:  observed,
		winnerBuf: []aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "late"}},
	}

	reducer := newParallelRoundReducer(ex, req, entries, candidates, nil)
	opened, err := reducer.Reduce(context.Background(), nil, []parallelArmOutcome{winner, loser})
	require.NoError(t, err, "the race must still be decided for the earliest ready arm")
	require.Equal(t, winnerSession, opened.ready.session)

	require.Len(t, loserLegs, 1, "the losing ready attempt must be terminalized exactly once")
	leg := loserLegs[0]
	require.Equal(t, "bleg-loser", leg.BLegID)
	require.Equal(t, usageevidence.LegOutcomeFailed, leg.Outcome)
	require.Equal(t, usageevidence.SurfacedNo, leg.Surfaced)
	require.True(t, leg.Evidence.Cost.Present, "loser leg dropped the provider cost the provider already charged: %+v", leg.Evidence)
	require.Equal(t, int64(125), leg.Evidence.Cost.NanoUnits)
	require.True(t, leg.Evidence.InputTokens.Present, "loser leg dropped its provider input usage: %+v", leg.Evidence)
	require.Equal(t, int64(1_000_000), leg.Evidence.InputTokens.Value)
	require.True(t, leg.Evidence.OutputTokens.Present, "loser leg dropped its provider output usage: %+v", leg.Evidence)
	require.Equal(t, int64(1_000_000), leg.Evidence.OutputTokens.Value)
}
