package billing_test

import (
	"context"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

func completeAttemptControl() *billing.AttemptControl {
	return &billing.AttemptControl{
		Authorize: func(context.Context, billing.AttemptAuthorizationInput) (billing.AttemptAuthorizationResult, error) {
			return billing.AttemptAuthorizationResult{}, nil
		},
		RegisterWork: func(context.Context, billing.AccountWorkInput, context.CancelCauseFunc) (func(), error) {
			return func() {}, nil
		},
		SealCall: func(context.Context, billing.FundingCallSealInput) error { return nil },
		RecordDisposition: func(context.Context, billing.SendDispositionInput) error {
			return nil
		},
	}
}

func TestFinancialSafetyBF401(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		cases := map[string]func(*billing.AttemptControl){
			"authorize":          func(c *billing.AttemptControl) { c.Authorize = nil },
			"register_work":      func(c *billing.AttemptControl) { c.RegisterWork = nil },
			"seal_call":          func(c *billing.AttemptControl) { c.SealCall = nil },
			"record_disposition": func(c *billing.AttemptControl) { c.RecordDisposition = nil },
		}
		for name, remove := range cases {
			t.Run(name, func(t *testing.T) {
				binding := validBinding(t)
				control := completeAttemptControl()
				remove(control)
				binding.AttemptControl = control
				if err := binding.Validate(); !errors.Is(err, billing.ErrInvalidBinding) || !errors.Is(err, billing.ErrMissingAttemptControl) {
					t.Fatalf("err=%v, want invalid binding with missing attempt control", err)
				}
			})
		}
		t.Run("typed_nil_callback", func(t *testing.T) {
			binding := validBinding(t)
			var authorize func(context.Context, billing.AttemptAuthorizationInput) (billing.AttemptAuthorizationResult, error)
			control := completeAttemptControl()
			control.Authorize = authorize
			binding.AttemptControl = control
			if err := binding.Validate(); !errors.Is(err, billing.ErrMissingAttemptControl) {
				t.Fatalf("err=%v, want missing attempt control", err)
			}
		})
	})

	t.Run("legacy", func(t *testing.T) {
		binding := validBinding(t)
		binding.AttemptControl = nil
		if err := binding.Validate(); err != nil {
			t.Fatalf("version-1 binding without attempt control must stay valid: %v", err)
		}
		if binding.Version != billing.BindingVersionV1 {
			t.Fatalf("version=%d, want version 1", binding.Version)
		}
		if err := billing.ValidateBindings([]billing.Binding{binding}); err != nil {
			t.Fatalf("legacy publication failed: %v", err)
		}
	})

	t.Run("complete", func(t *testing.T) {
		binding := validBinding(t)
		binding.AttemptControl = completeAttemptControl()
		if err := binding.Validate(); err != nil {
			t.Fatalf("complete attempt control must be accepted: %v", err)
		}
	})
}
