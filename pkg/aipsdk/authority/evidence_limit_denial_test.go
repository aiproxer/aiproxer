package authority_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/stretchr/testify/require"
)

func TestSafeEvidence_LimitDenialIsInProcessOnly(t *testing.T) {
	evidence := authority.SafeEvidence{Category: "quota", Code: "quota_exceeded", RuleID: "private-rule"}
	for _, detail := range []*aipapi.LimitDenialDetails{nil, {Class: aipapi.LimitClassCaller, PublicLimitID: "public-limit"}} {
		evidence.LimitDenial = detail
		encoded, err := json.Marshal(evidence)
		require.NoError(t, err)
		require.JSONEq(t, `{"category":"quota","code":"quota_exceeded","rule_id":"private-rule"}`, string(encoded))
	}
}

func TestSafeEvidence_ObserverJSONRetainsLegacyOmission(t *testing.T) {
	detail := aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, PublicLimitID: "public-limit"}
	for _, tc := range []struct {
		name     string
		evidence authority.SafeEvidence
		want     string
	}{
		{"zero", authority.SafeEvidence{}, ""},
		{"category", authority.SafeEvidence{Category: "quota"}, `{"category":"quota"}`},
		{"code", authority.SafeEvidence{Code: "quota_exceeded"}, `{"code":"quota_exceeded"}`},
		{"message", authority.SafeEvidence{Message: "denied"}, `{"message":"denied"}`},
		{"rule id", authority.SafeEvidence{RuleID: "rule"}, `{"rule_id":"rule"}`},
		{"provider id", authority.SafeEvidence{ProviderID: "provider"}, `{"provider_id":"provider"}`},
		{"empty nonnil attrs", authority.SafeEvidence{Attrs: map[string]string{}}, `{}`},
		{"empty nonnil refs", authority.SafeEvidence{EvidenceRefs: []metering.ObservationRef{}}, `{}`},
		{"quota policy ref", authority.SafeEvidence{QuotaPolicyRef: &authority.QuotaPolicyRef{ID: "policy"}}, `{"quota_policy_ref":{"method":"","id":"policy","version":"","hash":""}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, d := range []*aipapi.LimitDenialDetails{nil, &detail} {
				ev := tc.evidence
				ev.LimitDenial = d
				for _, result := range []any{
					authority.Decision{Kind: authority.DecisionDeny, Evidence: ev},
					authority.LeaseDecision{Kind: authority.LeaseDeny, Evidence: ev},
					authority.Settlement{Kind: authority.SettlementFinal, Evidence: ev},
				} {
					encoded, err := json.Marshal(result)
					require.NoError(t, err)
					var object map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(encoded, &object))
					require.Equal(t, tc.want, string(object["evidence"]), "%T with detail %v", result, d != nil)
				}
			}
		})
	}
}
