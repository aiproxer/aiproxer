package usageevidence

import (
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func TestCallUsageRecord_SealOwnsDispatchAttestation(t *testing.T) {
	t.Parallel()
	record := d1aRecord()
	att := record.SealDispatchAttestation(1, 0)
	want := att
	record.DispatchAttestation = &att

	requireFixturePopulatesMutableFields(t, reflect.ValueOf(record), "CallUsageRecord")
	sealed, err := record.Seal()
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	att.Attempts = 7
	att.Dispatches = 7
	att.ProofID = "mutated-proof"
	record.ExpectedBLegIDs[0] = "mutated-b-leg"
	if got := sealed.DispatchAttestation; got == nil || *got != want {
		t.Fatalf("sealed dispatch attestation = %+v, want %+v", got, want)
	}
	if len(sealed.ExpectedBLegIDs) != 1 || sealed.ExpectedBLegIDs[0] != "b-d1a" {
		t.Fatalf("sealed expected B-leg IDs = %v, want [b-d1a]", sealed.ExpectedBLegIDs)
	}
	if err := validateSealedCallUsage(sealed); err != nil {
		t.Fatalf("sealed record fingerprint no longer matches after caller mutation: %v", err)
	}
}

func TestCallLegUsageRecord_SealOwnsMutableCarriers(t *testing.T) {
	t.Parallel()
	original := ownedCarriersLegRecord(t)
	sealed, err := original.Seal()
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	assertOwnedCarriersRetained(t, sealed)
	mutateOwnedCarriers(&original)
	assertOwnedCarriersRetained(t, sealed)
	if err := validateSealedCallLegUsage(sealed); err != nil {
		t.Fatalf("sealed record fingerprint no longer matches after caller mutation: %v", err)
	}
}

func TestCallLegUsageRecord_CloneOwnsMutableCarriers(t *testing.T) {
	t.Parallel()
	original := ownedCarriersLegRecord(t)
	sealed, err := original.Seal()
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	assertOwnedCarriersRetained(t, sealed)
	cloned := sealed.Clone()
	assertOwnedCarriersRetained(t, cloned)
	if err := validateSealedCallLegUsage(cloned); err != nil {
		t.Fatalf("sealed clone fingerprint does not match: %v", err)
	}
	mutateOwnedCarriers(&sealed)
	assertOwnedCarriersRetained(t, cloned)
	if err := validateSealedCallLegUsage(cloned); err != nil {
		t.Fatalf("sealed clone fingerprint no longer matches after source mutation: %v", err)
	}
}

func ownedCarriersLegRecord(t *testing.T) CallLegUsageRecord {
	t.Helper()
	callID := mustBillingCallID(t)
	observation := phase5ChargeObservation(t, callID, "b-ownership", "obs-ownership", "provider", nil,
		metering.PaymentParty{Kind: metering.PaymentPartyOperator})
	record := phase5V2Leg(t, callID, "b-ownership", observation)
	charge := true
	record.CustomerChargeApplies = &charge
	wire := "native-model"
	record.WireModel = &wire
	record.ObservationRefs = []metering.ObservationRef{{
		StoreID: "store-1", ObservationID: "obs-ownership", Revision: 1, PayloadHash: "hash-1",
	}}
	record.EvidenceConflicts = []EvidenceConflict{{
		Identity: "conflict-1", ExistingHash: "hash-a", IncomingHash: "hash-b",
	}}
	disposition, err := NewEconomicEvidenceDisposition(observation, EconomicEvidenceCoverageComplete, "")
	if err != nil {
		t.Fatalf("NewEconomicEvidenceDisposition: %v", err)
	}
	record.EconomicEvidenceVersion = EconomicEvidenceDispositionVersionV1
	record.EconomicDispositions = []EconomicEvidenceDisposition{disposition}
	record.LegUsage = &LegUsage{
		Source:        LegUsageSourceProvider,
		InputUncached: legQ(7, true),
		ToolCalls:     map[string]int64{"web_search": 2},
	}
	requireFixturePopulatesMutableFields(t, reflect.ValueOf(record), "CallLegUsageRecord")
	return record
}

func mutateOwnedCarriers(record *CallLegUsageRecord) {
	*record.CustomerChargeApplies = false
	*record.WireModel = "mutated-model"
	record.LegUsage.InputUncached = legQ(99, true)
	record.LegUsage.ToolCalls["web_search"] = 99
	record.Observations[0].ID = "mutated-observation"
	record.Observations[0].Charges[0].ChargeItemID = "mutated-item"
	record.ObservationRefs[0].StoreID = "mutated-store"
	record.EvidenceConflicts[0].ExistingHash = "mutated-hash"
	record.EconomicDispositions[0].Coverage = EconomicEvidenceCoverage("mutated")
}

func assertOwnedCarriersRetained(t *testing.T, record CallLegUsageRecord) {
	t.Helper()
	if record.CustomerChargeApplies == nil {
		t.Fatal("customer charge applies carrier dropped")
	}
	if !*record.CustomerChargeApplies {
		t.Fatal("customer charge applies = false, want true")
	}
	if record.WireModel == nil {
		t.Fatal("wire model carrier dropped")
	}
	if *record.WireModel != "native-model" {
		t.Fatalf("wire model = %q, want %q", *record.WireModel, "native-model")
	}
	if record.LegUsage == nil {
		t.Fatal("leg usage carrier dropped")
	}
	if record.LegUsage.InputUncached != legQ(7, true) ||
		len(record.LegUsage.ToolCalls) != 1 || record.LegUsage.ToolCalls["web_search"] != 2 {
		t.Fatalf("leg usage = %+v, want input uncached 7 and tool calls web_search=2", record.LegUsage)
	}
	if len(record.Observations) != 1 || record.Observations[0].ID != "obs-ownership" ||
		len(record.Observations[0].Charges) != 1 || record.Observations[0].Charges[0].ChargeItemID != "provider" {
		t.Fatalf("observations = %+v, want original observation", record.Observations)
	}
	if len(record.ObservationRefs) != 1 || record.ObservationRefs[0].StoreID != "store-1" {
		t.Fatalf("observation refs = %+v, want store-1", record.ObservationRefs)
	}
	if len(record.EvidenceConflicts) != 1 || record.EvidenceConflicts[0].ExistingHash != "hash-a" {
		t.Fatalf("evidence conflicts = %+v, want existing hash hash-a", record.EvidenceConflicts)
	}
	if len(record.EconomicDispositions) != 1 ||
		record.EconomicDispositions[0].Coverage != EconomicEvidenceCoverageComplete ||
		record.EconomicDispositions[0].ObservationIdentity == "" {
		t.Fatalf("economic dispositions = %+v, want complete disposition", record.EconomicDispositions)
	}
}

func requireFixturePopulatesMutableFields(t *testing.T, v reflect.Value, path string) {
	t.Helper()
	if v.Kind() != reflect.Struct {
		return
	}
	typ := v.Type()
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.PkgPath != "" {
			continue
		}
		fv := v.Field(i)
		fieldPath := path + "." + field.Name
		switch fv.Kind() {
		case reflect.Pointer:
			if fv.IsNil() {
				t.Fatalf("ownership fixture does not populate mutable field %s; extend ownership coverage", fieldPath)
			}
		case reflect.Slice, reflect.Map:
			if fv.IsNil() || fv.Len() == 0 {
				t.Fatalf("ownership fixture does not populate mutable field %s; extend ownership coverage", fieldPath)
			}
		case reflect.Struct:
			requireFixturePopulatesMutableFields(t, fv, fieldPath)
		}
	}
}
