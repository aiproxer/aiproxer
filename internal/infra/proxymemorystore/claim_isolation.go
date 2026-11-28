package proxymemorystore

import (
	"context"
	"errors"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/plugins/features/proxymemory"
	"github.com/uptrace/bun"
)

// Candidate-level claim isolation (crash safety CS10, review rework).
//
// A claim call walks candidates one at a time, so a panic inside one candidate's
// claim must not abort the whole call. If it did, the poisoned candidate — the
// oldest idle session or the dirtiest bank, which stays first in the candidate
// order — would be selected again on every later claim and would indefinitely
// starve healthy candidates of other owners.
//
// isolateClaimCandidate runs one candidate's claim transaction under the core's
// recovered-panic boundary, with a cancelable child context so a panicking
// transaction stops its statements. A panic before COMMIT rolls the transaction
// back, leaving the row's lease and retry state exactly as it was; a panic after
// COMMIT (an ambiguous commit) leaves only the lease the claim wrote, which
// expires by itself under the ordinary lease fence. The recovered value is never
// inspected, logged or wrapped: the classification carries the static operation
// name only, and the caller records the candidate's identity — never content —
// for its own tick-local exclusion and for its bounded panic event.
func isolateClaimCandidate(ctx context.Context, operation string, fn func(context.Context) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return safety.Call(safety.BoundaryWorker, operation, func() error {
		bounded, cancel := context.WithCancel(ctx)
		defer cancel()
		return fn(bounded)
	})
}

// The claim boundaries are static at their call sites, so a classification can
// never carry request, owner or memory content.
const (
	claimIsolationOpSession      = "proxy_memory_claim_session"
	claimIsolationOpSessionOwner = "proxy_memory_claim_session_owner"
	claimIsolationOpBank         = "proxy_memory_claim_bank"
)

// isIsolatedClaim reports whether err is one candidate's recovered panic.
func isIsolatedClaim(err error) bool {
	_, ok := errors.AsType[*safety.PanicError](err)
	return ok
}

// deferIsolatedSession defers one isolated session candidate's next attempt so its
// exclusion outlives the claim call that observed the panic. The update never
// moves the row earlier than the gate it already carries, and it is scoped to the
// complete owner triple plus the A-leg, so it can never postpone a foreign row.
// A miss means the row left the candidate window (already completed or forgotten),
// which needs no deferral and is not an error.
func deferIsolatedSession(ctx context.Context, db *bun.DB, candidate sessionClaimCandidate, untilMS int64) error {
	if untilMS == 0 {
		return nil
	}
	_, err := db.NewRaw(`
		UPDATE proxy_memory_sessions
		SET next_attempt_ms = CASE WHEN next_attempt_ms < ? THEN ? ELSE next_attempt_ms END
		WHERE a_leg_id = ? AND tenant_id = ? AND principal_id = ? AND project_key = ?
	`, untilMS, untilMS, candidate.aLegID, candidate.tenantID, candidate.principalID, candidate.projectKey).Exec(ctx)
	if err != nil {
		return opErr("defer isolated session claim", err)
	}
	return nil
}

// deferIsolatedALeg defers one isolated session candidate whose owner columns are
// not resolved yet (the candidate's owner lookup itself panicked). The A-leg is
// the session row's primary key, so this update reaches exactly that row and can
// never postpone a foreign row. A miss means the row already left the candidate
// window, which needs no deferral and is not an error.
func deferIsolatedALeg(ctx context.Context, db *bun.DB, aLegID string, untilMS int64) error {
	if untilMS == 0 || aLegID == "" {
		return nil
	}
	_, err := db.NewRaw(`
		UPDATE proxy_memory_sessions
		SET next_attempt_ms = CASE WHEN next_attempt_ms < ? THEN ? ELSE next_attempt_ms END
		WHERE a_leg_id = ?
	`, untilMS, untilMS, aLegID).Exec(ctx)
	if err != nil {
		return opErr("defer isolated session claim", err)
	}
	return nil
}

// deferIsolatedBank is the bank counterpart of [deferIsolatedSession].
func deferIsolatedBank(ctx context.Context, db *bun.DB, key bankKey, untilMS int64) error {
	if untilMS == 0 {
		return nil
	}
	_, err := db.NewRaw(`
		UPDATE proxy_memory_banks
		SET next_attempt_ms = CASE WHEN next_attempt_ms < ? THEN ? ELSE next_attempt_ms END
		WHERE tenant_id = ? AND principal_id = ? AND project_key = ?
	`, untilMS, untilMS, key.tenantID, key.principalID, key.projectKey).Exec(ctx)
	if err != nil {
		return opErr("defer isolated bank claim", err)
	}
	return nil
}

// isolatedDeferral is one isolated candidate's pending durable deferral. The
// candidate's exclusion is already recorded in the claim call's own filters when
// this value exists, so applying it is best effort: the exclusion must never
// depend on the deferral write succeeding, and a failed or panicking deferral
// write must never end the claim call.
type isolatedDeferral struct {
	// operation is the static boundary the deferral write runs under.
	operation string
	// deferral performs the durable write. It runs isolated: its error is
	// reported as the bounded classification of its own boundary, never as the
	// claim call's outcome.
	deferral func(context.Context) error
}

// applyIsolatedDeferrals runs every pending deferral of one claim call under its
// own boundary. Nothing here can end the call, because the exclusions that
// matter are already part of the call's candidate filters: a deferral that fails
// or panics simply leaves that candidate deferred only for the current tick, and
// its degradation stays observable through the claim panic count the caller
// already emits.
func applyIsolatedDeferrals(ctx context.Context, deferrals []isolatedDeferral) {
	for _, pending := range deferrals {
		_ = safety.Call(safety.BoundaryWorker, pending.operation+"_defer", func() error {
			return pending.deferral(ctx)
		})
	}
}

func claimCandidateLimit(q proxymemory.ClaimQuery) int {
	if q.RecoveryAfter != nil {
		return min(q.Limit, 1)
	}
	return q.Limit
}

// claimIsolationError combines the isolated candidates of one claim call with
// its remaining outcome:
//
//   - nothing isolated and nothing failed keeps the previous shape (nil);
//   - only isolated candidates returns the partial-success report;
//   - isolated candidates and a genuine failure returns the report wrapping that
//     failure, so a caller can read the isolation and still see the failure.
func claimIsolationError(operation string, isolated []proxymemory.ClaimCandidate, err error) error {
	if len(isolated) == 0 {
		return err
	}
	return proxymemory.NewClaimIsolation(operation, isolated, err)
}
