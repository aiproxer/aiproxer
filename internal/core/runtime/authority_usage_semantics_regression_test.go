package runtime

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestAuthorityUsageEventDropsClientVisibleScopeFromBillableMerge(t *testing.T) {
	t.Parallel()

	provider := aipapi.ScopedUsageDelta{
		InputTokens:  20,
		OutputTokens: 5,
		TotalTokens:  25,
		Accounting: aipapi.UsageAccountingMetadata{
			Plane:     aipapi.UsagePlaneProviderBillable,
			Source:    aipapi.UsageSourceProviderReported,
			Authority: aipapi.UsageAuthorityAuthoritative,
		},
	}
	client := aipapi.ScopedUsageDelta{
		InputTokens:  3,
		OutputTokens: 40,
		TotalTokens:  43,
		Accounting: aipapi.UsageAccountingMetadata{
			Plane:     aipapi.UsagePlaneClientVisible,
			Source:    aipapi.UsageSourceLocalTokenizer,
			Authority: aipapi.UsageAuthorityEstimated,
		},
	}
	got := authorityUsageEvent([]aipapi.Event{{
		Kind:          aipapi.EventUsageDelta,
		UsageScopes:   []aipapi.ScopedUsageDelta{client, provider},
		CostNanoUnits: 99,
		Currency:      "USD",
		CostSource:    string(aipapi.UsageSourceLocalEstimator),
	}})
	if got.Kind != aipapi.EventUsageDelta || len(got.UsageScopes) != 1 {
		t.Fatalf("authority merge = %#v, want one provider scope", got)
	}
	if got.UsageScopes[0].Accounting != provider.Accounting || got.InputTokens != provider.InputTokens || got.OutputTokens != provider.OutputTokens {
		t.Fatalf("authority merge selected wrong counters/scope: %#v", got)
	}
	if got.CostNanoUnits != 0 || got.Currency != "" || got.CostSource != "" {
		t.Fatalf("ambiguous event-level cost leaked into provider merge: %#v", got)
	}
}

func TestMergeUsageEventsReturnsAbsentEventWhenNothingIsIncluded(t *testing.T) {
	t.Parallel()

	if got := mergeUsageEventsForClient(nil, false); got.Kind != "" {
		t.Fatalf("empty merge kind = %q, want absent event", got.Kind)
	}
	got := mergeUsageEventsForClient([]aipapi.Event{{Kind: aipapi.EventUsageDelta, UsageScopes: []aipapi.ScopedUsageDelta{{
		Accounting: aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneProviderBillable},
	}}}}, true)
	if got.Kind != "" {
		t.Fatalf("all-skipped merge kind = %q, want absent event", got.Kind)
	}
}

func TestUnmarkedProviderUsageIsNotAuthoritative(t *testing.T) {
	t.Parallel()

	if authoritativeProviderAccounting(aipapi.UsageAccountingMetadata{
		Plane:     aipapi.UsagePlaneProviderBillable,
		Authority: aipapi.UsageAuthorityAuthoritative,
	}) {
		t.Fatal("provider usage without an explicit provider source must not be authoritative")
	}
}
