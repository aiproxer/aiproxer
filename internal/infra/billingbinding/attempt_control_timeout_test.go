package billingbinding_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/infra/billingbinding"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

type bf402tPublicRegister func(context.Context, sdkbilling.AccountWorkInput, context.CancelCauseFunc) (func(), error)

func bf402tFinancialDenial() *sdkbilling.FinancialDenial {
	return &sdkbilling.FinancialDenial{Code: sdkbilling.FinancialAccountFrozen}
}

func bf402tAssertFinancialDenial(t *testing.T, err error) {
	t.Helper()
	var denial *sdkbilling.FinancialDenial
	if !errors.As(err, &denial) || denial.Code != sdkbilling.FinancialAccountFrozen {
		t.Fatalf("err=%v, lost the real SDK financial denial", err)
	}
	if !errors.Is(err, sdkbilling.ErrAccountFrozen) {
		t.Fatalf("err=%v, lost the real SDK ErrAccountFrozen identity", err)
	}
}

func bf402tPublicAdapter(t *testing.T, register bf402tPublicRegister) *billingbinding.Adapter {
	t.Helper()
	parts := newParts()
	parts.quoter.quote = quoteFixture(t)
	binding := validBinding(t, parts)
	binding.AttemptControl = &sdkbilling.AttemptControl{
		Authorize: func(context.Context, sdkbilling.AttemptAuthorizationInput) (sdkbilling.AttemptAuthorizationResult, error) {
			return sdkbilling.AttemptAuthorizationResult{}, nil
		},
		RegisterWork: register,
		SealCall:     func(context.Context, sdkbilling.FundingCallSealInput) error { return nil },
		RecordDisposition: func(context.Context, sdkbilling.SendDispositionInput) error {
			return nil
		},
	}
	adapter, err := billingbinding.NewAdapter(binding)
	if err != nil {
		t.Fatal(err)
	}
	return adapter
}

func bf402tPublicWork() billingport.AccountWorkInput {
	return billingport.AccountWorkInput{StoreID: testStore, AccountID: "acct-1", Scope: validScope()}
}

func bf402tDeadline(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	t.Cleanup(cancel)
	if ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("deadline fixture err=%v, want DeadlineExceeded", ctx.Err())
	}
	return ctx
}

func bf402tCanceled(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if ctx.Err() != context.Canceled {
		t.Fatalf("cancel fixture err=%v, want Canceled", ctx.Err())
	}
	return ctx
}

func bf402tAssertWrapped(t *testing.T, err error, causes ...error) {
	t.Helper()
	if err == sdkbilling.ErrRegistrationContextEnded {
		t.Fatal("sentinel was promoted unchanged")
	}
	if !errors.Is(err, billingbinding.ErrAttemptControl) {
		t.Fatalf("err=%v, want the public adapter wrapper identity", err)
	}
	for _, cause := range causes {
		if !errors.Is(err, cause) {
			t.Fatalf("err=%v, lost identity %v", err, cause)
		}
	}
}

func bf402tAssertSignal(t *testing.T, unregister func(), err error) {
	t.Helper()
	if err != sdkbilling.ErrRegistrationContextEnded {
		t.Fatalf("err=%v, want the exact opted-in sentinel", err)
	}
	if unregister != nil {
		t.Fatal("context-only signal returned a transferred inverse")
	}
}

func TestFinancialSafetyBF402T_Public(t *testing.T) {
	t.Run("signal/deadline", func(t *testing.T) {
		adapter := bf402tPublicAdapter(t, func(context.Context, sdkbilling.AccountWorkInput, context.CancelCauseFunc) (func(), error) {
			return nil, sdkbilling.ErrRegistrationContextEnded
		})
		unregister, err := adapter.AttemptControl().RegisterWork(bf402tDeadline(t), bf402tPublicWork(), func(error) {})
		bf402tAssertSignal(t, unregister, err)
	})

	t.Run("signal/cancellation", func(t *testing.T) {
		adapter := bf402tPublicAdapter(t, func(context.Context, sdkbilling.AccountWorkInput, context.CancelCauseFunc) (func(), error) {
			return nil, sdkbilling.ErrRegistrationContextEnded
		})
		unregister, err := adapter.AttemptControl().RegisterWork(bf402tCanceled(t), bf402tPublicWork(), func(error) {})
		bf402tAssertSignal(t, unregister, err)
	})

	t.Run("legacy_bare/deadline", func(t *testing.T) {
		adapter := bf402tPublicAdapter(t, func(context.Context, sdkbilling.AccountWorkInput, context.CancelCauseFunc) (func(), error) {
			return nil, context.DeadlineExceeded
		})
		_, err := adapter.AttemptControl().RegisterWork(bf402tDeadline(t), bf402tPublicWork(), func(error) {})
		bf402tAssertWrapped(t, err, context.DeadlineExceeded)
	})

	t.Run("legacy_bare/cancellation", func(t *testing.T) {
		adapter := bf402tPublicAdapter(t, func(context.Context, sdkbilling.AccountWorkInput, context.CancelCauseFunc) (func(), error) {
			return nil, context.Canceled
		})
		_, err := adapter.AttemptControl().RegisterWork(bf402tCanceled(t), bf402tPublicWork(), func(error) {})
		bf402tAssertWrapped(t, err, context.Canceled)
	})

	t.Run("signal_live_context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		releases := 0
		adapter := bf402tPublicAdapter(t, func(context.Context, sdkbilling.AccountWorkInput, context.CancelCauseFunc) (func(), error) {
			return func() { releases++; cancel() }, sdkbilling.ErrRegistrationContextEnded
		})
		unregister, err := adapter.AttemptControl().RegisterWork(ctx, bf402tPublicWork(), func(error) {})
		bf402tAssertWrapped(t, err, sdkbilling.ErrRegistrationContextEnded)
		if unregister != nil || releases != 1 || ctx.Err() == nil {
			t.Fatalf("unregister=%t releases=%d ctxErr=%v, want the live-context signal wrapped after one cleanup", unregister != nil, releases, ctx.Err())
		}
	})

	t.Run("nested_signal/wrapped", func(t *testing.T) {
		adapter := bf402tPublicAdapter(t, func(context.Context, sdkbilling.AccountWorkInput, context.CancelCauseFunc) (func(), error) {
			return nil, fmt.Errorf("producer: %w", sdkbilling.ErrRegistrationContextEnded)
		})
		_, err := adapter.AttemptControl().RegisterWork(bf402tDeadline(t), bf402tPublicWork(), func(error) {})
		bf402tAssertWrapped(t, err, sdkbilling.ErrRegistrationContextEnded)
	})

	t.Run("nested_signal/joined", func(t *testing.T) {
		denial := bf402tFinancialDenial()
		adapter := bf402tPublicAdapter(t, func(context.Context, sdkbilling.AccountWorkInput, context.CancelCauseFunc) (func(), error) {
			return nil, errors.Join(sdkbilling.ErrRegistrationContextEnded, denial)
		})
		_, err := adapter.AttemptControl().RegisterWork(bf402tDeadline(t), bf402tPublicWork(), func(error) {})
		bf402tAssertWrapped(t, err, sdkbilling.ErrRegistrationContextEnded)
		bf402tAssertFinancialDenial(t, err)
	})

	t.Run("financial_independent_overlap", func(t *testing.T) {
		denial := bf402tFinancialDenial()
		independent := errors.New("independent registrar failure")
		adapter := bf402tPublicAdapter(t, func(context.Context, sdkbilling.AccountWorkInput, context.CancelCauseFunc) (func(), error) {
			return nil, errors.Join(denial, independent)
		})
		_, err := adapter.AttemptControl().RegisterWork(bf402tDeadline(t), bf402tPublicWork(), func(error) {})
		bf402tAssertWrapped(t, err, independent)
		bf402tAssertFinancialDenial(t, err)
	})

	t.Run("error_cleanup/signal", func(t *testing.T) {
		releases := 0
		adapter := bf402tPublicAdapter(t, func(context.Context, sdkbilling.AccountWorkInput, context.CancelCauseFunc) (func(), error) {
			return func() { releases++ }, sdkbilling.ErrRegistrationContextEnded
		})
		unregister, err := adapter.AttemptControl().RegisterWork(bf402tDeadline(t), bf402tPublicWork(), func(error) {})
		bf402tAssertSignal(t, unregister, err)
		if releases != 1 {
			t.Fatalf("releases=%d, want exactly one cleanup call for the context-only signal", releases)
		}
	})

	t.Run("error_cleanup/independent", func(t *testing.T) {
		releases := 0
		independent := errors.New("independent registrar failure")
		adapter := bf402tPublicAdapter(t, func(context.Context, sdkbilling.AccountWorkInput, context.CancelCauseFunc) (func(), error) {
			return func() { releases++ }, independent
		})
		unregister, err := adapter.AttemptControl().RegisterWork(bf402tDeadline(t), bf402tPublicWork(), func(error) {})
		bf402tAssertWrapped(t, err, independent)
		if unregister != nil || releases != 1 {
			t.Fatalf("unregister=%t releases=%d, want the inverse released once and not returned", unregister != nil, releases)
		}
	})

	t.Run("nil_error_inverse/signal", func(t *testing.T) {
		producerReleases := 0
		adapter := bf402tPublicAdapter(t, func(context.Context, sdkbilling.AccountWorkInput, context.CancelCauseFunc) (func(), error) {
			producerReleases++
			return nil, sdkbilling.ErrRegistrationContextEnded
		})
		unregister, err := adapter.AttemptControl().RegisterWork(bf402tDeadline(t), bf402tPublicWork(), func(error) {})
		bf402tAssertSignal(t, unregister, err)
		if producerReleases != 1 {
			t.Fatalf("producer releases=%d, want the internal release preserved without an extra one", producerReleases)
		}
	})

	t.Run("nil_error_inverse/independent", func(t *testing.T) {
		producerReleases := 0
		independent := errors.New("independent registrar failure")
		adapter := bf402tPublicAdapter(t, func(context.Context, sdkbilling.AccountWorkInput, context.CancelCauseFunc) (func(), error) {
			producerReleases++
			return nil, independent
		})
		unregister, err := adapter.AttemptControl().RegisterWork(bf402tDeadline(t), bf402tPublicWork(), func(error) {})
		bf402tAssertWrapped(t, err, independent)
		if unregister != nil || producerReleases != 1 {
			t.Fatalf("unregister=%t producer releases=%d, want identity without an extra release", unregister != nil, producerReleases)
		}
	})

	t.Run("success_cleanup", func(t *testing.T) {
		releases := 0
		adapter := bf402tPublicAdapter(t, func(context.Context, sdkbilling.AccountWorkInput, context.CancelCauseFunc) (func(), error) {
			return func() { releases++ }, nil
		})
		unregister, err := adapter.AttemptControl().RegisterWork(t.Context(), bf402tPublicWork(), func(error) {})
		if err != nil || unregister == nil {
			t.Fatalf("unregister=%t err=%v, want a transferred inverse", unregister != nil, err)
		}
		if releases != 0 {
			t.Fatalf("releases=%d, want no early release", releases)
		}
		unregister()
		unregister()
		if releases != 1 {
			t.Fatalf("releases=%d, want one idempotent unregister effect", releases)
		}
	})

	t.Run("nil_success", func(t *testing.T) {
		adapter := bf402tPublicAdapter(t, func(context.Context, sdkbilling.AccountWorkInput, context.CancelCauseFunc) (func(), error) {
			return nil, nil
		})
		unregister, err := adapter.AttemptControl().RegisterWork(t.Context(), bf402tPublicWork(), func(error) {})
		if unregister != nil || !errors.Is(err, billingbinding.ErrAttemptControlIncomplete) {
			t.Fatalf("unregister=%t err=%v, want the existing incomplete refusal", unregister != nil, err)
		}
	})

	t.Run("nil_attachment", func(t *testing.T) {
		parts := newParts()
		parts.quoter.quote = quoteFixture(t)
		adapter, err := billingbinding.NewAdapter(validBinding(t, parts))
		if err != nil {
			t.Fatal(err)
		}
		if adapter.AttemptControl() != nil {
			t.Fatal("legacy binding without an attachment exposed attempt control")
		}
	})
}
