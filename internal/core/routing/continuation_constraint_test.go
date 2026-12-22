package routing

import (
	"errors"
	"testing"

	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

func TestContinuationConstraintFor(t *testing.T) {
	t.Parallel()
	if got := ContinuationConstraintFor(aipcont.Lineage{ProfileID: "p"}, nil); got != nil {
		t.Fatalf("empty portable continuation produced constraint %+v", got)
	}
	providerBound := aipcont.Lineage{ProfileID: "p", Model: "m", ProviderBound: true, ProviderID: "provider-a", CandidateKey: "provider-a:m"}
	got := ContinuationConstraintFor(providerBound, nil)
	if got == nil || !got.Lineage.ProviderBound || got.Lineage.CandidateKey != "provider-a:m" {
		t.Fatalf("provider-bound constraint = %+v", got)
	}
	duplicate := aipcont.NativeRequirement{BackendID: "provider-a", Model: "m", Kind: "reasoning"}
	got = ContinuationConstraintFor(aipcont.Lineage{ProfileID: "p"}, []aipcont.NativeRequirement{duplicate, duplicate})
	if got == nil || len(got.NativeRequirements) != 1 {
		t.Fatalf("native requirements constraint = %+v, want duplicate deduplicated", got)
	}
}

func TestContinuationConstraintForPortableNativeRequirementsDoNotPinLineage(t *testing.T) {
	t.Parallel()
	native := aipcont.NativeRequirement{BackendID: "provider-a", Model: "m", Kind: "reasoning"}
	constraint := ContinuationConstraintFor(aipcont.Lineage{
		ProfileID: "p", Model: "provider-a:m", RouteSelector: "provider-a:m", ResolvedModelRoute: true,
	}, []aipcont.NativeRequirement{native})
	if constraint == nil {
		t.Fatal("portable record with native requirements produced no constraint")
	}
	if got := constraint.Lineage; got.ProviderID != "" || got.Model != "" || got.CandidateKey != "" || got.RouteSelector != "" || got.ResolvedModelRoute {
		t.Fatalf("portable native constraint carried pinning lineage fields: %+v", got)
	}
	if err := CheckContinuationCandidate(*constraint, AttemptCandidate{Key: "provider-a:m", Primary: Primary{Backend: "provider-a", Model: "m"}}); err != nil {
		t.Fatalf("portable native constraint rejected matching candidate: %v", err)
	}
	err := CheckContinuationCandidate(*constraint, AttemptCandidate{Key: "provider-a:other", Primary: Primary{Backend: "provider-a", Model: "other"}})
	if !errors.Is(err, ErrContinuationNativeMismatch) {
		t.Fatalf("err = %v, want ErrContinuationNativeMismatch", err)
	}
}

func TestNormalizeNativeRequirementsPreservesDistinctImplementors(t *testing.T) {
	t.Parallel()
	base := aipcont.NativeRequirement{BackendID: "provider-a", Model: "m", Kind: "reasoning", Dialect: "reasoning.dialect.v1"}
	withImpl := func(impl string) aipcont.NativeRequirement {
		req := base
		req.Implementor = impl
		return req
	}
	got := NormalizeNativeRequirements([]aipcont.NativeRequirement{
		withImpl(""), withImpl("alpha"), withImpl("beta"), withImpl("alpha"),
	})
	if len(got) != 2 {
		t.Fatalf("normalized requirements = %+v, want two distinct implementors", got)
	}
	if got[0].Implementor != "alpha" || got[1].Implementor != "beta" {
		t.Fatalf("normalized implementors = %q, %q; want alpha, beta", got[0].Implementor, got[1].Implementor)
	}
	emptyAndOne := NormalizeNativeRequirements([]aipcont.NativeRequirement{withImpl(""), withImpl("alpha")})
	if len(emptyAndOne) != 1 || emptyAndOne[0].Implementor != "alpha" {
		t.Fatalf("empty implementor did not coalesce into alpha: %+v", emptyAndOne)
	}
}

func TestInheritContinuationLineage(t *testing.T) {
	t.Parallel()
	parent := aipcont.Lineage{
		ProfileID: "p", Model: "m", RouteSelector: "provider-a:m",
		ProviderBound: true, ProviderID: "provider-a", CandidateKey: "provider-a:m", ResolvedModelRoute: true,
	}
	child := aipcont.Lineage{ProfileID: "p", Model: "child", RouteSelector: "child:m"}
	native := aipcont.NativeRequirement{BackendID: "provider-a", Model: "m", Kind: "reasoning"}
	gotLineage, gotNative := InheritContinuationLineage(child, parent, []aipcont.NativeRequirement{native, native})
	if gotLineage.ProfileID != "p" || !gotLineage.ProviderBound || gotLineage.ProviderID != "provider-a" || gotLineage.CandidateKey != "provider-a:m" || gotLineage.Model != "m" || gotLineage.RouteSelector != "provider-a:m" || !gotLineage.ResolvedModelRoute {
		t.Fatalf("bound lineage inheritance = %+v", gotLineage)
	}
	if len(gotNative) != 1 || gotNative[0] != native {
		t.Fatalf("native inheritance = %+v, want one deduplicated requirement", gotNative)
	}
	portable, portableNative := InheritContinuationLineage(child, aipcont.Lineage{ProfileID: "p", Model: "other"}, nil)
	if portable.ProviderBound || portable.Model != "child" || portable.RouteSelector != "child:m" || portableNative != nil {
		t.Fatalf("portable lineage inheritance = %+v native=%+v, want child lineage unchanged", portable, portableNative)
	}
}
