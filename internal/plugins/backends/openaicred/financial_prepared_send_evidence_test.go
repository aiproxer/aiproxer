package openaicred

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/backends/credpool"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

func preparedUnpaidEvidenceReceipt(ordinal int64) billing.PreparedSendReceipt {
	return billing.PreparedSendReceipt{
		StoreID:       "store-bf403",
		AccountID:     "account-bf403",
		CallID:        "call-bf403",
		BLegID:        "bleg-bf403",
		SendOrdinal:   ordinal,
		RequestDigest: strings.Repeat("a", 64),
		Token:         "token-bf403",
	}
}

// TestPreparedUnpaidEvidenceKeyPersistsNoCredentialIdentity is the regression
// for a proven-unpaid evidence key that embedded credentialFingerprint.
//
// credentialFingerprint is a process-local equality token: this package and the
// core switch authority both document it as never logged, persisted, emitted
// on a usage event or published. It also aggregates the provider account's
// remote organization, project, workspace, account and region identifiers, so
// writing it into billing_funded_sends.evidence_key made that process-local
// pseudonym durable, cross-request linkable operator data. Credential
// attribution is already stored, by design, in the same row's
// provider_account_ref column, and the key only has to name the rejection
// class of this send.
func TestPreparedUnpaidEvidenceKeyPersistsNoCredentialIdentity(t *testing.T) {
	t.Parallel()
	receipt := preparedUnpaidEvidenceReceipt(1)
	key := preparedUnpaidEvidenceKey(receipt)
	if want := "provider_auth_invalid:v1:1"; key != want {
		t.Fatalf("evidence key = %q, want the class and send ordinal only (%q)", key, want)
	}
	cred := credpool.Credential{
		ID: "k1", Secret: "secret-a",
		RemoteOrgID: "org-a", RemoteProjectID: "project-a", RemoteWorkspaceID: "workspace-a",
		RemoteAccountID: "account-a", RemoteRegion: "region-a",
	}
	fingerprint := credentialFingerprint(cred)
	if fingerprint == "" {
		t.Fatal("the fixture credential must expose an identity")
	}
	// Neither the opaque fingerprint nor any raw remote-identity field may
	// appear in a durable column value.
	for _, fragment := range []string{fingerprint, "org-a", "project-a", "workspace-a", "account-a", "region-a", "secret-a"} {
		if strings.Contains(key, fragment) {
			t.Fatalf("durable evidence key embeds credential identity %q: %q", fragment, key)
		}
	}
}

// TestPreparedUnpaidEvidenceKeyStaysBoundedAndSendScoped pins the properties
// the disposition contract still needs: a valid proven-unpaid evidence key,
// within the public identity bound, and distinct for consecutive ordinals so a
// later acknowledged rotation can never replay the previous receipt.
func TestPreparedUnpaidEvidenceKeyStaysBoundedAndSendScoped(t *testing.T) {
	t.Parallel()
	first := preparedUnpaidEvidenceKey(preparedUnpaidEvidenceReceipt(1))
	second := preparedUnpaidEvidenceKey(preparedUnpaidEvidenceReceipt(2))
	if first == second {
		t.Fatalf("consecutive send ordinals share one evidence key %q", first)
	}
	for _, key := range []string{first, second} {
		if len(key) > billing.MaxIdentityBytes {
			t.Fatalf("evidence key %q exceeds the %d-byte identity bound", key, billing.MaxIdentityBytes)
		}
		if err := (billing.PreparedSendDisposition{State: billing.SendDispositionProvenUnpaid, EvidenceKey: key}).Validate(); err != nil {
			t.Fatalf("evidence key %q is not a valid proven-unpaid key: %v", key, err)
		}
	}
}
