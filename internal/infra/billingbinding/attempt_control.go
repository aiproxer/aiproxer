package billingbinding

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

var (
	// ErrAttemptControl identifies a failed attempt-control translation.
	ErrAttemptControl = errors.New("billingbinding: attempt control failed")
	// ErrAttemptControlIdentity identifies a callback answer for another attempt.
	ErrAttemptControlIdentity = errors.New("billingbinding: attempt control identity mismatch")
	// ErrAttemptControlIncomplete identifies a success answer without its inverse.
	ErrAttemptControlIncomplete = errors.New("billingbinding: attempt control callback incomplete")
)

// AttemptControl exposes the optional attachment; legacy returns nil.
func (a *Adapter) AttemptControl() billingport.AttemptControl {
	if a == nil || a.binding.AttemptControl == nil {
		return nil
	}
	return &attemptControlAdapter{adapter: a}
}

type attemptControlAdapter struct {
	adapter *Adapter
}

var _ billingport.AttemptControl = (*attemptControlAdapter)(nil)

func (c *attemptControlAdapter) Authorize(ctx context.Context, in billingport.AttemptAuthorizationInput) (billingport.AttemptAuthorizationResult, error) {
	var zero billingport.AttemptAuthorizationResult
	publicIn := publicAttemptAuthorizationInput(in)
	if err := publicIn.Validate(); err != nil {
		return zero, fmt.Errorf("%w: invalid input: %w", ErrAttemptControl, err)
	}
	if err := c.trustedAttempt(ctx, publicIn); err != nil {
		return zero, err
	}
	control := c.control()
	if control == nil || control.Authorize == nil {
		return zero, fmt.Errorf("%w: authorize callback is unavailable", ErrAttemptControl)
	}
	result, err := control.Authorize(ctx, publicIn)
	if err != nil {
		return zero, fmt.Errorf("%w: authorize: %w", ErrAttemptControl, err)
	}
	if result.GrantID == "" || result.Epoch <= 0 || result.FundingVersion <= 0 {
		return zero, fmt.Errorf("%w: invalid result", ErrAttemptControl)
	}
	if !result.MatchesInput(publicIn) {
		return zero, fmt.Errorf("%w: callback result names another trusted attempt: %w", ErrAttemptControl, ErrAttemptControlIdentity)
	}
	return billingport.AttemptAuthorizationResult{
		GrantID: result.GrantID, Fresh: result.Fresh, Epoch: result.Epoch, FundingVersion: result.FundingVersion,
		Send: billingport.AttemptSendIdentity{
			StoreID: result.Send.StoreID, AccountID: result.Send.AccountID, CallID: result.Send.CallID,
			BLegID: result.Send.BLegID, SendOrdinal: result.Send.SendOrdinal, MaterialID: result.Send.MaterialID,
			RequestDigest: result.Send.RequestDigest, GrantID: result.Send.GrantID, State: result.Send.State,
			ProviderAccountRef: result.Send.ProviderAccountRef,
		},
	}, nil
}

func (c *attemptControlAdapter) RegisterWork(ctx context.Context, in billingport.AccountWorkInput, cancel context.CancelCauseFunc) (func(), error) {
	publicIn := publicAccountWorkInput(in)
	if err := c.trustedAccountWork(ctx, publicIn); err != nil {
		return nil, err
	}
	if cancel == nil {
		return nil, fmt.Errorf("%w: cancellation callback is required", ErrAttemptControlIncomplete)
	}
	control := c.control()
	if control == nil || control.RegisterWork == nil {
		return nil, fmt.Errorf("%w: register-work callback is unavailable", ErrAttemptControl)
	}
	unregister, err := control.RegisterWork(ctx, publicIn, cancel)
	if err != nil {
		// P11: only the exact opt-in sentinel may cross unchanged, and only
		// while the same supplied context is ended. Decide before invoking the
		// inverse so cleanup cannot promote an earlier invalid signal.
		forward := err == sdkbilling.ErrRegistrationContextEnded && ctx.Err() != nil
		if unregister != nil {
			unregister()
		}
		if forward {
			return nil, err
		}
		return nil, fmt.Errorf("%w: register work: %w", ErrAttemptControl, err)
	}
	if unregister == nil {
		return nil, fmt.Errorf("%w: register work returned no unregister", ErrAttemptControlIncomplete)
	}
	// Enforce idempotence at the seam so a double-unregister cannot leak or panic.
	var once sync.Once
	return func() { once.Do(unregister) }, nil
}

func (c *attemptControlAdapter) SealCall(ctx context.Context, in billingport.FundingCallSealInput) error {
	publicIn := sdkbilling.FundingCallSealInput{
		StoreID: in.StoreID, AccountID: in.AccountID, CallID: in.CallID,
		Outcome: sdkbilling.TerminalOutcome(in.Outcome), ExpectedBLegIDs: append([]string(nil), in.ExpectedBLegIDs...),
	}
	if err := c.trustedStore(publicIn.StoreID, "seal call"); err != nil {
		return err
	}
	control := c.control()
	if control == nil || control.SealCall == nil {
		return fmt.Errorf("%w: seal-call callback is unavailable", ErrAttemptControl)
	}
	if err := control.SealCall(ctx, publicIn); err != nil {
		return fmt.Errorf("%w: seal call: %w", ErrAttemptControl, err)
	}
	return nil
}

func (c *attemptControlAdapter) RecordDisposition(ctx context.Context, in billingport.SendDispositionInput) error {
	publicIn := sdkbilling.SendDispositionInput{
		StoreID: in.StoreID, AccountID: in.AccountID, CallID: in.CallID, BLegID: in.BLegID,
		SendOrdinal: in.SendOrdinal, State: sdkbilling.SendDispositionState(in.State),
		EvidenceKey: in.EvidenceKey, ReasonCode: in.ReasonCode,
	}
	if err := c.trustedStore(publicIn.StoreID, "record disposition"); err != nil {
		return err
	}
	control := c.control()
	if control == nil || control.RecordDisposition == nil {
		return fmt.Errorf("%w: record-disposition callback is unavailable", ErrAttemptControl)
	}
	if err := control.RecordDisposition(ctx, publicIn); err != nil {
		return fmt.Errorf("%w: record disposition: %w", ErrAttemptControl, err)
	}
	return nil
}

func (c *attemptControlAdapter) control() *sdkbilling.AttemptControl {
	if c == nil || c.adapter == nil {
		return nil
	}
	return c.adapter.binding.AttemptControl
}

// trustedAttempt enforces the binding store and scope before any callback.
func (c *attemptControlAdapter) trustedAttempt(ctx context.Context, in sdkbilling.AttemptAuthorizationInput) error {
	if err := c.trustedStore(in.Subject.StoreID, "attempt authorize"); err != nil {
		return err
	}
	if in.RootExposure.StoreID != c.adapter.scope.StoreID {
		return fmt.Errorf("%w: root exposure store %q differs from binding store %q: %w",
			ErrAttemptControl, in.RootExposure.StoreID, c.adapter.scope.StoreID, sdkbilling.ErrStoreMismatch)
	}
	return c.trustedScope(ctx, in.Scope, "attempt authorize")
}

func (c *attemptControlAdapter) trustedAccountWork(ctx context.Context, in sdkbilling.AccountWorkInput) error {
	if err := c.trustedStore(in.StoreID, "register work"); err != nil {
		return err
	}
	if in.AccountID == "" {
		return fmt.Errorf("%w: trusted account work account is required", ErrAttemptControl)
	}
	return c.trustedScope(ctx, in.Scope, "register work")
}

func (c *attemptControlAdapter) trustedStore(storeID, operation string) error {
	if c == nil || c.adapter == nil {
		return fmt.Errorf("%w: nil adapter", ErrAttemptControl)
	}
	if storeID != c.adapter.scope.StoreID {
		return fmt.Errorf("%w: %s store %q differs from binding store %q: %w",
			ErrAttemptControl, operation, storeID, c.adapter.scope.StoreID, sdkbilling.ErrStoreMismatch)
	}
	return nil
}

func (c *attemptControlAdapter) trustedScope(ctx context.Context, in scope.PrincipalScopeView, operation string) error {
	ctxScope, ok := scopeOf(ctx)
	if !ok {
		return nil
	}
	if ctxScope.PrincipalID.String() != in.PrincipalID.String() {
		return fmt.Errorf("%w: %s scope principal %q differs from context principal %q",
			ErrAttemptControl, operation, in.PrincipalID.String(), ctxScope.PrincipalID.String())
	}
	return nil
}

func publicAttemptAuthorizationInput(in billingport.AttemptAuthorizationInput) sdkbilling.AttemptAuthorizationInput {
	return sdkbilling.AttemptAuthorizationInput{
		Subject: in.Subject.Clone(), AccountID: in.AccountID, SendOrdinal: in.SendOrdinal,
		RootExposure: sdkbilling.ExposureHandle{
			StoreID: in.RootExposure.StoreID, BillingCallID: in.RootExposure.BillingCallID,
			ExposureID: in.RootExposure.ExposureID, QuoteID: in.RootExposure.QuoteID,
		},
		ExpectedRootAdmission: in.ExpectedRootAdmission,
		Scope:                 in.Scope.Clone(),
		Backend:               in.Backend,
		Model:                 in.Model,
		RequestDigest:         in.RequestDigest,
		InputCeiling:          in.InputCeiling,
		CatalogOutputCeiling:  in.CatalogOutputCeiling,
		TransmittedOutputCap:  in.TransmittedOutputCap,
		OutputCapEnforced:     in.OutputCapEnforced,
		Multiplicity:          in.Multiplicity,
		EconomicProfileID:     in.EconomicProfileID,
		ProviderAccountRef:    in.ProviderAccountRef,
	}
}

func publicAccountWorkInput(in billingport.AccountWorkInput) sdkbilling.AccountWorkInput {
	return sdkbilling.AccountWorkInput{
		StoreID: in.StoreID, AccountID: in.AccountID, Scope: in.Scope.Clone(),
		BillingCallID: in.BillingCallID, BLegID: in.BLegID,
	}
}
