package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/snapshotgen"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/runtimegen"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type remediationBindReq struct{ id string }

func (s remediationBindReq) Describe() authority.ProviderDescriptor {
	return authority.ProviderDescriptor{
		ID: s.id, Kind: authority.ProviderKindAuthority,
		Postures: []authority.StagePosture{{
			Stage: authority.StageRequestAdmit, Strength: authority.StrengthRequired,
			FailureBehavior: authority.FailureFailClosed,
		}},
	}
}

func (s remediationBindReq) AdmitRequest(context.Context, authority.RequestAdmission) (authority.Decision, error) {
	return authority.Decision{Kind: authority.DecisionAllow}, nil
}

func (s remediationBindReq) SettleRequest(context.Context, authority.RequestSettlement) (authority.Settlement, error) {
	return authority.Settlement{}, nil
}

func (s remediationBindReq) ReleaseRequest(context.Context, authority.RequestRelease) error {
	return nil
}

type remediationBindConc struct{ id string }

func (s remediationBindConc) Describe() authority.ProviderDescriptor {
	return authority.ProviderDescriptor{
		ID: s.id, Kind: authority.ProviderKindAuthority,
		Postures: []authority.StagePosture{{
			Stage: authority.StageLeaseAdmit, Strength: authority.StrengthRequired,
			FailureBehavior: authority.FailureFailClosed,
		}},
	}
}

func (s remediationBindConc) AdmitLease(context.Context, authority.LeaseAdmission) (authority.LeaseDecision, error) {
	return authority.LeaseDecision{Kind: authority.LeaseAllow, LeaseID: "L-" + s.id, Generation: 1}, nil
}

func (s remediationBindConc) RenewLease(context.Context, authority.LeaseRenew) (authority.LeaseDecision, error) {
	return authority.LeaseDecision{Kind: authority.LeaseAllow, LeaseID: "L-" + s.id, Generation: 2}, nil
}

func (s remediationBindConc) ReleaseLease(context.Context, authority.LeaseRelease) error { return nil }

func (s remediationBindConc) QueryLeases(context.Context, authority.LeaseQuery) (authority.LeasePage, error) {
	return authority.LeasePage{}, nil
}

func findBoundVersion(versions []economics.PolicySnapshotRef, evidenceID string) *economics.PolicySnapshotRef {
	for i := range versions {
		if versions[i].ID == evidenceID && versions[i].PolicyID == evidenceID {
			return &versions[i]
		}
	}
	return nil
}

func TestRemediation_BindBeforeAdmitUsesBoundGeneration(t *testing.T) {
	t.Parallel()
	pub := snapshotgen.NewPublisher()
	g1, err := snapshotgen.CompileExecutable(runtimegen.GenerationContribution{
		SourceID: "static", Version: "bind-g1", State: economics.SnapshotReady,
		ConcurrencyRegistration: &authority.ConcurrencyRegistration{
			Descriptor: remediationBindConc{id: "conc"}.Describe(),
			Provider:   remediationBindConc{id: "conc"},
		},
		MaxActiveRequests: 5,
		RequestRegistrations: []authority.RequestRegistration{{
			Descriptor: remediationBindReq{id: "quota-v1"}.Describe(),
			Priority:   authority.RequestPriorityQuotaBudgetRate,
			Provider:   remediationBindReq{id: "quota-v1"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pub.PublishExecutable(g1); err != nil {
		t.Fatal(err)
	}
	// Build-time coordinator is intentionally nil so admit must use bound generation.
	ex := &Executor{AccountingRuntime: AccountingRuntime{SnapshotGeneration: pub}}
	ctx, err := ex.admitRequestAuthorityOnce(context.Background(), "req-bind", "a-1", "tr-bind", scope.PrincipalScopeView{})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	st := requestAuthorityFrom(ctx)
	if st == nil || st.ExecutableGen == nil {
		t.Fatal("request must bind ExecutableGen before/during admit")
	}
	if st.ExecutableGen.Version != "bind-g1" {
		t.Fatalf("bound version=%q", st.ExecutableGen.Version)
	}
	if st.ExecutableGen.LiveRefs() < 1 {
		t.Fatal("bound generation must be retained for request lifetime")
	}
	boundEvidence := st.ExecutableGen.EvidenceObjectID()

	g2, err := snapshotgen.CompileExecutable(runtimegen.GenerationContribution{
		SourceID: "static", Version: "bind-g2", State: economics.SnapshotReady,
		ConcurrencyRegistration: &authority.ConcurrencyRegistration{
			Descriptor: remediationBindConc{id: "conc"}.Describe(),
			Provider:   remediationBindConc{id: "conc"},
		},
		MaxActiveRequests: 2,
		RequestRegistrations: []authority.RequestRegistration{{
			Descriptor: remediationBindReq{id: "quota-v2"}.Describe(),
			Priority:   authority.RequestPriorityQuotaBudgetRate,
			Provider:   remediationBindReq{id: "quota-v2"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pub.PublishExecutable(g2); err != nil {
		t.Fatal(err)
	}
	if pub.CurrentExecutable().Version != "bind-g2" {
		t.Fatal("refresh must publish new current executable")
	}
	if st.ExecutableGen.Version != "bind-g1" {
		t.Fatal("in-flight binding must remain on old generation")
	}
	bound := findBoundVersion(st.Decision.BoundVersions, boundEvidence)
	if bound == nil || bound.Version != "bind-g1" {
		t.Fatalf("settlement evidence must name bound generation objects: %+v", st.Decision.BoundVersions)
	}
	if bound.Version == pub.CurrentExecutable().Version {
		t.Fatal("mid-flight refresh must not rewrite bound settlement evidence")
	}
	coord := ex.requestCoordinatorFor(st)
	if coord == nil || coord != st.ExecutableGen.RequestCoord {
		t.Fatal("settle/release path must use bound generation RequestCoord")
	}
	if err := ex.releaseRequestAuthority(ctx); err != nil {
		t.Fatalf("release: %v", err)
	}
}
