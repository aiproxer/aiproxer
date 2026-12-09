package authority_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func quotaIdentitySubject() metering.SubjectRef {
	return metering.SubjectRef{Kind: metering.SubjectAccountWindow, StoreID: "store-1", ProviderAccountKey: "account-a", PoolID: "primary", WindowID: "minute"}
}

func quotaIdentityBinding(reset time.Time) authority.QuotaBinding {
	return authority.QuotaBinding{StoreID: "store-1", ProviderAccountKey: "account-a", PoolID: "primary", WindowID: "minute", ResetAt: reset}
}

func quotaIdentityField() authority.QuotaField {
	return authority.QuotaField{Direction: metering.DirectionNone, Component: "provider:utilization", Unit: metering.UnitPercent, SchemaID: "quota.v1"}
}

func validQuotaPolicyConfig(t *testing.T, reset time.Time) authority.QuotaPolicyConfig {
	t.Helper()
	return authority.QuotaPolicyConfig{
		ID:        "provider-quota",
		Version:   "2026-01",
		Binding:   quotaIdentityBinding(reset),
		Freshness: 5 * time.Minute,
		Required:  []authority.QuotaField{quotaIdentityField()},
	}
}

func validQuotaDecision(t *testing.T, reset time.Time) authority.QuotaDecision {
	t.Helper()
	policy, err := authority.CompileQuotaPolicy(validQuotaPolicyConfig(t, reset))
	if err != nil {
		t.Fatalf("fixture quota policy: %v", err)
	}
	return authority.QuotaDecision{
		Kind:           authority.QuotaDecisionAllow,
		Reason:         authority.QuotaReasonAllowed,
		EvidenceStatus: authority.QuotaEvidenceComplete,
		Policy:         policy.PolicyRef(),
		ResetAt:        reset,
	}
}

func TestQuotaValueObjectsPreserveNestedPublicCauses(t *testing.T) {
	t.Parallel()

	reset := time.Date(2026, time.January, 3, 12, 0, 0, 0, time.UTC)
	cases := map[string]struct {
		compile func(t *testing.T) error
		outer   error
		cause   error
	}{
		"required field component identity": {
			compile: func(t *testing.T) error {
				config := validQuotaPolicyConfig(t, reset)
				config.Required = []authority.QuotaField{{Direction: metering.DirectionNone, Component: "provider:utilization"}}
				_, err := authority.CompileQuotaPolicy(config)
				return err
			},
			outer: authority.ErrInvalidQuotaPolicy,
			cause: metering.ErrInvalidComponentKey,
		},
		"required field unit": {
			compile: func(t *testing.T) error {
				config := validQuotaPolicyConfig(t, reset)
				config.Required = []authority.QuotaField{{Direction: metering.DirectionNone, Component: "provider:utilization", Unit: "percent ", SchemaID: "quota.v1"}}
				_, err := authority.CompileQuotaPolicy(config)
				return err
			},
			outer: authority.ErrInvalidQuotaPolicy,
			cause: metering.ErrInvalidComponentKey,
		},
		"threshold value decimal": {
			compile: func(t *testing.T) error {
				config := validQuotaPolicyConfig(t, reset)
				config.Thresholds = []authority.QuotaThreshold{{
					Kind:      authority.QuotaThresholdMaxUtilization,
					Field:     quotaIdentityField(),
					ValueKind: authority.QuotaValuePercent,
					Value:     metering.Decimal{Coefficient: "1", Scale: 255},
				}}
				_, err := authority.CompileQuotaPolicy(config)
				return err
			},
			outer: authority.ErrInvalidQuotaPolicy,
			cause: metering.ErrInvalidDecimal,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assertQuotaErrorIdentity(t, tc.compile(t), tc.outer, tc.cause)
		})
	}
}

func TestQuotaDecisionPreservesNestedPublicCauses(t *testing.T) {
	t.Parallel()

	reset := time.Date(2026, time.January, 3, 12, 0, 0, 0, time.UTC)
	t.Run("policy reference", func(t *testing.T) {
		t.Parallel()
		decision := validQuotaDecision(t, reset)
		decision.Policy.Hash = strings.Repeat("z", 64)
		assertQuotaErrorIdentity(t, decision.Validate(), authority.ErrInvalidQuotaEvaluation, authority.ErrInvalidQuotaPolicy)
	})
	t.Run("evidence ref", func(t *testing.T) {
		t.Parallel()
		decision := validQuotaDecision(t, reset)
		decision.EvidenceRefs = []metering.ObservationRef{{StoreID: "store-1", ObservationID: "obs-1", Revision: 0}}
		assertQuotaErrorIdentity(t, decision.Validate(), authority.ErrInvalidQuotaEvaluation, metering.ErrInvalidObservation)
	})
	t.Run("measure", func(t *testing.T) {
		t.Parallel()
		decision := validQuotaDecision(t, reset)
		decision.Measures = []metering.Measure{{
			Key:     metering.ComponentKey{Direction: metering.DirectionNone, Component: "provider:utilization", Unit: metering.UnitPercent, SchemaID: "quota.v1"},
			Value:   &metering.Decimal{Coefficient: "1", Scale: 255},
			Quality: metering.QualityObserved,
		}}
		assertQuotaErrorIdentity(t, decision.Validate(), authority.ErrInvalidQuotaEvaluation, metering.ErrInvalidObservation)
	})
}

func assertQuotaErrorIdentity(t *testing.T, err, outer, cause error) {
	t.Helper()
	if !errors.Is(err, outer) {
		t.Errorf("error = %v, want outer class %v", err, outer)
	}
	if got := errors.Unwrap(err); got != outer {
		t.Errorf("errors.Unwrap(%v) = %v, want %v", err, got, outer)
	}
	if !errors.Is(err, cause) {
		t.Errorf("error = %v, want nested cause %v", err, cause)
	}
}

func TestQuotaValueObjectsPinRenderedText(t *testing.T) {
	t.Parallel()

	reset := time.Date(2026, time.January, 3, 12, 0, 0, 0, time.UTC)
	config := validQuotaPolicyConfig(t, reset)
	config.Required = []authority.QuotaField{{Direction: metering.DirectionNone, Component: "provider:utilization"}}
	_, err := authority.CompileQuotaPolicy(config)
	if err == nil {
		t.Fatal("invalid quota policy was accepted")
	}
	if !strings.Contains(err.Error(), "required[0]: ") {
		t.Fatalf("compile error = %q, want the unchanged wrap prefix", err)
	}
	if !strings.Contains(err.Error(), metering.ErrInvalidComponentKey.Error()) {
		t.Fatalf("compile error = %q, want the nested cause text preserved", err)
	}
}
