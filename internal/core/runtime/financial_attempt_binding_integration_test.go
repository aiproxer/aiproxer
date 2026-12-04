package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	runtimecore "github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/infra/billingbinding"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
)

var errBF402IndependentAdapter = errors.New("independent adapter registration error")

func bf402PrincipalContextForAdapter() context.Context {
	return execview.WithPrincipal(context.Background(), execview.PrincipalView{ID: "usr-bf402"})
}

type bf402BindingScreen struct{}

func (bf402BindingScreen) Check(context.Context, sdkbilling.CreditScreenInput) (sdkbilling.CreditScreenResult, error) {
	return sdkbilling.CreditScreenResult{}, nil
}

type bf402BindingQuoter struct{}

func (bf402BindingQuoter) Quote(context.Context, economics.QuoteInput) (economics.ExposureQuote, error) {
	return economics.ExposureQuote{}, nil
}

type bf402BindingAdmission struct{}

func (bf402BindingAdmission) Admit(context.Context, sdkbilling.ExposureAdmissionInput) (sdkbilling.ExposureHandle, error) {
	return sdkbilling.ExposureHandle{}, nil
}

type bf402BindingTerminal struct{}

func (bf402BindingTerminal) AppendTerminal(context.Context, sdkbilling.TerminalEnvelope) (sdkbilling.TerminalAck, error) {
	return sdkbilling.TerminalAck{}, nil
}

type bf402AdapterCounts struct {
	registrations  atomic.Int32
	authorizations atomic.Int32
	unregisters    atomic.Int32
}

// bf402PublicAdapter constructs the real public binding adapter around the
// supplied registrar. It crosses the same adapter the runtime consumes, not a
// lookalike port.
func bf402PublicAdapter(t *testing.T, counts *bf402AdapterCounts, register func(context.Context, sdkbilling.AccountWorkInput, context.CancelCauseFunc) (func(), error)) *billingbinding.Adapter {
	t.Helper()
	binding := sdkbilling.Binding{
		ID:      "bf402-integration-binding",
		Version: sdkbilling.BindingVersionV1,
		Scope: sdkbilling.BindingScope{
			StoreID: "store-bf402",
			Tariff:  economics.RatingSnapshotRef{VersionRef: economics.VersionRef{ID: "tariff", Version: "v1"}},
			Policy:  economics.PolicySnapshotRef{VersionRef: economics.VersionRef{ID: "policy", Version: "v1"}, PolicyID: "policy-1"},
		},
		CreditScreen: bf402BindingScreen{},
		Quoter:       bf402BindingQuoter{},
		Admission:    bf402BindingAdmission{},
		Terminal:     bf402BindingTerminal{},
		AttemptControl: &sdkbilling.AttemptControl{
			RegisterWork: register,
			Authorize: func(_ context.Context, in sdkbilling.AttemptAuthorizationInput) (sdkbilling.AttemptAuthorizationResult, error) {
				counts.authorizations.Add(1)
				grant := "integration-grant"
				return sdkbilling.AttemptAuthorizationResult{
					GrantID: grant, Fresh: true, Epoch: 1, FundingVersion: 1,
					Send: sdkbilling.AttemptSendIdentity{
						StoreID: in.Subject.StoreID, AccountID: in.AccountID,
						CallID: in.Subject.BillingCallID, BLegID: in.Subject.BLegID,
						SendOrdinal: in.SendOrdinal, RequestDigest: in.RequestDigest,
						ProviderAccountRef: in.ProviderAccountRef, GrantID: grant,
						MaterialID: "integration-material", State: "authorized_unknown",
					},
				}, nil
			},
			SealCall:          func(context.Context, sdkbilling.FundingCallSealInput) error { return nil },
			RecordDisposition: func(context.Context, sdkbilling.SendDispositionInput) error { return nil },
		},
	}
	adapter, err := billingbinding.NewAdapter(binding)
	require.NoError(t, err)
	return adapter
}

// TestFinancialSafetyBF402RegistrationAdapter proves the registration contract
// through the real public binding adapter and the canonical executor. The
// producer is a controlled fixture; no monetary outcome is asserted.
func TestFinancialSafetyBF402RegistrationAdapter(t *testing.T) {
	t.Run("leaf_exact_signal_fails_over_to_funded_second", runtimecore.WithSimulatedDeadline(func(t *testing.T) {
		counts := &bf402AdapterCounts{}
		adapter := bf402PublicAdapter(t, counts, func(ctx context.Context, _ sdkbilling.AccountWorkInput, _ context.CancelCauseFunc) (func(), error) {
			if counts.registrations.Add(1) == 1 {
				<-ctx.Done()
				return nil, sdkbilling.ErrRegistrationContextEnded
			}
			return func() { counts.unregisters.Add(1) }, nil
		})
		opens, sends, err := runtimecore.RunBF402RegistrationThroughAdapter(bf402PrincipalContextForAdapter(), t, adapter.AttemptControl(), "[ttft_timeout=1]")
		require.NoError(t, err)
		require.EqualValues(t, 2, counts.registrations.Load(), "the second candidate registers independently")
		require.EqualValues(t, 1, counts.authorizations.Load(), "only the funded second candidate authorizes")
		require.EqualValues(t, 1, counts.unregisters.Load(), "the second registration is released once")
		require.EqualValues(t, 1, opens)
		require.EqualValues(t, 1, sends)
	}))

	t.Run("global_exact_signal_preserves_ttft_identity", runtimecore.WithSimulatedDeadline(func(t *testing.T) {
		counts := &bf402AdapterCounts{}
		adapter := bf402PublicAdapter(t, counts, func(ctx context.Context, _ sdkbilling.AccountWorkInput, _ context.CancelCauseFunc) (func(), error) {
			counts.registrations.Add(1)
			<-ctx.Done()
			return nil, sdkbilling.ErrRegistrationContextEnded
		})
		opens, sends, err := runtimecore.RunBF402RegistrationThroughAdapter(bf402PrincipalContextForAdapter(), t, adapter.AttemptControl(), "{ttft_timeout=1}")
		require.ErrorIs(t, err, aipapi.ErrTTFTTimeout)
		require.EqualValues(t, 1, counts.registrations.Load())
		require.EqualValues(t, 0, counts.authorizations.Load())
		require.EqualValues(t, 0, counts.unregisters.Load())
		require.EqualValues(t, 0, opens)
		require.EqualValues(t, 0, sends)
	}))

	t.Run("raw_v1_context_error_stays_terminal", runtimecore.WithSimulatedDeadline(func(t *testing.T) {
		counts := &bf402AdapterCounts{}
		adapter := bf402PublicAdapter(t, counts, func(ctx context.Context, _ sdkbilling.AccountWorkInput, _ context.CancelCauseFunc) (func(), error) {
			counts.registrations.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		opens, sends, err := runtimecore.RunBF402RegistrationThroughAdapter(bf402PrincipalContextForAdapter(), t, adapter.AttemptControl(), "[ttft_timeout=1]")
		require.ErrorIs(t, err, sdkbilling.ErrPreparedSendRefused)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.False(t, errors.Is(err, aipapi.ErrTTFTTimeout))
		require.EqualValues(t, 1, counts.registrations.Load())
		require.EqualValues(t, 0, counts.authorizations.Load())
		require.EqualValues(t, 0, counts.unregisters.Load())
		require.EqualValues(t, 0, opens)
		require.EqualValues(t, 0, sends)
	}))

	t.Run("joined_signal_stays_terminal", runtimecore.WithSimulatedDeadline(func(t *testing.T) {
		counts := &bf402AdapterCounts{}
		adapter := bf402PublicAdapter(t, counts, func(ctx context.Context, _ sdkbilling.AccountWorkInput, _ context.CancelCauseFunc) (func(), error) {
			counts.registrations.Add(1)
			<-ctx.Done()
			return nil, errors.Join(sdkbilling.ErrRegistrationContextEnded, sdkbilling.ErrAccountFrozen)
		})
		opens, sends, err := runtimecore.RunBF402RegistrationThroughAdapter(bf402PrincipalContextForAdapter(), t, adapter.AttemptControl(), "[ttft_timeout=1]")
		require.ErrorIs(t, err, sdkbilling.ErrPreparedSendRefused)
		require.ErrorIs(t, err, sdkbilling.ErrAccountFrozen)
		require.False(t, errors.Is(err, aipapi.ErrTTFTTimeout))
		require.EqualValues(t, 1, counts.registrations.Load())
		require.EqualValues(t, 0, counts.authorizations.Load())
		require.EqualValues(t, 0, counts.unregisters.Load())
		require.EqualValues(t, 0, opens)
		require.EqualValues(t, 0, sends)
	}))

	t.Run("caller_cancellation_exact_signal", runtimecore.WithSimulatedDeadline(func(t *testing.T) {
		counts := &bf402AdapterCounts{}
		parent, cancelCaller := context.WithCancelCause(bf402PrincipalContextForAdapter())
		adapter := bf402PublicAdapter(t, counts, func(ctx context.Context, _ sdkbilling.AccountWorkInput, _ context.CancelCauseFunc) (func(), error) {
			counts.registrations.Add(1)
			cancelCaller(errors.New("custom caller cause"))
			<-ctx.Done()
			return nil, sdkbilling.ErrRegistrationContextEnded
		})
		opens, sends, err := runtimecore.RunBF402RegistrationThroughAdapter(parent, t, adapter.AttemptControl(), "[ttft_timeout=60]")
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, errors.Is(err, sdkbilling.ErrPreparedSendRefused), "caller cancellation is not a financial refusal")
		require.False(t, errors.Is(err, sdkbilling.ErrAccountFrozen), "a caller cause is not a registered refusal")
		require.EqualValues(t, 1, counts.registrations.Load())
		require.EqualValues(t, 0, counts.authorizations.Load())
		require.EqualValues(t, 0, counts.unregisters.Load())
		require.EqualValues(t, 0, opens)
		require.EqualValues(t, 0, sends)
	}))

	t.Run("late_success_released_once", runtimecore.WithSimulatedDeadline(func(t *testing.T) {
		counts := &bf402AdapterCounts{}
		adapter := bf402PublicAdapter(t, counts, func(ctx context.Context, _ sdkbilling.AccountWorkInput, _ context.CancelCauseFunc) (func(), error) {
			if counts.registrations.Add(1) == 1 {
				<-ctx.Done()
				return func() { counts.unregisters.Add(1) }, nil
			}
			return func() { counts.unregisters.Add(1) }, nil
		})
		opens, sends, err := runtimecore.RunBF402RegistrationThroughAdapter(bf402PrincipalContextForAdapter(), t, adapter.AttemptControl(), "[ttft_timeout=1]")
		require.ErrorIs(t, err, sdkbilling.ErrPreparedSendRefused)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.EqualValues(t, 1, counts.registrations.Load())
		require.EqualValues(t, 0, counts.authorizations.Load())
		require.EqualValues(t, 1, counts.unregisters.Load(), "a late-acquired inverse is released once")
		require.EqualValues(t, 0, opens)
		require.EqualValues(t, 0, sends)
	}))

	t.Run("registered_freeze_overlap_stays_terminal", func(t *testing.T) {
		for _, registeredFirst := range []bool{false, true} {
			name := "caller_first"
			if registeredFirst {
				name = "registered_first"
			}
			t.Run(name, runtimecore.WithSimulatedDeadline(func(t *testing.T) {
				counts := &bf402AdapterCounts{}
				adapter := bf402PublicAdapter(t, counts, func(ctx context.Context, _ sdkbilling.AccountWorkInput, cancel context.CancelCauseFunc) (func(), error) {
					counts.registrations.Add(1)
					if registeredFirst {
						cancel(&sdkbilling.FinancialDenial{Code: sdkbilling.FinancialAccountFrozen})
					}
					<-ctx.Done()
					if !registeredFirst {
						cancel(&sdkbilling.FinancialDenial{Code: sdkbilling.FinancialAccountFrozen})
					}
					return nil, sdkbilling.ErrRegistrationContextEnded
				})
				opens, sends, err := runtimecore.RunBF402RegistrationThroughAdapter(bf402PrincipalContextForAdapter(), t, adapter.AttemptControl(), "[ttft_timeout=1]")
				require.ErrorIs(t, err, sdkbilling.ErrPreparedSendRefused)
				require.ErrorIs(t, err, sdkbilling.ErrAccountFrozen)
				require.EqualValues(t, 1, counts.registrations.Load())
				require.EqualValues(t, 0, counts.authorizations.Load())
				require.EqualValues(t, 0, counts.unregisters.Load())
				require.EqualValues(t, 0, opens)
				require.EqualValues(t, 0, sends)
			}))
		}
	})

	t.Run("independent_error_overlap_stays_terminal", runtimecore.WithSimulatedDeadline(func(t *testing.T) {
		counts := &bf402AdapterCounts{}
		adapter := bf402PublicAdapter(t, counts, func(ctx context.Context, _ sdkbilling.AccountWorkInput, _ context.CancelCauseFunc) (func(), error) {
			counts.registrations.Add(1)
			<-ctx.Done()
			return nil, fmt.Errorf("independent registration: %w", errors.Join(errBF402IndependentAdapter, ctx.Err()))
		})
		opens, sends, err := runtimecore.RunBF402RegistrationThroughAdapter(bf402PrincipalContextForAdapter(), t, adapter.AttemptControl(), "[ttft_timeout=1]")
		require.ErrorIs(t, err, sdkbilling.ErrPreparedSendRefused)
		require.ErrorIs(t, err, errBF402IndependentAdapter)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.EqualValues(t, 1, counts.registrations.Load())
		require.EqualValues(t, 0, counts.authorizations.Load())
		require.EqualValues(t, 0, counts.unregisters.Load())
		require.EqualValues(t, 0, opens)
		require.EqualValues(t, 0, sends)
	}))
}
