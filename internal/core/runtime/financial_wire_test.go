package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/largebody"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// BF404 exercises the real runtime wire path, not a private helper: every row
// crosses ExecuteLargeBody -> openWireAttemptTx -> OpenWire and the real
// request-scoped SDK prepared-send helper. The account port is the
// deterministic neutral double from BF402, so these rows prove callback,
// receipt, send-once and refusal ownership; the store-backed durable outcome
// is proved by the Enterprise fixture.
const (
	bf404Store           = "store-bf404"
	bf404Account         = "acct-bf404"
	bf404ExposureID      = "exposure:v1:bf404"
	bf404QuoteID         = "store-bf404:call-bf404"
	bf404WireBackend     = "wire-backend"
	bf404Canonical       = "canonical-backend"
	bf404Model           = "gpt-4o-mini"
	bf404ProfileID       = "openai.chat.text.fs1"
	bf404ProviderAccount = "provider-acct-bf404"
	bf404InputCeiling    = int64(4096)
	bf404CatalogOutput   = int64(8000)
	bf404Cap             = int64(100)
)

func bf404Digest(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// bf404ExposureAdmission returns the admitted root exposure handle with the
// trusted call identity the runtime generated. It also captures the A-leg ID
// the wire admission resolved, so a lifecycle-cancel row can target the real
// launch.
type bf404ExposureAdmission struct {
	mu     sync.Mutex
	aLegID string
}

func (a *bf404ExposureAdmission) Admit(_ context.Context, in BillingExposureAdmissionInput) (billingport.CallExposure, error) {
	a.mu.Lock()
	a.aLegID = in.ALegID
	a.mu.Unlock()
	return billingport.CallExposure{
		AccountID:   bf404Account,
		CallID:      in.CallID,
		Fingerprint: bf404ExposureID,
		AttemptExposure: billingport.AttemptExposureHandle{
			StoreID: bf404Store, BillingCallID: in.CallID,
			ExposureID: bf404ExposureID, QuoteID: bf404QuoteID,
		},
		Status: billingport.ExposureOpen,
	}, nil
}

func (a *bf404ExposureAdmission) capturedALeg() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.aLegID
}

// bf404BoundControl refuses a changed wire input bound exactly as a real
// frozen-material check would, before any provider send.
type bf404BoundControl struct {
	*bf402Control
	mu     sync.Mutex
	inputs []billingport.AttemptAuthorizationInput
}

func (c *bf404BoundControl) Authorize(ctx context.Context, in billingport.AttemptAuthorizationInput) (billingport.AttemptAuthorizationResult, error) {
	c.mu.Lock()
	c.inputs = append(c.inputs, in)
	c.mu.Unlock()
	if in.InputCeiling.Tokens > bf404InputCeiling {
		return billingport.AttemptAuthorizationResult{}, &billing.FinancialDenial{
			Code:  billing.FinancialUnsupportedEconomics,
			Cause: errors.New("wire bound exceeds the frozen material"),
		}
	}
	return c.bf402Control.Authorize(ctx, in)
}

func (c *bf404BoundControl) authorizedInputs() []billingport.AttemptAuthorizationInput {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]billingport.AttemptAuthorizationInput(nil), c.inputs...)
}

// bf404AcceptingAssessor is the deterministic assessment double for the
// pre-commit fallback rows. The row under test is the runtime's FS1 fallback
// decision, not proof compilation.
type bf404AcceptingAssessor struct{ assessment largebody.Assessment }

func (a bf404AcceptingAssessor) AssessLargeBody(context.Context, largebody.Proof) (largebody.Assessment, error) {
	return a.assessment, nil
}

type bf404WireFixture struct {
	opens   atomic.Int32
	sends   atomic.Int32
	bound   int64
	fail    error
	mu      sync.Mutex
	digest  string
	receipt billing.PreparedSendReceipt
}

// bf404CallerCancelRegistration cancels the caller before the first
// registration completes, then returns the exact BF402T context-only signal.
// It models the accepted canonical caller-cancellation case on the wire lane.
type bf404CallerCancelRegistration struct {
	*bf402Control
	cancel context.CancelCauseFunc
	calls  atomic.Int32
}

func (c *bf404CallerCancelRegistration) RegisterWork(ctx context.Context, in billingport.AccountWorkInput, cancel context.CancelCauseFunc) (func(), error) {
	if c.calls.Add(1) == 1 {
		c.cancel(errors.New("custom caller cause"))
		<-ctx.Done()
		return nil, billing.ErrRegistrationContextEnded
	}
	return c.bf402Control.RegisterWork(ctx, in, cancel)
}

// bf404ALegCancelRegistration cancels the real A-leg launch synchronously
// during the first registration, then waits for the registration context to
// observe the cancellation. It proves the funded registration descends from
// the launch-permit authority.
type bf404ALegCancelRegistration struct {
	*bf402Control
	ex        *Executor
	admission *bf404ExposureAdmission
	calls     atomic.Int32
	observed  chan error
}

func (c *bf404ALegCancelRegistration) RegisterWork(ctx context.Context, in billingport.AccountWorkInput, cancel context.CancelCauseFunc) (func(), error) {
	if c.calls.Add(1) == 1 {
		if err := c.ex.lifecycleCoordinator().CancelALeg(context.Background(), c.admission.capturedALeg(),
			leglifecycle.CancelCause{Kind: leglifecycle.CancelExplicit, Detail: "bf404 pre-registration cancel"}); err != nil {
			return nil, err
		}
		c.observed <- bf404WaitForContext(ctx)
		return nil, billing.ErrRegistrationContextEnded
	}
	return c.bf402Control.RegisterWork(ctx, in, cancel)
}

// bf404FreezeControl captures the real registered account-work cancellation
// handle so a row can deliver an authoritative financial freeze exactly as the
// registry would.
type bf404FreezeControl struct {
	*bf402Control
	mu     sync.Mutex
	cancel context.CancelCauseFunc
}

func (c *bf404FreezeControl) RegisterWork(ctx context.Context, in billingport.AccountWorkInput, cancel context.CancelCauseFunc) (func(), error) {
	c.mu.Lock()
	c.cancel = cancel
	c.mu.Unlock()
	return c.bf402Control.RegisterWork(ctx, in, cancel)
}

func (c *bf404FreezeControl) freeze(cause error) {
	c.mu.Lock()
	cancel := c.cancel
	c.mu.Unlock()
	if cancel != nil {
		cancel(cause)
	}
}

func (f *bf404WireFixture) facts(req largebody.WireOpenRequest) billing.PreparedSendInput {
	bound := f.bound
	if bound == 0 {
		bound = bf404InputCeiling
	}
	transmitted := req.WireRequest.MaxOutputTokens
	if transmitted <= 0 {
		transmitted = bf404Cap
	}
	return billing.PreparedSendInput{
		Backend:              req.PreparedSend.Backend,
		Model:                req.PreparedSend.Model,
		EconomicProfileID:    bf404ProfileID,
		RequestDigest:        f.digest,
		InputCeiling:         economics.RouteOutputBound{Tokens: bound, Present: true},
		CatalogOutputCeiling: economics.RouteOutputBound{Tokens: bf404CatalogOutput, Present: true},
		TransmittedOutputCap: economics.RouteOutputBound{Tokens: transmitted, Present: true},
		OutputCapEnforced:    true,
		Multiplicity:         1,
		ProviderAccountRef:   bf404ProviderAccount,
	}
}

func (f *bf404WireFixture) backend() execbackend.Backend {
	return execbackend.Backend{
		WirePreparedSendAccountingVersion: largebody.WirePreparedSendAccountingVersionV1,
		OpenWire: func(ctx context.Context, req largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
			f.opens.Add(1)
			if err := req.Validate(); err != nil {
				return nil, err
			}
			if req.PreparedSend == nil {
				return nil, errors.New("bf404: wire prepared-send facts are missing")
			}
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			f.mu.Lock()
			f.digest = bf404Digest(body)
			f.mu.Unlock()
			receipt, err := billing.BeforePreparedSend(ctx, f.facts(req))
			if err != nil {
				return nil, err
			}
			if receipt.Token == "" {
				return nil, errors.New("bf404: no prepared-send owner is attached")
			}
			f.mu.Lock()
			f.receipt = receipt
			f.mu.Unlock()
			if f.fail != nil {
				// Accept-then-error: the grant is retained as unknown liability.
				return nil, f.fail
			}
			f.sends.Add(1)
			return bf404Stream(), nil
		},
	}
}

func (f *bf404WireFixture) captured() (string, billing.PreparedSendReceipt) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.digest, f.receipt
}

func bf404Stream() aipapi.ManagedEventStream {
	return aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventResponseFinished},
	})
}

func bf404PrincipalContext() context.Context {
	return bf402PrincipalContext()
}

type bf404Rig struct {
	ex        *Executor
	admission *bf404ExposureAdmission
}

func newBF404Rig(t *testing.T, control *bf402Control) *bf404Rig {
	t.Helper()
	base := newBindPanicRig(t)
	admission := &bf404ExposureAdmission{}
	base.ex.BillingIdentity.StoreID = func(context.Context) string { return bf404Store }
	base.ex.BillingExposureAdmission = admission
	base.ex.AttemptControl = control
	return &bf404Rig{ex: base.ex, admission: admission}
}

func bf404Assessment(t *testing.T, src *testSource, selector string) largebody.Assessment {
	t.Helper()
	acc := makeTestAcceptedAssessment(t, "gen-1", "openai-chat", src, false, selector)
	acc.WireRequest.CandidateModel = selector
	acc.WireRequest.MaxOutputTokens = bf404Cap
	return acc
}

func bf404Proof(src *testSource, selector string) largebody.Proof {
	return largebody.Proof{
		ProfileID:       "openai-chat",
		Operation:       aipapi.OperationOpenAIChatCompletions,
		Delivery:        aipapi.DeliveryModeStreaming,
		RouteSelector:   selector,
		ClientModel:     bf404Model,
		MaxOutputTokens: bf404Cap,
		Mode:            largebody.BodyModeIdentityJSON,
		Rewrite:         largebody.NewNoRewrite(),
		Identity:        largebody.NewIdentityDigest(sha256.Sum256([]byte("bf404-proof"))),
		Source:          src.digest,
		BodyBytes:       src.size,
	}
}

func (r *bf404Rig) executeWire(ctx context.Context, acc largebody.Assessment, src *testSource) error {
	res, err := r.ex.ExecuteLargeBody(ctx, acc, src)
	if err != nil {
		return err
	}
	return drainBF402Stream(ctx, res.Stream)
}

func (r *bf404Rig) executeCanonical(ctx context.Context, selector string) error {
	stream, err := r.ex.Execute(ctx, canonicalPanicCall("call-bf404", selector))
	if err != nil {
		return err
	}
	return drainBF402Stream(ctx, stream)
}

func TestFinancialSafetyBF404(t *testing.T) {
	t.Run("wire_positive", func(t *testing.T) {
		control := &bf402Control{}
		rig := newBF404Rig(t, control)
		fixture := &bf404WireFixture{}
		rig.ex.Backends = map[string]execbackend.Backend{
			bf404WireBackend: fixture.backend(),
		}
		src := newTestSource(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"wire"}]}`)
		acc := bf404Assessment(t, src, bf404WireBackend+":"+bf404Model)

		require.NoError(t, rig.executeWire(bf404PrincipalContext(), acc, src))
		require.EqualValues(t, 1, fixture.opens.Load(), "the real wire adapter seam is reached once")
		require.EqualValues(t, 1, fixture.sends.Load(), "one physical wire send follows one grant")
		digest, receipt := fixture.captured()
		require.Equal(t, bf404Digest(src.data), digest, "the adapter binds the exact serialized wire body")
		require.NotEmpty(t, receipt.Token)
		require.Equal(t, digest, receipt.RequestDigest)
		require.Equal(t, int64(1), receipt.SendOrdinal)

		authorizes, dispositions, registers, unregisters := control.snapshot()
		require.Len(t, authorizes, 1, "one prepared-send authorization per physical wire send")
		require.Len(t, registers, 1, "account work is registered before authorization")
		require.Empty(t, dispositions, "a successful send retains unknown liability until evidence")
		require.Equal(t, 1, unregisters)
		got := authorizes[0]
		require.Equal(t, bf404Store, got.Subject.StoreID)
		require.Equal(t, bf404Account, got.AccountID)
		require.Equal(t, metering.SubjectBLeg, got.Subject.Kind)
		require.NotEmpty(t, got.Subject.BillingCallID)
		require.NotEmpty(t, got.Subject.BLegID)
		require.Equal(t, int64(1), got.SendOrdinal)
		require.Equal(t, 1, got.Multiplicity)
		require.Equal(t, bf404WireBackend, got.Backend)
		require.Equal(t, bf404Model, got.Model)
		require.Equal(t, bf404ProfileID, got.EconomicProfileID)
		require.Equal(t, bf404ProviderAccount, got.ProviderAccountRef)
		require.Equal(t, digest, got.RequestDigest, "authorization sees the exact final wire digest")
		require.Equal(t, bf404InputCeiling, got.InputCeiling.Tokens)
		require.Equal(t, bf404CatalogOutput, got.CatalogOutputCeiling.Tokens)
		require.Equal(t, bf404Cap, got.TransmittedOutputCap.Tokens)
		require.Equal(t, bf404ExposureID, got.RootExposure.ExposureID)
		require.Equal(t, bf404QuoteID, got.RootExposure.QuoteID)
		require.Equal(t, got.RootExposure.ExposureID, got.ExpectedRootAdmission)
		require.True(t, got.Scope.PrincipalID.IsKnown())
		require.Equal(t, receipt.CallID, got.Subject.BillingCallID)
		require.Equal(t, receipt.BLegID, got.Subject.BLegID)
	})

	t.Run("wire_denied", func(t *testing.T) {
		t.Run("missing_proof", func(t *testing.T) {
			control := &bf402Control{}
			rig := newBF404Rig(t, control)
			fixture := &bf404WireFixture{}
			be := fixture.backend()
			be.WirePreparedSendAccountingVersion = 0
			var canonicalOpens atomic.Int32
			rig.ex.Backends = map[string]execbackend.Backend{
				bf404WireBackend: be,
				bf404Canonical: {
					Caps:                          aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
					PreparedSendAccountingVersion: execbackend.PreparedSendAccountingVersionV1,
					Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
						canonicalOpens.Add(1)
						return nil, errors.New("bf404: empty-call fallback must not authorize a wire refusal")
					},
				},
			}
			src := newTestSource(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"wire"}]}`)
			acc := bf404Assessment(t, src, bf404WireBackend+":"+bf404Model)

			err := rig.executeWire(bf404PrincipalContext(), acc, src)
			require.ErrorIs(t, err, billing.ErrUnsupportedEconomics)
			require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
			require.EqualValues(t, 0, fixture.opens.Load(), "an undeclared wire capability is never opened")
			require.EqualValues(t, 0, fixture.sends.Load())
			require.EqualValues(t, 0, canonicalOpens.Load(), "no synthetic empty-call fallback runs")
			authorizes, _, registers, _ := control.snapshot()
			require.Empty(t, authorizes, "an undeclared wire capability receives no grant")
			require.Empty(t, registers)
		})

		t.Run("bound_change", func(t *testing.T) {
			control := &bf404BoundControl{bf402Control: &bf402Control{}}
			rig := newBF404Rig(t, control.bf402Control)
			rig.ex.AttemptControl = control
			fixture := &bf404WireFixture{bound: bf404InputCeiling + 4096}
			rig.ex.Backends = map[string]execbackend.Backend{
				bf404WireBackend: fixture.backend(),
			}
			src := newTestSource(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"wire"}]}`)
			acc := bf404Assessment(t, src, bf404WireBackend+":"+bf404Model)

			err := rig.executeWire(bf404PrincipalContext(), acc, src)
			require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
			require.ErrorIs(t, err, billing.ErrUnsupportedEconomics)
			require.EqualValues(t, 1, fixture.opens.Load(), "the adapter is reached with the changed bound")
			require.EqualValues(t, 0, fixture.sends.Load(), "a changed bound cannot perform a provider send")
			require.Len(t, control.authorizedInputs(), 1, "the changed bound reaches the funded authorization")
			_, dispositions, _, _ := control.snapshot()
			require.Empty(t, dispositions, "a refused bound invents no unpaid disposition")
		})
	})

	t.Run("fallback", func(t *testing.T) {
		t.Run("representable", func(t *testing.T) {
			control := &bf402Control{}
			rig := newBF404Rig(t, control)
			var wireOpens atomic.Int32
			var canonicalSends atomic.Int32
			wireBackend := execbackend.Backend{
				OpenWire: func(context.Context, largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
					wireOpens.Add(1)
					return nil, errors.New("bf404: undeclared wire capability must not open")
				},
			}
			canonicalBackend := execbackend.Backend{
				Caps:                          aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
				PreparedSendAccountingVersion: execbackend.PreparedSendAccountingVersionV1,
				Open: func(ctx context.Context, _ aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					facts := bf404CanonicalFacts(cand)
					if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
						return nil, err
					}
					canonicalSends.Add(1)
					return bf404Stream(), nil
				},
			}
			rig.ex.Backends = map[string]execbackend.Backend{
				bf404WireBackend: wireBackend,
				bf404Canonical:   canonicalBackend,
			}
			src := newTestSource(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"fallback"}]}`)
			assessment := bf404Assessment(t, src, bf404WireBackend+":"+bf404Model)
			rig.ex.LargeBodyAssessor = bf404AcceptingAssessor{assessment: assessment}

			got, err := rig.ex.AssessLargeBody(bf404PrincipalContext(), bf404Proof(src, bf404WireBackend+":"+bf404Model))
			require.NoError(t, err)
			require.False(t, got.Accepted(), "a non-declaring wire capability declines to the existing canonical fallback")
			require.Equal(t, largebody.DeclineReasonBackendIncompatible, got.Reason)

			require.NoError(t, rig.executeCanonical(bf404PrincipalContext(), bf404Canonical+":"+bf404Model))
			require.EqualValues(t, 0, wireOpens.Load(), "the wire seam is not opened when canonical can represent the request")
			require.EqualValues(t, 1, canonicalSends.Load(), "the canonical funded path sends once")
			authorizes, _, _, _ := control.snapshot()
			require.Len(t, authorizes, 1)
			require.Equal(t, bf404Canonical, authorizes[0].Backend)
		})

		t.Run("oversized", func(t *testing.T) {
			control := &bf402Control{}
			rig := newBF404Rig(t, control)
			fixture := &bf404WireFixture{}
			be := fixture.backend()
			be.WirePreparedSendAccountingVersion = 0
			rig.ex.Backends = map[string]execbackend.Backend{
				bf404WireBackend: be,
			}
			data := []byte(`{"model":"gpt-4o-mini"}`)
			src := &testSource{
				digest: largebody.NewSourceDigest(sha256.Sum256(data)),
				size:   config.ServerConfig{}.EffectiveMaxRequestBodyBytesForBudget() + 1,
				data:   data,
			}
			assessment := bf404Assessment(t, src, bf404WireBackend+":"+bf404Model)
			rig.ex.LargeBodyAssessor = bf404AcceptingAssessor{assessment: assessment}

			got, err := rig.ex.AssessLargeBody(bf404PrincipalContext(), bf404Proof(src, bf404WireBackend+":"+bf404Model))
			require.NoError(t, err)
			require.True(t, got.Accepted(), "an unrepresentable wire shape reaches the executor's explicit refusal")

			err = rig.executeWire(bf404PrincipalContext(), assessment, src)
			require.ErrorIs(t, err, billing.ErrUnsupportedEconomics)
			require.EqualValues(t, 0, fixture.opens.Load())
			require.EqualValues(t, 0, fixture.sends.Load())
			authorizes, _, _, _ := control.snapshot()
			require.Empty(t, authorizes, "an unrepresentable wire shape receives no grant")
		})
	})

	t.Run("wire_error", func(t *testing.T) {
		control := &bf402Control{}
		rig := newBF404Rig(t, control)
		fixture := &bf404WireFixture{fail: errors.New("bf404: accepted wire request lost its response")}
		rig.ex.Backends = map[string]execbackend.Backend{
			bf404WireBackend: fixture.backend(),
		}
		src := newTestSource(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"wire error"}]}`)
		acc := bf404Assessment(t, src, bf404WireBackend+":"+bf404Model)

		err := rig.executeWire(bf404PrincipalContext(), acc, src)
		require.Error(t, err)
		require.EqualValues(t, 1, fixture.opens.Load())
		require.EqualValues(t, 0, fixture.sends.Load())
		authorizes, dispositions, _, _ := control.snapshot()
		require.Len(t, authorizes, 1, "the grant was committed before the accepted error")
		require.Empty(t, dispositions, "accept-then-error preserves unknown liability; it is not proven unpaid")
	})

	t.Run("registration_leaf", func(t *testing.T) {
		base := &bf402Control{}
		rig := newBF404Rig(t, base)
		control := &bf402RegistrationTimeout{bf402Control: base, mode: "signal"}
		rig.ex.AttemptControl = control
		rig.ex.Now = time.Now
		fixture := &bf404WireFixture{}
		rig.ex.Backends = map[string]execbackend.Backend{bf404WireBackend: fixture.backend()}
		selector := "[ttft_timeout=1]" + bf404WireBackend + ":" + bf404Model + "|" + bf404WireBackend + ":second"
		src := newTestSource(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"registration leaf"}]}`)

		require.NoError(t, rig.executeWire(bf404PrincipalContext(), bf404Assessment(t, src, selector), src))
		require.EqualValues(t, 2, control.calls.Load(), "the second candidate registers independently")
		authorizes, _, registers, unregisters := base.snapshot()
		require.Len(t, authorizes, 1, "only the funded second candidate authorizes")
		require.Len(t, registers, 1)
		require.Equal(t, 1, unregisters)
		require.EqualValues(t, 1, fixture.opens.Load(), "only the second candidate reaches the wire adapter")
		require.EqualValues(t, 1, fixture.sends.Load())
	})

	t.Run("registration_global", func(t *testing.T) {
		base := &bf402Control{}
		rig := newBF404Rig(t, base)
		control := &bf402RegistrationTimeout{bf402Control: base, mode: "signal"}
		rig.ex.AttemptControl = control
		rig.ex.Now = time.Now
		fixture := &bf404WireFixture{}
		rig.ex.Backends = map[string]execbackend.Backend{bf404WireBackend: fixture.backend()}
		selector := "{ttft_timeout=1}" + bf404WireBackend + ":" + bf404Model + "|" + bf404WireBackend + ":second"
		src := newTestSource(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"registration global"}]}`)

		err := rig.executeWire(bf404PrincipalContext(), bf404Assessment(t, src, selector), src)
		require.ErrorIs(t, err, aipapi.ErrTTFTTimeout)
		require.EqualValues(t, 1, control.calls.Load())
		authorizes, _, registers, unregisters := base.snapshot()
		require.Empty(t, authorizes)
		require.Empty(t, registers)
		require.Equal(t, 0, unregisters)
		require.EqualValues(t, 0, fixture.opens.Load())
		require.EqualValues(t, 0, fixture.sends.Load())
	})

	t.Run("registration_caller", func(t *testing.T) {
		parent, cancelCaller := context.WithCancelCause(bf404PrincipalContext())
		t.Cleanup(func() { cancelCaller(nil) })
		base := &bf402Control{}
		rig := newBF404Rig(t, base)
		control := &bf404CallerCancelRegistration{bf402Control: base, cancel: cancelCaller}
		rig.ex.AttemptControl = control
		rig.ex.Now = time.Now
		fixture := &bf404WireFixture{}
		rig.ex.Backends = map[string]execbackend.Backend{bf404WireBackend: fixture.backend()}
		selector := "[ttft_timeout=60]" + bf404WireBackend + ":" + bf404Model + "|" + bf404WireBackend + ":second"
		src := newTestSource(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"registration caller"}]}`)

		err := rig.executeWire(parent, bf404Assessment(t, src, selector), src)
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, errors.Is(err, billing.ErrPreparedSendRefused), "caller cancellation is not a financial refusal")
		require.False(t, errors.Is(err, billing.ErrAccountFrozen), "a caller cause is not a registered refusal")
		require.EqualValues(t, 1, control.calls.Load())
		authorizes, _, _, _ := base.snapshot()
		require.Empty(t, authorizes)
		require.EqualValues(t, 0, fixture.opens.Load())
		require.EqualValues(t, 0, fixture.sends.Load())
	})

	t.Run("prepared_leaf", func(t *testing.T) {
		base := &bf402Control{}
		rig := newBF404Rig(t, base)
		rig.ex.Now = time.Now
		fixture := &bf404WireFixture{}
		be := fixture.backend()
		original := be.OpenWire
		var entries atomic.Int32
		be.OpenWire = func(ctx context.Context, req largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
			if entries.Add(1) == 1 {
				<-ctx.Done()
			}
			return original(ctx, req)
		}
		rig.ex.Backends = map[string]execbackend.Backend{bf404WireBackend: be}
		selector := "[ttft_timeout=1]" + bf404WireBackend + ":" + bf404Model + "|" + bf404WireBackend + ":second"
		src := newTestSource(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"prepared leaf"}]}`)

		require.NoError(t, rig.executeWire(bf404PrincipalContext(), bf404Assessment(t, src, selector), src))
		require.EqualValues(t, 2, entries.Load(), "both candidates reach the wire adapter")
		require.EqualValues(t, 1, fixture.sends.Load(), "only the second candidate performs a send")
		authorizes, _, _, _ := base.snapshot()
		require.Len(t, authorizes, 1, "the pure leaf timeout is normalized and fails over to a funded send")
	})

	t.Run("prepared_caller", func(t *testing.T) {
		parent, cancelCaller := context.WithCancelCause(bf404PrincipalContext())
		t.Cleanup(func() { cancelCaller(nil) })
		base := &bf402Control{}
		rig := newBF404Rig(t, base)
		rig.ex.Now = time.Now
		fixture := &bf404WireFixture{}
		be := fixture.backend()
		original := be.OpenWire
		var entries atomic.Int32
		be.OpenWire = func(ctx context.Context, req largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
			if entries.Add(1) == 1 {
				cancelCaller(errors.New("custom caller cause"))
				<-ctx.Done()
			}
			return original(ctx, req)
		}
		rig.ex.Backends = map[string]execbackend.Backend{bf404WireBackend: be}
		selector := "[ttft_timeout=60]" + bf404WireBackend + ":" + bf404Model + "|" + bf404WireBackend + ":second"
		src := newTestSource(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"prepared caller"}]}`)

		err := rig.executeWire(parent, bf404Assessment(t, src, selector), src)
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, errors.Is(err, billing.ErrPreparedSendRefused), "caller cancellation is not a financial refusal")
		require.False(t, errors.Is(err, billing.ErrAccountFrozen), "a caller cause is not a registered refusal")
		require.EqualValues(t, 1, entries.Load())
		require.EqualValues(t, 0, fixture.sends.Load())
		authorizes, _, _, _ := base.snapshot()
		require.Empty(t, authorizes)
	})

	t.Run("stream_liveness", func(t *testing.T) {
		prev := otel.GetTracerProvider()
		rec := tracetest.NewSpanRecorder()
		otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
		t.Cleanup(func() { otel.SetTracerProvider(prev) })

		control := &bf402Control{}
		rig := newBF404Rig(t, control)
		rig.ex.Now = time.Now
		fixture := &bf404WireFixture{}
		be := fixture.backend()
		original := be.OpenWire
		var adapterCtx context.Context
		var adapterSpanValid bool
		be.OpenWire = func(ctx context.Context, req largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
			adapterCtx = ctx
			adapterSpanValid = trace.SpanContextFromContext(ctx).IsValid()
			stream, err := original(ctx, req)
			if err != nil {
				return nil, err
			}
			_ = stream.Close()
			return &ctxBoundStream{openCtx: ctx, events: []aipapi.Event{
				{Kind: aipapi.EventTextDelta, Delta: "first"},
				{Kind: aipapi.EventTextDelta, Delta: "second"},
				{Kind: aipapi.EventResponseFinished},
			}}, nil
		}
		rig.ex.Backends = map[string]execbackend.Backend{bf404WireBackend: be}
		selector := "{ttft_timeout=10}" + bf404WireBackend + ":" + bf404Model
		src := newTestSource(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"stream lifetime"}]}`)

		res, err := rig.ex.ExecuteLargeBody(bf404PrincipalContext(), bf404Assessment(t, src, selector), src)
		require.NoError(t, err)
		defer func() { _ = res.Stream.Close() }()
		require.NotNil(t, adapterCtx)
		require.NoError(t, adapterCtx.Err(), "the funded adapter context must survive a successful handoff")
		require.True(t, adapterSpanValid, "the adapter context must carry the backend-open span")
		_, receipt := fixture.captured()
		require.NotEmpty(t, receipt.Token, "the adapter context must carry the prepared-send control")
		for range 2 {
			ev, recvErr := res.Stream.Recv(bf404PrincipalContext())
			require.NoError(t, recvErr, "the handed-off funded stream must remain readable")
			require.NotEmpty(t, ev.Delta)
		}
	})

	t.Run("aleg_cancel_before_registration", func(t *testing.T) {
		base := &bf402Control{}
		rig := newBF404Rig(t, base)
		rig.ex.Now = time.Now
		control := &bf404ALegCancelRegistration{
			bf402Control: base, ex: rig.ex, admission: rig.admission,
			observed: make(chan error, 1),
		}
		rig.ex.AttemptControl = control
		fixture := &bf404WireFixture{}
		rig.ex.Backends = map[string]execbackend.Backend{bf404WireBackend: fixture.backend()}
		src := newTestSource(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"aleg registration"}]}`)

		err := rig.executeWire(bf404PrincipalContext(), bf404Assessment(t, src, bf404WireBackend+":"+bf404Model), src)
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, errors.Is(err, billing.ErrPreparedSendRefused), "A-leg cancellation is not a financial refusal")
		require.Equal(t, context.Canceled, <-control.observed, "the funded registration must observe the A-leg cancellation")
		authorizes, _, registers, _ := base.snapshot()
		require.Empty(t, authorizes)
		require.Empty(t, registers)
		require.EqualValues(t, 0, fixture.opens.Load())
		require.EqualValues(t, 0, fixture.sends.Load())
	})

	t.Run("aleg_cancel_before_prepared_send", func(t *testing.T) {
		control := &bf402Control{}
		rig := newBF404Rig(t, control)
		fixture := &bf404WireFixture{}
		be := fixture.backend()
		original := be.OpenWire
		var adapterErr error
		be.OpenWire = func(ctx context.Context, req largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
			if cancelErr := rig.ex.lifecycleCoordinator().CancelALeg(context.Background(), req.ALegID,
				leglifecycle.CancelCause{Kind: leglifecycle.CancelExplicit, Detail: "bf404 pre-send cancel"}); cancelErr != nil {
				return nil, cancelErr
			}
			adapterErr = ctx.Err()
			if adapterErr != nil {
				return nil, adapterErr
			}
			return original(ctx, req)
		}
		rig.ex.Backends = map[string]execbackend.Backend{bf404WireBackend: be}
		src := newTestSource(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"aleg pre-send"}]}`)

		err := rig.executeWire(bf404PrincipalContext(), bf404Assessment(t, src, bf404WireBackend+":"+bf404Model), src)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, context.Canceled, adapterErr, "the adapter must observe the A-leg cancellation")
		authorizes, _, _, _ := control.snapshot()
		require.Empty(t, authorizes, "no grant after a pre-send A-leg cancellation")
		require.EqualValues(t, 0, fixture.sends.Load(), "no send after a pre-send A-leg cancellation")
	})

	t.Run("aleg_cancel_while_open", func(t *testing.T) {
		control := &bf402Control{}
		rig := newBF404Rig(t, control)
		entered := make(chan struct{})
		var once sync.Once
		be := execbackend.Backend{
			WirePreparedSendAccountingVersion: largebody.WirePreparedSendAccountingVersionV1,
			OpenWire: func(ctx context.Context, _ largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
				once.Do(func() { close(entered) })
				return nil, bf404WaitForContext(ctx)
			},
		}
		rig.ex.Backends = map[string]execbackend.Backend{bf404WireBackend: be}
		src := newTestSource(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"aleg in-flight"}]}`)
		acc := bf404Assessment(t, src, bf404WireBackend+":"+bf404Model)

		resultCh := make(chan error, 1)
		go func() {
			resultCh <- rig.executeWire(bf404PrincipalContext(), acc, src)
		}()
		<-entered
		require.NoError(t, rig.ex.lifecycleCoordinator().CancelALeg(context.Background(), rig.admission.capturedALeg(),
			leglifecycle.CancelCause{Kind: leglifecycle.CancelExplicit, Detail: "bf404 in-flight cancel"}))
		select {
		case err := <-resultCh:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Fatal("in-flight A-leg cancellation did not terminate the open")
		}
		authorizes, _, _, _ := control.snapshot()
		require.Empty(t, authorizes, "no grant after an in-flight A-leg cancellation")
	})

	t.Run("freeze_before_pre_send", func(t *testing.T) {
		base := &bf402Control{}
		rig := newBF404Rig(t, base)
		control := &bf404FreezeControl{bf402Control: base}
		rig.ex.AttemptControl = control
		fixture := &bf404WireFixture{}
		be := fixture.backend()
		original := be.OpenWire
		var adapterCtx context.Context
		var adapterCause error
		var preSendErr error
		be.OpenWire = func(ctx context.Context, req largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
			adapterCtx = ctx
			control.freeze(billing.ErrAccountFrozen)
			adapterCause = context.Cause(ctx)
			_, preSendErr = original(ctx, req)
			return nil, preSendErr
		}
		rig.ex.Backends = map[string]execbackend.Backend{bf404WireBackend: be}
		src := newTestSource(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"freeze pre-send"}]}`)

		err := rig.executeWire(bf404PrincipalContext(), bf404Assessment(t, src, bf404WireBackend+":"+bf404Model), src)
		require.ErrorIs(t, err, billing.ErrAccountFrozen)
		require.ErrorIs(t, preSendErr, billing.ErrAccountFrozen)
		require.Equal(t, context.Canceled, adapterCtx.Err(), "the registered freeze must cancel the active adapter context")
		require.ErrorIs(t, adapterCause, billing.ErrAccountFrozen, "the adapter context must carry the financial cause")
		authorizes, _, _, _ := base.snapshot()
		require.Empty(t, authorizes, "a registered freeze before the pre-send check grants nothing")
		require.EqualValues(t, 0, fixture.sends.Load())
	})

	t.Run("freeze_while_open", func(t *testing.T) {
		base := &bf402Control{}
		rig := newBF404Rig(t, base)
		control := &bf404FreezeControl{bf402Control: base}
		rig.ex.AttemptControl = control
		entered := make(chan struct{})
		var once sync.Once
		var adapterCtx context.Context
		var adapterCause error
		be := execbackend.Backend{
			WirePreparedSendAccountingVersion: largebody.WirePreparedSendAccountingVersionV1,
			OpenWire: func(ctx context.Context, _ largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
				adapterCtx = ctx
				once.Do(func() { close(entered) })
				<-ctx.Done()
				adapterCause = context.Cause(ctx)
				return nil, ctx.Err()
			},
		}
		rig.ex.Backends = map[string]execbackend.Backend{bf404WireBackend: be}
		src := newTestSource(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"freeze in-flight"}]}`)
		acc := bf404Assessment(t, src, bf404WireBackend+":"+bf404Model)

		resultCh := make(chan error, 1)
		go func() {
			resultCh <- rig.executeWire(bf404PrincipalContext(), acc, src)
		}()
		<-entered
		control.freeze(billing.ErrAccountFrozen)
		select {
		case err := <-resultCh:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Fatal("registered financial freeze did not terminate the blocked open")
		}
		require.Equal(t, context.Canceled, adapterCtx.Err())
		require.ErrorIs(t, adapterCause, billing.ErrAccountFrozen)
		authorizes, _, _, _ := base.snapshot()
		require.Empty(t, authorizes, "a registered freeze releases a blocked open without a grant")
	})

	t.Run("freeze_after_handoff", func(t *testing.T) {
		base := &bf402Control{}
		rig := newBF404Rig(t, base)
		control := &bf404FreezeControl{bf402Control: base}
		rig.ex.AttemptControl = control
		fixture := &bf404WireFixture{}
		be := fixture.backend()
		original := be.OpenWire
		var adapterCtx context.Context
		be.OpenWire = func(ctx context.Context, req largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
			adapterCtx = ctx
			stream, err := original(ctx, req)
			if err != nil {
				return nil, err
			}
			_ = stream.Close()
			return &ctxBoundStream{openCtx: ctx, events: []aipapi.Event{
				{Kind: aipapi.EventTextDelta, Delta: "first"},
				{Kind: aipapi.EventTextDelta, Delta: "second"},
				{Kind: aipapi.EventResponseFinished},
			}}, nil
		}
		rig.ex.Backends = map[string]execbackend.Backend{bf404WireBackend: be}
		src := newTestSource(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"freeze handed off"}]}`)

		res, err := rig.ex.ExecuteLargeBody(bf404PrincipalContext(), bf404Assessment(t, src, bf404WireBackend+":"+bf404Model), src)
		require.NoError(t, err)
		defer func() { _ = res.Stream.Close() }()
		control.freeze(billing.ErrAccountFrozen)
		require.Equal(t, context.Canceled, adapterCtx.Err(), "the registered freeze must cancel the handed-off transport")
		require.ErrorIs(t, context.Cause(adapterCtx), billing.ErrAccountFrozen)
		ev, recvErr := res.Stream.Recv(bf404PrincipalContext())
		require.ErrorIs(t, recvErr, context.Canceled, "the handed-off stream must fail after the registered freeze")
		require.Empty(t, ev.Delta)
		authorizes, dispositions, _, _ := base.snapshot()
		require.Len(t, authorizes, 1, "the send was authorized before the post-handoff freeze")
		require.Empty(t, dispositions, "a registered freeze does not invent an unpaid disposition")
	})
}

// bf404WaitForContext waits for cancellation with a bounded fallback so a
// broken context lineage fails the row instead of hanging the suite.
func bf404WaitForContext(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Second):
		return errors.New("bf404: context lineage did not carry the A-leg cancellation")
	}
}

// bf404CanonicalFacts builds the canonical adapter's final facts for the
// fallback row.
func bf404CanonicalFacts(cand routing.AttemptCandidate) billing.PreparedSendInput {
	return billing.PreparedSendInput{
		Backend:              cand.Primary.Backend,
		Model:                cand.Primary.Model,
		EconomicProfileID:    bf404ProfileID,
		RequestDigest:        bf404Digest([]byte("canonical-final-payload")),
		InputCeiling:         economics.RouteOutputBound{Tokens: bf404InputCeiling, Present: true},
		CatalogOutputCeiling: economics.RouteOutputBound{Tokens: bf404CatalogOutput, Present: true},
		TransmittedOutputCap: economics.RouteOutputBound{Tokens: bf404Cap, Present: true},
		OutputCapEnforced:    true,
		Multiplicity:         1,
		ProviderAccountRef:   bf404ProviderAccount,
	}
}
