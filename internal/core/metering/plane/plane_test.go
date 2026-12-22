package plane_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/internal/core/metering/plane"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func TestMoneyFromUsageEvent_ExplicitPresenceOnly(t *testing.T) {
	t.Parallel()
	if plane.MoneyFromUsageEvent(aipapi.Event{CostNanoUnits: 99, Currency: "USD", CostSource: "provider_reported"}) != nil {
		t.Fatal("nonzero cost without CostPresent must stay absent")
	}
	got := plane.MoneyFromUsageEvent(aipapi.Event{CostPresent: true, CostNanoUnits: 0, Currency: "EUR"})
	if got == nil || !got.Present || got.NanoUnits != 0 || got.Currency != "EUR" {
		t.Fatalf("authoritative zero lost: %+v", got)
	}
}

func TestQuantitiesFromUsageEvent_EmptyUnmarkedUsageDeltaOmits(t *testing.T) {
	t.Parallel()
	qs := plane.QuantitiesFromUsageEvent(aipapi.Event{Kind: aipapi.EventUsageDelta})
	if len(qs) != 0 {
		t.Fatalf("all-zero unmarked UsageDelta must omit quantities; got %+v", qs)
	}
}

func TestQuantitiesFromUsageEvent_LegacyUnmarkedNonzeroOnly(t *testing.T) {
	t.Parallel()
	qs := plane.QuantitiesFromUsageEvent(aipapi.Event{
		Kind: aipapi.EventUsageDelta, InputTokens: 3,
	})
	if len(qs) != 2 {
		t.Fatalf("want input + derived total only; got %+v", qs)
	}
	in, ok := checkpoint.QuantityComponentValue(qs, metering.ComponentInputToken)
	if !ok || in != 3 {
		t.Fatalf("input=%d ok=%v", in, ok)
	}
	total, ok := checkpoint.QuantityComponentValue(qs, metering.ComponentTotalToken)
	if !ok || total != 3 {
		t.Fatalf("derived total=%d ok=%v", total, ok)
	}
}

func TestQuantitiesFromUsageEvent_ExplicitZeroPresenceRetained(t *testing.T) {
	t.Parallel()
	qs := plane.QuantitiesFromUsageEvent(aipapi.Event{
		Kind: aipapi.EventUsageDelta,
		UsagePresence: aipapi.UsagePresence{
			InputTokens: true, OutputTokens: true, TotalTokens: true,
		},
	})
	in, ok := checkpoint.QuantityComponentValue(qs, metering.ComponentInputToken)
	if !ok || in != 0 {
		t.Fatalf("authoritative zero input lost: ok=%v v=%d", ok, in)
	}
}

func TestCustomerPlaneUsageEvent_StripsProviderScopesAndMoney(t *testing.T) {
	t.Parallel()
	ev := aipapi.Event{
		Kind:          aipapi.EventUsageDelta,
		CostNanoUnits: 999,
		Currency:      "USD",
		CostPresent:   true,
		CostSource:    string(aipapi.UsageSourceProviderReported),
		MessageIndex:  3,
		RawUsageJSON:  `{"provider":"x"}`,
		UsageScopes: []aipapi.ScopedUsageDelta{
			{
				InputTokens: 40, OutputTokens: 12, TotalTokens: 52,
				Accounting: aipapi.UsageAccountingMetadata{
					Plane: aipapi.UsagePlaneClientVisible, Source: aipapi.UsageSourceLocalTokenizer, Authority: aipapi.UsageAuthorityEstimated,
				},
			},
			{
				InputTokens: 200, OutputTokens: 80, TotalTokens: 280,
				Accounting: aipapi.UsageAccountingMetadata{
					Plane: aipapi.UsagePlaneProviderBillable, Source: aipapi.UsageSourceProviderReported, Authority: aipapi.UsageAuthorityAuthoritative,
				},
			},
		},
	}
	got := plane.CustomerPlaneUsageEvent(ev)
	if got.InputTokens != 40 || got.OutputTokens != 12 {
		t.Fatalf("customer plane tokens in=%d out=%d", got.InputTokens, got.OutputTokens)
	}
	if got.CostPresent || got.CostNanoUnits != 0 || got.Currency != "" {
		t.Fatalf("customer plane must strip money; got %+v", got)
	}
	// Projection is a fresh UsageDelta: aipapi.Event has no trace/model identity fields,
	// and provider RawUsageJSON must not leak onto the customer plane.
	if got.MessageIndex != 0 || got.RawUsageJSON != "" {
		t.Fatalf("customer projection must not carry provider envelope fields: %+v", got)
	}
}

func TestCustomerPlaneUsageEvent_DropsRelabeledProviderReportedScopesAndShells(t *testing.T) {
	t.Parallel()

	local := aipapi.ScopedUsageDelta{
		InputTokens: 40, OutputTokens: 12, TotalTokens: 52,
		Accounting: aipapi.UsageAccountingMetadata{
			Plane: aipapi.UsagePlaneClientVisible, Source: aipapi.UsageSourceLocalTokenizer, Authority: aipapi.UsageAuthorityEstimated,
		},
	}
	relabeled := func(source aipapi.UsageSource) aipapi.ScopedUsageDelta {
		scope := local
		scope.InputTokens, scope.OutputTokens, scope.TotalTokens = 900, 90, 990
		scope.Accounting.Source = source
		scope.Accounting.Authority = aipapi.UsageAuthorityAuthoritative
		return scope
	}
	billableCountAPI := relabeled(aipapi.UsageSourceProviderCountAPI)
	billableCountAPI.Accounting.Plane = aipapi.UsagePlaneProviderBillable
	mixed := aipapi.Event{
		Kind: aipapi.EventUsageDelta,
		UsageScopes: []aipapi.ScopedUsageDelta{
			local,
			relabeled(aipapi.UsageSourceProviderReported),
			relabeled(aipapi.UsageSourceProviderCountAPI),
			billableCountAPI,
		},
	}
	// The relabeled provider-reported scope drops, as does the
	// provider-billable provider-count-api scope (dropped by plane); the
	// relabeled client-visible provider-count-api scope (customer ingress
	// counted by the provider) is retained alongside the local scope.
	if got := plane.CustomerPlaneUsageEvent(mixed); got.InputTokens != 940 || got.OutputTokens != 102 || got.TotalTokens != 1042 || len(got.UsageScopes) != 2 {
		t.Fatalf("customer plane of mixed scopes = %+v, want local + provider-count-api scopes only", got)
	}

	shell := relabeled(aipapi.UsageSourceProviderReported)
	if got := plane.CustomerPlaneUsageEvent(aipapi.Event{
		Kind:        aipapi.EventUsageDelta,
		InputTokens: shell.InputTokens, OutputTokens: shell.OutputTokens, TotalTokens: shell.TotalTokens,
		Accounting: shell.Accounting,
	}); got.Kind != "" || len(got.UsageScopes) != 0 {
		t.Fatalf("customer plane of authoritative provider-reported shell = %+v, want zero Event", got)
	}

	billableShell := billableCountAPI
	if got := plane.CustomerPlaneUsageEvent(aipapi.Event{
		Kind:        aipapi.EventUsageDelta,
		InputTokens: billableShell.InputTokens, OutputTokens: billableShell.OutputTokens, TotalTokens: billableShell.TotalTokens,
		Accounting: billableShell.Accounting,
	}); got.Kind != "" || len(got.UsageScopes) != 0 {
		t.Fatalf("customer plane of provider-billable provider-count-api shell = %+v, want zero Event", got)
	}

	localShell := aipapi.Event{
		Kind:        aipapi.EventUsageDelta,
		InputTokens: 40, OutputTokens: 12, TotalTokens: 52,
		Accounting: local.Accounting,
	}
	if got := plane.CustomerPlaneUsageEvent(localShell); got.InputTokens != 40 || got.OutputTokens != 12 || len(got.UsageScopes) != 1 {
		t.Fatalf("customer plane of local shell = %+v, want the local counters", got)
	}
}

// A provider count-API result measures the customer's ingress input, and
// the streamusage reconstructor forces such results onto the client-visible
// plane. Authoritative provider-count-api scopes on that plane are customer
// evidence; only provider-billable scopes and provider-reported accounting
// (provider response usage, at any authority) drop from the customer plane.
func TestCustomerPlaneUsageEvent_RetainsAuthoritativeProviderCountAPIClientVisibleScope(t *testing.T) {
	t.Parallel()

	countAPI := aipapi.ScopedUsageDelta{
		InputTokens: 40, OutputTokens: 12, TotalTokens: 52,
		Accounting: aipapi.UsageAccountingMetadata{
			Plane: aipapi.UsagePlaneClientVisible, Source: aipapi.UsageSourceProviderCountAPI, Authority: aipapi.UsageAuthorityAuthoritative,
		},
	}
	got := plane.CustomerPlaneUsageEvent(aipapi.Event{
		Kind:        aipapi.EventUsageDelta,
		InputTokens: countAPI.InputTokens, OutputTokens: countAPI.OutputTokens, TotalTokens: countAPI.TotalTokens,
		Accounting:  countAPI.Accounting,
		UsageScopes: []aipapi.ScopedUsageDelta{countAPI},
	})
	if got.InputTokens != 40 || got.OutputTokens != 12 || got.TotalTokens != 52 || len(got.UsageScopes) != 1 {
		t.Fatalf("customer plane of authoritative provider-count-api client-visible scope = %+v, want retained counters", got)
	}
}

// Provider-reported response usage is never customer evidence, whatever its
// authority: relabeling (clientVisibleProviderUsageEvent) copies source and
// authority verbatim, so a non-authoritative provider-reported scope that
// lost its provider-billable plane must still drop from the customer plane.
func TestCustomerPlaneUsageEvent_DropsNonAuthoritativeProviderReportedScopesAndShells(t *testing.T) {
	t.Parallel()

	for _, authority := range []aipapi.UsageAuthority{
		aipapi.UsageAuthorityAdvisory,
		aipapi.UsageAuthorityEstimated,
		aipapi.UsageAuthorityUnknown,
	} {
		acct := aipapi.UsageAccountingMetadata{
			Plane: aipapi.UsagePlaneClientVisible, Source: aipapi.UsageSourceProviderReported, Authority: authority,
		}
		scoped := aipapi.Event{
			Kind: aipapi.EventUsageDelta,
			UsageScopes: []aipapi.ScopedUsageDelta{{
				InputTokens: 900, OutputTokens: 90, TotalTokens: 990, Accounting: acct,
			}},
		}
		if got := plane.CustomerPlaneUsageEvent(scoped); got.Kind != "" || len(got.UsageScopes) != 0 {
			t.Fatalf("authority=%q: customer plane of provider-reported scope = %+v, want zero Event", authority, got)
		}
		shell := aipapi.Event{
			Kind: aipapi.EventUsageDelta, InputTokens: 900, OutputTokens: 90, TotalTokens: 990, Accounting: acct,
		}
		if got := plane.CustomerPlaneUsageEvent(shell); got.Kind != "" || len(got.UsageScopes) != 0 {
			t.Fatalf("authority=%q: customer plane of provider-reported shell = %+v, want zero Event", authority, got)
		}
	}
}
