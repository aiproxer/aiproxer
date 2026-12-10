package runtime

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/largebody"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// errFinancialAttemptClosed identifies a closed attempt owner; public refusals wrap it.
var errFinancialAttemptClosed = errors.New("runtime: financial attempt is closed")

// errFinancialPreAuthorizationContext marks a pre-authorization context end; it is not a financial denial.
var errFinancialPreAuthorizationContext = errors.New("runtime: financial registration context ended before authorization")

type preAuthorizationContextEnd struct{ error }

func (e *preAuthorizationContextEnd) Unwrap() []error {
	return []error{billing.ErrPreparedSendRefused, errFinancialPreAuthorizationContext, e.error}
}

// financialSendState is the attempt-local send lifecycle, not durable evidence.
type financialSendState int

const (
	financialSendAuthorizing financialSendState = iota + 1
	financialSendAuthorized
	financialSendRefused
)

// financialSend records one owner-ordinal send identity; an unresolved send never advances.
type financialSend struct {
	ordinal int64
	digest  string
	token   string
	state   financialSendState

	receipt     billing.PreparedSendReceipt
	disposition *billing.PreparedSendDisposition
	disposing   bool
	done        chan struct{}
}

// financialAttempt is the canonical one-use prepared-send owner for an explicit FS1 attempt.
type financialAttempt struct {
	control billingport.AttemptControl

	storeID   string
	accountID string
	callID    string
	bLegID    string
	backend   string
	// model is the frozen material identity; wireModel is the adapter-facing name.
	model     string
	wireModel string
	exposure  billingport.AttemptExposureHandle
	scope     scope.PrincipalScopeView

	unregister func()
	cancel     context.CancelCauseFunc
	// ctx is the registered account-work context; registered causes win.
	ctx        context.Context
	registered *registrationCauses

	mu          sync.Mutex
	closed      bool
	nextOrdinal int64
	last        *financialSend
	sends       map[int64]*financialSend

	releaseOnce sync.Once
}

func (e *Executor) attemptControl() billingport.AttemptControl {
	if e == nil || e.AttemptControl == nil {
		return nil
	}
	value := reflect.ValueOf(e.AttemptControl)
	switch value.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		if value.IsNil() {
			return nil
		}
	}
	return e.AttemptControl
}

// requirePreparedSendAccounting refuses an undeclared backend before registration or I/O.
func requirePreparedSendAccounting(be execbackend.Backend, backendID string) error {
	if be.PreparedSendAccountingVersion == execbackend.PreparedSendAccountingVersionV1 {
		return nil
	}
	return fmt.Errorf("%w: backend %q declares prepared-send accounting version %d; FS1 requires %d",
		billing.ErrPreparedSendRefused, strings.TrimSpace(backendID),
		be.PreparedSendAccountingVersion, execbackend.PreparedSendAccountingVersionV1)
}

// wirePreparedSendVersion reads the wire capability's independent declaration.
// A canonical declaration never implies it: opaque wire bytes are not a
// financial bound.
func wirePreparedSendVersion(be execbackend.Backend) uint32 {
	if version := be.WirePreparedSendAccountingVersion; version != 0 {
		return version
	}
	if be.WireBackend != nil {
		return largebody.WirePreparedSendVersion(be.WireBackend)
	}
	return 0
}

// requireWirePreparedSendAccounting refuses a wire backend that cannot honor
// the funded prepared-send boundary. The paid shape is unsupported economics
// for FS1, and the refusal happens before any provider I/O.
func requireWirePreparedSendAccounting(be execbackend.Backend, backendID string) error {
	version := wirePreparedSendVersion(be)
	if version == largebody.WirePreparedSendAccountingVersionV1 {
		return nil
	}
	return fmt.Errorf("%w: wire backend %q declares prepared-send accounting version %d; FS1 wire execution requires %d: %w",
		billing.ErrUnsupportedEconomics, strings.TrimSpace(backendID), version,
		largebody.WirePreparedSendAccountingVersionV1, billing.ErrPreparedSendRefused)
}

// wirePreparedSendFacts fixes the trusted attempt identity the wire adapter
// must echo into its final facts. The adapter supplies the exact serialized
// digest, quantity/cap facts, economic profile and provider-account reference;
// it cannot replace this identity or select another frozen offer.
func wirePreparedSendFacts(c routing.AttemptCandidate) *largebody.WirePreparedSendFacts {
	return &largebody.WirePreparedSendFacts{
		Backend: strings.TrimSpace(c.Primary.Backend),
		Model:   strings.TrimSpace(c.Primary.WireModel()),
	}
}

// isPreparedSendFailure is terminal even with a recoverable cause: never another send.
func isPreparedSendFailure(err error) bool {
	return errors.Is(err, billing.ErrPreparedSendRefused) ||
		errors.Is(err, billing.ErrPreparedSendReplay) ||
		errors.Is(err, billing.ErrPreparedSendIdentity)
}

// isPreparedSendNotDispatched reports whether an adapter positively proved this
// attempt stopped before its provider send. It is the ONLY error class the
// no-dispatch attestation counts as a non-dispatch: never a bare
// ErrPreparedSendRefused, never an unknown error, never an absence.
func isPreparedSendNotDispatched(err error) bool {
	return errors.Is(err, billing.ErrPreparedSendNotDispatched)
}

// endedCause returns the authoritative cancellation cause, or nil while live; registered causes win.
func (f *financialAttempt) endedCause(ctx context.Context) error {
	if f != nil && f.ctx != nil && f.ctx.Err() != nil {
		if f.registered != nil {
			if cause := f.registered.first(); cause != nil {
				return cause
			}
		}
		return f.ctx.Err()
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func (f *financialAttempt) registeredCause() error {
	if f == nil || f.registered == nil {
		return nil
	}
	return f.registered.first()
}

// authorizationEntered is true once any PrepareSend created a send identity.
func (f *financialAttempt) authorizationEntered() bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sends) > 0
}

// registrationCauses retains the first registered-handle cause, apart from any inherited caller cause.
type registrationCauses struct {
	mu    sync.Mutex
	cause error
}

func (c *registrationCauses) record(cause error) {
	if cause == nil {
		return
	}
	c.mu.Lock()
	if c.cause == nil {
		c.cause = cause
	}
	c.mu.Unlock()
}

func (c *registrationCauses) first() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cause
}

// newFinancialAttemptWithTransport builds the trusted attempt owner and
// registers its account work before authorization. The owner is parented on
// openCtx (the TTFT child whenever a TTFT scope is active), so registration,
// authorization and refusal keep the deadline identity. transportCancel also cancels the
// active provider transport when the registered account-work handle fires: the
// edge is created before RegisterWork, so a freeze arriving synchronously during
// registration reaches a blocked adapter and the handed-off stream. The
// transport context is a sibling of that child (it descends from the
// launch-permit/span context), so this never re-links the TTFT child to the
// stream.
func (e *Executor) newFinancialAttemptWithTransport(openCtx context.Context, transportCancel context.CancelCauseFunc, tx *attemptTx, control billingport.AttemptControl) (*financialAttempt, context.Context, error) {
	if tx == nil || control == nil {
		return nil, openCtx, fmt.Errorf("%w: no canonical attempt owner", billing.ErrPreparedSendRefused)
	}
	facts := tx.reqFacts
	storeID := strings.TrimSpace(facts.billingStoreID)
	accountID := strings.TrimSpace(facts.billingAccountID)
	callID := strings.TrimSpace(facts.billingCallID.String())
	bLegID := strings.TrimSpace(tx.bleg.BLegID)
	if storeID == "" || accountID == "" || callID == "" || bLegID == "" {
		return nil, openCtx, fmt.Errorf("%w: trusted attempt store/account/call/b-leg identity is incomplete", billing.ErrPreparedSendRefused)
	}
	exposure, ok := facts.billingCallState.attemptExposureHandle()
	if !ok || exposure.ExposureID == "" || exposure.QuoteID == "" {
		return nil, openCtx, fmt.Errorf("%w: no admitted root exposure handle for this attempt", billing.ErrPreparedSendRefused)
	}
	if exposure.StoreID != storeID || exposure.BillingCallID != callID {
		return nil, openCtx, fmt.Errorf("%w: admitted root exposure does not bind this attempt store/call", billing.ErrPreparedSendRefused)
	}
	attemptScope := facts.recvViews.Scope.Clone()
	if !attemptScope.PrincipalID.IsKnown() {
		return nil, openCtx, fmt.Errorf("%w: trusted customer scope is required", billing.ErrPreparedSendRefused)
	}
	backend := strings.TrimSpace(tx.cand.Primary.Backend)
	model := strings.TrimSpace(tx.cand.Primary.Model)
	wireModel := strings.TrimSpace(routing.BackendFacingCandidate(tx.cand).Primary.Model)
	if backend == "" || model == "" || wireModel == "" {
		return nil, openCtx, fmt.Errorf("%w: attempt backend/model identity is incomplete", billing.ErrPreparedSendRefused)
	}

	finCtx, cancel := context.WithCancelCause(openCtx)
	causes := &registrationCauses{}
	unregister, err := control.RegisterWork(openCtx, billingport.AccountWorkInput{
		StoreID:       storeID,
		AccountID:     accountID,
		Scope:         attemptScope,
		BillingCallID: callID,
		BLegID:        bLegID,
	}, func(cause error) {
		causes.record(cause)
		cancel(cause)
		if transportCancel != nil {
			transportCancel(cause)
		}
	})
	// Only the exact BF402T signal with an ended attempt context and no registered cause is context-only.
	contextErr := openCtx.Err()
	registered := causes.first()
	exactSignal := err == billing.ErrRegistrationContextEnded
	if registered != nil {
		err = errors.Join(err, registered)
	}
	if unregister != nil && err != nil {
		unregister()
		unregister = nil
	}
	if err != nil {
		cancel(nil)
		if exactSignal && contextErr != nil && registered == nil {
			return nil, openCtx, fmt.Errorf("%w: %w", errFinancialPreAuthorizationContext, contextErr)
		}
		return nil, openCtx, fmt.Errorf("%w: register account work: %w", billing.ErrPreparedSendRefused, err)
	}
	if unregister == nil {
		cancel(nil)
		return nil, openCtx, fmt.Errorf("%w: register account work returned no unregister", billing.ErrPreparedSendRefused)
	}
	attempt := &financialAttempt{
		control: control, storeID: storeID, accountID: accountID, callID: callID, bLegID: bLegID,
		backend: backend, model: model, wireModel: wireModel, exposure: exposure, scope: attemptScope.Clone(),
		unregister: unregister, cancel: cancel, ctx: finCtx, registered: causes,
		nextOrdinal: 1,
		sends:       make(map[int64]*financialSend),
	}
	// A synchronous freeze is terminal; a late success is released and never opens.
	if finErr := finCtx.Err(); contextErr != nil || finErr != nil {
		registered = causes.first()
		attempt.release()
		if registered != nil {
			return nil, openCtx, fmt.Errorf("%w: account work was canceled before authorization: %w", billing.ErrPreparedSendRefused, registered)
		}
		if contextErr == nil {
			contextErr = finErr
		}
		return nil, openCtx, fmt.Errorf("%w: account work was acquired after the attempt ended: %w", billing.ErrPreparedSendRefused, contextErr)
	}
	return attempt, finCtx, nil
}

// release closes the owner once; retained grants and receipts are never no-send proof.
func (f *financialAttempt) release() {
	if f == nil {
		return
	}
	f.releaseOnce.Do(func() {
		f.mu.Lock()
		f.closed = true
		f.mu.Unlock()
		if f.cancel != nil {
			defer f.cancel(nil)
		}
		if f.unregister != nil {
			f.unregister()
		}
	})
}

// PrepareSend consumes one fresh grant per generated send identity; failures mint nothing.
func (f *financialAttempt) PrepareSend(ctx context.Context, in billing.PreparedSendInput) (billing.PreparedSendReceipt, error) {
	var zero billing.PreparedSendReceipt
	if f == nil {
		return zero, fmt.Errorf("%w: no attempt owner", billing.ErrPreparedSendRefused)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := in.Validate(); err != nil {
		return zero, err
	}
	if strings.TrimSpace(in.Backend) != f.backend {
		return zero, fmt.Errorf("%w: final facts name backend %q for attempt %q: %w",
			billing.ErrPreparedSendRefused, in.Backend, f.backend, billing.ErrPreparedSendIdentity)
	}
	if model := strings.TrimSpace(in.Model); model != f.model && model != f.wireModel {
		return zero, fmt.Errorf("%w: final facts name model %q for attempt %q/%q: %w",
			billing.ErrPreparedSendRefused, in.Model, f.model, f.wireModel, billing.ErrPreparedSendIdentity)
	}
	if cause := f.endedCause(ctx); cause != nil {
		return zero, &preAuthorizationContextEnd{cause}
	}

	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return zero, fmt.Errorf("%w: %w", billing.ErrPreparedSendRefused, errFinancialAttemptClosed)
	}
	// Re-read the context under the owner lock: no send identity or accounting
	// call may start after a deadline observed while waiting for the lock.
	if cause := f.endedCause(ctx); cause != nil {
		f.mu.Unlock()
		return zero, &preAuthorizationContextEnd{cause}
	}
	// One unresolved payable send per B-leg; only a committed proven-unpaid receipt advances.
	if prior := f.last; prior != nil {
		if prior.digest != in.RequestDigest {
			f.mu.Unlock()
			return zero, fmt.Errorf("%w: b-leg %q already owns a different final request; the initial profile permits one economic send per b-leg", billing.ErrPreparedSendRefused, f.bLegID)
		}
		if prior.disposition == nil || prior.disposition.State != billing.SendDispositionProvenUnpaid {
			f.mu.Unlock()
			return zero, fmt.Errorf("%w: send identity %d for this request digest is not resolved as proven unpaid", billing.ErrPreparedSendReplay, prior.ordinal)
		}
		// A committed proven-unpaid receipt is the only evidence that permits a
		// new ordinal for the same final payload.
	}
	ordinal := f.nextOrdinal
	f.nextOrdinal++
	send := &financialSend{
		ordinal: ordinal, digest: in.RequestDigest, token: rand.Text(),
		state: financialSendAuthorizing,
	}
	f.sends[ordinal] = send
	f.last = send
	f.mu.Unlock()

	input := f.authorizationInput(in, ordinal)
	result, err := f.control.Authorize(ctx, input)

	f.mu.Lock()
	if err != nil {
		send.state = financialSendRefused
		cause := f.endedCause(ctx)
		f.mu.Unlock()
		if cause != nil && !errors.Is(err, cause) {
			err = errors.Join(err, cause)
		}
		return zero, fmt.Errorf("%w: authorize: %w", billing.ErrPreparedSendRefused, err)
	}
	if !result.Fresh {
		send.state = financialSendRefused
		f.mu.Unlock()
		return zero, fmt.Errorf("%w: durable grant is a replay, not a fresh permission", billing.ErrPreparedSendReplay)
	}
	if !f.matchesResult(result, input) {
		send.state = financialSendRefused
		f.mu.Unlock()
		return zero, fmt.Errorf("%w: durable grant names another trusted attempt: %w", billing.ErrPreparedSendRefused, billing.ErrPreparedSendIdentity)
	}
	receipt := billing.PreparedSendReceipt{
		StoreID: f.storeID, AccountID: f.accountID, CallID: f.callID, BLegID: f.bLegID,
		SendOrdinal: ordinal, RequestDigest: in.RequestDigest, Token: send.token,
	}
	if cause := f.endedCause(ctx); cause != nil || f.closed {
		if cause == nil {
			cause = errFinancialAttemptClosed
		}
		// The grant committed but this still-live owner did not release a send.
		// Retain the obligation; never fabricate a proven-unpaid disposition.
		send.state = financialSendRefused
		f.mu.Unlock()
		return zero, fmt.Errorf("%w: attempt ended after the grant and before the send: %w", billing.ErrPreparedSendRefused, cause)
	}
	send.state = financialSendAuthorized
	send.receipt = receipt
	f.mu.Unlock()
	return receipt, nil
}

// RecordSendDisposition records one truthful transition for an owner-issued send.
func (f *financialAttempt) RecordSendDisposition(ctx context.Context, receipt billing.PreparedSendReceipt, disposition billing.PreparedSendDisposition) error {
	if f == nil {
		return fmt.Errorf("%w: no attempt owner: %w", billing.ErrPreparedSendRefused, billing.ErrPreparedSendIdentity)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := receipt.Validate(); err != nil {
		return fmt.Errorf("%w: %w", billing.ErrPreparedSendRefused, err)
	}
	if err := disposition.Validate(); err != nil {
		return err
	}

	f.mu.Lock()
	send := f.sends[receipt.SendOrdinal]
	if send == nil || !f.receiptMatches(send, receipt) {
		f.mu.Unlock()
		return fmt.Errorf("%w: receipt does not name an issued send of this attempt: %w", billing.ErrPreparedSendRefused, billing.ErrPreparedSendIdentity)
	}
	for send.disposing {
		done := send.done
		f.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return fmt.Errorf("%w: disposition wait: %w", billing.ErrPreparedSendRefused, ctx.Err())
		}
		f.mu.Lock()
	}
	if send.disposition != nil && *send.disposition == disposition {
		f.mu.Unlock()
		return nil
	}
	// BF401/BF305 owns legal S03 transitions; exact replay is inert and a
	// rejected transition leaves durable and local state unchanged.
	send.disposing = true
	send.done = make(chan struct{})
	f.mu.Unlock()

	err := f.control.RecordDisposition(ctx, billingport.SendDispositionInput{
		StoreID:     f.storeID,
		AccountID:   f.accountID,
		CallID:      f.callID,
		BLegID:      f.bLegID,
		SendOrdinal: receipt.SendOrdinal,
		State:       string(disposition.State),
		EvidenceKey: disposition.EvidenceKey,
		ReasonCode:  disposition.ReasonCode,
	})

	f.mu.Lock()
	send.disposing = false
	if err == nil {
		committed := disposition
		send.disposition = &committed
	}
	close(send.done)
	f.mu.Unlock()
	if err != nil {
		return fmt.Errorf("%w: record disposition: %w", billing.ErrPreparedSendRefused, err)
	}
	return nil
}

// authorizationInput binds final facts to the immutable trusted attempt identity.
func (f *financialAttempt) authorizationInput(in billing.PreparedSendInput, ordinal int64) billingport.AttemptAuthorizationInput {
	return billingport.AttemptAuthorizationInput{
		Subject: metering.SubjectRef{
			Kind:          metering.SubjectBLeg,
			StoreID:       f.storeID,
			BillingCallID: f.callID,
			BLegID:        f.bLegID,
		},
		AccountID:             f.accountID,
		SendOrdinal:           ordinal,
		RootExposure:          f.exposure,
		ExpectedRootAdmission: f.exposure.ExposureID,
		Scope:                 f.scope.Clone(),
		Backend:               f.backend,
		Model:                 f.model,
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

// matchesResult proves the durable grant retains exactly this send identity.
func (f *financialAttempt) matchesResult(result billingport.AttemptAuthorizationResult, in billingport.AttemptAuthorizationInput) bool {
	return result.GrantID != "" && result.Epoch > 0 && result.FundingVersion > 0 &&
		result.Send.GrantID == result.GrantID &&
		result.Send.StoreID == f.storeID &&
		result.Send.AccountID == f.accountID &&
		result.Send.CallID == f.callID &&
		result.Send.BLegID == f.bLegID &&
		result.Send.SendOrdinal == in.SendOrdinal &&
		result.Send.RequestDigest == in.RequestDigest &&
		result.Send.ProviderAccountRef == in.ProviderAccountRef
}

// receiptMatches requires every identity field of the owner-issued receipt.
func (f *financialAttempt) receiptMatches(send *financialSend, receipt billing.PreparedSendReceipt) bool {
	if send == nil || send.state != financialSendAuthorized {
		return false
	}
	want := send.receipt
	return want.Token != "" && want.Token == receipt.Token &&
		want.StoreID == receipt.StoreID &&
		want.AccountID == receipt.AccountID &&
		want.CallID == receipt.CallID &&
		want.BLegID == receipt.BLegID &&
		want.SendOrdinal == receipt.SendOrdinal &&
		want.RequestDigest == receipt.RequestDigest
}
