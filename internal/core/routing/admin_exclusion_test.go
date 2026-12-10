package routing

import (
	"errors"
	"testing"
)

func TestAdminScopedEligibility(t *testing.T) {
	pair := BackendModel{Backend: "a", Model: "logical"}
	for _, selector := range []string{
		"a:logical?temperature=0.1|a:other|b:logical",
		"a:logical?temperature=0.1!a:other!b:logical",
		"[weight=100]a:logical?temperature=0.1^[weight=100]a:other^[weight=100]b:logical",
	} {
		t.Run(selector, func(t *testing.T) {
			sel, err := Parse(selector)
			if err != nil {
				t.Fatal(err)
			}
			opt := PlanOptions{AdminExclusions: AdminExclusions{BackendModels: map[BackendModel]struct{}{pair: {}}}, StickyBackendID: "a", PreferredCandidateKeys: []string{"a:logical?temperature=0.1"}, Rand: rng(0)}
			got, err := ExpandFailover(sel, opt)
			if err != nil || len(got) == 0 {
				t.Fatalf("eligible siblings: %v %v", got, err)
			}
			for _, c := range got {
				if c.Primary.Backend == "a" && c.Primary.Model == "logical" {
					t.Fatalf("excluded decorated pair selected: %+v", got)
				}
			}
			// Clearing model policy cannot clear breaker or request-recovery exclusions.
			opt.AdminExclusions = AdminExclusions{}
			opt.Unhealthy = map[string]struct{}{"a:other": {}}
			opt.Excluded = map[string]struct{}{"b:logical": {}}
			got, err = ExpandFailover(sel, opt)
			if err != nil || len(got) != 1 || got[0].Primary.Model != "logical" || got[0].Primary.Backend != "a" {
				t.Fatalf("independent enable: %+v %v", got, err)
			}
			opt.AdminExclusions.BackendModels = map[BackendModel]struct{}{pair: {}}
			if _, err := ExpandFailover(sel, opt); !errors.Is(err, ErrNoEligibleCandidate) {
				t.Fatalf("all excluded: %v", err)
			}
		})
	}
	opt := PlanOptions{AdminExclusions: AdminExclusions{BackendModels: map[BackendModel]struct{}{pair: {}}}}
	if candidateEligible(Primary{Backend: "a", Model: "logical", NativeModel: "wire-name"}, "alias?timeout=3", opt) {
		t.Fatal("native name/alias bypassed logical pair")
	}
	if !candidateEligible(Primary{Backend: "a", Model: "other", NativeModel: "logical"}, "other", opt) {
		t.Fatal("wire name incorrectly matched logical policy")
	}
}

func TestAdminBackendEligibility(t *testing.T) {
	for _, selector := range []string{"a:m1|a:m2|b:m", "a:m1!a:m2!b:m", "[weight=100]a:m1^[weight=100]a:m2^[weight=1]b:m"} {
		t.Run(selector, func(t *testing.T) {
			sel, err := Parse(selector)
			if err != nil {
				t.Fatal(err)
			}
			opt := PlanOptions{AdminExclusions: AdminExclusions{Backends: map[string]struct{}{"a": {}}}, StickyBackendID: "a", PreferredCandidateKeys: []string{"a:m2"}, Rand: rng(0)}
			got, err := ExpandFailover(sel, opt)
			if err != nil || len(got) != 1 || got[0].Key != "b:m" {
				t.Fatalf("eligible candidates: %+v %v", got, err)
			}
			opt.Unhealthy = map[string]struct{}{"b:m": {}}
			if _, err = ExpandFailover(sel, opt); !errors.Is(err, ErrNoEligibleCandidate) {
				t.Fatalf("all excluded: %v", err)
			}
			opt.AdminExclusions = AdminExclusions{}
			got, err = ExpandFailover(sel, opt)
			if err != nil || len(got) == 0 {
				t.Fatalf("enable: %+v %v", got, err)
			}
			for _, c := range got {
				if c.Primary.Backend != "a" {
					t.Fatalf("breaker exclusion lost: %+v", got)
				}
			}
		})
	}
}
