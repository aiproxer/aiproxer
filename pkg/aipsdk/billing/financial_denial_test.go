package billing

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestFinancialSafetyBF204(t *testing.T) {
	t.Run("identity", func(t *testing.T) {
		for _, tc := range []struct {
			code   FinancialDenialCode
			target error
		}{
			{FinancialInsufficientFunds, ErrInsufficientFunds},
			{FinancialAccountingUnavailable, ErrAccountingUnavailable},
			{FinancialUnsupportedEconomics, ErrUnsupportedEconomics},
			{FinancialAccountFrozen, ErrAccountFrozen},
		} {
			t.Run(string(tc.code), func(t *testing.T) {
				cause := errors.New("private cause")
				denial := &FinancialDenial{Code: tc.code, Cause: cause}
				wrapped := fmt.Errorf("outer: %w", denial)
				var got *FinancialDenial
				if !errors.Is(wrapped, tc.target) || !errors.Is(wrapped, cause) || !errors.As(wrapped, &got) || got != denial {
					t.Fatalf("lost reason or cause: %v", wrapped)
				}
			})
		}
	})
	t.Run("privacy", func(t *testing.T) {
		secret := "fake-token.private.invalid/foreign-account"
		err := &FinancialDenial{Code: FinancialDenialCode(secret), Cause: errors.New(secret)}
		if strings.Contains(err.Error(), secret) || errors.Is(err, ErrInsufficientFunds) {
			t.Fatalf("unknown code escaped: %v", err)
		}
	})
}
