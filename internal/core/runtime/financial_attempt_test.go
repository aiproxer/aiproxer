package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// BF402 exercises the canonical attempt owner, not a private helper: every row
// opens an attempt through Execute, crosses the real openAttemptTx/session
// boundary and the request-scoped SDK helpers, and counts the provider send that
// the test backend performs. The account port is a deterministic neutral double
// (decision 6), so these rows prove callback/receipt/send ownership and never
// claim a durable monetary outcome.
const (
	bf402Store           = "store-bf402"
	bf402Account         = "acct-bf402"
	bf402ExposureID      = "exposure:v1:bf402"
	bf402QuoteID         = "store-bf402:call-bf402"
	bf402BackendID       = "bf402-backend"
	bf402ModelID         = "bf402-model"
	bf402ProfileID       = "profile-bf402"
	bf402ProviderAccount = "provider-acct-bf402"
	// bf402CanonicalEstimate is the early canonical input estimate the attempt
	// holds before an adapter builds its final payload. The late transform grows
	// the request past it; the authorized facts must be the final ones.
	bf402CanonicalEstimate = int64(64)
	bf402FinalEstimate     = int64(900)
)

func bf402Digest(payload string) string {
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

// bf402Control is a deterministic neutral attempt-control double. It records the
// trusted facts the runtime hands to the Authorize port and the dispositions the
// attempt owner records through the BF401 callback. It evaluates no money.
type bf402Control struct {
	mu             sync.Mutex
	authorizes     []billingport.AttemptAuthorizationInput
	dispositions   []billingport.SendDispositionInput
	registers      []billingport.AccountWorkInput
	order          []string
	unregisters    int
	seals          int
	grantSeq       int
	authorizeErr   error
	authorizeEnter chan struct{}
	authorizeGate  chan struct{}
	enterOnce      sync.Once
	cancel         context.CancelCauseFunc
	cancelOnReg    bool
}

var _ billingport.AttemptControl = (*bf402Control)(nil)

// bf402RecoverableAuthorization returns one recoverable-classified accounting
// failure before delegating. A financial refusal is terminal even when its
// cause also carries a recoverable upstream classification.
type bf402RecoverableAuthorization struct {
	*bf402Control
	count atomic.Int32
}

func (c *bf402RecoverableAuthorization) Authorize(ctx context.Context, in billingport.AttemptAuthorizationInput) (billingport.AttemptAuthorizationResult, error) {
	if c.count.Add(1) == 1 {
		return billingport.AttemptAuthorizationResult{}, aipapi.RecoverablePreOutputError(errors.New("test accounting outage"))
	}
	return c.bf402Control.Authorize(ctx, in)
}

// bf402TimeoutAuthorization models an accounting port that observes the real
// leaf deadline. It distinguishes a pre-authorization refusal from an
// authorization that entered while its context was live and then failed or
// returned a test grant after the leaf expired.
type bf402TimeoutAuthorization struct {
	*bf402Control
	mode        string
	entries     atomic.Int32
	enteredLive atomic.Bool
}

func (c *bf402TimeoutAuthorization) Authorize(ctx context.Context, in billingport.AttemptAuthorizationInput) (billingport.AttemptAuthorizationResult, error) {
	if c.entries.Add(1) != 1 || c.mode == "before_authorization" {
		return c.bf402Control.Authorize(ctx, in)
	}
	c.enteredLive.Store(ctx.Err() == nil)
	switch c.mode {
	case "own_deadline":
		return billingport.AttemptAuthorizationResult{}, context.DeadlineExceeded
	case "grant_then_deadline":
		grant, err := c.bf402Control.Authorize(ctx, in)
		if err != nil {
			return grant, err
		}
		<-ctx.Done()
		return grant, nil
	default: // inflight_deadline
		<-ctx.Done()
		return billingport.AttemptAuthorizationResult{}, ctx.Err()
	}
}

// bf402DeadlineAfterCheck stages the pre-authorization lock window: the first
// Err call observes a live context and blocks until the context deadline expires,
// so the post-lock check must re-read the context before creating a send.
type bf402DeadlineAfterCheck struct {
	context.Context
	checked chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (c *bf402DeadlineAfterCheck) Err() error {
	err := c.Context.Err()
	c.once.Do(func() {
		close(c.checked)
		<-c.resume
	})
	return err
}

// bf402CancelRegistration synchronously cancels the supplied handle with an
// authoritative frozen-account denial, then returns the valid unregister.
type bf402CancelRegistration struct{ *bf402Control }

func (c *bf402CancelRegistration) RegisterWork(ctx context.Context, in billingport.AccountWorkInput, cancel context.CancelCauseFunc) (func(), error) {
	unregister, err := c.bf402Control.RegisterWork(ctx, in, cancel)
	cancel(&billing.FinancialDenial{Code: billing.FinancialAccountFrozen})
	return unregister, err
}

// bf402RegistrationTimeout blocks the first registration until the real attempt
// deadline, then returns the exact BF402T signal, a legacy bare context error,
// or acquires late.
type bf402RegistrationTimeout struct {
	*bf402Control
	mode  string
	calls atomic.Int32
}

func (c *bf402RegistrationTimeout) RegisterWork(ctx context.Context, in billingport.AccountWorkInput, cancel context.CancelCauseFunc) (func(), error) {
	if c.calls.Add(1) == 1 {
		<-ctx.Done()
		switch c.mode {
		case "signal":
			return nil, billing.ErrRegistrationContextEnded
		case "error":
			return nil, ctx.Err()
		}
	}
	return c.bf402Control.RegisterWork(ctx, in, cancel)
}

var errBF402IndependentRegistration = errors.New("independent registration port error")

// bf402RegistrationFreeze delivers a financial freeze to the registered handle
// before the parent deadline, then returns the inherited context error.
type bf402RegistrationFreeze struct {
	*bf402Control
	calls atomic.Int32
}

func (c *bf402RegistrationFreeze) RegisterWork(ctx context.Context, in billingport.AccountWorkInput, cancel context.CancelCauseFunc) (func(), error) {
	if c.calls.Add(1) == 1 {
		cancel(&billing.FinancialDenial{Code: billing.FinancialAccountFrozen})
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c.bf402Control.RegisterWork(ctx, in, cancel)
}

// bf402RegistrationDenial returns an authoritative financial denial or an
// independent port error after the real attempt deadline.
type bf402RegistrationDenial struct {
	*bf402Control
	mode  string
	calls atomic.Int32
}

func (c *bf402RegistrationDenial) RegisterWork(ctx context.Context, in billingport.AccountWorkInput, cancel context.CancelCauseFunc) (func(), error) {
	if c.calls.Add(1) == 1 {
		<-ctx.Done()
		switch c.mode {
		case "frozen":
			return nil, &billing.FinancialDenial{Code: billing.FinancialAccountFrozen, Cause: ctx.Err()}
		case "accounting":
			return nil, &billing.FinancialDenial{Code: billing.FinancialAccountingUnavailable, Cause: ctx.Err()}
		default:
			return nil, fmt.Errorf("independent registration: %w", errors.Join(errBF402IndependentRegistration, ctx.Err()))
		}
	}
	return c.bf402Control.RegisterWork(ctx, in, cancel)
}

// bf402RegistrationDirect returns direct-port registration errors, including
// exact, bare, wrapped and joined signals. It never registers a handle.
type bf402RegistrationDirect struct {
	*bf402Control
	mode  string
	calls atomic.Int32
}

func (c *bf402RegistrationDirect) RegisterWork(ctx context.Context, in billingport.AccountWorkInput, cancel context.CancelCauseFunc) (func(), error) {
	c.calls.Add(1)
	switch c.mode {
	case "exact_signal_live":
		return nil, billing.ErrRegistrationContextEnded
	case "bare_deadline":
		<-ctx.Done()
		return nil, ctx.Err()
	case "wrapped_signal":
		<-ctx.Done()
		return nil, fmt.Errorf("wrapped: %w", billing.ErrRegistrationContextEnded)
	case "joined_signal":
		<-ctx.Done()
		return nil, errors.Join(billing.ErrRegistrationContextEnded, billing.ErrAccountFrozen)
	case "frozen":
		<-ctx.Done()
		return nil, &billing.FinancialDenial{Code: billing.FinancialAccountFrozen, Cause: ctx.Err()}
	case "accounting":
		<-ctx.Done()
		return nil, &billing.FinancialDenial{Code: billing.FinancialAccountingUnavailable, Cause: ctx.Err()}
	case "independent":
		<-ctx.Done()
		return nil, fmt.Errorf("independent: %w", errors.Join(errBF402IndependentRegistration, ctx.Err()))
	}
	return c.bf402Control.RegisterWork(ctx, in, cancel)
}

// bf402RegistrationCauseOrder schedules the caller and registered cancellation
// causes before returning the exact signal. A post-decision cause is delivered
// only after the test observes the route result.
type bf402RegistrationCauseOrder struct {
	*bf402Control
	mode         string
	cancelCaller context.CancelCauseFunc
	late         <-chan struct{}
	lateDone     chan<- struct{}
	calls        atomic.Int32
}

func (c *bf402RegistrationCauseOrder) RegisterWork(ctx context.Context, in billingport.AccountWorkInput, cancel context.CancelCauseFunc) (func(), error) {
	if c.calls.Add(1) != 1 {
		return c.bf402Control.RegisterWork(ctx, in, cancel)
	}
	switch c.mode {
	case "caller_first":
		c.cancelCaller(errors.New("caller custom cause"))
		cancel(&billing.FinancialDenial{Code: billing.FinancialAccountFrozen})
		return nil, billing.ErrRegistrationContextEnded
	case "registered_first":
		cancel(&billing.FinancialDenial{Code: billing.FinancialAccountFrozen})
		c.cancelCaller(errors.New("caller custom cause"))
		return nil, billing.ErrRegistrationContextEnded
	case "caller_only":
		c.cancelCaller(&billing.FinancialDenial{Code: billing.FinancialAccountFrozen})
		return nil, billing.ErrRegistrationContextEnded
	case "post_decision":
		<-ctx.Done()
		go func() {
			<-c.late
			cancel(&billing.FinancialDenial{Code: billing.FinancialAccountFrozen})
			close(c.lateDone)
		}()
		return nil, billing.ErrRegistrationContextEnded
	}
	return c.bf402Control.RegisterWork(ctx, in, cancel)
}

// bf402RegistrationCleanup returns an inverse with an error, or acquires late,
// so the runtime is the first receiver and must release it exactly once.
type bf402RegistrationCleanup struct {
	*bf402Control
	mode         string
	cancelCaller context.CancelCauseFunc
	calls        atomic.Int32
}

func (c *bf402RegistrationCleanup) RegisterWork(ctx context.Context, in billingport.AccountWorkInput, cancel context.CancelCauseFunc) (func(), error) {
	if c.calls.Add(1) != 1 {
		return c.bf402Control.RegisterWork(ctx, in, cancel)
	}
	switch c.mode {
	case "signal_inverse_custom_cancel", "late_success_custom_cancel":
		c.cancelCaller(errors.New("caller custom cause"))
	}
	<-ctx.Done()
	unregister := func() {
		c.mu.Lock()
		c.unregisters++
		c.mu.Unlock()
	}
	switch c.mode {
	case "signal_inverse", "signal_inverse_custom_cancel":
		return unregister, billing.ErrRegistrationContextEnded
	case "independent_inverse":
		return unregister, fmt.Errorf("independent: %w", errors.Join(errBF402IndependentRegistration, ctx.Err()))
	case "bare_inverse":
		return unregister, ctx.Err()
	default: // late_success
		return unregister, nil
	}
}

var errBF402IndependentAuthorize = errors.New("independent authorize port error")

// bf402FreezeAuthorization freezes the registered handle during Authorize and
// then returns a generic cancellation, an independent port error, or a grant.
type bf402FreezeAuthorization struct {
	*bf402Control
	mode string
}

func (c *bf402FreezeAuthorization) Authorize(ctx context.Context, in billingport.AttemptAuthorizationInput) (billingport.AttemptAuthorizationResult, error) {
	result, err := c.bf402Control.Authorize(ctx, in)
	if err != nil {
		return result, err
	}
	c.mu.Lock()
	cancel := c.cancel
	c.mu.Unlock()
	cancel(&billing.FinancialDenial{Code: billing.FinancialAccountFrozen})
	switch c.mode {
	case "grant":
		return result, nil
	case "independent":
		return billingport.AttemptAuthorizationResult{}, fmt.Errorf("independent authorize: %w", errBF402IndependentAuthorize)
	default:
		return billingport.AttemptAuthorizationResult{}, ctx.Err()
	}
}

func (c *bf402Control) Authorize(_ context.Context, in billingport.AttemptAuthorizationInput) (billingport.AttemptAuthorizationResult, error) {
	c.mu.Lock()
	c.authorizes = append(c.authorizes, in)
	c.order = append(c.order, "authorize")
	c.grantSeq++
	seq := c.grantSeq
	enter, gate, injected := c.authorizeEnter, c.authorizeGate, c.authorizeErr
	c.mu.Unlock()
	if enter != nil {
		c.enterOnce.Do(func() { close(enter) })
	}
	if gate != nil {
		// The gate models a store call that committed the grant and is observed
		// before the prepared-send callback returns. It is released by the test,
		// never by a sleep.
		<-gate
	}
	if injected != nil {
		return billingport.AttemptAuthorizationResult{}, injected
	}
	grant := fmt.Sprintf("grant-bf402-%d", seq)
	return billingport.AttemptAuthorizationResult{
		GrantID: grant, Fresh: true, Epoch: 1, FundingVersion: 1,
		Send: billingport.AttemptSendIdentity{
			StoreID: in.Subject.StoreID, AccountID: in.AccountID,
			CallID: in.Subject.BillingCallID, BLegID: in.Subject.BLegID,
			SendOrdinal: in.SendOrdinal, MaterialID: "material-bf402",
			RequestDigest: in.RequestDigest, GrantID: grant,
			State: "authorized_unknown", ProviderAccountRef: in.ProviderAccountRef,
		},
	}, nil
}

func (c *bf402Control) RegisterWork(_ context.Context, in billingport.AccountWorkInput, cancel context.CancelCauseFunc) (func(), error) {
	c.mu.Lock()
	c.registers = append(c.registers, in)
	c.order = append(c.order, "register")
	c.cancel = cancel
	cancelNow := c.cancelOnReg
	c.mu.Unlock()
	if cancelNow && cancel != nil {
		cancel(errors.New("bf402 fixture account frozen"))
	}
	return func() {
		c.mu.Lock()
		c.unregisters++
		c.mu.Unlock()
	}, nil
}

func (c *bf402Control) SealCall(context.Context, billingport.FundingCallSealInput) error {
	c.mu.Lock()
	c.seals++
	c.mu.Unlock()
	return nil
}

func (c *bf402Control) RecordDisposition(_ context.Context, in billingport.SendDispositionInput) error {
	c.mu.Lock()
	c.dispositions = append(c.dispositions, in)
	c.mu.Unlock()
	return nil
}

func (c *bf402Control) snapshot() (authorizes []billingport.AttemptAuthorizationInput, dispositions []billingport.SendDispositionInput, registers []billingport.AccountWorkInput, unregisters int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]billingport.AttemptAuthorizationInput(nil), c.authorizes...),
		append([]billingport.SendDispositionInput(nil), c.dispositions...),
		append([]billingport.AccountWorkInput(nil), c.registers...), c.unregisters
}

func (c *bf402Control) callOrder() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.order...)
}

// bf402ExposureAdmission returns the admitted root exposure handle with the
// trusted call identity the runtime generated.
type bf402ExposureAdmission struct{}

func (bf402ExposureAdmission) Admit(_ context.Context, in BillingExposureAdmissionInput) (billingport.CallExposure, error) {
	return billingport.CallExposure{
		AccountID:   bf402Account,
		CallID:      in.CallID,
		Fingerprint: bf402ExposureID,
		AttemptExposure: billingport.AttemptExposureHandle{
			StoreID: bf402Store, BillingCallID: in.CallID,
			ExposureID: bf402ExposureID, QuoteID: bf402QuoteID,
		},
		Status: billingport.ExposureOpen,
	}, nil
}

type bf402Rig struct {
	ex      *Executor
	control *bf402Control
	sink    *capturingTerminalUsageSink
	opens   atomic.Int32
	sends   atomic.Int32

	mu     sync.Mutex
	helper []error
	// retryOrdinal records the owner-generated ordinal of an allowed credential
	// retry so the row can assert it advanced exactly once.
	retryOrdinal int64
}

func (r *bf402Rig) recordHelper(err error) {
	r.mu.Lock()
	r.helper = append(r.helper, err)
	r.mu.Unlock()
}

func (r *bf402Rig) helperErrors() []error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]error(nil), r.helper...)
}

func (r *bf402Rig) backend(version uint32, open func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error)) {
	r.ex.Backends = map[string]execbackend.Backend{
		bf402BackendID: {
			Caps:                          aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			PreparedSendAccountingVersion: version,
			Open:                          open,
		},
	}
}

func (r *bf402Rig) execute(ctx context.Context) error {
	stream, err := r.ex.Execute(ctx, canonicalPanicCall("call-bf402", bf402BackendID+":"+bf402ModelID))
	if err != nil {
		return err
	}
	return drainBF402Stream(ctx, stream)
}

func drainBF402Stream(ctx context.Context, stream aipapi.EventStream) error {
	if stream == nil {
		return errors.New("bf402: nil stream")
	}
	defer func() { _ = stream.Close() }()
	for {
		_, err := stream.Recv(ctx)
		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
}

func newBF402Rig(t *testing.T, control *bf402Control) *bf402Rig {
	t.Helper()
	base := newBindPanicRig(t)
	base.ex.BillingIdentity.StoreID = func(context.Context) string { return bf402Store }
	base.ex.BillingExposureAdmission = bf402ExposureAdmission{}
	base.ex.AttemptControl = control
	return &bf402Rig{ex: base.ex, control: control, sink: base.sink}
}

func bf402SuccessStream() aipapi.ManagedEventStream {
	return aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventResponseFinished},
	})
}

func bf402PrincipalContext() context.Context {
	return execview.WithPrincipal(context.Background(), execview.PrincipalView{ID: "usr-bf402"})
}

// bf402PreparedFacts builds the adapter-side final facts for one physical send.
func bf402PreparedFacts(digest string, ceiling int64) billing.PreparedSendInput {
	return billing.PreparedSendInput{
		Backend:              bf402BackendID,
		Model:                bf402ModelID,
		EconomicProfileID:    bf402ProfileID,
		RequestDigest:        digest,
		InputCeiling:         economics.RouteOutputBound{Tokens: ceiling, Present: true},
		CatalogOutputCeiling: economics.RouteOutputBound{Tokens: 128, Present: true},
		TransmittedOutputCap: economics.RouteOutputBound{Tokens: 64, Present: true},
		OutputCapEnforced:    true,
		Multiplicity:         1,
		ProviderAccountRef:   bf402ProviderAccount,
	}
}

// WithSimulatedDeadline runs a leaf case with the Go runtime's simulated clock.
func WithSimulatedDeadline(run func(*testing.T)) func(*testing.T) {
	return func(t *testing.T) { synctest.Test(t, run) }
}

func TestFinancialSafetyBF402(t *testing.T) {
	t.Run("final_transform", func(t *testing.T) {
		control := &bf402Control{authorizeErr: errors.New("funding shortfall after the final transform")}
		rig := newBF402Rig(t, control)
		finalPayload := "instructions:" + strings.Repeat("x", 4096) + ":final"
		finalDigest := bf402Digest(finalPayload)
		rig.backend(1, func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			rig.opens.Add(1)
			// Late adapter transform: the final payload supersedes the earlier
			// canonical estimate. Authorization must see these final facts.
			receipt, err := billing.BeforePreparedSend(ctx, bf402PreparedFacts(finalDigest, bf402FinalEstimate))
			if err != nil {
				rig.recordHelper(err)
				return nil, err
			}
			_ = receipt
			rig.sends.Add(1)
			return bf402SuccessStream(), nil
		})

		err := rig.execute(bf402PrincipalContext())
		require.Error(t, err)
		require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
		require.EqualValues(t, 1, rig.opens.Load(), "the backend open was reached with final facts")
		require.EqualValues(t, 0, rig.sends.Load(), "a funding shortfall cannot record a provider send")

		authorizes, _, registers, _ := control.snapshot()
		require.Len(t, authorizes, 1)
		require.Len(t, registers, 1, "account work is registered before authorization")
		require.Equal(t, []string{"register", "authorize"}, control.callOrder(), "registration precedes authorization")
		got := authorizes[0]
		require.Equal(t, bf402FinalEstimate, got.InputCeiling.Tokens)
		require.NotEqual(t, bf402CanonicalEstimate, got.InputCeiling.Tokens)
		require.Equal(t, finalDigest, got.RequestDigest)
		require.Equal(t, bf402BackendID, got.Backend)
		require.Equal(t, bf402ModelID, got.Model)
		require.Equal(t, bf402ProfileID, got.EconomicProfileID)
		require.Equal(t, bf402ProviderAccount, got.ProviderAccountRef)
		require.Equal(t, bf402Account, got.AccountID)
		require.Equal(t, metering.SubjectBLeg, got.Subject.Kind)
		require.Equal(t, bf402Store, got.Subject.StoreID)
		require.NotEmpty(t, got.Subject.BillingCallID)
		require.NotEmpty(t, got.Subject.BLegID)
		require.Equal(t, int64(1), got.SendOrdinal)
		require.Equal(t, 1, got.Multiplicity)
		require.Equal(t, bf402ExposureID, got.RootExposure.ExposureID)
		require.Equal(t, bf402QuoteID, got.RootExposure.QuoteID)
		require.Equal(t, got.RootExposure.ExposureID, got.ExpectedRootAdmission)
		require.True(t, got.Scope.PrincipalID.IsKnown(), "trusted customer scope is required")
		require.Equal(t, bf402Store, registers[0].StoreID)
		require.Equal(t, bf402Account, registers[0].AccountID)
		require.NotEmpty(t, registers[0].BLegID)
	})

	t.Run("one_use", func(t *testing.T) {
		control := &bf402Control{}
		rig := newBF402Rig(t, control)
		digest := bf402Digest("one-use-final-payload")
		rig.backend(1, func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			var wg sync.WaitGroup
			start := make(chan struct{})
			results := make([]error, 2)
			for i := range results {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					_, err := billing.BeforePreparedSend(ctx, bf402PreparedFacts(digest, bf402FinalEstimate))
					results[i] = err
					if err == nil {
						rig.sends.Add(1)
					}
				}(i)
			}
			close(start)
			wg.Wait()
			accepted := 0
			for _, err := range results {
				if err == nil {
					accepted++
					continue
				}
				require.ErrorIs(t, err, billing.ErrPreparedSendReplay)
			}
			require.Equal(t, 1, accepted, "one send identity permits exactly one permission")
			return bf402SuccessStream(), nil
		})

		require.NoError(t, rig.execute(bf402PrincipalContext()))
		require.EqualValues(t, 1, rig.sends.Load())
		authorizes, _, _, _ := control.snapshot()
		require.Len(t, authorizes, 1, "a duplicate identity must not reach the Authorize port twice")
		require.Equal(t, int64(1), authorizes[0].SendOrdinal)
	})

	t.Run("accounting_failure_terminal", func(t *testing.T) {
		// The attached control may return a valid accounting error whose cause
		// also carries ErrRecoverablePreOutput. The SDK wraps it as a financial
		// refusal; it must end the route without opening a second candidate or
		// performing a send.
		control := &bf402Control{}
		authorization := &bf402RecoverableAuthorization{bf402Control: control}
		rig := newBF402Rig(t, control)
		rig.ex.AttemptControl = authorization
		digest := bf402Digest("recoverable-accounting-failure")
		rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			rig.opens.Add(1)
			facts := bf402PreparedFacts(digest, bf402FinalEstimate)
			facts.Model = candidate.Primary.Model
			if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
				return nil, err
			}
			rig.sends.Add(1)
			return bf402SuccessStream(), nil
		})
		ctx := bf402PrincipalContext()
		call := canonicalPanicCall("call-bf402", bf402BackendID+":"+bf402ModelID+"|"+bf402BackendID+":second")
		stream, err := rig.ex.Execute(ctx, call)
		if err == nil {
			err = drainBF402Stream(ctx, stream)
		}
		require.Error(t, err)
		require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
		require.EqualValues(t, 1, rig.opens.Load(), "a financial refusal must not open another candidate")
		require.EqualValues(t, 0, rig.sends.Load(), "a financial refusal must not send")
	})

	t.Run("deadline_boundary", func(t *testing.T) {
		// Context deadline classification at the financial call site. An
		// authorization that entered while its context was live is terminal,
		// including a test grant returned after the leaf expired. A refusal
		// before authorization begins keeps ordinary leaf failover.
		for _, tc := range []struct {
			name        string
			mode        string
			leaf        string
			wantOpens   int32
			wantSends   int32
			wantEntries int32
			terminal    bool
			wantGrant   bool
		}{
			{"accounting_deadline_terminal", "own_deadline", "60", 1, 0, 1, true, false},
			{"leaf_deadline_during_authorization_terminal", "inflight_deadline", "1", 1, 0, 1, true, false},
			{"leaf_deadline_after_grant_terminal", "grant_then_deadline", "1", 1, 0, 1, true, true},
			{"pre_authorization_leaf_timeout_fails_over", "before_authorization", "1", 2, 1, 1, false, false},
		} {
			t.Run(tc.name, WithSimulatedDeadline(func(t *testing.T) {
				base := &bf402Control{}
				control := &bf402TimeoutAuthorization{bf402Control: base, mode: tc.mode}
				rig := newBF402Rig(t, base)
				rig.ex.AttemptControl = control
				rig.ex.Now = time.Now
				selector := "[ttft_timeout=" + tc.leaf + "]" + bf402BackendID + ":" + bf402ModelID + "|" + bf402BackendID + ":second"
				digest := bf402Digest("deadline-" + tc.name)
				rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					open := rig.opens.Add(1)
					if tc.mode == "before_authorization" && open == 1 {
						<-ctx.Done()
					}
					facts := bf402PreparedFacts(digest, bf402FinalEstimate)
					facts.Model = candidate.Primary.Model
					if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
						return nil, err
					}
					rig.sends.Add(1)
					return bf402SuccessStream(), nil
				})
				ctx := bf402PrincipalContext()
				stream, err := rig.ex.Execute(ctx, canonicalPanicCall("call-bf402", selector))
				if err == nil {
					err = drainBF402Stream(ctx, stream)
				}
				if tc.terminal {
					require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.True(t, control.enteredLive.Load(), "authorization must be entered while its context is live")
				} else {
					require.NoError(t, err)
				}
				_, dispositions, _, _ := base.snapshot()
				require.Empty(t, dispositions, "an ambiguous financial deadline never fabricates a disposition")
				if tc.wantGrant {
					authorizes, _, _, _ := base.snapshot()
					require.Len(t, authorizes, 1, "the test grant is retained")
				}
				require.EqualValues(t, tc.wantOpens, rig.opens.Load(), "opens")
				require.EqualValues(t, tc.wantSends, rig.sends.Load(), "sends")
				require.EqualValues(t, tc.wantEntries, control.entries.Load(), "authorization entries")
			}))
		}
	})

	t.Run("deadline_while_waiting_for_authorization_lock", WithSimulatedDeadline(func(t *testing.T) {
		// The pre-lock context check can observe a live context and then wait
		// for the owner mutex until the context deadline expires. The owner must
		// re-check after taking the lock and before creating a send identity, so
		// no accounting call starts after the deadline.
		base := &bf402Control{authorizeErr: context.DeadlineExceeded}
		attempt := &financialAttempt{
			control: base, storeID: bf402Store, accountID: bf402Account,
			callID: "call-bf402", bLegID: "leg-bf402", backend: bf402BackendID,
			model: bf402ModelID, wireModel: bf402ModelID,
			nextOrdinal: 1, sends: make(map[int64]*financialSend),
		}
		parent, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		ctx := &bf402DeadlineAfterCheck{Context: parent, checked: make(chan struct{}), resume: make(chan struct{})}
		result := make(chan error, 1)
		attempt.mu.Lock()
		go func() {
			_, err := attempt.PrepareSend(ctx, bf402PreparedFacts(bf402Digest("deadline-lock"), bf402FinalEstimate))
			result <- err
		}()
		select {
		case <-ctx.checked:
		case <-time.After(4 * time.Second):
			cancel()
			close(ctx.resume)
			attempt.mu.Unlock()
			t.Fatal("fixture did not reach the pre-lock deadline check")
		}
		<-parent.Done()
		close(ctx.resume)
		attempt.mu.Unlock()
		select {
		case err := <-result:
			require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
			require.ErrorIs(t, err, context.DeadlineExceeded)
		case <-time.After(4 * time.Second):
			t.Fatal("prepare did not return")
		}
		authorizes, dispositions, _, _ := base.snapshot()
		require.Empty(t, authorizes, "an expired context must not enter accounting")
		require.Empty(t, dispositions)
	}))

	t.Run("global_accounting_identity", func(t *testing.T) {
		// A live global TTFT budget must not replace an entered authorization's
		// typed accounting refusal and deadline cause.
		control := &bf402Control{authorizeErr: &billing.FinancialDenial{
			Code: billing.FinancialAccountingUnavailable, Cause: context.DeadlineExceeded,
		}}
		rig := newBF402Rig(t, control)
		rig.ex.Now = time.Now
		digest := bf402Digest("global-accounting-identity")
		rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			rig.opens.Add(1)
			require.NoError(t, ctx.Err())
			facts := bf402PreparedFacts(digest, bf402FinalEstimate)
			facts.Model = candidate.Primary.Model
			if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
				return nil, err
			}
			rig.sends.Add(1)
			return bf402SuccessStream(), nil
		})
		ctx := bf402PrincipalContext()
		call := canonicalPanicCall("call-bf402", "{ttft_timeout=60}"+bf402BackendID+":"+bf402ModelID+"|"+bf402BackendID+":second")
		stream, err := rig.ex.Execute(ctx, call)
		if err == nil {
			err = drainBF402Stream(ctx, stream)
		}
		require.Error(t, err)
		require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
		require.ErrorIs(t, err, billing.ErrAccountingUnavailable)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.False(t, errors.Is(err, aipapi.ErrTTFTTimeout), "financial identity must not be replaced by TTFT")
		authorizes, dispositions, _, unregisters := control.snapshot()
		require.Len(t, authorizes, 1)
		require.Empty(t, dispositions)
		require.Equal(t, 1, unregisters)
		require.EqualValues(t, 1, rig.opens.Load())
		require.EqualValues(t, 0, rig.sends.Load())
	})

	t.Run("registration_frozen_identity", func(t *testing.T) {
		// A registrar that synchronously cancels its handle with an
		// authoritative frozen-account denial must preserve that cause while
		// refusing before Open and unregistering exactly once.
		base := &bf402Control{}
		rig := newBF402Rig(t, base)
		rig.ex.AttemptControl = &bf402CancelRegistration{bf402Control: base}
		rig.backend(1, func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			rig.opens.Add(1)
			return bf402SuccessStream(), nil
		})
		err := rig.execute(bf402PrincipalContext())
		require.Error(t, err)
		require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
		require.ErrorIs(t, err, billing.ErrAccountFrozen)
		authorizes, _, registers, unregisters := base.snapshot()
		require.Empty(t, authorizes)
		require.Len(t, registers, 1)
		require.Equal(t, 1, unregisters)
		require.EqualValues(t, 0, rig.opens.Load())
	})

	t.Run("registration_timeout_boundary", func(t *testing.T) {
		// Only the exact BF402T signal, with the actual attempt context ended,
		// enters ordinary pre-authorization timeout handling: leaf failover may
		// fund a new candidate; global retains ErrTTFTTimeout. Bare V1 context
		// errors and late success remain terminal and never open or authorize.
		for _, tc := range []struct {
			name, mode, selector string
			wantErr              error
			wantTTFT             bool
			wantOpens            int32
			wantSends            int32
			wantAuth             int
			wantUnregisters      int
		}{
			{"leaf_signal", "signal", "[ttft_timeout=1]", nil, false, 1, 1, 1, 1},
			{"global_signal", "signal", "{ttft_timeout=1}", aipapi.ErrTTFTTimeout, true, 0, 0, 0, 0},
			{"leaf_bare_error", "error", "[ttft_timeout=1]", billing.ErrPreparedSendRefused, false, 0, 0, 0, 0},
			{"global_bare_error", "error", "{ttft_timeout=1}", billing.ErrPreparedSendRefused, false, 0, 0, 0, 0},
			{"leaf_late_success", "success", "[ttft_timeout=1]", billing.ErrPreparedSendRefused, false, 0, 0, 0, 1},
			{"global_late_success", "success", "{ttft_timeout=1}", billing.ErrPreparedSendRefused, false, 0, 0, 0, 1},
		} {
			t.Run(tc.name, WithSimulatedDeadline(func(t *testing.T) {
				base := &bf402Control{}
				registrar := &bf402RegistrationTimeout{bf402Control: base, mode: tc.mode}
				rig := newBF402Rig(t, base)
				rig.ex.AttemptControl = registrar
				rig.ex.Now = time.Now
				digest := bf402Digest("registration-timeout-" + tc.name)
				rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					rig.opens.Add(1)
					facts := bf402PreparedFacts(digest, bf402FinalEstimate)
					facts.Model = candidate.Primary.Model
					if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
						return nil, err
					}
					rig.sends.Add(1)
					return bf402SuccessStream(), nil
				})
				ctx := bf402PrincipalContext()
				stream, err := rig.ex.Execute(ctx, canonicalPanicCall("call-bf402", tc.selector+bf402BackendID+":"+bf402ModelID+"|"+bf402BackendID+":second"))
				if err == nil {
					err = drainBF402Stream(ctx, stream)
				}
				if tc.wantErr == nil {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, tc.wantErr)
				}
				require.Equal(t, tc.wantTTFT, errors.Is(err, aipapi.ErrTTFTTimeout))
				if tc.mode != "signal" {
					require.ErrorIs(t, err, context.DeadlineExceeded, "the terminal refusal retains the actual context error")
				}
				authorizes, dispositions, _, unregisters := base.snapshot()
				require.Len(t, authorizes, tc.wantAuth)
				require.Empty(t, dispositions)
				require.EqualValues(t, tc.wantOpens, rig.opens.Load())
				require.EqualValues(t, tc.wantSends, rig.sends.Load())
				require.Equal(t, tc.wantUnregisters, unregisters)
			}))
		}
	})

	t.Run("registration_denial_identity", func(t *testing.T) {
		// An authoritative financial denial or an independent port error that
		// coincides with the attempt deadline must stay terminal and retain its
		// identity; it is not ordinary registration-timeout failover.
		for _, tc := range []struct {
			name, mode string
			want       error
		}{
			{"frozen", "frozen", billing.ErrAccountFrozen},
			{"accounting", "accounting", billing.ErrAccountingUnavailable},
			{"independent", "independent", errBF402IndependentRegistration},
		} {
			t.Run(tc.name, WithSimulatedDeadline(func(t *testing.T) {
				base := &bf402Control{}
				registrar := &bf402RegistrationDenial{bf402Control: base, mode: tc.mode}
				rig := newBF402Rig(t, base)
				rig.ex.AttemptControl = registrar
				rig.ex.Now = time.Now
				rig.backend(1, func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					rig.opens.Add(1)
					return bf402SuccessStream(), nil
				})
				ctx := bf402PrincipalContext()
				stream, err := rig.ex.Execute(ctx, canonicalPanicCall("call-bf402", "[ttft_timeout=1]"+bf402BackendID+":"+bf402ModelID+"|"+bf402BackendID+":second"))
				if err == nil {
					err = drainBF402Stream(ctx, stream)
				}
				require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
				require.ErrorIs(t, err, tc.want)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				if tc.mode != "independent" {
					var denial *billing.FinancialDenial
					require.ErrorAs(t, err, &denial)
				}
				require.EqualValues(t, 0, rig.opens.Load())
				require.EqualValues(t, 0, rig.sends.Load())
				authorizes, _, registers, _ := base.snapshot()
				require.Empty(t, authorizes)
				require.Empty(t, registers)
				require.EqualValues(t, 1, registrar.calls.Load())
			}))
		}
	})

	t.Run("registration_errors", func(t *testing.T) {
		// Only the exact signal with an ended attempt context is context-only.
		// Bare, wrapped and joined signals, financial denials and independent
		// errors stay terminal even when the attempt deadline expires.
		for _, tc := range []struct {
			name, mode   string
			want         error
			wantDenial   bool
			wantDeadline bool
		}{
			{"bare_deadline", "bare_deadline", context.DeadlineExceeded, false, true},
			{"wrapped_signal", "wrapped_signal", billing.ErrRegistrationContextEnded, false, false},
			{"joined_signal", "joined_signal", billing.ErrAccountFrozen, false, false},
			{"financial_frozen", "frozen", billing.ErrAccountFrozen, true, true},
			{"financial_accounting", "accounting", billing.ErrAccountingUnavailable, true, true},
			{"independent", "independent", errBF402IndependentRegistration, false, true},
			{"exact_signal_live", "exact_signal_live", billing.ErrRegistrationContextEnded, false, false},
		} {
			t.Run(tc.name, WithSimulatedDeadline(func(t *testing.T) {
				base := &bf402Control{}
				registrar := &bf402RegistrationDirect{bf402Control: base, mode: tc.mode}
				rig := newBF402Rig(t, base)
				rig.ex.AttemptControl = registrar
				rig.ex.Now = time.Now
				rig.backend(1, func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					rig.opens.Add(1)
					return bf402SuccessStream(), nil
				})
				ctx := bf402PrincipalContext()
				stream, err := rig.ex.Execute(ctx, canonicalPanicCall("call-bf402", "[ttft_timeout=1]"+bf402BackendID+":"+bf402ModelID+"|"+bf402BackendID+":second"))
				if err == nil {
					err = drainBF402Stream(ctx, stream)
				}
				require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
				require.ErrorIs(t, err, tc.want)
				if tc.wantDeadline {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				}
				require.False(t, errors.Is(err, aipapi.ErrTTFTTimeout), "a terminal registration error must not become TTFT")
				if tc.wantDenial {
					var denial *billing.FinancialDenial
					require.ErrorAs(t, err, &denial)
				}
				require.EqualValues(t, 0, rig.opens.Load())
				require.EqualValues(t, 0, rig.sends.Load())
				authorizes, dispositions, registers, unregisters := base.snapshot()
				require.Empty(t, authorizes)
				require.Empty(t, dispositions)
				require.Empty(t, registers)
				require.Equal(t, 0, unregisters)
				require.EqualValues(t, 1, registrar.calls.Load())
			}))
		}
	})

	t.Run("registration_cause_order", func(t *testing.T) {
		// The separately registered cause is captured before the classification
		// decision. Caller-first and registered-first schedules retain a freeze;
		// a financial-looking caller cause alone remains caller cancellation; a
		// post-decision cause cannot change the result.
		for _, tc := range []struct {
			name, mode string
			wantErr    error
			wantCaller bool
			wantOpens  int32
			wantSends  int32
			wantAuth   int
		}{
			{"caller_first_registered_freeze", "caller_first", billing.ErrAccountFrozen, false, 0, 0, 0},
			{"registered_first_freeze", "registered_first", billing.ErrAccountFrozen, false, 0, 0, 0},
			{"caller_only_financial_looking", "caller_only", nil, true, 0, 0, 0},
			{"post_decision_cause_ignored", "post_decision", nil, false, 1, 1, 1},
		} {
			t.Run(tc.name, WithSimulatedDeadline(func(t *testing.T) {
				base := &bf402Control{}
				parent, cancelCaller := context.WithCancelCause(bf402PrincipalContext())
				defer cancelCaller(nil)
				late := make(chan struct{})
				lateDone := make(chan struct{})
				registrar := &bf402RegistrationCauseOrder{
					bf402Control: base, mode: tc.mode, cancelCaller: cancelCaller, late: late, lateDone: lateDone,
				}
				rig := newBF402Rig(t, base)
				rig.ex.AttemptControl = registrar
				rig.ex.Now = time.Now
				digest := bf402Digest("registration-cause-order-" + tc.name)
				rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					rig.opens.Add(1)
					facts := bf402PreparedFacts(digest, bf402FinalEstimate)
					facts.Model = candidate.Primary.Model
					if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
						return nil, err
					}
					rig.sends.Add(1)
					return bf402SuccessStream(), nil
				})
				stream, err := rig.ex.Execute(parent, canonicalPanicCall("call-bf402", "[ttft_timeout=1]"+bf402BackendID+":"+bf402ModelID+"|"+bf402BackendID+":second"))
				if err == nil {
					err = drainBF402Stream(parent, stream)
				}
				switch {
				case tc.mode == "post_decision":
					close(late)
					<-lateDone
					require.NoError(t, err, "a post-decision freeze cannot retroactively change the result")
				case tc.wantCaller:
					require.ErrorIs(t, err, context.Canceled)
					require.False(t, errors.Is(err, billing.ErrPreparedSendRefused), "caller cancellation is not a financial refusal")
					require.False(t, errors.Is(err, billing.ErrAccountFrozen), "a caller cause is not a registered refusal")
				default:
					require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
					require.ErrorIs(t, err, tc.wantErr)
					var denial *billing.FinancialDenial
					require.ErrorAs(t, err, &denial)
				}
				authorizes, dispositions, _, unregisters := base.snapshot()
				require.Len(t, authorizes, tc.wantAuth)
				require.Empty(t, dispositions)
				require.EqualValues(t, tc.wantOpens, rig.opens.Load())
				require.EqualValues(t, tc.wantSends, rig.sends.Load())
				if tc.mode == "post_decision" {
					require.Equal(t, 1, unregisters, "only the later candidate's registration is released")
				} else {
					require.Equal(t, 0, unregisters)
				}
			}))
		}
	})

	t.Run("registration_post_open_cause", func(t *testing.T) {
		// A registered cause that arrives after a successful registration but
		// before Open's outcome is decided must remain terminal and keep its
		// identity. A caller-inherited financial-looking cause alone stays caller
		// cancellation; the legacy no-control path is unchanged.
		for _, tc := range []struct {
			name, mode, selector string
			legacy               bool
			wantFreeze           bool
			wantIndependent      bool
		}{
			{"leaf_then_registered_freeze", "leaf_freeze", "[ttft_timeout=1]", false, true, false},
			{"caller_then_registered_freeze", "caller_freeze", "[ttft_timeout=60]", false, true, false},
			{"leaf_then_registered_independent", "leaf_independent", "[ttft_timeout=1]", false, false, true},
			{"caller_financial_cause_only", "caller_financial", "[ttft_timeout=60]", false, false, false},
			{"legacy_caller_financial_cause_only", "caller_financial", "[ttft_timeout=60]", true, false, false},
		} {
			t.Run(tc.name, WithSimulatedDeadline(func(t *testing.T) {
				control := &bf402Control{}
				rig := newBF402Rig(t, control)
				rig.ex.Now = time.Now
				if tc.legacy {
					rig.ex.AttemptControl = nil
				}
				parent, cancelCaller := context.WithCancelCause(bf402PrincipalContext())
				defer cancelCaller(nil)
				rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					rig.opens.Add(1)
					if candidate.Primary.Model == "second" {
						facts := bf402PreparedFacts(bf402Digest("post-open-cause"), bf402FinalEstimate)
						facts.Model = candidate.Primary.Model
						if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
							return nil, err
						}
						rig.sends.Add(1)
						return bf402SuccessStream(), nil
					}
					switch tc.mode {
					case "caller_freeze":
						cancelCaller(errors.New("caller canceled first"))
					case "caller_financial":
						cancelCaller(&billing.FinancialDenial{Code: billing.FinancialAccountFrozen})
					}
					<-ctx.Done()
					if tc.wantFreeze || tc.wantIndependent {
						control.mu.Lock()
						cancelRegistered := control.cancel
						control.mu.Unlock()
						require.NotNil(t, cancelRegistered)
						if tc.wantFreeze {
							cancelRegistered(&billing.FinancialDenial{Code: billing.FinancialAccountFrozen})
						} else {
							cancelRegistered(errBF402IndependentRegistration)
						}
					}
					return nil, ctx.Err()
				})
				stream, err := rig.ex.Execute(parent, canonicalPanicCall("call-bf402", tc.selector+bf402BackendID+":"+bf402ModelID+"|"+bf402BackendID+":second"))
				if err == nil {
					err = drainBF402Stream(parent, stream)
				}
				switch {
				case tc.wantFreeze:
					require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
					require.ErrorIs(t, err, billing.ErrAccountFrozen)
					require.False(t, errors.Is(err, aipapi.ErrTTFTTimeout))
				case tc.wantIndependent:
					require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
					require.ErrorIs(t, err, errBF402IndependentRegistration)
					// The backend joined its own open-context error: that is the
					// detachable provider transport, whose TTFT expiry is the
					// scope's cancellation now. The owner keeps the deadline
					// identity for registration and refusal classification.
					require.ErrorIs(t, err, context.Canceled)
					require.False(t, errors.Is(err, aipapi.ErrTTFTTimeout))
				default:
					require.ErrorIs(t, err, context.Canceled)
					require.False(t, errors.Is(err, billing.ErrPreparedSendRefused))
					require.False(t, errors.Is(err, billing.ErrAccountFrozen))
				}
				authorizes, dispositions, _, _ := control.snapshot()
				require.Empty(t, authorizes, "no post-cancellation authorization")
				require.Empty(t, dispositions, "no fabricated unpaid disposition")
				require.EqualValues(t, 1, rig.opens.Load(), "only the first candidate opened")
				require.EqualValues(t, 0, rig.sends.Load(), "no fake second send")
			}))
		}
	})

	t.Run("presend_refusal_deadline", func(t *testing.T) {
		// A real prepared-send refusal joined with a deadline stays terminal and
		// keeps its identities; only a pure context-only pre-authorization end
		// retains the ordinary leaf/global/caller outcomes.
		for _, tc := range []struct {
			name, selector string
			denial         bool
			independent    bool
			contextOnly    bool
			caller         bool
			wantTTFT       bool
			wantCaller     bool
		}{
			{"invalid_facts_leaf", "[ttft_timeout=1]", false, false, false, false, false, false},
			{"invalid_facts_global", "{ttft_timeout=1}", false, false, false, false, false, false},
			{"financial_denial_leaf", "[ttft_timeout=1]", true, false, false, false, false, false},
			{"mixed_independent_leaf", "[ttft_timeout=1]", false, true, false, false, false, false},
			{"context_only_global", "{ttft_timeout=1}", false, false, true, false, true, false},
			{"context_only_caller", "[ttft_timeout=60]", false, false, true, true, false, true},
		} {
			t.Run(tc.name, WithSimulatedDeadline(func(t *testing.T) {
				control := &bf402Control{}
				rig := newBF402Rig(t, control)
				rig.ex.Now = time.Now
				parent := bf402PrincipalContext()
				var cancelCaller context.CancelCauseFunc
				if tc.caller {
					parent, cancelCaller = context.WithCancelCause(parent)
				}
				rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					rig.opens.Add(1)
					facts := bf402PreparedFacts(bf402Digest("presend-refusal"), bf402FinalEstimate)
					facts.Model = candidate.Primary.Model
					if candidate.Primary.Model == "second" {
						if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
							return nil, err
						}
						rig.sends.Add(1)
						return bf402SuccessStream(), nil
					}
					if tc.contextOnly {
						if tc.caller {
							cancelCaller(errors.New("caller canceled first"))
						}
						<-ctx.Done()
						_, refusal := billing.BeforePreparedSend(ctx, facts)
						return nil, refusal
					}
					var refusal error
					switch {
					case tc.denial:
						refusal = errors.Join(billing.ErrPreparedSendRefused, &billing.FinancialDenial{Code: billing.FinancialAccountFrozen})
					case tc.independent:
						refusal = fmt.Errorf("%w: %w", billing.ErrPreparedSendRefused, errBF402IndependentAuthorize)
					default:
						facts.InputCeiling.Present = false
						_, refusal = billing.BeforePreparedSend(ctx, facts)
						require.ErrorIs(t, refusal, billing.ErrPreparedSendRefused)
					}
					<-ctx.Done()
					return nil, errors.Join(refusal, ctx.Err())
				})
				stream, err := rig.ex.Execute(parent, canonicalPanicCall("call-bf402", tc.selector+bf402BackendID+":"+bf402ModelID+"|"+bf402BackendID+":second"))
				if err == nil {
					err = drainBF402Stream(parent, stream)
				}
				switch {
				case tc.wantTTFT:
					require.ErrorIs(t, err, aipapi.ErrTTFTTimeout)
				case tc.wantCaller:
					require.ErrorIs(t, err, context.Canceled)
					require.False(t, errors.Is(err, aipapi.ErrTTFTTimeout))
				default:
					require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
					// The backend joined the error of the context it ran under:
					// that is the detachable provider transport, whose TTFT
					// expiry is the scope's cancellation. Registration,
					// authorization and refusal classification keep the owner's
					// deadline identity.
					require.ErrorIs(t, err, context.Canceled)
					require.False(t, errors.Is(err, aipapi.ErrTTFTTimeout), "a real refusal must not become a global TTFT timeout")
					if tc.denial {
						require.ErrorIs(t, err, billing.ErrAccountFrozen)
					}
					if tc.independent {
						require.ErrorIs(t, err, errBF402IndependentAuthorize)
					}
				}
				authorizes, dispositions, _, _ := control.snapshot()
				require.Empty(t, authorizes, "a refused attempt is not authorized")
				require.Empty(t, dispositions, "no fabricated unpaid disposition")
				require.EqualValues(t, 1, rig.opens.Load(), "only the refused first candidate opened")
				require.EqualValues(t, 0, rig.sends.Load(), "no second fake send")
			}))
		}
	})

	t.Run("caller_only_prepare", func(t *testing.T) {
		// A pure caller cancellation observed by the actual BeforePreparedSend
		// helper is caller termination, not the SDK's financial-refusal class.
		for _, tc := range []struct {
			name  string
			cause error
		}{
			{"custom_caller_cause", errors.New("caller canceled")},
			{"financial_looking_caller_cause", &billing.FinancialDenial{Code: billing.FinancialAccountFrozen}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				control := &bf402Control{}
				rig := newBF402Rig(t, control)
				rig.ex.Now = time.Now
				parent, cancelCaller := context.WithCancelCause(bf402PrincipalContext())
				defer cancelCaller(nil)
				rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					rig.opens.Add(1)
					cancelCaller(tc.cause)
					<-ctx.Done()
					facts := bf402PreparedFacts(bf402Digest("caller-only-prepare"), bf402FinalEstimate)
					facts.Model = candidate.Primary.Model
					_, err := billing.BeforePreparedSend(ctx, facts)
					return nil, err
				})
				stream, err := rig.ex.Execute(parent, canonicalPanicCall("call-bf402", "[ttft_timeout=60]"+bf402BackendID+":"+bf402ModelID+"|"+bf402BackendID+":second"))
				if err == nil {
					err = drainBF402Stream(parent, stream)
				}
				require.ErrorIs(t, err, context.Canceled)
				require.False(t, errors.Is(err, billing.ErrPreparedSendRefused), "pure caller cancellation is not a financial refusal")
				require.False(t, errors.Is(err, billing.ErrAccountFrozen))
				require.False(t, errors.Is(err, aipapi.ErrTTFTTimeout))
				authorizes, dispositions, _, _ := control.snapshot()
				require.Empty(t, authorizes)
				require.Empty(t, dispositions)
				require.EqualValues(t, 1, rig.opens.Load())
				require.EqualValues(t, 0, rig.sends.Load())
			})
		}
	})

	t.Run("binding_failure_registered_cause", func(t *testing.T) {
		// A registered financial cause received before the evidence-binding
		// decision is terminal and preserves the binding failure identity. The
		// no-cause control keeps ordinary binding-panic failover.
		for _, tc := range []struct {
			name                 string
			freeze               bool
			wantErr              bool
			wantOpens, wantSends int32
			wantAuth, wantRegs   int
			wantUnregs           int
		}{
			{"registered_freeze_terminal", true, true, 1, 1, 1, 1, 1},
			{"no_registered_cause_failover", false, false, 2, 2, 2, 2, 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				control := &bf402Control{}
				rig := newBF402Rig(t, control)
				var firstStream *panicBinderStream
				rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					rig.opens.Add(1)
					facts := bf402PreparedFacts(bf402Digest("binding-cause"), bf402FinalEstimate)
					facts.Model = candidate.Primary.Model
					if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
						return nil, err
					}
					rig.sends.Add(1)
					if candidate.Primary.Model != "second" {
						if tc.freeze {
							control.mu.Lock()
							cancel := control.cancel
							control.mu.Unlock()
							require.NotNil(t, cancel)
							cancel(&billing.FinancialDenial{Code: billing.FinancialAccountFrozen})
						}
						firstStream = &panicBinderStream{ManagedEventStream: bf402SuccessStream()}
						return firstStream, nil
					}
					return bf402SuccessStream(), nil
				})
				ctx := bf402PrincipalContext()
				stream, err := rig.ex.Execute(ctx, canonicalPanicCall("call-bf402", bf402BackendID+":"+bf402ModelID+"|"+bf402BackendID+":second"))
				if err == nil {
					err = drainBF402Stream(ctx, stream)
				}
				if tc.wantErr {
					require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
					require.ErrorIs(t, err, billing.ErrAccountFrozen)
					require.ErrorIs(t, err, aipapi.ErrRecoverablePreOutput)
					require.True(t, aipapi.IsRecoverablePreOutput(err))
				} else {
					require.NoError(t, err)
				}
				authorizes, dispositions, registers, unregisters := control.snapshot()
				require.Len(t, authorizes, tc.wantAuth)
				require.Len(t, registers, tc.wantRegs)
				require.Equal(t, tc.wantUnregs, unregisters)
				require.Empty(t, dispositions, "no fabricated unpaid disposition")
				require.EqualValues(t, tc.wantOpens, rig.opens.Load())
				require.EqualValues(t, tc.wantSends, rig.sends.Load())
				require.NotNil(t, firstStream)
				require.EqualValues(t, 1, firstStream.closes.Load(), "acquired stream is closed exactly once")
				rig.sink.mu.Lock()
				require.NotEmpty(t, rig.sink.legs)
				require.Equal(t, "failed", string(rig.sink.legs[0].Outcome), "invoked Open remains Failed")
				rig.sink.mu.Unlock()
			})
		}
	})

	t.Run("registration_cleanup", func(t *testing.T) {
		// A direct neutral port makes the runtime the first receiver. An inverse
		// returned with an error and a late-acquired inverse are released once,
		// never authorize or Open the expired attempt, and invent no unpaid proof.
		for _, tc := range []struct {
			name, mode, selector string
			wantErr              error
			wantCaller           bool
			wantOpens            int32
			wantSends            int32
			wantAuth             int
			wantUnregisters      int
		}{
			{"signal_inverse_leaf", "signal_inverse", "[ttft_timeout=1]", nil, false, 1, 1, 1, 2},
			{"signal_inverse_global", "signal_inverse", "{ttft_timeout=1}", aipapi.ErrTTFTTimeout, false, 0, 0, 0, 1},
			{"signal_inverse_custom_cancel", "signal_inverse_custom_cancel", "[ttft_timeout=60]", nil, true, 0, 0, 0, 1},
			{"independent_inverse", "independent_inverse", "[ttft_timeout=1]", billing.ErrPreparedSendRefused, false, 0, 0, 0, 1},
			{"bare_inverse", "bare_inverse", "[ttft_timeout=1]", billing.ErrPreparedSendRefused, false, 0, 0, 0, 1},
			{"late_success", "late_success", "[ttft_timeout=1]", billing.ErrPreparedSendRefused, false, 0, 0, 0, 1},
			{"late_success_custom_cancel", "late_success_custom_cancel", "[ttft_timeout=60]", billing.ErrPreparedSendRefused, false, 0, 0, 0, 1},
		} {
			t.Run(tc.name, WithSimulatedDeadline(func(t *testing.T) {
				base := &bf402Control{}
				parent, cancelCaller := context.WithCancelCause(bf402PrincipalContext())
				defer cancelCaller(nil)
				registrar := &bf402RegistrationCleanup{bf402Control: base, mode: tc.mode, cancelCaller: cancelCaller}
				rig := newBF402Rig(t, base)
				rig.ex.AttemptControl = registrar
				rig.ex.Now = time.Now
				digest := bf402Digest("registration-cleanup-" + tc.name)
				rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					rig.opens.Add(1)
					facts := bf402PreparedFacts(digest, bf402FinalEstimate)
					facts.Model = candidate.Primary.Model
					if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
						return nil, err
					}
					rig.sends.Add(1)
					return bf402SuccessStream(), nil
				})
				stream, err := rig.ex.Execute(parent, canonicalPanicCall("call-bf402", tc.selector+bf402BackendID+":"+bf402ModelID+"|"+bf402BackendID+":second"))
				if err == nil {
					err = drainBF402Stream(parent, stream)
				}
				switch {
				case tc.wantCaller:
					require.ErrorIs(t, err, context.Canceled)
					require.False(t, errors.Is(err, billing.ErrPreparedSendRefused))
				case tc.wantErr == nil:
					require.NoError(t, err)
				default:
					require.ErrorIs(t, err, tc.wantErr)
				}
				authorizes, dispositions, _, unregisters := base.snapshot()
				require.Len(t, authorizes, tc.wantAuth)
				require.Empty(t, dispositions, "no registration result fabricates unpaid evidence")
				require.EqualValues(t, tc.wantOpens, rig.opens.Load())
				require.EqualValues(t, tc.wantSends, rig.sends.Load())
				require.Equal(t, tc.wantUnregisters, unregisters)
			}))
		}
	})

	t.Run("registered_freeze_identity", func(t *testing.T) {
		// The registered cancellation handle must carry an authoritative freeze
		// through preparation, Authorize cancellation, an independent Authorize
		// error, and a returned grant. No send or disposition is produced.
		for _, tc := range []struct {
			name, mode string
			wantAuth   int
		}{
			{"after_registration", "", 0},
			{"authorize_cancellation", "cancel", 1},
			{"independent_authorize_error", "independent", 1},
			{"grant_returned", "grant", 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				base := &bf402Control{}
				rig := newBF402Rig(t, base)
				if tc.mode != "" {
					rig.ex.AttemptControl = &bf402FreezeAuthorization{bf402Control: base, mode: tc.mode}
				}
				digest := bf402Digest("registered-freeze-" + tc.name)
				rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					rig.opens.Add(1)
					if tc.mode == "" {
						base.mu.Lock()
						cancel := base.cancel
						base.mu.Unlock()
						cancel(&billing.FinancialDenial{Code: billing.FinancialAccountFrozen})
					}
					facts := bf402PreparedFacts(digest, bf402FinalEstimate)
					facts.Model = candidate.Primary.Model
					if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
						return nil, err
					}
					rig.sends.Add(1)
					return bf402SuccessStream(), nil
				})
				err := rig.execute(bf402PrincipalContext())
				require.ErrorIs(t, err, billing.ErrAccountFrozen)
				var denial *billing.FinancialDenial
				require.ErrorAs(t, err, &denial)
				if tc.mode == "independent" {
					require.ErrorIs(t, err, errBF402IndependentAuthorize)
				}
				authorizes, dispositions, _, unregisters := base.snapshot()
				require.Len(t, authorizes, tc.wantAuth)
				require.Empty(t, dispositions)
				require.EqualValues(t, 0, rig.sends.Load())
				require.Equal(t, 1, unregisters)
			})
		}
	})

	t.Run("freeze_deadline_overlap", func(t *testing.T) {
		// An authoritative freeze must survive a deadline that overlaps it:
		// during RegisterWork (before the registrar returns ctx.Err()), and
		// after registration before authorization for both the typed denial and
		// the standalone sentinel forms.
		for _, tc := range []struct {
			name               string
			selector           string
			duringRegistration bool
			sentinel           bool
			wantRegisters      int
			wantUnregisters    int
		}{
			{"registration_leaf", "[ttft_timeout=1]", true, false, 0, 0},
			{"registration_global", "{ttft_timeout=1}", true, false, 0, 0},
			{"post_registration_denial_leaf", "[ttft_timeout=60]", false, false, 1, 1},
			{"post_registration_denial_global", "{ttft_timeout=60}", false, false, 1, 1},
			{"post_registration_sentinel_leaf", "[ttft_timeout=60]", false, true, 1, 1},
			{"post_registration_sentinel_global", "{ttft_timeout=60}", false, true, 1, 1},
		} {
			t.Run(tc.name, WithSimulatedDeadline(func(t *testing.T) {
				base := &bf402Control{}
				rig := newBF402Rig(t, base)
				rig.ex.Now = time.Now
				var registrar *bf402RegistrationFreeze
				if tc.duringRegistration {
					registrar = &bf402RegistrationFreeze{bf402Control: base}
					rig.ex.AttemptControl = registrar
				}
				digest := bf402Digest("freeze-overlap-" + tc.name)
				rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					open := rig.opens.Add(1)
					if open == 1 && !tc.duringRegistration {
						base.mu.Lock()
						cancel := base.cancel
						base.mu.Unlock()
						if tc.sentinel {
							cancel(errors.Join(billing.ErrAccountFrozen, context.DeadlineExceeded))
						} else {
							cancel(&billing.FinancialDenial{Code: billing.FinancialAccountFrozen, Cause: context.DeadlineExceeded})
						}
					}
					facts := bf402PreparedFacts(digest, bf402FinalEstimate)
					facts.Model = candidate.Primary.Model
					if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
						return nil, err
					}
					rig.sends.Add(1)
					return bf402SuccessStream(), nil
				})
				ctx := bf402PrincipalContext()
				stream, err := rig.ex.Execute(ctx, canonicalPanicCall("call-bf402", tc.selector+bf402BackendID+":"+bf402ModelID+"|"+bf402BackendID+":second"))
				if err == nil {
					err = drainBF402Stream(ctx, stream)
				}
				require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
				require.ErrorIs(t, err, billing.ErrAccountFrozen)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.False(t, errors.Is(err, aipapi.ErrTTFTTimeout))
				if !tc.sentinel {
					var denial *billing.FinancialDenial
					require.ErrorAs(t, err, &denial)
				}
				authorizes, dispositions, registers, unregisters := base.snapshot()
				require.Empty(t, authorizes)
				require.Empty(t, dispositions)
				require.Len(t, registers, tc.wantRegisters)
				require.Equal(t, tc.wantUnregisters, unregisters)
				require.EqualValues(t, 0, rig.sends.Load())
				if tc.duringRegistration {
					require.EqualValues(t, 1, registrar.calls.Load())
					require.EqualValues(t, 0, rig.opens.Load())
				} else {
					require.EqualValues(t, 1, rig.opens.Load())
				}
			}))
		}
	})

	t.Run("freeze_before_prepared_helper", func(t *testing.T) {
		// A backend may exit on registered cancellation before it calls the
		// helper. The open boundary must retain the frozen cause (typed or
		// sentinel), keep independent backend errors, and not fabricate a
		// financial refusal for an ordinary custom caller cancellation.
		for _, tc := range []struct {
			name, selector string
			returnCause    bool
			sentinel       bool
			customCaller   bool
			independent    bool
		}{
			{"backend_context_error", "[ttft_timeout=60]", false, false, false, false},
			{"backend_cause_leaf", "[ttft_timeout=60]", true, false, false, false},
			{"backend_cause_global", "{ttft_timeout=60}", true, false, false, false},
			{"sentinel_leaf", "[ttft_timeout=60]", false, true, false, false},
			{"sentinel_global", "{ttft_timeout=60}", false, true, false, false},
			{"custom_caller_cancellation", "[ttft_timeout=60]", false, false, true, false},
			{"independent_backend_error_with_freeze", "[ttft_timeout=60]", false, false, false, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				base := &bf402Control{}
				rig := newBF402Rig(t, base)
				rig.ex.Now = time.Now
				parent := bf402PrincipalContext()
				var cancelCaller context.CancelCauseFunc
				if tc.customCaller {
					parent, cancelCaller = context.WithCancelCause(parent)
				}
				digest := bf402Digest("early-open-" + tc.name)
				rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					if rig.opens.Add(1) == 1 {
						if tc.customCaller {
							cancelCaller(errors.New("caller custom cancellation"))
							return nil, ctx.Err()
						}
						base.mu.Lock()
						cancel := base.cancel
						base.mu.Unlock()
						switch {
						case tc.sentinel:
							cancel(errors.Join(billing.ErrAccountFrozen, context.DeadlineExceeded))
						case tc.independent:
							cancel(&billing.FinancialDenial{Code: billing.FinancialAccountFrozen})
							return nil, fmt.Errorf("backend independent: %w", errors.Join(errBF402IndependentAuthorize, ctx.Err()))
						default:
							denial := &billing.FinancialDenial{Code: billing.FinancialAccountFrozen}
							if tc.returnCause {
								denial.Cause = context.DeadlineExceeded
							}
							cancel(denial)
						}
						if tc.returnCause || tc.sentinel {
							return nil, context.Cause(ctx)
						}
						return nil, ctx.Err()
					}
					facts := bf402PreparedFacts(digest, bf402FinalEstimate)
					facts.Model = candidate.Primary.Model
					if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
						return nil, err
					}
					rig.sends.Add(1)
					return bf402SuccessStream(), nil
				})
				stream, err := rig.ex.Execute(parent, canonicalPanicCall("call-bf402", tc.selector+bf402BackendID+":"+bf402ModelID+"|"+bf402BackendID+":second"))
				if err == nil {
					err = drainBF402Stream(parent, stream)
				}
				require.Error(t, err)
				if tc.customCaller {
					require.False(t, errors.Is(err, billing.ErrAccountFrozen), "ordinary custom cancellation is not financial")
				} else {
					require.ErrorIs(t, err, billing.ErrAccountFrozen)
					if !tc.sentinel {
						var denial *billing.FinancialDenial
						require.ErrorAs(t, err, &denial)
					}
					if tc.returnCause || tc.sentinel {
						require.ErrorIs(t, err, context.DeadlineExceeded)
					}
					require.False(t, errors.Is(err, aipapi.ErrTTFTTimeout))
				}
				if tc.independent {
					require.ErrorIs(t, err, errBF402IndependentAuthorize)
				}
				require.EqualValues(t, 1, rig.opens.Load())
				require.EqualValues(t, 0, rig.sends.Load())
				authorizes, dispositions, registers, unregisters := base.snapshot()
				require.Empty(t, authorizes)
				require.Empty(t, dispositions)
				require.Len(t, registers, 1)
				require.Equal(t, 1, unregisters)
				rig.sink.mu.Lock()
				require.Len(t, rig.sink.legs, 1)
				require.Equal(t, "failed", string(rig.sink.legs[0].Outcome), "Open was invoked, so the leg is potentially started")
				rig.sink.mu.Unlock()
			})
		}
	})

	t.Run("freeze_after_prepared_refusal", func(t *testing.T) {
		// The helper may return an independent prepared-send refusal and the
		// registered handle may then freeze before Open returns it. Both the
		// existing refusal/port error and the authoritative frozen cause must
		// survive, with no retry or send.
		for _, tc := range []struct {
			name, selector string
			portErr        error
		}{
			{"independent", "[ttft_timeout=60]", errBF402IndependentAuthorize},
			{"deadline_leaf", "[ttft_timeout=60]", context.DeadlineExceeded},
			{"deadline_global", "{ttft_timeout=60}", context.DeadlineExceeded},
		} {
			t.Run(tc.name, func(t *testing.T) {
				base := &bf402Control{authorizeErr: tc.portErr}
				rig := newBF402Rig(t, base)
				rig.ex.Now = time.Now
				digest := bf402Digest("prepared-refusal-freeze-" + tc.name)
				rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					rig.opens.Add(1)
					facts := bf402PreparedFacts(digest, bf402FinalEstimate)
					facts.Model = candidate.Primary.Model
					_, err := billing.BeforePreparedSend(ctx, facts)
					require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
					require.ErrorIs(t, err, tc.portErr)
					base.mu.Lock()
					cancel := base.cancel
					base.mu.Unlock()
					cancel(&billing.FinancialDenial{Code: billing.FinancialAccountFrozen})
					return nil, err
				})
				ctx := bf402PrincipalContext()
				stream, err := rig.ex.Execute(ctx, canonicalPanicCall("call-bf402", tc.selector+bf402BackendID+":"+bf402ModelID+"|"+bf402BackendID+":second"))
				if err == nil {
					err = drainBF402Stream(ctx, stream)
				}
				require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
				require.ErrorIs(t, err, billing.ErrAccountFrozen)
				require.ErrorIs(t, err, tc.portErr)
				var denial *billing.FinancialDenial
				require.ErrorAs(t, err, &denial)
				require.Equal(t, billing.FinancialAccountFrozen, denial.Code)
				require.False(t, errors.Is(err, aipapi.ErrTTFTTimeout))
				require.EqualValues(t, 1, rig.opens.Load())
				require.EqualValues(t, 0, rig.sends.Load())
				authorizes, dispositions, registers, unregisters := base.snapshot()
				require.Len(t, authorizes, 1)
				require.Empty(t, dispositions)
				require.Len(t, registers, 1)
				require.Equal(t, 1, unregisters)
				rig.sink.mu.Lock()
				require.Len(t, rig.sink.legs, 1)
				require.Equal(t, "failed", string(rig.sink.legs[0].Outcome))
				rig.sink.mu.Unlock()
			})
		}
	})

	t.Run("unresolved_second_send", func(t *testing.T) {
		// The initial supported profile keeps at most one unresolved payable
		// send per B-leg: a different final request cannot mint a second ordinal
		// while the first permission is unresolved.
		control := &bf402Control{}
		rig := newBF402Rig(t, control)
		firstDigest := bf402Digest("first-final-payload")
		secondDigest := bf402Digest("different-final-payload")
		rig.backend(1, func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			if _, err := billing.BeforePreparedSend(ctx, bf402PreparedFacts(firstDigest, bf402FinalEstimate)); err != nil {
				return nil, err
			}
			rig.sends.Add(1)
			_, err := billing.BeforePreparedSend(ctx, bf402PreparedFacts(secondDigest, bf402FinalEstimate))
			rig.recordHelper(err)
			return bf402SuccessStream(), nil
		})

		require.NoError(t, rig.execute(bf402PrincipalContext()))
		require.EqualValues(t, 1, rig.sends.Load(), "only the first permission became a send")
		errs := rig.helperErrors()
		require.Len(t, errs, 1)
		require.ErrorIs(t, errs[0], billing.ErrPreparedSendRefused)
		authorizes, _, _, _ := control.snapshot()
		require.Len(t, authorizes, 1)
		require.Equal(t, int64(1), authorizes[0].SendOrdinal)
	})

	t.Run("proven_unpaid_advance", func(t *testing.T) {
		// A new ordinal is refused until the committed proven-unpaid receipt.
		// The legal evidence_pending -> proven_unpaid transition is delegated to
		// the BF401/BF305 authority; only its successful proof unlocks the retry.
		control := &bf402Control{}
		rig := newBF402Rig(t, control)
		digest := bf402Digest("retry-final-payload")
		rig.backend(1, func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			first, err := billing.BeforePreparedSend(ctx, bf402PreparedFacts(digest, bf402FinalEstimate))
			if err != nil {
				return nil, err
			}
			if err := billing.RecordPreparedSendDisposition(ctx, first, billing.PreparedSendDisposition{State: billing.SendDispositionEvidencePending}); err != nil {
				return nil, err
			}
			_, pendingErr := billing.BeforePreparedSend(ctx, bf402PreparedFacts(digest, bf402FinalEstimate))
			rig.recordHelper(pendingErr)
			unpaid := billing.PreparedSendDisposition{
				State: billing.SendDispositionProvenUnpaid, EvidenceKey: "provider-unpaid-proof", ReasonCode: "provider_auth",
			}
			if err := billing.RecordPreparedSendDisposition(ctx, first, unpaid); err != nil {
				return nil, fmt.Errorf("pending to unpaid: %w", err)
			}
			// The exact committed proof replay is inert, not a second transition.
			if err := billing.RecordPreparedSendDisposition(ctx, first, unpaid); err != nil {
				return nil, err
			}
			second, err := billing.BeforePreparedSend(ctx, bf402PreparedFacts(digest, bf402FinalEstimate))
			if err != nil {
				return nil, err
			}
			rig.mu.Lock()
			rig.retryOrdinal = second.SendOrdinal
			rig.mu.Unlock()
			rig.sends.Add(1)
			return bf402SuccessStream(), nil
		})

		require.NoError(t, rig.execute(bf402PrincipalContext()))
		require.EqualValues(t, 1, rig.sends.Load())
		errs := rig.helperErrors()
		require.Len(t, errs, 1)
		require.ErrorIs(t, errs[0], billing.ErrPreparedSendReplay, "a pending, unresolved send cannot advance the ordinal")
		authorizes, dispositions, _, _ := control.snapshot()
		require.Len(t, authorizes, 2)
		require.Equal(t, int64(1), authorizes[0].SendOrdinal)
		require.Equal(t, int64(2), authorizes[1].SendOrdinal)
		require.Len(t, dispositions, 2, "the legal transition and exact replay reach the port exactly once each")
		require.Equal(t, string(billing.SendDispositionEvidencePending), dispositions[0].State)
		require.Equal(t, string(billing.SendDispositionProvenUnpaid), dispositions[1].State)
		require.Equal(t, "provider-unpaid-proof", dispositions[1].EvidenceKey)
		require.Equal(t, "provider_auth", dispositions[1].ReasonCode)
		rig.mu.Lock()
		retryOrdinal := rig.retryOrdinal
		rig.mu.Unlock()
		require.Equal(t, int64(2), retryOrdinal)
	})

	t.Run("missing_adapter", func(t *testing.T) {
		digest := bf402Digest("legacy-payload")
		sharedOpen := func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			_, err := billing.BeforePreparedSend(ctx, bf402PreparedFacts(digest, bf402FinalEstimate))
			if err != nil {
				return nil, err
			}
			return bf402SuccessStream(), nil
		}

		t.Run("version0_fs1_refused_before_open", func(t *testing.T) {
			control := &bf402Control{}
			rig := newBF402Rig(t, control)
			rig.backend(0, func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				rig.opens.Add(1)
				return sharedOpen(ctx, call, cand)
			})
			err := rig.execute(bf402PrincipalContext())
			require.Error(t, err)
			require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
			require.EqualValues(t, 0, rig.opens.Load(), "an unsupported backend must be refused before Open")
			authorizes, _, registers, _ := control.snapshot()
			require.Empty(t, authorizes)
			require.Empty(t, registers, "a refused backend performs no account work registration")
		})

		t.Run("identical_unbound_backend_unchanged", func(t *testing.T) {
			rig := &bf402Rig{ex: newBindPanicRig(t).ex}
			rig.backend(0, func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				rig.opens.Add(1)
				return sharedOpen(ctx, call, cand)
			})
			require.NoError(t, rig.execute(bf402PrincipalContext()))
			require.EqualValues(t, 1, rig.opens.Load(), "legacy/no-binding behavior is unchanged")
		})
	})

	t.Run("cancel", func(t *testing.T) {
		control := &bf402Control{
			authorizeEnter: make(chan struct{}),
			authorizeGate:  make(chan struct{}),
		}
		rig := newBF402Rig(t, control)
		digest := bf402Digest("cancel-final-payload")
		rig.backend(1, func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			if _, err := billing.BeforePreparedSend(ctx, bf402PreparedFacts(digest, bf402FinalEstimate)); err != nil {
				rig.recordHelper(err)
				return nil, err
			}
			rig.sends.Add(1)
			return bf402SuccessStream(), nil
		})

		ctx, cancel := context.WithCancel(bf402PrincipalContext())
		result := make(chan error, 1)
		go func() { result <- rig.execute(ctx) }()
		select {
		case <-control.authorizeEnter:
		case err := <-result:
			t.Fatalf("attempt finished before the prepared-send authorization was entered: %v", err)
		}
		// The grant commits, then the request is canceled before the callback
		// returns. The owner must retain the obligation and never send.
		cancel()
		close(control.authorizeGate)
		err := <-result
		require.Error(t, err)
		require.EqualValues(t, 0, rig.sends.Load(), "a canceled attempt owns no new send")
		authorizes, dispositions, _, unregisters := control.snapshot()
		require.Len(t, authorizes, 1)
		require.Empty(t, dispositions, "no proof of a no-send exists, so no proven_unpaid disposition")
		require.Equal(t, 1, unregisters, "request work is unregistered exactly once at cleanup")
		helperErrs := rig.helperErrors()
		require.Len(t, helperErrs, 1)
		require.ErrorIs(t, helperErrs[0], billing.ErrPreparedSendRefused)
	})

	t.Run("receipt_scope", func(t *testing.T) {
		control := &bf402Control{}
		rig := newBF402Rig(t, control)
		digest := bf402Digest("receipt-scope-final-payload")
		rig.backend(1, func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			receipt, err := billing.BeforePreparedSend(ctx, bf402PreparedFacts(digest, bf402FinalEstimate))
			if err != nil {
				return nil, err
			}
			unpaid := billing.PreparedSendDisposition{
				State: billing.SendDispositionProvenUnpaid, EvidenceKey: "provider-unpaid-proof", ReasonCode: "provider_auth",
			}

			forgedToken := receipt
			forgedToken.Token = "forged-token"
			foreignLeg := receipt
			foreignLeg.BLegID = "b-leg-foreign"
			foreignAccount := receipt
			foreignAccount.AccountID = "acct-foreign"
			foreignCall := receipt
			foreignCall.CallID = "call-foreign"

			for _, foreign := range []billing.PreparedSendReceipt{forgedToken, foreignLeg, foreignAccount, foreignCall} {
				rig.recordHelper(billing.RecordPreparedSendDisposition(ctx, foreign, unpaid))
			}
			// Matching disposition twice: the second is inert, not a second store transition.
			rig.recordHelper(billing.RecordPreparedSendDisposition(ctx, receipt, unpaid))
			rig.recordHelper(billing.RecordPreparedSendDisposition(ctx, receipt, unpaid))
			rig.sends.Add(1)
			return bf402SuccessStream(), nil
		})

		require.NoError(t, rig.execute(bf402PrincipalContext()))
		require.EqualValues(t, 1, rig.sends.Load())
		errs := rig.helperErrors()
		require.Len(t, errs, 6)
		for i := range 4 {
			require.ErrorIs(t, errs[i], billing.ErrPreparedSendIdentity, "foreign receipt/B-leg/account/call row %d", i)
		}
		require.NoError(t, errs[4])
		require.NoError(t, errs[5])
		_, dispositions, _, _ := control.snapshot()
		require.Len(t, dispositions, 1, "only the matching first disposition reaches the store port")
		require.Equal(t, string(billing.SendDispositionProvenUnpaid), dispositions[0].State)
		require.Equal(t, "provider-unpaid-proof", dispositions[0].EvidenceKey)
		require.Equal(t, "provider_auth", dispositions[0].ReasonCode)
		require.Equal(t, bf402Account, dispositions[0].AccountID)
		require.Equal(t, bf402Store, dispositions[0].StoreID)
		require.Equal(t, int64(1), dispositions[0].SendOrdinal)
	})
}

// RunBF402RegistrationThroughAdapter is a test-only bridge for the external
// runtime_test package: it runs the real canonical executor with the supplied
// public-adapter attempt control and reports the provider opens and sends.
func RunBF402RegistrationThroughAdapter(parent context.Context, t *testing.T, control billingport.AttemptControl, selector string) (int32, int32, error) {
	t.Helper()
	if parent == nil {
		parent = bf402PrincipalContext()
	}
	base := &bf402Control{}
	rig := newBF402Rig(t, base)
	rig.ex.AttemptControl = control
	rig.ex.Now = time.Now
	rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
		rig.opens.Add(1)
		facts := bf402PreparedFacts(bf402Digest("actual-binding-registration"), bf402FinalEstimate)
		facts.Model = candidate.Primary.Model
		if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
			return nil, err
		}
		rig.sends.Add(1)
		return bf402SuccessStream(), nil
	})
	stream, err := rig.ex.Execute(parent, canonicalPanicCall("call-bf402", selector+bf402BackendID+":"+bf402ModelID+"|"+bf402BackendID+":second"))
	if err == nil {
		err = drainBF402Stream(parent, stream)
	}
	return rig.opens.Load(), rig.sends.Load(), err
}

func TestFinancialSafetyBF402RegistrationRefusal(t *testing.T) {
	// A required-but-unavailable registrar refuses the attempt before any
	// authorization or provider I/O.
	control := &bf402Control{cancelOnReg: true}
	rig := newBF402Rig(t, control)
	digest := bf402Digest("registration-refusal")
	rig.backend(1, func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
		rig.opens.Add(1)
		if _, err := billing.BeforePreparedSend(ctx, bf402PreparedFacts(digest, bf402FinalEstimate)); err != nil {
			return nil, err
		}
		rig.sends.Add(1)
		return bf402SuccessStream(), nil
	})
	err := rig.execute(bf402PrincipalContext())
	require.Error(t, err)
	require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
	require.EqualValues(t, 0, rig.opens.Load(), "a canceled account-work registration refuses before Open")
	authorizes, _, registers, _ := control.snapshot()
	require.Len(t, registers, 1)
	require.Empty(t, authorizes)
	require.EqualValues(t, 0, rig.sends.Load())
}
