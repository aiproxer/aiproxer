package usageevidence

import "testing"

// Phase 6 (#3216): the customer-charge carrier is additive like LegUsage.
// A nil carrier seals with the historical fingerprint; a present carrier
// participates in replay identity, and Clone deep-copies the pointer.
func TestCustomerChargeCarrierFingerprintAndClone(t *testing.T) {
	t.Parallel()
	callID := BillingCallID("bc_0123456789abcdef0123456789abcdef")
	base := testCallLegUsageRecord(callID, "b-leg-charge")

	legacy, err := base.Seal()
	if err != nil {
		t.Fatal(err)
	}
	legacyAgain, err := base.Seal()
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckCallLegUsageReplay(legacy, legacyAgain); err != nil {
		t.Fatalf("nil-carrier record must keep historical replay identity: %v", err)
	}

	charge := true
	withCharge := base
	withCharge.CustomerChargeApplies = &charge
	sealed, err := withCharge.Seal()
	if err != nil {
		t.Fatal(err)
	}
	if sealed.Fingerprint == legacy.Fingerprint {
		t.Fatal("present carrier must change the fingerprint")
	}
	if err := CheckCallLegUsageReplay(sealed, withCharge); err == nil {
		t.Fatal("unsealed carrier record must not replay against sealed record")
	}
	// Same carrier value under the same key replays clean.
	if err := CheckCallLegUsageReplay(sealed, sealed); err != nil {
		t.Fatalf("identical carrier record must replay: %v", err)
	}
	// A flipped carrier under the same key is a replay conflict.
	noCharge := false
	flippedBase := base
	flippedBase.CustomerChargeApplies = &noCharge
	flipped, err := flippedBase.Seal()
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckCallLegUsageReplay(sealed, flipped); err == nil {
		t.Fatal("flipped carrier must conflict under the same key")
	}
	// Nil vs present-false also conflict: presence is part of identity.
	presentFalse := base
	presentFalse.CustomerChargeApplies = &noCharge
	sealedFalse, err := presentFalse.Seal()
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckCallLegUsageReplay(legacy, sealedFalse); err == nil {
		t.Fatal("nil carrier must conflict with present-false carrier")
	}

	cloned := sealed.Clone()
	*cloned.CustomerChargeApplies = false
	if !*sealed.CustomerChargeApplies {
		t.Fatal("Clone shares CustomerChargeApplies with the original")
	}
}
