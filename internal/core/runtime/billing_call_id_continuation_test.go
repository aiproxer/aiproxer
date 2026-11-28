package runtime

import (
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/submission"
)

// continuationParentCallID is the trusted parent invocation a continuation
// authority names.
const continuationParentCallID = usageevidence.BillingCallID("bc_0123456789abcdef0123456789abcdef")

// continuationPrep is one prepared invocation whose trusted authority claims
// the parent call. It models a client re-entering the same tool loop.
func continuationPrep(kind submission.Kind, claimed usageevidence.BillingCallID) *preparedRequest {
	authority := submission.Authority{
		Kind:         kind,
		Source:       submission.SourceAuthenticatedContinuation,
		SubmissionID: "submission-tool-loop",
	}
	if claimed != "" {
		authority.BillingCallID = claimed.String()
	}
	return &preparedRequest{
		call:       &aipapi.Call{ID: "call-tool-loop-continuation"},
		submission: submission.BindingResult{Status: submission.StatusTrusted, Authority: authority},
	}
}

// continuationIdentityBoundTurn is the runtime-owned scope a prepared request
// binds its submission authority against.
func continuationIdentityBoundTurn() *identityBoundTurn {
	return &identityBoundTurn{
		aLeg:       b2bua.ALegRecord{ALegID: "a-leg-tool-loop"},
		preSession: session.SessionView{ALegID: "a-leg-tool-loop"},
	}
}

// TestToolContinuationStartsItsOwnBillingCall proves a served tool
// continuation is a new provider invocation: the trusted parent call identity
// is kept as the continuation's lineage, and the request is billed under a
// fresh call so its own legs, closure and settlement exist. Reusing the parent
// call made the second served turn unbillable: the call-leg and call-closure
// records are immutable and unique per call.
func TestToolContinuationStartsItsOwnBillingCall(t *testing.T) {
	t.Parallel()

	prep := continuationPrep(submission.KindToolContinuation, continuationParentCallID)
	if err := stampBillingCallID(prep); err != nil {
		t.Fatalf("stampBillingCallID() error = %v", err)
	}
	if prep.billingCallID == "" || prep.billingCallID == continuationParentCallID {
		t.Fatalf("tool continuation billing call = %q, want a fresh call distinct from the parent %q",
			prep.billingCallID, continuationParentCallID)
	}
	if err := prep.billingCallID.Validate(); err != nil {
		t.Fatalf("tool continuation billing call id: %v", err)
	}
	if got := prep.billingCallState.submissionIdentity(); got != "submission-tool-loop" {
		t.Fatalf("continuation submission identity = %q, want the parent submission", got)
	}
	stamped := prep.billingCallID
	if err := stampBillingCallID(prep); err != nil {
		t.Fatalf("restamp of the same invocation error = %v", err)
	}
	if prep.billingCallID != stamped {
		t.Fatalf("restamp changed the invocation billing call: %q -> %q", stamped, prep.billingCallID)
	}
	if err := completeSubmissionAuthority(prep, continuationIdentityBoundTurn()); err != nil {
		t.Fatalf("completeSubmissionAuthority() error = %v", err)
	}
	if got := prep.submission.Authority.BillingCallID; got != continuationParentCallID.String() {
		t.Fatalf("continuation authority billing call = %q, want the parent lineage %q",
			got, continuationParentCallID)
	}
}

// TestToolContinuationWithNoClaimKeepsNoFabricatedParent proves a continuation
// that names no parent call reports none: the runtime mints its own call and
// never presents that fresh call as the invocation it continues.
func TestToolContinuationWithNoClaimKeepsNoFabricatedParent(t *testing.T) {
	t.Parallel()

	prep := continuationPrep(submission.KindToolContinuation, "")
	if err := stampBillingCallID(prep); err != nil {
		t.Fatalf("stampBillingCallID() error = %v", err)
	}
	if prep.billingCallID == "" {
		t.Fatal("tool continuation did not receive a billing call")
	}
	if err := completeSubmissionAuthority(prep, continuationIdentityBoundTurn()); err != nil {
		t.Fatalf("completeSubmissionAuthority() error = %v", err)
	}
	if got := prep.submission.Authority.BillingCallID; got != "" {
		t.Fatalf("claimless continuation authority billing call = %q, want no fabricated parent", got)
	}
}

// TestToolContinuationCannotReuseTheParentBillingCall fails closed on a
// prepared invocation already holding the parent call: a continuation must
// never be billed under the call whose closure it would collide with.
func TestToolContinuationCannotReuseTheParentBillingCall(t *testing.T) {
	t.Parallel()

	prep := continuationPrep(submission.KindToolContinuation, continuationParentCallID)
	prep.billingCallID = continuationParentCallID
	if err := stampBillingCallID(prep); !errors.Is(err, submission.ErrLifecycleConflict) {
		t.Fatalf("stampBillingCallID() error = %v, want ErrLifecycleConflict", err)
	}
}

// TestCompleteSubmissionAuthorityRejectsToolContinuationReusingItsOwnCall
// proves the completion seam rejects a continuation whose trusted parent claim
// is the invocation's own fresh call.
func TestCompleteSubmissionAuthorityRejectsToolContinuationReusingItsOwnCall(t *testing.T) {
	t.Parallel()

	ownCall, err := usageevidence.NewBillingCallID()
	if err != nil {
		t.Fatalf("NewBillingCallID() error = %v", err)
	}
	prep := continuationPrep(submission.KindToolContinuation, ownCall)
	prep.billingCallID = ownCall
	if err := completeSubmissionAuthority(prep, continuationIdentityBoundTurn()); !errors.Is(err, submission.ErrLifecycleConflict) {
		t.Fatalf("completeSubmissionAuthority() error = %v, want ErrLifecycleConflict", err)
	}
}

// TestTransportRetryReusesTheSuppliedBillingCall keeps the same-invocation
// re-delivery contract: a transport retry names the invocation it re-sends, so
// the runtime must not mint a second billing grouping for it.
func TestTransportRetryReusesTheSuppliedBillingCall(t *testing.T) {
	t.Parallel()

	prep := continuationPrep(submission.KindTransportRetry, continuationParentCallID)
	if err := stampBillingCallID(prep); err != nil {
		t.Fatalf("stampBillingCallID() error = %v", err)
	}
	if prep.billingCallID != continuationParentCallID {
		t.Fatalf("transport retry billing call = %q, want the supplied %q", prep.billingCallID, continuationParentCallID)
	}
	if err := completeSubmissionAuthority(prep, continuationIdentityBoundTurn()); err != nil {
		t.Fatalf("completeSubmissionAuthority() error = %v", err)
	}
	if got := prep.submission.Authority.BillingCallID; got != continuationParentCallID.String() {
		t.Fatalf("transport retry authority billing call = %q, want %q", got, continuationParentCallID)
	}
}
