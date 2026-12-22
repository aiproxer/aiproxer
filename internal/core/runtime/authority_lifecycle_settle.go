package runtime

import (
	"context"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// Settle atomically finalizes the reservation set with retryable compensation.
func (l *authorityLifecycle) Settle(ctx context.Context, completion authorityCompletion, usageEv aipapi.Event, clientCanceled bool) bool {
	if l == nil || l.control == nil {
		return false
	}
	l.control.mu.Lock()
	defer l.control.mu.Unlock()
	if !l.isActiveLocked() {
		return false
	}
	if l.control.terminal == authorityTerminalReleased {
		return false
	}
	if l.control.terminal == authorityTerminalSettled {
		return false
	}
	if !l.control.state.viaCoordinator {
		return false
	}
	return l.settleViaCoordinatorLocked(ctx, completion, usageEv, clientCanceled)
}

func (l *authorityLifecycle) settleViaCoordinatorLocked(ctx context.Context, completion authorityCompletion, usageEv aipapi.Event, clientCanceled bool) bool {
	if l.attemptCoord == nil {
		return false
	}
	cleanupCtx, cancel := cleanupContext(ctx, l.control.state.cleanupTimeout)
	defer cancel()
	if l.control.state.settledProviders == nil {
		l.control.state.settledProviders = make(map[string]struct{})
	}
	state := l.control.state
	outputCommitted := l.outputCommitted != nil && l.outputCommitted.Load()
	evidence := attemptSettlementEvidence(l, completion, usageEv, outputCommitted, clientCanceled)

	for _, providerID := range uniqueStackProviderIDs(state.stack) {
		if providerSettled(l.control.state.settledProviders, providerID) {
			continue
		}
		sub := filterStackByProvider(state.stack, providerID)
		if len(sub.Handles()) == 0 {
			continue
		}
		settleIn := evidence
		settleIn.Handles = sub.Handles()
		settleIn.Reservations = filterSDKReservations(evidence.Reservations, sub.Handles())
		if err := l.attemptCoord.Settle(cleanupCtx, sub, settleIn); err != nil {
			if l.log != nil {
				l.log.DebugContext(ctx, "attempt coordinator settle failed", "error", err, "provider_id", providerID, "candidate_key", l.control.cand.Key)
			}
			continue
		}
		markProviderSettled(&l.control.state, providerID)
	}

	unfinished := unfinishedStack(l.control.state.stack, l.control.state.settledProviders)
	if len(unfinished.Handles()) == 0 {
		l.control.terminal = authorityTerminalSettled
		return true
	}

	if outputCommitted {
		// Keep terminal open so only unfinished providers are retried (15.5).
		return false
	}

	// Before output is committed, release only providers that never settled.
	if l.releaseViaCoordinatorStackLocked(ctx, unfinished) {
		if len(l.control.state.settledProviders) > 0 {
			l.control.terminal = authorityTerminalSettled
			return true
		}
		l.control.terminal = authorityTerminalReleased
	}
	return false
}

func attemptSettlementEvidence(
	l *authorityLifecycle,
	completion authorityCompletion,
	usageEv aipapi.Event,
	outputCommitted bool,
	clientCanceled bool,
) authority.AttemptSettlement {
	state := l.control.state
	requestID := strings.TrimSpace(state.requestID)
	if requestID == "" {
		requestID = strings.TrimSpace(state.correlation.RequestID)
	}
	attemptID := strings.TrimSpace(state.attemptID)
	if attemptID == "" {
		attemptID = strings.TrimSpace(state.bLegID)
	}
	if attemptID == "" {
		attemptID = strings.TrimSpace(state.correlation.BLegID)
	}
	bLegID := strings.TrimSpace(state.bLegID)
	if bLegID == "" {
		bLegID = strings.TrimSpace(state.correlation.BLegID)
	}
	outcome, surfaced := mapAttemptSettlementPosture(completion, outputCommitted, clientCanceled)
	qs := quantitiesFromUsageEvent(usageEv)
	presence := metering.PresenceUnknown
	if len(qs) > 0 {
		presence = metering.PresencePresent
	}
	authorityLevel := metering.AuthorityEstimated
	if eventCarriesAuthoritativeProviderUsage(usageEv) {
		authorityLevel = metering.AuthorityAuthoritative
	}
	fact := metering.Fact{
		FactID:      "attempt-settle:" + attemptID,
		StreamID:    "be-egress:" + bLegID,
		Sequence:    1,
		Kind:        metering.FactKindCumulative,
		Perspective: metering.PerspectiveOperator,
		Boundary:    metering.BoundaryBackendEgress,
		Lifecycle:   metering.LifecycleBackendAttempt,
		Correlation: metering.Correlation{RequestID: requestID, AttemptID: attemptID, BLegID: bLegID},
		Quantities:  qs,
		// Money/Rated are intentionally omitted: stream CostNanoUnits are not
		// usage-authority financial input. Post-turn TUR rating owns money;
		// metering egress may still carry MoneyObservation for telemetry.
		Source:         metering.SourceObserved,
		Authority:      authorityLevel,
		Presence:       presence,
		AttemptOutcome: outcome,
		Surfaced:       surfaced,
		RecordedAt:     time.Now().UTC(),
	}
	var facts []metering.Fact
	if err := fact.Validate(); err == nil {
		facts = []metering.Fact{fact}
	}
	return authority.AttemptSettlement{
		RequestID:        requestID,
		AttemptID:        attemptID,
		BLegID:           bLegID,
		ALegID:           strings.TrimSpace(state.correlation.ALegID),
		BackendID:        strings.TrimSpace(state.correlation.BackendID),
		Model:            strings.TrimSpace(state.correlation.Model),
		Scope:            state.scope,
		Reservations:     stackReservations(state.stack),
		Facts:            facts,
		Outcome:          outcome,
		Surfaced:         surfaced,
		Kind:             string(completion),
		BackendAttempted: l.backendAttempted != nil && l.backendAttempted.Load(),
		OutputCommitted:  outputCommitted,
		ClientCanceled:   clientCanceled,
		BoundVersions:    append([]economics.PolicySnapshotRef(nil), state.boundVersions...),
	}
}

// stackReservations returns the admitted reservation descriptors in stack order
// so each owning provider receives its own reservations filtered by handle.
func stackReservations(stack authoritycoord.CompensationStack) []authority.Reservation {
	entries := stack.Entries()
	out := make([]authority.Reservation, 0, len(entries))
	for _, entry := range entries {
		reservation := entry.Reservation
		if strings.TrimSpace(reservation.Handle) == "" {
			reservation.Handle = strings.TrimSpace(entry.Handle)
		}
		if strings.TrimSpace(reservation.Handle) == "" {
			continue
		}
		out = append(out, reservation)
	}
	return out
}

func filterSDKReservations(reservations []authority.Reservation, handles []string) []authority.Reservation {
	if len(reservations) == 0 || len(handles) == 0 {
		return nil
	}
	allow := make(map[string]struct{}, len(handles))
	for _, h := range handles {
		h = strings.TrimSpace(h)
		if h != "" {
			allow[h] = struct{}{}
		}
	}
	out := make([]authority.Reservation, 0, len(handles))
	for _, r := range reservations {
		if _, ok := allow[strings.TrimSpace(r.Handle)]; ok {
			out = append(out, r)
		}
	}
	return out
}

func mapAttemptSettlementPosture(completion authorityCompletion, outputCommitted, clientCanceled bool) (metering.AttemptOutcome, metering.SurfacedState) {
	switch completion {
	case authorityCompletionCancellation:
		if clientCanceled {
			return metering.AttemptOutcomeCanceled, metering.SurfacedNo
		}
		return metering.AttemptOutcomeCanceled, metering.SurfacedUnknown
	case authorityCompletionLosing, authorityCompletionSwallowed:
		return metering.AttemptOutcomeLoser, metering.SurfacedNo
	case authorityCompletionUnavailable, authorityCompletionPartial:
		return metering.AttemptOutcomeFailed, metering.SurfacedNo
	default:
		if outputCommitted {
			return metering.AttemptOutcomeWinner, metering.SurfacedYes
		}
		return metering.AttemptOutcomeUnknown, metering.SurfacedUnknown
	}
}

func providerSettled(settled map[string]struct{}, providerID string) bool {
	if settled == nil {
		return false
	}
	_, ok := settled[strings.TrimSpace(providerID)]
	return ok
}

func markProviderSettled(state *attemptAuthorityState, providerID string) {
	if state == nil {
		return
	}
	id := strings.TrimSpace(providerID)
	if id == "" {
		return
	}
	if state.settledProviders == nil {
		state.settledProviders = make(map[string]struct{})
	}
	state.settledProviders[id] = struct{}{}
}

func uniqueStackProviderIDs(stack authoritycoord.CompensationStack) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, e := range stack.Entries() {
		id := strings.TrimSpace(e.ProviderID)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func filterStackByProvider(stack authoritycoord.CompensationStack, providerID string) authoritycoord.CompensationStack {
	want := strings.TrimSpace(providerID)
	var out authoritycoord.CompensationStack
	for _, e := range stack.Entries() {
		if strings.TrimSpace(e.ProviderID) == want {
			out.Push(e)
		}
	}
	return out
}

func unfinishedStack(stack authoritycoord.CompensationStack, settled map[string]struct{}) authoritycoord.CompensationStack {
	var out authoritycoord.CompensationStack
	for _, e := range stack.Entries() {
		if providerSettled(settled, e.ProviderID) {
			continue
		}
		out.Push(e)
	}
	return out
}
