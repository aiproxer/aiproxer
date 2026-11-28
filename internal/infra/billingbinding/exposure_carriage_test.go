package billingbinding_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

// testOpaqueQuote is deliberately not store + ":" + call, so a derived quote
// identity can never satisfy the carriage assertions.
const testOpaqueQuote, testExposureID = "quote-9c41f2-opaque", "exposure-bf402p-7d31"

func TestFinancialSafetyBF402P_Adapter(t *testing.T) {
	t.Run("adapter_carries_exact_handle", func(t *testing.T) {
		parts := newParts()
		a := newAdapter(t, parts)
		parts.quoter.quote.ID = testOpaqueQuote
		parts.admitter.handle = sdkbilling.ExposureHandle{StoreID: testStore, BillingCallID: testCall, ExposureID: testExposureID, QuoteID: testOpaqueQuote}
		exp, err := a.Admit(scopedCtx(validScope()), admitInput())
		if err != nil {
			t.Fatalf("Admit: %v", err)
		}
		got := exp.AttemptExposure
		if got.StoreID != testStore || got.BillingCallID != testCall || got.ExposureID != testExposureID || got.QuoteID != testOpaqueQuote {
			t.Fatalf("admitted handle = %+v, want the exact producer identity", got)
		}
		if got.QuoteID == testStore+":"+testCall {
			t.Fatal("quote identity was derived from store/call")
		}
	})

	t.Run("adapter_rejects_mismatched_identity", func(t *testing.T) {
		parts := newParts()
		a := newAdapter(t, parts)
		parts.quoter.quote.ID = testOpaqueQuote
		foreign := map[string]sdkbilling.ExposureHandle{
			"store": {StoreID: "store-foreign", BillingCallID: testCall, ExposureID: testExposureID, QuoteID: testOpaqueQuote},
			"call":  {StoreID: testStore, BillingCallID: "call-foreign", ExposureID: testExposureID, QuoteID: testOpaqueQuote},
			"quote": {StoreID: testStore, BillingCallID: testCall, ExposureID: testExposureID, QuoteID: "quote-foreign"},
		}
		for name, handle := range foreign {
			t.Run(name, func(t *testing.T) {
				parts.admitter.handle = handle
				exp, err := a.Admit(scopedCtx(validScope()), admitInput())
				if !errors.Is(err, sdkbilling.ErrAdmissionMismatch) {
					t.Fatalf("Admit error = %v, want ErrAdmissionMismatch", err)
				}
				if exp.AccountID != "" || exp.CallID != "" || exp.AttemptExposure != (billingport.AttemptExposureHandle{}) {
					t.Fatalf("foreign %s identity escaped into %+v", name, exp)
				}
			})
		}
	})

	t.Run("json_exclusion", func(t *testing.T) {
		parts := newParts()
		a := newAdapter(t, parts)
		parts.quoter.quote.ID = testOpaqueQuote
		parts.admitter.handle = sdkbilling.ExposureHandle{StoreID: testStore, BillingCallID: testCall, ExposureID: testExposureID, QuoteID: testOpaqueQuote}
		exp, err := a.Admit(scopedCtx(validScope()), admitInput())
		if err != nil {
			t.Fatalf("Admit: %v", err)
		}
		raw, err := json.Marshal(exp)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		for _, forbidden := range []string{"AttemptExposure", "attempt_exposure", testExposureID, testOpaqueQuote} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatalf("transient handle identity %q leaked into %s", forbidden, raw)
			}
		}
	})
}
