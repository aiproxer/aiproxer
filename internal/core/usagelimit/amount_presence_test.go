package usagelimit

import "testing"

// A count that could not be computed must reach a rule's amount selection as
// "no amount" rather than a present zero, so the rule's configured failure
// behavior decides instead of a fabricated reservation of 0.
func TestPreflightUsageUnavailableInputHasNoInputAmount(t *testing.T) {
	t.Parallel()
	p := PreflightUsage{InputTokensUnavailable: true}
	if _, ok := p.AmountForUnit(AmountUnitInputTokens); ok {
		t.Fatal("unavailable ingress count must not yield a present input_tokens amount")
	}
}

// A total inferred from an unknown input would present missing evidence as a
// real number; only an explicit total may survive the unknown input.
func TestPreflightUsageUnavailableInputHasNoInferredTotal(t *testing.T) {
	t.Parallel()
	p := PreflightUsage{InputTokensUnavailable: true, OutputTokens: 20}
	if _, ok := p.AmountForUnit(AmountUnitTotalTokens); ok {
		t.Fatal("a total inferred from an unknown input must stay unavailable")
	}

	explicit := PreflightUsage{InputTokensUnavailable: true, OutputTokens: 20, TotalTokens: 33, TotalTokensPresent: true}
	got, ok := explicit.AmountForUnit(AmountUnitTotalTokens)
	if !ok || got.Value != 33 {
		t.Fatalf("explicit total = %+v ok=%v, want 33 present", got, ok)
	}
}

// Every existing zero-value literal keeps meaning "known", so presence is
// opt-in and the documented inclusion schema is unchanged.
func TestPreflightUsageKnownInputStaysPresent(t *testing.T) {
	t.Parallel()
	p := PreflightUsage{InputTokens: 12, OutputTokens: 4}
	if got, ok := p.AmountForUnit(AmountUnitInputTokens); !ok || got.Value != 12 {
		t.Fatalf("input amount = %+v ok=%v, want 12 present", got, ok)
	}
	if got, ok := p.AmountForUnit(AmountUnitTotalTokens); !ok || got.Value != 16 {
		t.Fatalf("inferred total = %+v ok=%v, want 16 present", got, ok)
	}
}
