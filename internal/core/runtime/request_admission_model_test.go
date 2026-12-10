package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// Logical-request admission carries the one model the resolved route names so
// model-family policy has a deterministic scope. A composite route may run more
// than one model, so it carries none and family rules fall back to the broad
// ceiling.
func TestRequestAdmit_CarriesResolvedSingleLeafModel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, selector, want string
		uses                 bool
	}{
		{"explicit route", "backend:claude-opus-4-1", "claude-opus-4-1", true},
		{"model only", "claude-opus-4-1", "claude-opus-4-1", true},
		{"failover route", "a:claude-opus-4-1|b:claude-haiku-4", "", true},
		{"parallel route", "a:claude-opus-4-1!b:claude-haiku-4", "", true},
		{"empty selector", "", "", true},
		{"provider without model scope", "backend:claude-opus-4-1", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			prov := &countingAdmitRequestProvider{}
			ex := &Executor{}
			ex.RequestCoordinator = &authoritycoord.RequestCoordinator{
				Slots: []authoritycoord.RequestSlot{{
					ID: "qty-req", Class: authoritycoord.PriorityQuotaBudgetRate, Provider: prov, Strength: authority.StrengthRequired, NeedsRequestModel: tc.uses,
				}},
			}
			ingress := aipapi.Call{ID: "req-model", Route: aipapi.RouteIntent{Selector: tc.selector}}
			_, err := ex.admitRequestAuthority(context.Background(), "req-model", "a-1", "trace-model",
				scope.PrincipalScopeView{TenantID: scope.Known("tenant"), PrincipalID: scope.Known("user")}, &ingress)
			if err != nil {
				t.Fatalf("admitRequestAuthority: %v", err)
			}
			got, _ := prov.last.Load().(authority.RequestAdmission)
			if got.Model != tc.want {
				t.Fatalf("admission model = %q, want %q", got.Model, tc.want)
			}
		})
	}
}
