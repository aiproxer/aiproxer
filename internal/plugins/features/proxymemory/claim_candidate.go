package proxymemory

import "errors"

// Candidate-level claim isolation (crash safety CS10, review rework).
//
// The worker claims one candidate at a time, so a panic inside one candidate's
// claim must not end the phase. If it did, that same candidate — the oldest idle
// session or the dirtiest bank — would be selected first again on every later
// claim and would indefinitely starve healthy candidates of other owners.
//
// The store isolates each candidate's own claim transaction, records the identity
// of the candidate it isolated, and keeps claiming the remaining candidates of
// the same call. That identity is what the worker excludes for the rest of the
// tick, so the healthy items behind the poisoned one are still served.
//
// The isolated claim has one of two durable outcomes, and neither is invented:
//
//   - a transaction that panicked before COMMIT rolls back, so the row keeps
//     exactly the lease and retry state it had, and the existing retry gate
//     decides the next attempt;
//   - a transaction that panicked after COMMIT (an ambiguous commit) holds the
//     lease the claim wrote, and that lease expires by itself, so a later
//     attempt — this worker's or another instance's — reclaims it under the
//     ordinary lease fence.
//
// No claim snapshot exists for a panicked claim, so nothing is released through
// FailSession or FailBank and no publication can be duplicated for it.
//
// The identity below never reaches a log record, a metric label or a durable
// artifact: [ClaimIsolation.Error] is one bounded classification, the failure
// it may wrap keeps its own classification, and the worker reports the
// isolation on its closed, bounded events only.

// The closed set of claim boundaries that may report an isolation. They are
// static strings, so a reported operation can never carry request, owner or
// memory content.
const (
	ClaimOperationSession = "claim_sessions"
	ClaimOperationBanks   = "claim_banks"
)

// ClaimCandidate is the identity of one isolated claim candidate. It carries
// owner columns and an A-leg only: never a transcript, memory text, a panic
// payload or a stack.
type ClaimCandidate struct {
	Owner  Owner
	ALegID string
}

// ClaimSweepAdvance reports a candidate that left the sweep's eligible set
// before it could be claimed. After is a cursor, not a lease or an error label.
type ClaimSweepAdvance struct{ After ClaimCandidate }

func (*ClaimSweepAdvance) Error() string { return ID + ": recovery candidate changed" }

// ClaimIsolation reports the candidates one claim call isolated while it kept
// claiming. The claims returned alongside it are usable: Count is at most the
// call's Limit, and the isolated candidates are exactly the ones the call could
// not claim.
//
// A call that isolated candidates and then hit a genuine failure returns this
// report with that failure wrapped: [ClaimIsolation.Unwrap] exposes it, so
// errors.Is and errors.As keep working, and a caller can tell "isolated and kept
// claiming" from "isolated and then failed".
type ClaimIsolation struct {
	operation string
	isolated  []ClaimCandidate
	failure   error
}

var _ error = (*ClaimIsolation)(nil)

// NewClaimIsolation builds the partial-success report for one claim boundary.
// operation is one of the ClaimOperation* constants; candidates are copied, so
// the caller keeps ownership of its slices. failure is the genuine failure the
// same call hit after isolating candidates, and is nil when the call only
// isolated.
func NewClaimIsolation(operation string, candidates []ClaimCandidate, failure error) *ClaimIsolation {
	isolated := make([]ClaimCandidate, len(candidates))
	copy(isolated, candidates)
	return &ClaimIsolation{operation: operation, isolated: isolated, failure: failure}
}

// Error returns the bounded classification only: never an identity, a payload
// or the wrapped failure's text, so the value is safe to log.
func (e *ClaimIsolation) Error() string {
	if e == nil {
		return ""
	}
	return ID + ": isolated claim candidate: operation=" + e.operation
}

// Unwrap exposes the genuine failure the same call hit, so errors.Is and
// errors.As traverse it. It is nil for a call that only isolated candidates.
func (e *ClaimIsolation) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.failure
}

// Count reports how many candidates this call isolated. It is nil-safe.
func (e *ClaimIsolation) Count() int {
	if e == nil {
		return 0
	}
	return len(e.isolated)
}

// OperationName returns the static claim boundary name. It is nil-safe.
func (e *ClaimIsolation) OperationName() string {
	if e == nil {
		return ""
	}
	return e.operation
}

// Candidates returns the isolated identities in candidate order. It is
// nil-safe and returns a copy.
func (e *ClaimIsolation) Candidates() []ClaimCandidate {
	if e == nil {
		return nil
	}
	return append([]ClaimCandidate(nil), e.isolated...)
}

// IsolatedBankOwners returns the complete owner triples of the isolated bank
// candidates, so the caller can exclude them from its next candidate query. It
// is nil-safe.
func (e *ClaimIsolation) IsolatedBankOwners() []Owner {
	if e == nil {
		return nil
	}
	out := make([]Owner, 0, len(e.isolated))
	for _, candidate := range e.isolated {
		out = append(out, candidate.Owner)
	}
	return out
}

// IsolatedALegs returns the A-legs of the isolated session candidates. It is
// nil-safe and skips a candidate whose A-leg is blank.
func (e *ClaimIsolation) IsolatedALegs() []string {
	if e == nil {
		return nil
	}
	out := make([]string, 0, len(e.isolated))
	for _, candidate := range e.isolated {
		if candidate.ALegID != "" {
			out = append(out, candidate.ALegID)
		}
	}
	return out
}

// IsClaimIsolation reports whether err reports one or more isolated claim
// candidates. A genuine store error is never classified here.
func IsClaimIsolation(err error) (*ClaimIsolation, bool) {
	isolation, ok := errors.AsType[*ClaimIsolation](err)
	if !ok || isolation == nil || isolation.Count() == 0 {
		return nil, false
	}
	return isolation, true
}

// isClaimIsolationError reports whether err carries an isolation report, for
// bounded classification without inspecting any identity it carries.
func isClaimIsolationError(err error) bool {
	_, ok := IsClaimIsolation(err)
	return ok
}
