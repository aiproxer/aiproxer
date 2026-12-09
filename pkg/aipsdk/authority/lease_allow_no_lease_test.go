package authority_test

import (
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
)

// TestLeaseDecisionValidate_AllowWithoutLeaseIsWellFormed is the regression for
// the configured-concurrency-coordinator defect: a principal that matches no
// configured limit is admitted with no lease, but LeaseDecision.Validate used to
// reject that shape as contradictory. The runtime path already produces it, so
// the two entry points disagreed.
func TestLeaseDecisionValidate_AllowWithoutLeaseIsWellFormed(t *testing.T) {
	t.Parallel()

	// Exactly the shape the app service returns when no rule matches.
	unmatched := authority.LeaseDecision{Kind: authority.LeaseAllow}
	if err := unmatched.Validate(); err != nil {
		t.Fatalf("allow-without-lease must be a well-formed no-op admission; got %v", err)
	}

	reg := authority.ProviderDescriptor{
		ID: "concurrency",
		Postures: []authority.StagePosture{{
			Stage:           authority.StageLeaseAdmit,
			Strength:        authority.StrengthRequired,
			FailureBehavior: authority.FailureFailClosed,
		}},
	}
	if err := unmatched.ValidateFor(authority.LeaseAdmission{RequestID: "req-1"}, reg); err != nil {
		t.Fatalf("allow-without-lease must validate for lease admission; got %v", err)
	}
}

// TestLeaseDecisionValidate_AllowWithLeaseStillRequiresCompleteOccupancy keeps
// the real invariant: an allow that claims a lease must carry the fields the
// release and renew paths need.
func TestLeaseDecisionValidate_AllowWithLeaseStillRequiresCompleteOccupancy(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		d    authority.LeaseDecision
	}{
		{"missing generation", authority.LeaseDecision{Kind: authority.LeaseAllow, LeaseID: "l-1"}},
		{"missing expires_at", authority.LeaseDecision{Kind: authority.LeaseAllow, LeaseID: "l-1", Generation: 1}},
		{"zero generation", authority.LeaseDecision{Kind: authority.LeaseAllow, LeaseID: "l-1", ExpiresAt: time.Now().Add(time.Minute)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.d.Validate(); err == nil {
				t.Fatal("a claiming allow must still be rejected when occupancy fields are incomplete")
			}
		})
	}

	complete := authority.LeaseDecision{
		Kind:       authority.LeaseAllow,
		LeaseID:    "l-1",
		Generation: 1,
		ExpiresAt:  time.Now().Add(time.Minute),
		TTL:        time.Minute,
	}
	if err := complete.Validate(); err != nil {
		t.Fatalf("complete allow must validate: %v", err)
	}
}

// TestLeaseDecisionValidate_DenyWithOccupancyStillRejected preserves the deny
// invariant while the no-lease allow becomes legal.
func TestLeaseDecisionValidate_DenyWithOccupancyStillRejected(t *testing.T) {
	t.Parallel()

	bad := authority.LeaseDecision{Kind: authority.LeaseDeny, LeaseID: "l-1"}
	if err := bad.Validate(); err == nil {
		t.Fatal("deny must not claim occupancy")
	}
}
