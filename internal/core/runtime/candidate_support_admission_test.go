package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/capabilities"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestCandidateAdmission_ObservesBuiltinSupportOnce(t *testing.T) {
	t.Parallel()
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: "backend", Model: "logical", NativeModel: "native"}}
	resolvedModels := map[string][]string{}
	note := func(facet string, c routing.AttemptCandidate) {
		resolvedModels[facet] = append(resolvedModels[facet], c.Primary.Model)
	}
	be := execbackend.Backend{
		ResolveCaps: func(_ context.Context, _ aipapi.Call, c routing.AttemptCandidate) aipapi.BackendCaps {
			note("caps", c)
			return aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
		},
		ResolveReplaySupport: func(_ context.Context, _ aipapi.Call, c routing.AttemptCandidate) aipapi.ReasoningReplaySupport {
			note("replay", c)
			return aipapi.ReasoningReplaySupport{}
		},
		ResolveDialectSupport: func(_ context.Context, _ aipapi.Call, c routing.AttemptCandidate) aipapi.DialectSupport {
			note("dialect", c)
			return aipapi.DialectSupport{}
		},
	}
	call := aipapi.Call{}
	out := TestExecutor().evaluateCandidateAdmission(t.Context(), "trace", call, cand, be, capabilities.NewFailoverRequirementSet(call), false)
	for _, facet := range []string{"caps", "replay", "dialect"} {
		if got := resolvedModels[facet]; len(got) != 1 || got[0] != "native" {
			t.Errorf("%s models = %q, want [native]", facet, got)
		}
	}
	if got := out.facts.Match.InputModel; got != "logical" {
		t.Errorf("catalog input model = %q, want logical", got)
	}
}

func TestCandidateAdmission_CapsOnlyResolverRemainsAuthoritative(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		caps aipapi.BackendCaps
	}{
		{"nil", nil},
		{"empty", aipapi.NewBackendCaps()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: "backend", Model: "logical", NativeModel: "native"}}
			var capsCalls, replayCalls, dialectCalls int
			be := execbackend.Backend{
				ResolveCaps: func(context.Context, aipapi.Call, routing.AttemptCandidate) aipapi.BackendCaps {
					t.Fatal("backend caps callback was shadowed")
					return nil
				},
				ResolveSupport: func(context.Context, aipapi.Call, routing.AttemptCandidate) execbackend.SupportObservation {
					t.Fatal("compound callback cannot override caps-only injection")
					return execbackend.SupportObservation{}
				},
				ResolveReplaySupport: func(context.Context, aipapi.Call, routing.AttemptCandidate) aipapi.ReasoningReplaySupport {
					replayCalls++
					return aipapi.ReasoningReplaySupport{}
				},
				ResolveDialectSupport: func(context.Context, aipapi.Call, routing.AttemptCandidate) aipapi.DialectSupport {
					dialectCalls++
					return aipapi.DialectSupport{}
				},
			}
			ex := TestExecutor()
			ex.CapsResolver = capabilities.MapResolver{"backend": func(_ context.Context, c routing.AttemptCandidate, _ aipapi.Call) aipapi.BackendCaps {
				capsCalls++
				if c.Primary.Model != "native" {
					t.Errorf("custom caps resolver model = %q, want native", c.Primary.Model)
				}
				return tc.caps
			}}
			call := aipapi.Call{}
			out := ex.evaluateCandidateAdmission(t.Context(), "trace", call, cand, be, capabilities.NewFailoverRequirementSet(call), false)
			if got := out.facts.BackendCaps; len(got) != 0 || (got == nil) != (tc.caps == nil) {
				t.Errorf("backend caps = %#v, want %#v", got, tc.caps)
			}
			if capsCalls != 1 || replayCalls != 2 || dialectCalls != 1 {
				t.Errorf("legacy callbacks: caps=%d replay=%d dialect=%d, want 1/2/1", capsCalls, replayCalls, dialectCalls)
			}
		})
	}
}
