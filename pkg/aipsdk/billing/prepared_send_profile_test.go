package billing_test

// BF403P — the typed prepared-send economic-profile attachment. These rows pin
// the public carrier's own contract: it accepts one complete profile, refuses an
// incomplete one before any host is built, and never widens binding version 1
// for a binding that omits it.

import (
	"context"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
)

const (
	bf403pMaterialID  = "2f8c1d0e9b7a64530fedcba98765432100ffeeddccbbaa998877665544332211"
	bf403pInstance    = "openai-legacy"
	bf403pModel       = "gpt-4o-mini"
	bf403pProfileID   = "openai.chat.text.fs1"
	bf403pCeilingSrc  = "provider_context_ceiling"
	bf403pInputTokens = int64(4096)
	bf403pCatalogOut  = int64(8000)
)

// bf403pProfile is the one complete attachment the supported profile needs.
func bf403pProfile() *billing.PreparedSendProfile {
	return &billing.PreparedSendProfile{
		BackendInstance:           bf403pInstance,
		Model:                     bf403pModel,
		MaterialID:                bf403pMaterialID,
		EconomicProfileID:         bf403pProfileID,
		InputCeilingSource:        bf403pCeilingSrc,
		InputCeilingTokens:        bf403pInputTokens,
		CatalogOutputTokens:       bf403pCatalogOut,
		AllowClientOutputFallback: true,
		OutputIncludesReasoning:   true,
		OutputCapEnforced:         true,
	}
}

// bf403pValidBinding is a complete version-1 binding the carrier rides on.
func bf403pValidBinding(profile *billing.PreparedSendProfile) billing.Binding {
	return billing.Binding{
		ID: "bf403p-binding", Version: billing.BindingVersionV1,
		Scope: billing.BindingScope{
			StoreID: "store-bf403p",
			Tariff:  economics.RatingSnapshotRef{VersionRef: economics.VersionRef{ID: "tariff-bf403p", Version: "v1"}},
			Policy:  economics.PolicySnapshotRef{VersionRef: economics.VersionRef{ID: "policy-bf403p", Version: "v1"}, PolicyID: "policy-bf403p"},
		},
		CreditScreen:        &bf403pScreen{},
		Quoter:              &bf403pQuoter{},
		Admission:           &bf403pAdmitter{},
		Terminal:            &bf403pTerminal{},
		PreparedSendProfile: profile,
	}
}

func TestFinancialSafetyBF403PCarrier(t *testing.T) {
	t.Run("complete_profile_is_accepted", func(t *testing.T) {
		profile := bf403pProfile()
		if err := profile.Validate(); err != nil {
			t.Fatalf("complete profile rejected: %v", err)
		}
		if err := bf403pValidBinding(profile).Validate(); err != nil {
			t.Fatalf("binding with a complete attachment rejected: %v", err)
		}
	})

	t.Run("absent_profile_keeps_version_one_valid", func(t *testing.T) {
		// The attachment is additive: a version-1 binding without it must stay
		// exactly as valid as before, so no existing external binding breaks.
		binding := bf403pValidBinding(nil)
		if err := binding.Validate(); err != nil {
			t.Fatalf("binding without an attachment must stay valid: %v", err)
		}
		if binding.Version != billing.BindingVersionV1 {
			t.Fatalf("binding version = %d, want the unchanged v1", binding.Version)
		}
	})

	t.Run("incomplete_profiles_are_refused", func(t *testing.T) {
		for name, mutate := range map[string]func(*billing.PreparedSendProfile){
			"missing_instance":       func(p *billing.PreparedSendProfile) { p.BackendInstance = "" },
			"missing_model":          func(p *billing.PreparedSendProfile) { p.Model = "  " },
			"missing_material":       func(p *billing.PreparedSendProfile) { p.MaterialID = "" },
			"upper_material":         func(p *billing.PreparedSendProfile) { p.MaterialID = strings.ToUpper(p.MaterialID) },
			"short_material":         func(p *billing.PreparedSendProfile) { p.MaterialID = p.MaterialID[:63] },
			"missing_economic_id":    func(p *billing.PreparedSendProfile) { p.EconomicProfileID = "" },
			"missing_ceiling_source": func(p *billing.PreparedSendProfile) { p.InputCeilingSource = "" },
			"zero_input_ceiling":     func(p *billing.PreparedSendProfile) { p.InputCeilingTokens = 0 },
			"negative_input":         func(p *billing.PreparedSendProfile) { p.InputCeilingTokens = -1 },
			"negative_catalog":       func(p *billing.PreparedSendProfile) { p.CatalogOutputTokens = -1 },
			"zero_catalog_no_fallback": func(p *billing.PreparedSendProfile) {
				p.CatalogOutputTokens, p.AllowClientOutputFallback = 0, false
			},
			"unenforced_cap": func(p *billing.PreparedSendProfile) { p.OutputCapEnforced = false },
		} {
			profile := bf403pProfile()
			mutate(profile)
			if err := bf403pValidBinding(profile).Validate(); err == nil {
				t.Fatalf("%s: an incomplete attachment must be refused before publication", name)
			}
		}
	})

	t.Run("covers_is_exact_identity_only", func(t *testing.T) {
		// Covers compares two exact identities: the configured backend instance
		// and the NATIVE upstream model. It is not an alias matcher and infers
		// nothing, so a canonical alias correctly reports false.
		profile := bf403pProfile()
		if !profile.Covers(bf403pInstance, bf403pModel) {
			t.Fatal("the attachment must cover the instance/native model it names")
		}
		for name, pair := range map[string][2]string{
			"other_instance": {"another-backend", bf403pModel},
			"other_model":    {bf403pInstance, "gpt-4o"},
			// A configured alias is a separate identity: the attachment never
			// derives a native wire id from a route name or suffix.
			"canonical_alias": {bf403pInstance, "gpt-4o-mini-alias"},
			"suffixed_native": {bf403pInstance, bf403pModel + "-2024-07-18"},
			"empty_pair":      {"", ""},
		} {
			if profile.Covers(pair[0], pair[1]) {
				t.Fatalf("%s: the attachment must not cover an unnamed identity", name)
			}
		}
		if (*billing.PreparedSendProfile)(nil).Covers(bf403pInstance, bf403pModel) {
			t.Fatal("a nil attachment must cover nothing")
		}
	})

	t.Run("clone_severs_caller_mutation", func(t *testing.T) {
		profile := bf403pProfile()
		cloned := profile.Clone()
		profile.Model = "mutated"
		if cloned.Model != bf403pModel {
			t.Fatal("Clone must return an independent copy")
		}
		if (*billing.PreparedSendProfile)(nil).Clone() != nil {
			t.Fatal("a nil attachment must clone to nil")
		}
	})
}

// bf403pScreen, bf403pQuoter, bf403pAdmitter and bf403pTerminal are the minimal
// monetary ports a complete binding needs. They decide nothing about money.
type bf403pScreen struct{}

func (bf403pScreen) Check(_ context.Context, _ billing.CreditScreenInput) (billing.CreditScreenResult, error) {
	return billing.CreditScreenResult{Decision: billing.CreditAllow, StoreID: "store-bf403p", AccountID: "acct-bf403p"}, nil
}

type bf403pQuoter struct{}

func (bf403pQuoter) Quote(_ context.Context, _ economics.QuoteInput) (economics.ExposureQuote, error) {
	return economics.ExposureQuote{}, nil
}

type bf403pAdmitter struct{}

func (bf403pAdmitter) Admit(_ context.Context, _ billing.ExposureAdmissionInput) (billing.ExposureHandle, error) {
	return billing.ExposureHandle{StoreID: "store-bf403p", BillingCallID: "call-bf403p", ExposureID: "exp-bf403p", QuoteID: "quote-bf403p"}, nil
}

type bf403pTerminal struct{}

func (bf403pTerminal) AppendTerminal(_ context.Context, env billing.TerminalEnvelope) (billing.TerminalAck, error) {
	return billing.TerminalAck{StoreID: env.StoreID, EnvelopeID: env.EnvelopeID, Revision: 1}, nil
}
