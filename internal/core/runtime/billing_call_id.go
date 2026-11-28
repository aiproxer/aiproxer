package runtime

import (
	"context"
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/submission"
)

// continuationStartsOwnBillingCall reports whether a trusted continuation kind
// is a new provider request. A tool continuation carries the client's tool
// result and asks the backend for new work, so it is a new invocation and must
// start its own billing call: the parent invocation is already closed, and its
// call-leg and call-closure records are immutable and unique per call. Every
// other continuation kind re-delivers the invocation its authority names, so it
// keeps that invocation's call and a repeated delivery is never charged twice.
func continuationStartsOwnBillingCall(kind submission.Kind) bool {
	return kind == submission.KindToolContinuation
}

func stampBillingCallID(prep *preparedRequest) error {
	if prep == nil {
		return fmt.Errorf("%w: prepared request is required", usageevidence.ErrBillingCallIDInvalid)
	}
	trusted := prep.submission.Trusted()
	kind := prep.submission.Authority.Kind
	claimed := ""
	if trusted {
		claimed = strings.TrimSpace(prep.submission.Authority.BillingCallID)
	}
	continuation := trusted && isSubmissionContinuation(kind)
	startsOwnCall := continuation && continuationStartsOwnBillingCall(kind)
	if prep.billingCallID != "" {
		// This invocation already owns its billing call; the trusted authority
		// may only restate that fact.
		switch {
		case continuation && !startsOwnCall && claimed != "" && claimed != prep.billingCallID.String():
			return fmt.Errorf("%w: continuation cannot change billing call identity", submission.ErrScopeMismatch)
		case trusted && (kind == submission.KindNewSubmission || kind == submission.KindFollowUp) &&
			claimed != prep.billingCallID.String():
			return fmt.Errorf("%w: new submission cannot reuse billing call identity", submission.ErrLifecycleConflict)
		}
		if err := prep.billingCallID.Validate(); err != nil {
			return err
		}
		if prep.billingCallState == nil {
			prep.billingCallState = newBillingCallState(prep.billingCallID)
		}
		if prep.submission.Billable() {
			if err := prep.billingCallState.ensureSubmissionID(prep.submission.Authority.SubmissionID); err != nil {
				return err
			}
		}
		// The parent claim is judged after the submission identity: a
		// continuation that changed submission is a scope conflict first.
		if startsOwnCall && claimed == prep.billingCallID.String() {
			return fmt.Errorf("%w: tool continuation cannot reuse the parent billing call", submission.ErrLifecycleConflict)
		}
		return nil
	}
	if claimed != "" {
		id := usageevidence.BillingCallID(claimed)
		if err := id.Validate(); err != nil {
			return fmt.Errorf("%w: trusted continuation billing call id: %v", usageevidence.ErrBillingCallIDInvalid, err)
		}
		if !startsOwnCall {
			prep.billingCallID = id
			prep.billingCallState = newBillingCallState(id)
			if prep.submission.Billable() {
				if err := prep.billingCallState.ensureSubmissionID(prep.submission.Authority.SubmissionID); err != nil {
					return err
				}
			}
			return nil
		}
		// A tool continuation's claim names the parent invocation it continues.
		// It is lineage, never this request's billing grouping: the provider
		// billed a new request, and the parent call's closure is already sealed.
	}
	id, err := usageevidence.NewBillingCallID()
	if err == nil {
		prep.billingCallID = id
		prep.billingCallState = newBillingCallState(id)
		if prep.submission.Billable() {
			if err := prep.billingCallState.ensureSubmissionID(prep.submission.Authority.SubmissionID); err != nil {
				return err
			}
		}
	}
	return err
}

// resolveBillingStoreID reads the trusted durable-store lineage through the
// existing backend safety boundary. A panicking resolver fails closed with
// an error; an empty result stays an explicit absence, never a fabricated
// store identity.
func (e *Executor) resolveBillingStoreID(ctx context.Context) (string, error) {
	if e == nil || e.BillingIdentity.StoreID == nil {
		return "", nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	storeID, err := safety.CallValue(safety.BoundaryBackend, "billing_store_identity", func() (string, error) {
		return strings.TrimSpace(e.BillingIdentity.StoreID(ctx)), nil
	})
	if err != nil {
		return "", err
	}
	return storeID, nil
}

// stampBillingStoreID freezes the trusted durable-store lineage alongside the
// request BillingCallID. An empty resolver result is intentionally retained as
// an absent fact; terminal V1 compatibility evidence may still be recorded, but
// V2 observations must not be assigned a fabricated store identity. The resolver
// runs through the existing backend safety boundary so a panicking callback
// fails closed with an error instead of leaking the request-authority guard.
func (e *Executor) stampBillingStoreID(ctx context.Context, request *preparedRequest) error {
	if e == nil || request == nil || request.billingStoreIDStamped {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	storeID, err := e.resolveBillingStoreID(ctx)
	if err != nil {
		return err
	}
	request.billingStoreID = storeID
	request.billingStoreIDStamped = true
	return nil
}
