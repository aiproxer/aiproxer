package frontendpipe_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

func TestApplyContinuationSurfacePreservesPortableBaseModel(t *testing.T) {
	base := aipcont.Lineage{ProfileID: "openresponses", Model: "client:alias", RouteSelector: "provider-a:m"}
	got, native := frontendpipe.ApplyContinuationSurface(base, nil, routing.ContinuationSurface{
		BackendID: "provider-a", Model: "m", CandidateKey: "provider-a:m",
	}, true)
	if got.Model != base.Model || got.RouteSelector != base.RouteSelector {
		t.Fatalf("portable lineage = %+v, want base model %q preserved", got, base.Model)
	}
	if got.ProviderBound {
		t.Fatalf("portable lineage = %+v, want ProviderBound=false", got)
	}
	if len(native) != 0 {
		t.Fatalf("portable native = %+v, want none", native)
	}
}

func TestApplyContinuationSurfaceStampsProviderPinAndPreservesClientModel(t *testing.T) {
	base := aipcont.Lineage{ProfileID: "openresponses", Model: "client:alias", RouteSelector: "provider-a:m"}
	got, native := frontendpipe.ApplyContinuationSurface(base, nil, routing.ContinuationSurface{
		ProviderBound: true,
		BackendID:     "provider-a",
		Model:         "m",
		CandidateKey:  "provider-a:m",
		NativeRequirements: []aipcont.NativeRequirement{{
			BackendID: "provider-a", Model: "m", Kind: "reasoning",
		}},
	}, true)
	if !got.ProviderBound || got.ProviderID != "provider-a" || got.CandidateKey != "provider-a:m" {
		t.Fatalf("provider-bound lineage = %+v, want provider-a/provider-a:m pin", got)
	}
	if got.Model != base.Model || got.RouteSelector != base.RouteSelector {
		t.Fatalf("provider-bound lineage model = %+v, want client model %q and route %q preserved", got, base.Model, base.RouteSelector)
	}
	if len(native) != 1 || native[0].BackendID != "provider-a" || native[0].Model != "m" {
		t.Fatalf("native requirements = %+v, want provider-a/m preserved despite client model", native)
	}
}

func TestApplyContinuationSurfacePreservesExistingProviderPin(t *testing.T) {
	base := aipcont.Lineage{
		ProfileID: "openresponses", ProviderBound: true,
		ProviderID: "provider-a", CandidateKey: "provider-a:m", Model: "m",
	}
	got, _ := frontendpipe.ApplyContinuationSurface(base, []aipcont.NativeRequirement{
		{BackendID: "provider-a", Model: "m", Kind: "reasoning"},
	}, routing.ContinuationSurface{
		ProviderBound: true, BackendID: "provider-b", CandidateKey: "provider-b:m", Model: "m",
		NativeRequirements: []aipcont.NativeRequirement{{BackendID: "provider-b", Model: "m", Kind: "reasoning"}},
	}, true)
	if got.ProviderID != "provider-a" || got.CandidateKey != "provider-a:m" || got.Model != "m" {
		t.Fatalf("pinned lineage = %+v, want existing provider-a pin preserved", got)
	}
}

func TestContinuationSurfaceTrackerMergesContinuationEvidence(t *testing.T) {
	tracker := &frontendpipe.ContinuationSurfaceTracker{}
	tracker.ObserveContinuationSurface(routing.ContinuationSurface{
		ProviderBound: true, BackendID: "provider-a", CandidateKey: "provider-a:m", Model: "m",
		NativeRequirements: []aipcont.NativeRequirement{{BackendID: "provider-a", Model: "m", Kind: "reasoning"}},
	})
	tracker.ObserveContinuationSurface(routing.ContinuationSurface{
		BackendID: "provider-b", CandidateKey: "provider-b:m", Model: "m",
	})
	got, ok := tracker.Snapshot()
	if !ok {
		t.Fatal("tracker has no surface")
	}
	if !got.ProviderBound || got.BackendID != "provider-a" || got.CandidateKey != "provider-a:m" || got.Model != "m" {
		t.Fatalf("merged surface = %+v, want committed provider-a pin retained", got)
	}
	if len(got.NativeRequirements) != 1 || got.NativeRequirements[0].BackendID != "provider-a" {
		t.Fatalf("merged native = %+v, want provider-a reasoning retained", got.NativeRequirements)
	}
}

func TestContinuationSurfaceTrackerReplacementSupersedesPriorEvidence(t *testing.T) {
	tracker := &frontendpipe.ContinuationSurfaceTracker{}
	tracker.ObserveContinuationSurface(routing.ContinuationSurface{
		ProviderBound: true, BackendID: "provider-a", CandidateKey: "provider-a:m", Model: "m",
		NativeRequirements: []aipcont.NativeRequirement{{BackendID: "provider-a", Model: "m", Kind: "reasoning"}},
	})
	tracker.ObserveContinuationSurface(routing.ContinuationSurface{
		Replace: true, BackendID: "provider-b", CandidateKey: "provider-b:m", Model: "m2",
	})
	got, ok := tracker.Snapshot()
	if !ok {
		t.Fatal("tracker has no surface")
	}
	if got.ProviderBound || got.BackendID != "provider-b" || got.CandidateKey != "provider-b:m" || got.Model != "m2" || len(got.NativeRequirements) != 0 {
		t.Fatalf("replaced surface = %+v, want portable provider-b surface", got)
	}
}
