package anthropicmessages

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Claim: admission applies cfg.NormalizeModel exactly as wire serialization
// does, so an alias normalizing to a pre-thinking Claude model loses the
// CapabilityReasoningReplay claim and both replay dialects at admission
// instead of being admitted and failing closed mid-Open.
// Source: #3435 follow-up; paramsForCallWithCache already judges the
// normalized model on the wire path.
// Mutant: ResolveCaps/ResolveReplaySupport resolving the raw model ->
// FAIL on the pre-thinking row.
func TestNewBackend_NormalizeModelAppliesAtAdmission(t *testing.T) {
	t.Parallel()
	normalize := func(model string) string {
		switch model {
		case "alias-prethinking":
			return "claude-3-5-haiku-20241022"
		case "alias-thinking":
			return "claude-3-7-sonnet-20250219"
		}
		return model
	}
	be := NewBackend(Config{
		BackendID:      "anthropic",
		BaseURL:        "https://example.invalid",
		APIKey:         "secret",
		NormalizeModel: normalize,
	})
	for _, tc := range []struct {
		name       string
		model      string
		wantReplay bool
	}{
		{name: "alias normalizing to pre-thinking", model: "alias-prethinking", wantReplay: false},
		{name: "alias normalizing to thinking-capable", model: "alias-thinking", wantReplay: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cand := routing.AttemptCandidate{Primary: routing.Primary{Model: tc.model}}
			caps := be.ResolveCaps(t.Context(), aipapi.Call{}, cand)
			_, hasReplayCap := caps[aipapi.CapabilityReasoningReplay]
			if hasReplayCap != tc.wantReplay {
				t.Fatalf("CapabilityReasoningReplay claimed = %v, want %v (caps = %v)", hasReplayCap, tc.wantReplay, caps)
			}
			support := be.ResolveReplaySupport(t.Context(), aipapi.Call{}, cand)
			wantDialects := 0
			if tc.wantReplay {
				wantDialects = 2
			}
			if len(support.Dialects) != wantDialects {
				t.Fatalf("replay dialects = %v, want %d entries", support.Dialects, wantDialects)
			}
		})
	}
}

// Claim: the config-error backend's ResolveCaps judges the normalized
// model like the main backend's, so an alias normalizing to a pre-thinking
// Claude model does not claim CapabilityReasoningReplay on a backend whose
// Open always errors.
// Source: #3439 follow-up; newConfigErrorBackend is a ResolveCaps admission
// site and NewBackend has cfg.NormalizeModel at every call site.
// Mutant: newConfigErrorBackend.ResolveCaps resolving the raw model ->
// FAIL on the pre-thinking row.
func TestNewBackend_ConfigErrorResolveCapsAppliesNormalizeModel(t *testing.T) {
	t.Parallel()
	be := NewBackend(Config{
		BackendID: "anthropic",
		// Empty BaseURL routes NewBackend to newConfigErrorBackend.
		NormalizeModel: func(model string) string {
			switch model {
			case "alias-prethinking":
				return "claude-3-5-haiku-20241022"
			case "alias-thinking":
				return "claude-3-7-sonnet-20250219"
			}
			return model
		},
	})
	for _, tc := range []struct {
		name       string
		model      string
		wantReplay bool
	}{
		{name: "alias normalizing to pre-thinking", model: "alias-prethinking", wantReplay: false},
		{name: "alias normalizing to thinking-capable", model: "alias-thinking", wantReplay: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cand := routing.AttemptCandidate{Primary: routing.Primary{Model: tc.model}}
			caps := be.ResolveCaps(t.Context(), aipapi.Call{}, cand)
			_, hasReplayCap := caps[aipapi.CapabilityReasoningReplay]
			if hasReplayCap != tc.wantReplay {
				t.Fatalf("CapabilityReasoningReplay claimed = %v, want %v (caps = %v)", hasReplayCap, tc.wantReplay, caps)
			}
		})
	}
}
