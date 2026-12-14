package runtimebundle

import (
	"fmt"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
)

type (
	characterizationRequest     struct{ authority.RequestProvider }
	characterizationAttempt     struct{ authority.AttemptProvider }
	characterizationConcurrency struct{ authority.ConcurrencyProvider }
)

func TestRegistrationCharacterization_OwnerEntryPrecedence(t *testing.T) {
	desc := func(id string, stages ...authority.Stage) authority.ProviderDescriptor {
		d := authority.ProviderDescriptor{ID: id, Kind: authority.ProviderKindAuthority}
		for _, stage := range stages {
			d.Postures = append(d.Postures, authority.StagePosture{Stage: stage, Strength: authority.StrengthRequired, FailureBehavior: authority.FailureFailClosed})
		}
		return d
	}
	request := func(id string, extra ...authority.Stage) authority.RequestRegistration {
		return authority.RequestRegistration{Descriptor: desc(id, append([]authority.Stage{authority.StageRequestAdmit}, extra...)...), Priority: authority.RequestPriorityQuotaBudgetRate, Provider: characterizationRequest{}}
	}
	attempt := func(id string, extra ...authority.Stage) authority.AttemptRegistration {
		return authority.AttemptRegistration{Descriptor: desc(id, append([]authority.Stage{authority.StageAttemptAdmit}, extra...)...), Priority: authority.AttemptPriorityQuotaRate, Provider: characterizationAttempt{}}
	}
	overlap := fmt.Sprintf("%s: duplicate provider id %q for overlapping stage %q", "runtimebundle", "shared", authority.StageRequestSettle)
	for _, row := range []struct {
		name string
		n    ProductionOptions
		want string
	}{
		{"distinct-stages", ProductionOptions{RequestRegistrations: []authority.RequestRegistration{request(" shared ")}, AttemptRegistrations: []authority.AttemptRegistration{attempt("shared")}}, ""},
		{"cross-stage-trim", ProductionOptions{RequestRegistrations: []authority.RequestRegistration{request(" shared ", authority.StageRequestSettle)}, AttemptRegistrations: []authority.AttemptRegistration{attempt("shared", authority.StageRequestSettle)}}, overlap},
		{"same-stage-repeat", ProductionOptions{RequestRegistrations: []authority.RequestRegistration{request("shared"), request(" shared ")}}, "runtimebundle: duplicate request registration id \"shared\""},
		{"duplicate-posture", ProductionOptions{RequestRegistrations: []authority.RequestRegistration{request("shared", authority.StageRequestAdmit)}}, "runtimebundle: request_registrations[0]: authority: postures[1]: duplicate stage \"request_admit\""},
		{"blank-id", ProductionOptions{RequestRegistrations: []authority.RequestRegistration{request(" ")}}, "runtimebundle: request_registrations[0]: authority: provider id required"},
		{"concurrency-overlap", ProductionOptions{RequestRegistrations: []authority.RequestRegistration{request("shared", authority.StageLeaseAdmit)}, ConcurrencyRegistration: &authority.ConcurrencyRegistration{Descriptor: desc(" shared ", authority.StageLeaseAdmit), Provider: characterizationConcurrency{}}}, fmt.Sprintf("%s: duplicate provider id %q for overlapping stage %q", "runtimebundle", "shared", authority.StageLeaseAdmit)},
		{"invalid-before-overlap", ProductionOptions{RequestRegistrations: []authority.RequestRegistration{request("shared", authority.StageRequestSettle)}, AttemptRegistrations: []authority.AttemptRegistration{attempt("shared", authority.StageRequestSettle)}, ConcurrencyRegistration: &authority.ConcurrencyRegistration{}}, "runtimebundle: concurrency_registration: authority: concurrency registration provider required"},
		{"entry-order", ProductionOptions{RequestRegistrations: []authority.RequestRegistration{{}}, ConcurrencyRegistration: &authority.ConcurrencyRegistration{}}, "runtimebundle: concurrency_registration: authority: concurrency registration provider required"},
		{"request-order", ProductionOptions{RequestRegistrations: []authority.RequestRegistration{{}}, AttemptRegistrations: []authority.AttemptRegistration{{}}}, "runtimebundle: request_registrations[0]: authority: request registration provider required"},
	} {
		t.Run(row.name, func(t *testing.T) {
			n := row.n
			err := attachAuthorityCoordinators(&runtime.AccountingRuntime{}, n)
			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != row.want {
				t.Fatalf("got %q want %q", got, row.want)
			}
		})
	}
}
