package usageevidence

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func providerAnswerRecord(class ProviderAnswerClass, outcome LegOutcome, surfaced SurfacedState) CallLegUsageRecord {
	callID, err := ParseBillingCallID("bc_00000000000000000000000000000001")
	if err != nil {
		panic(err)
	}
	return CallLegUsageRecord{
		CallID: callID, ALegID: "a-1", BLegID: "b-1", AttemptSeq: 1,
		BackendID: "backend", ProviderID: "provider", ModelID: "model",
		StartedAt: time.Unix(100, 0).UTC(), FinishedAt: time.Unix(101, 0).UTC(),
		Outcome: outcome, Surfaced: surfaced,
		Evidence:            FinalBillingEvidence{Source: EvidenceSourceUnavailable, Authority: EvidenceAuthorityUnavailable},
		ProviderAnswerClass: class,
	}
}

func TestProviderAnswerClassDurableFact(t *testing.T) {
	t.Run("legacy_record_without_fact_stays_readable", func(t *testing.T) {
		sealed, err := providerAnswerRecord(ProviderAnswerNone, LegOutcomeFailed, SurfacedNo).Seal()
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
		encoded, err := json.Marshal(sealed)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		if string(encoded) == "" {
			t.Fatal("empty record payload")
		}
		var legacy map[string]any
		if err := json.Unmarshal(encoded, &legacy); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if _, present := legacy["provider_answer_class"]; present {
			t.Fatal("an empty provider answer class must not be serialized")
		}
		var decoded CallLegUsageRecord
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatalf("decode: %v", err)
		}
		resealed, err := decoded.Seal()
		if err != nil {
			t.Fatalf("reseal: %v", err)
		}
		if resealed.Fingerprint != sealed.Fingerprint {
			t.Fatalf("legacy record fingerprint changed: %q != %q", resealed.Fingerprint, sealed.Fingerprint)
		}
	})

	t.Run("fact_participates_in_replay_identity", func(t *testing.T) {
		without, err := providerAnswerRecord(ProviderAnswerNone, LegOutcomeFailed, SurfacedNo).Seal()
		if err != nil {
			t.Fatalf("Seal without: %v", err)
		}
		with, err := providerAnswerRecord(ProviderAnswerServerError, LegOutcomeFailed, SurfacedNo).Seal()
		if err != nil {
			t.Fatalf("Seal with: %v", err)
		}
		if with.Fingerprint == without.Fingerprint {
			t.Fatal("a provider answer fact must change the durable replay identity")
		}
		if err := CheckCallLegUsageReplay(without, with); !errors.Is(err, ErrReplayConflict) {
			t.Fatalf("replay mismatch = %v, want ErrReplayConflict", err)
		}
	})

	t.Run("fact_requires_a_pre_output_failure", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			outcome  LegOutcome
			surfaced SurfacedState
		}{
			{name: "winner", outcome: LegOutcomeWinner, surfaced: SurfacedNo},
			{name: "surfaced", outcome: LegOutcomeFailed, surfaced: SurfacedYes},
			{name: "canceled", outcome: LegOutcomeCanceled, surfaced: SurfacedNo},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := providerAnswerRecord(ProviderAnswerServerError, tc.outcome, tc.surfaced).Seal(); !errors.Is(err, ErrInvalidRecord) {
					t.Fatalf("Seal = %v, want ErrInvalidRecord", err)
				}
			})
		}
		if _, err := providerAnswerRecord(ProviderAnswerClass("http_boom"), LegOutcomeFailed, SurfacedNo).Seal(); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("unknown class Seal = %v, want ErrInvalidRecord", err)
		}
	})

	t.Run("fact_requires_an_uncharged_leg", func(t *testing.T) {
		rec := providerAnswerRecord(ProviderAnswerServerError, LegOutcomeFailed, SurfacedNo)
		charge := true
		rec.CustomerChargeApplies = &charge
		if _, err := rec.Seal(); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("Seal with CustomerChargeApplies=true = %v, want ErrInvalidRecord", err)
		}
		charge = false
		rec.CustomerChargeApplies = &charge
		if _, err := rec.Seal(); err != nil {
			t.Fatalf("Seal with CustomerChargeApplies=false: %v", err)
		}
	})

	t.Run("status_class_mapping", func(t *testing.T) {
		cases := map[int]ProviderAnswerClass{
			200: ProviderAnswerNone, 302: ProviderAnswerNone,
			400: ProviderAnswerClientError, 429: ProviderAnswerClientError,
			500: ProviderAnswerServerError, 599: ProviderAnswerServerError,
			600: ProviderAnswerNone, 0: ProviderAnswerNone,
		}
		for status, want := range cases {
			if got := ProviderAnswerClassForStatus(status); got != want {
				t.Fatalf("ProviderAnswerClassForStatus(%d) = %q, want %q", status, got, want)
			}
		}
	})
}
