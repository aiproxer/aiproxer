package extensions_test

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolpolicy"
)

type outputBatchProof struct {
	key               policydecision.BindingKey
	snapshots, checks int
	allow             bool
}

func (p *outputBatchProof) NativeBatchKey() *policydecision.BindingKey { return &p.key }
func (p *outputBatchProof) BeginNativeBatch() func(policydecision.TurnFacts) (bool, func(context.Context)) {
	p.snapshots++
	return func(policydecision.TurnFacts) (bool, func(context.Context)) { p.checks++; return p.allow, nil }
}

type provenOutputPolicy struct {
	testPolicyStub
	*outputBatchProof
}
type provenOutputFinalizer struct {
	testFinalizerStub
	*outputBatchProof
}

func TestNativeBatchRequiresOutputProofAndKeepsBackgroundRestricted(t *testing.T) {
	for _, allow := range []bool{false, true} {
		p := &outputBatchProof{allow: allow}
		set := feature.NewContributionSet()
		if err := feature.Contribute(set, feature.PlaneToolCallPolicies, "output", []toolpolicy.Policy{provenOutputPolicy{testPolicyStub{id: "policy"}, p}}); err != nil {
			t.Fatal(err)
		}
		if err := feature.Contribute(set, feature.PlaneToolCallFinalizers, "output", []toolcall.Finalizer{provenOutputFinalizer{testFinalizerStub{id: "finalizer"}, p}}); err != nil {
			t.Fatal(err)
		}
		snap := extensions.NewRequestRuntimeSnapshot(nil, extensions.SnapshotOptions{FeaturePlanes: set.Freeze()})
		ctx := scope.WithScope(t.Context(), scope.PrincipalScopeView{PrincipalID: scope.Known("principal")})
		generation := new(int)
		if snap.PermitsNativeRequest(ctx, generation, "a:m", false) {
			t.Fatal("batch proof authorized native background")
		}
		ctx = extensions.WithNativeBatchPlanning(ctx)
		for range 2 {
			if snap.PermitsNativeRequest(ctx, generation, "a:m", false) != allow {
				t.Fatal("incorrect output proof outcome")
			}
		}
		wantChecks := 1
		if allow {
			wantChecks = 2
		}
		if p.snapshots != 1 || p.checks != wantChecks {
			t.Fatalf("duplicate shared-generation proof: snapshots=%d checks=%d", p.snapshots, p.checks)
		}
		if allow && snap.PermitsNativeRequest(ctx, new(int), "a:m", false) {
			t.Fatal("accepted output proof crossed generation identity")
		}
	}
}
