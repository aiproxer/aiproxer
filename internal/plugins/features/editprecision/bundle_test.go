package editprecision

import (
	"context"
	"testing"

	aipfeature "github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
)

// TestFeatureBundle_ContributesExactlyOneAttemptTransform pins the package's
// whole composition surface: one fail-open attempt transform, no lifecycle, and
// no other occupied standard plane.
func TestFeatureBundle_ContributesExactlyOneAttemptTransform(t *testing.T) {
	t.Parallel()

	cfg := supportedConfig(ModelRule{
		BackendID:    "openai-responses",
		ModelPattern: "^model$",
		Support:      SupportSupported,
	})
	bundle, err := FeatureBundle(cfg)
	if err != nil {
		t.Fatalf("FeatureBundle: %v", err)
	}
	if err := bundle.Validate(); err != nil {
		t.Fatalf("bundle.Validate: %v", err)
	}
	if bundle.SchemaVersion != aipfeature.SchemaVersionV1 {
		t.Fatalf("SchemaVersion=%d, want %d", bundle.SchemaVersion, aipfeature.SchemaVersionV1)
	}
	if len(bundle.Lifecycles) != 0 {
		t.Fatalf("lifecycles=%d, want none", len(bundle.Lifecycles))
	}
	contributed := aipfeature.Get(bundle.PlaneSet, aipfeature.PlaneAttemptTransforms)
	if len(contributed) != 1 {
		t.Fatalf("bundle contributes %d attempt transforms, want exactly 1", len(contributed))
	}
	transform := contributed[0]
	if transform.ID() != ID {
		t.Fatalf("transform ID=%q, want %q", transform.ID(), ID)
	}
	if transform.Order() != attemptOrder {
		t.Fatalf("transform Order=%d, want %d", transform.Order(), attemptOrder)
	}
	if transform.FailureMode() != sdkhooks.FailOpen {
		t.Fatalf("transform FailureMode=%v, want %v", transform.FailureMode(), sdkhooks.FailOpen)
	}
	occupied := bundle.PlaneSet.ToContributions()
	for _, plane := range aipfeature.StandardPlanes {
		if plane.PlaneID() == aipfeature.PlaneAttemptTransforms.ID {
			continue
		}
		if occupied.Has(plane.PlaneID()) {
			t.Fatalf("bundle also occupies plane %q; it must contribute only attempt transforms", plane.PlaneID())
		}
	}
}

// TestFeatureBundle_AcceptsZeroConfig pins the corrected zero-value contract:
// a hand-built Config is valid and builds, but it prescribes a target of 0 and
// carries no support rules, so it never overrides anything.
func TestFeatureBundle_AcceptsZeroConfig(t *testing.T) {
	t.Parallel()

	bundle, err := FeatureBundle(Config{})
	if err != nil {
		t.Fatalf("FeatureBundle(Config{}): %v", err)
	}
	if err := bundle.Validate(); err != nil {
		t.Fatalf("bundle.Validate: %v", err)
	}
	if got := len(aipfeature.Get(bundle.PlaneSet, aipfeature.PlaneAttemptTransforms)); got != 1 {
		t.Fatalf("attempt transforms=%d, want 1", got)
	}
	if _, err := NewAttemptTransform(Config{}); err != nil {
		t.Fatalf("NewAttemptTransform(Config{}): %v", err)
	}
}

// TestFeatureBundle_ZeroConfigTargetIsZeroNotTheDefault pins the observable
// consequence of the corrected Config documentation: only [DefaultConfig] and
// [DecodeConfig] carry the documented 0.2 target; a zero Config means 0.0.
func TestFeatureBundle_ZeroConfigTargetIsZeroNotTheDefault(t *testing.T) {
	t.Parallel()

	rule := ModelRule{BackendID: "openai-responses", ModelPattern: "^model$", Support: SupportSupported}
	defaultCfg := DefaultConfig()
	defaultCfg.Rules = []ModelRule{rule}
	for _, tc := range []struct {
		name string
		cfg  Config
		want float64
	}{
		{name: "zero Config", cfg: Config{Rules: []ModelRule{rule}}, want: 0},
		{name: "DefaultConfig", cfg: defaultCfg, want: DefaultTargetTemperature},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bundle, err := FeatureBundle(tc.cfg)
			if err != nil {
				t.Fatalf("FeatureBundle: %v", err)
			}
			transform := aipfeature.Get(bundle.PlaneSet, aipfeature.PlaneAttemptTransforms)[0]
			call := triggeredCall(nil)
			decision, err := transform.HandleAttempt(context.Background(), &call,
				attemptMeta("openai-responses", "model"), request.Services{})
			if err != nil {
				t.Fatalf("HandleAttempt: %v", err)
			}
			if decision.Kind != request.AttemptContinue {
				t.Fatalf("decision=%q, want %q", decision.Kind, request.AttemptContinue)
			}
			if call.Options.Temperature == nil {
				t.Fatal("triggered supported candidate was not overridden")
			}
			if got := *call.Options.Temperature; got != tc.want {
				t.Fatalf("temperature=%g, want %g", got, tc.want)
			}
		})
	}
}

// TestFeatureBundle_RejectsInvalidConfig proves the bundle is not reachable with
// a configuration that never passed a decoder.
func TestFeatureBundle_RejectsInvalidConfig(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{
			name: "invalid model pattern",
			cfg: Config{Rules: []ModelRule{{
				BackendID: "openai-responses", ModelPattern: "(", Support: SupportSupported,
			}}},
		},
		{
			name: "supported Codex rule",
			cfg: Config{Rules: []ModelRule{{
				BackendID: "openai-codex", ModelPattern: "^model$", Support: SupportSupported,
			}}},
		},
		{
			name: "supported future Codex route",
			cfg: Config{Rules: []ModelRule{{
				BackendID: "openai-codex-future-route", ModelPattern: "^model$", Support: SupportSupported,
			}}},
		},
		{
			name: "supported SIWC rule",
			cfg: Config{Rules: []ModelRule{{
				BackendID: "openai-chatgpt-plan", ModelPattern: "^model$", Support: SupportSupported,
			}}},
		},
		{
			name: "supported reserved SIWC app-server route",
			cfg: Config{Rules: []ModelRule{{
				BackendID: "openai-chatgpt-plan-app-server", ModelPattern: "^model$", Support: SupportSupported,
			}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := FeatureBundle(tc.cfg); err == nil {
				t.Fatal("FeatureBundle accepted an invalid configuration")
			}
		})
	}
}
