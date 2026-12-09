package execerr

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

func TestFinancialSafetyBF204(t *testing.T) {
	t.Run("identity", func(t *testing.T) {
		for _, tc := range []struct {
			code    sdkbilling.FinancialDenialCode
			target  error
			status  int
			message string
		}{
			{sdkbilling.FinancialInsufficientFunds, sdkbilling.ErrInsufficientFunds, 429, "insufficient credit"},
			{sdkbilling.FinancialAccountingUnavailable, sdkbilling.ErrAccountingUnavailable, 503, "billing unavailable"},
			{sdkbilling.FinancialUnsupportedEconomics, sdkbilling.ErrUnsupportedEconomics, 400, "unsupported economics"},
			{sdkbilling.FinancialAccountFrozen, sdkbilling.ErrAccountFrozen, 429, "insufficient credit"},
			{sdkbilling.FinancialSpendLimitExceeded, sdkbilling.ErrSpendLimitExceeded, 402, "spend limit exceeded"},
		} {
			t.Run(string(tc.code), func(t *testing.T) {
				err := fmt.Errorf("fake-token private.invalid foreign-account: %w", &sdkbilling.FinancialDenial{Code: tc.code, Cause: errors.New("foreign-account")})
				out := ClassifyExecute(err)
				if out.Status != tc.status || out.Message != tc.message || !errors.Is(out.Err, tc.target) {
					t.Fatalf("outcome=%+v", out)
				}
			})
		}
	})
	t.Run("privacy", func(t *testing.T) {
		secret := "fake-token.private.invalid/foreign-account"
		for _, code := range []sdkbilling.FinancialDenialCode{sdkbilling.FinancialInsufficientFunds, sdkbilling.FinancialAccountingUnavailable, sdkbilling.FinancialUnsupportedEconomics, sdkbilling.FinancialAccountFrozen, sdkbilling.FinancialSpendLimitExceeded, sdkbilling.FinancialDenialCode(secret)} {
			out := ClassifyExecute(fmt.Errorf("%s: %w", secret, &sdkbilling.FinancialDenial{Code: code, Cause: errors.New(secret)}))
			for _, fragment := range []string{"fake-token", "private.invalid", "foreign-account"} {
				if strings.Contains(out.Message, fragment) {
					t.Fatalf("leak: %q", out.Message)
				}
			}
		}
	})
	t.Run("legacy", func(t *testing.T) {
		for _, tc := range []struct {
			err     error
			status  int
			message string
		}{
			{billingport.ErrInsufficientSpendable, 429, "insufficient credit"}, {billingport.ErrAccountNotReady, 429, "insufficient credit"}, {billingport.ErrBillingStoreUnavailable, 503, "billing unavailable"},
		} {
			out := ClassifyExecute(fmt.Errorf("private: %w", tc.err))
			if out.Status != tc.status || out.Message != tc.message || !errors.Is(out.Err, tc.err) {
				t.Fatalf("legacy outcome=%+v", out)
			}
		}
	})
}
