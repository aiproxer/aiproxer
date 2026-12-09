package usagecost

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/accounting"
	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkmetering "github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func TestRawReturnsOnlyTheProviderLexeme(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		usage string
		want  string
	}{
		{name: "decimal", usage: `{"cost":0.000000125}`, want: "0.000000125"},
		{name: "explicit zero", usage: `{"cost":0}`, want: "0"},
		{name: "absent", usage: `{"input_tokens":1}`, want: ""},
		{name: "null", usage: `{"cost":null}`, want: ""},
		{name: "empty", usage: "", want: ""},
		{name: "malformed object", usage: `{"cost":`, want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := Raw(tc.usage); got != tc.want {
				t.Fatalf("Raw(%q) = %q, want %q", tc.usage, got, tc.want)
			}
		})
	}
}

func TestNanoUnitsRoundsRationalExactly(t *testing.T) {
	t.Parallel()
	tests := []struct {
		raw   string
		want  int64
		valid bool
	}{
		{raw: "0.000000125", want: 125, valid: true},
		{raw: "0.0000000015", want: 2, valid: true},
		{raw: "1", want: 1_000_000_000, valid: true},
		{raw: "0", want: 0, valid: true},
		{raw: "1.25e-7", want: 125, valid: true},
		{raw: "-0.5", valid: false},
		{raw: `"0.5"`, valid: false},
		{raw: "1e100", valid: false},
		{raw: "not-a-number", valid: false},
		{raw: "", valid: false},
	}
	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			t.Parallel()
			got, ok := NanoUnits(tc.raw)
			if ok != tc.valid {
				t.Fatalf("NanoUnits(%q) ok = %v, want %v", tc.raw, ok, tc.valid)
			}
			if ok && got != tc.want {
				t.Fatalf("NanoUnits(%q) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}

func TestApplyKeepsPresenceSeparateFromValue(t *testing.T) {
	t.Parallel()
	zero := aipapi.Event{}
	Apply(&zero, "0")
	if !zero.CostPresent || zero.CostNanoUnits != 0 || zero.Currency != "USD" || zero.CostSource != accounting.CostSourceProviderReported {
		t.Fatalf("explicit zero cost = %+v, want present 0 USD %q", zero, accounting.CostSourceProviderReported)
	}

	absent := aipapi.Event{}
	Apply(&absent, "")
	if absent.CostPresent || absent.CostNanoUnits != 0 || absent.Currency != "" || absent.CostSource != "" {
		t.Fatalf("absent cost became money: %+v", absent)
	}
}

func TestAppendChargeRequiresAuthoritativeProviderMoney(t *testing.T) {
	t.Parallel()
	money := aipapi.Event{
		RawUsageJSON: `{"cost":0.000000125}`,
		Accounting:   aipapi.UsageAccountingMetadata{Source: aipapi.UsageSourceProviderReported},
	}
	Apply(&money, Raw(money.RawUsageJSON))
	draft := coremetering.ProviderEvidenceDraft{SourceEventKey: "cost:source"}
	AppendCharge(&draft, money)
	if len(draft.Charges) != 1 {
		t.Fatalf("charges = %d, want 1: %+v", len(draft.Charges), draft.Charges)
	}
	charge := draft.Charges[0]
	if charge.ChargeItemID != "cost:cost:source" || charge.Kind != sdkmetering.ChargeKindAggregate || charge.Currency != "USD" {
		t.Fatalf("charge = %+v", charge)
	}
	if charge.Amount == nil || charge.Amount.CanonicalString() != "125/9" {
		t.Fatalf("charge amount = %v, want 125 nano", charge.Amount)
	}

	unknown := money
	unknown.Accounting.Source = aipapi.UsageSourceLocalEstimator
	unknownDraft := coremetering.ProviderEvidenceDraft{SourceEventKey: "cost:source"}
	AppendCharge(&unknownDraft, unknown)
	if len(unknownDraft.Charges) != 0 {
		t.Fatalf("non-provider evidence produced a charge: %+v", unknownDraft.Charges)
	}
}
