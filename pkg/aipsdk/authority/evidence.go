package authority

import (
	"context"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

// SafeEvidence is denial/allow evidence without secrets, raw payloads, or
// credentials (requirements 12.8, 14.x). Prefer stable categories and identifiers.
type SafeEvidence struct {
	Category       string                    `json:"category,omitempty"`
	Code           string                    `json:"code,omitempty"`
	Message        string                    `json:"message,omitempty"`
	RuleID         string                    `json:"rule_id,omitempty"`
	ProviderID     string                    `json:"provider_id,omitempty"`
	Attrs          map[string]string         `json:"attrs,omitempty"`
	QuotaPolicyRef *QuotaPolicyRef           `json:"quota_policy_ref,omitempty"`
	EvidenceRefs   []metering.ObservationRef `json:"evidence_refs,omitempty"`
	// LimitDenial carries optional evidence for the selected denial in-process.
	// Providers authorize disclosure; it is never part of observer JSON.
	LimitDenial *aipapi.LimitDenialDetails `json:"-"`
}

// IsZero preserves the observer JSON omission of evidence with no legacy fields.
// LimitDenial is in-process only, and nonnil empty maps and slices retain their
// existing nonzero semantics.
func (e SafeEvidence) IsZero() bool {
	return e.Category == "" && e.Code == "" && e.Message == "" && e.RuleID == "" &&
		e.ProviderID == "" && e.Attrs == nil && e.QuotaPolicyRef == nil && e.EvidenceRefs == nil
}

// EvidenceSink projects authority outcomes into policy-decision and control-plane
// evidence without exposing storage or HTTP concerns (requirement 12.1).
// Closed enterprise modules inject implementations through aipruntime.Options.
type EvidenceSink interface {
	RecordPolicyDecision(ctx context.Context, record policydecision.Record) error
	RecordAccountingAuthority(ctx context.Context, event controlplane.Event) error
}
