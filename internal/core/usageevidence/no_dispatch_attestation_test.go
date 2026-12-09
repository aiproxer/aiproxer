package usageevidence

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// d1aRecord is one sealed call record with a fixed identity. Callers add an
// attestation and re-seal through the same public path production uses.
func d1aRecord() CallUsageRecord {
	started := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	return CallUsageRecord{
		SchemaVersion:      CurrentRecordSchemaVersion,
		CallID:             BillingCallID("bc_" + strings.Repeat("a", 32)),
		AccountID:          "acct-d1a",
		ALegID:             "a-d1a",
		SessionID:          "sess-d1a",
		StartedAt:          started,
		FinishedAt:         started.Add(time.Second),
		Outcome:            TurnOutcomeFailed,
		CustomerPricingRef: VersionRef{ID: "pricing", Version: "v1"},
		ChargePolicyRef:    VersionRef{ID: "policy", Version: "v1"},
		ExpectedBLegIDs:    []string{"b-d1a"},
	}
}

// TestD1A_AttestationFingerprintAndAbsence pins the A1 decision: an absent
// attestation keeps the closure's pre-carrier fingerprint byte-for-byte, and a
// differing attestation under the same call identity is a replay CONFLICT rather
// than a silently inert re-licensing.
func TestD1A_AttestationFingerprintAndAbsence(t *testing.T) {
	t.Parallel()

	// Absence is the pre-carrier shape. Its fingerprint must equal, byte for
	// byte, the value this exact record produced at the D1 base (captured by
	// sealing it with the field removed), so every already-durable closure
	// continues to pass validateSealedCallUsage and replays inertly.
	sealed, err := d1aRecord().Seal()
	if err != nil {
		t.Fatalf("seal without an attestation: %v", err)
	}
	const preCarrierFingerprint = "702c95b8362d05ab66ede1f77f9db156fc1fc49030b1e8ffd431ea7c729f7ba1"
	if sealed.Fingerprint != preCarrierFingerprint {
		t.Fatalf("an absent attestation changed the closure fingerprint: %s, want the pre-carrier %s",
			sealed.Fingerprint, preCarrierFingerprint)
	}
	reDerived, err := sealed.SemanticFingerprint()
	if err != nil {
		t.Fatalf("re-derive: %v", err)
	}
	if reDerived != sealed.Fingerprint {
		t.Fatalf("absent attestation did not preserve the fingerprint: %s != %s", reDerived, sealed.Fingerprint)
	}

	// Presence changes the fingerprint, and the change is attestation-only: the
	// same record with a different claim must conflict on replay.
	withZero := sealed
	att := sealed.SealDispatchAttestation(1, 0)
	withZero.DispatchAttestation = &att
	resealedZero, err := withZero.Seal()
	if err != nil {
		t.Fatalf("seal zero-dispatch attestation: %v", err)
	}
	if resealedZero.Fingerprint == sealed.Fingerprint {
		t.Fatal("an attestation must participate in the closure fingerprint")
	}
	if err := CheckCallUsageReplay(sealed, resealedZero); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("replay with an added attestation = %v, want ErrReplayConflict", err)
	}

	// An altered attestation under the same call identity conflicts: this is the
	// whole point of folding it into the fingerprint.
	withOne := sealed
	one := sealed.SealDispatchAttestation(1, 1)
	withOne.DispatchAttestation = &one
	resealedOne, err := withOne.Seal()
	if err != nil {
		t.Fatalf("seal dispatched attestation: %v", err)
	}
	if err := CheckCallUsageReplay(resealedZero, resealedOne); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("altered attestation replay = %v, want ErrReplayConflict", err)
	}

	// An identical attestation replays inertly.
	replay, err := withZero.Seal()
	if err != nil {
		t.Fatalf("seal the replay copy: %v", err)
	}
	if err := CheckCallUsageReplay(resealedZero, replay); err != nil {
		t.Fatalf("identical attestation replay = %v, want nil", err)
	}
}

// TestD1A_ProofBindsCallIdentity proves the proof digest cannot be transplanted
// onto another call, account, A-leg or session.
func TestD1A_ProofBindsCallIdentity(t *testing.T) {
	t.Parallel()

	base := d1aRecord()
	seed := base.SealDispatchAttestation(2, 0)

	for _, mutation := range []struct {
		name   string
		mutate func(*CallUsageRecord)
	}{
		{"call", func(r *CallUsageRecord) { r.CallID = BillingCallID("bc_" + strings.Repeat("b", 32)) }},
		{"account", func(r *CallUsageRecord) { r.AccountID = "acct-other" }},
		{"a-leg", func(r *CallUsageRecord) { r.ALegID = "a-other" }},
		{"session", func(r *CallUsageRecord) { r.SessionID = "sess-other" }},
		{"counters", func(*CallUsageRecord) {}},
	} {
		other := d1aRecord()
		mutation.mutate(&other)
		attempts, dispatches := 2, 0
		if mutation.name == "counters" {
			dispatches = 1
		}
		moved := other.SealDispatchAttestation(attempts, dispatches)
		if moved.ProofID == seed.ProofID {
			t.Fatalf("proof digest is transplanted across %s", mutation.name)
		}
	}

	// Identical inputs are stable.
	again := base.SealDispatchAttestation(2, 0)
	if again.ProofID != seed.ProofID {
		t.Fatal("proof digest is not deterministic for identical input")
	}
}

// TestD1A_AttestationValidation pins the fail-closed validation: a malformed
// attestation is refused at seal time instead of becoming a release candidate.
func TestD1A_AttestationValidation(t *testing.T) {
	t.Parallel()

	base, err := d1aRecord().Seal()
	if err != nil {
		t.Fatal(err)
	}
	valid := base.SealDispatchAttestation(1, 0)
	for _, tc := range []struct {
		name string
		att  DispatchAttestation
	}{
		{"version", func() DispatchAttestation { a := valid; a.Version = 99; return a }()},
		{"negative_attempts", func() DispatchAttestation { a := valid; a.Attempts = -1; return a }()},
		{"negative_dispatches", func() DispatchAttestation { a := valid; a.Dispatches = -1; return a }()},
		{"dispatches_exceed_attempts", func() DispatchAttestation {
			a := valid
			a.Attempts = 1
			a.Dispatches = 2
			a.ProofID = DispatchAttestationProofID(base, 1, 2)
			return a
		}()},
		{"empty_proof", func() DispatchAttestation { a := valid; a.ProofID = ""; return a }()},
		{"short_proof", func() DispatchAttestation { a := valid; a.ProofID = "abc"; return a }()},
		{"uppercase_proof", func() DispatchAttestation { a := valid; a.ProofID = strings.ToUpper(a.ProofID); return a }()},
	} {
		record := base
		att := tc.att
		record.DispatchAttestation = &att
		if _, err := record.Seal(); err == nil {
			t.Fatalf("%s: a malformed attestation was sealed", tc.name)
		}
	}

	// The honest zero-of-zero claim is valid: nothing entered an adapter.
	record := base
	zero := base.SealDispatchAttestation(0, 0)
	record.DispatchAttestation = &zero
	if _, err := record.Seal(); err != nil {
		t.Fatalf("zero-of-zero attestation must be valid: %v", err)
	}
}
