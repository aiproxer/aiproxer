package conformance

import (
	"context"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

// caseAccountingEvidenceNegotiated proves a service that advertises the V1
// accounting-evidence sideband emits provider-billable evidence before its
// first canonical usage delta, with counters matching the folded usage:
// split usage deltas (input-only, then output-only) fold by summing the
// additive counters each delta reports, with presence as the union, and by
// taking the latest nonzero total, mirroring aipapi.Collected semantics.
// Services that do
// not advertise the feature (or advertise below its minor floor) pass as not
// applicable, mirroring caseInventoryProvenance.
//
// There is deliberately no generic aborted-stream counterpart: the
// backendplugin.Service interface exposes no abort/failure knob (the Mode*
// fixtures live on the testkit fake, and localstub's abort is its own
// stream_error_after_text_delta config key), and Execute implementations need
// not observe a ClientFrameCancel after Start, so a generic case could only
// assert against a mechanism most services do not implement.
func caseAccountingEvidenceNegotiated(ctx context.Context, svc backendplugin.Service, opts Options) Result {
	const name = "accounting.evidence_negotiated"
	inst, desc, err := configure(ctx, svc, "c-acct-ev", opts)
	if err != nil {
		return fail(name, err.Error(), "accounting")
	}
	defer func() { _ = inst.Close(ctx) }()
	if !advertisedAccountingEvidence(desc) {
		return pass(name)
	}
	inv := sampleInvocation(opts.SampleModel)
	frames, err := runExecute(ctx, inst, backendplugin.ClientFrame{
		Kind: backendplugin.ClientFrameStart, InstanceID: "c-acct-ev", Invocation: &inv,
	})
	if err != nil {
		return fail(name, err.Error(), "accounting")
	}
	if err := validateServerStream(frames); err != nil {
		return fail(name, err.Error(), "accounting")
	}
	usageIdx := -1
	folded := backendplugin.UsageEvidence{}
	v1Idx := -1
	var evidences []backendplugin.AccountingEvidence
	for i, f := range frames {
		if f.Kind == backendplugin.ServerFrameEvent && f.Event != nil && f.Event.Kind == backendplugin.EventUsageDelta && f.Event.Usage != nil {
			if usageIdx == -1 {
				usageIdx = i
			}
			foldUsageEvidence(&folded, *f.Event.Usage)
		}
		// Only a V1 Accounting payload counts as the negotiated sideband;
		// a V2-only frame never satisfies the V1 evidence requirement. Every
		// V1 frame is collected: a correct first payload must not conceal a
		// later conflicting one.
		if f.Kind == backendplugin.ServerFrameAccountingEvidence && f.Accounting != nil {
			if v1Idx == -1 {
				v1Idx = i
			}
			evidences = append(evidences, *f.Accounting)
		}
	}
	if usageIdx == -1 {
		if opts.DisableUsageRequirement {
			return pass(name)
		}
		return fail(name, "missing usage event", "accounting")
	}
	if v1Idx == -1 {
		return fail(name, "missing V1 accounting sideband before usage delta", "accounting")
	}
	if v1Idx > usageIdx {
		return fail(name, "accounting sideband must precede the usage delta", "accounting")
	}
	for _, evidence := range evidences {
		if err := backendplugin.ValidateAccountingEvidence(evidence); err != nil {
			return fail(name, err.Error(), "accounting")
		}
		if !accountingCountersMatchUsage(evidence, folded) {
			return fail(name, "accounting sideband counters do not match the folded usage deltas", "accounting")
		}
	}
	return pass(name)
}

// caseAccountingEvidenceUnnegotiated proves a service emits no accounting
// sideband when the host did not negotiate it, regardless of whether the
// service advertises the feature.
func caseAccountingEvidenceUnnegotiated(ctx context.Context, svc backendplugin.Service, opts Options) Result {
	const name = "accounting.evidence_unnegotiated"
	desc, err := svc.Describe(ctx)
	if err != nil {
		return fail(name, err.Error(), "accounting")
	}
	if err := desc.Validate(); err != nil {
		return fail(name, err.Error(), "accounting")
	}
	neg, negotiable := negotiationWithoutAccountingEvidence(desc)
	if !negotiable {
		// The plugin requires an accounting-evidence feature (or its minor)
		// that a host without accounting negotiation cannot satisfy, so
		// honest negotiation is incompatible and Configure must not run:
		// no sideband can be emitted on an unconfigured instance.
		return pass(name)
	}
	inst, _, err := configureWithNegotiation(ctx, svc, "c-acct-unneg", opts, desc, neg)
	if err != nil {
		return fail(name, err.Error(), "accounting")
	}
	defer func() { _ = inst.Close(ctx) }()
	inv := sampleInvocation(opts.SampleModel)
	frames, err := runExecute(ctx, inst, backendplugin.ClientFrame{
		Kind: backendplugin.ClientFrameStart, InstanceID: "c-acct-unneg", Invocation: &inv,
	})
	if err != nil {
		return fail(name, err.Error(), "accounting")
	}
	if err := validateServerStream(frames); err != nil {
		return fail(name, err.Error(), "accounting")
	}
	for _, f := range frames {
		if f.Kind == backendplugin.ServerFrameAccountingEvidence && (f.Accounting != nil || f.AccountingV2 != nil) {
			return fail(name, "accounting sideband emitted without negotiation", "accounting")
		}
	}
	return pass(name)
}

func advertisedAccountingEvidence(desc backendplugin.PluginDescriptor) bool {
	if desc.ProtocolMinor < backendplugin.ProtocolMinorAccountingEvidence {
		return false
	}
	for _, feature := range desc.Features {
		if feature.Name == backendplugin.FeatureAccountingEvidence {
			return true
		}
	}
	return false
}

// foldUsageEvidence folds one usage delta into the accumulated usage:
// an additive counter reported by any delta is present in the fold with
// the sum of the reported values. Absent counters contribute nothing.
// TotalTokens follows aipapi.Collected's merge semantics instead: the
// latest nonzero reported total replaces the folded total (totals are
// snapshots, not increments), while an explicit zero does not erase it.
func foldUsageEvidence(folded *backendplugin.UsageEvidence, usage backendplugin.UsageEvidence) {
	add := func(dst **int64, dstPresent *bool, src *int64, srcPresent bool) {
		if !srcPresent {
			return
		}
		*dstPresent = true
		if *dst == nil {
			*dst = new(int64)
		}
		if src != nil {
			**dst += *src
		}
	}
	add(&folded.InputTokens, &folded.Presence.InputTokens, usage.InputTokens, usage.Presence.InputTokens)
	add(&folded.OutputTokens, &folded.Presence.OutputTokens, usage.OutputTokens, usage.Presence.OutputTokens)
	add(&folded.CacheReadTokens, &folded.Presence.CacheReadTokens, usage.CacheReadTokens, usage.Presence.CacheReadTokens)
	add(&folded.CacheWriteTokens, &folded.Presence.CacheWriteTokens, usage.CacheWriteTokens, usage.Presence.CacheWriteTokens)
	add(&folded.ReasoningTokens, &folded.Presence.ReasoningTokens, usage.ReasoningTokens, usage.Presence.ReasoningTokens)
	if usage.Presence.TotalTokens {
		folded.Presence.TotalTokens = true
		if folded.TotalTokens == nil {
			folded.TotalTokens = new(int64)
		}
		if usage.TotalTokens != nil && *usage.TotalTokens != 0 {
			*folded.TotalTokens = *usage.TotalTokens
		}
	}
}

func accountingCountersMatchUsage(evidence backendplugin.AccountingEvidence, usage backendplugin.UsageEvidence) bool {
	pairs := []struct {
		evidencePresent bool
		usagePresent    bool
		value           *int64
		usage           *int64
	}{
		{evidence.Presence.InputTokens, usage.Presence.InputTokens, evidence.InputTokens, usage.InputTokens},
		{evidence.Presence.OutputTokens, usage.Presence.OutputTokens, evidence.OutputTokens, usage.OutputTokens},
		{evidence.Presence.CacheReadTokens, usage.Presence.CacheReadTokens, evidence.CacheReadTokens, usage.CacheReadTokens},
		{evidence.Presence.CacheWriteTokens, usage.Presence.CacheWriteTokens, evidence.CacheWriteTokens, usage.CacheWriteTokens},
		{evidence.Presence.ReasoningTokens, usage.Presence.ReasoningTokens, evidence.ReasoningTokens, usage.ReasoningTokens},
		{evidence.Presence.TotalTokens, usage.Presence.TotalTokens, evidence.TotalTokens, usage.TotalTokens},
	}
	for _, pair := range pairs {
		if pair.evidencePresent != pair.usagePresent {
			return false
		}
		if !pair.evidencePresent {
			continue
		}
		if pair.value == nil || pair.usage == nil || *pair.value != *pair.usage {
			return false
		}
	}
	return true
}

func isAccountingFeature(name string) bool {
	switch name {
	case backendplugin.FeatureAccountingEvidence, backendplugin.FeatureAccountingEvidenceV2, backendplugin.FeatureHostBoundEconomicEvidenceV2:
		return true
	default:
		return false
	}
}

// negotiationWithoutAccountingEvidence negotiates as a host that does not
// offer any accounting-evidence feature. It reports false when honest
// negotiation fails (the plugin marks an accounting feature required, or
// requires a minor this host cannot meet); callers must not fabricate a
// compatible negotiation in that case, because Compatible means required
// features are mutual. The second result lets the caller treat the case as
// not applicable instead of configuring the service with a forged outcome.
func negotiationWithoutAccountingEvidence(desc backendplugin.PluginDescriptor) (backendplugin.Negotiation, bool) {
	hostFeatures := make([]backendplugin.Feature, 0, len(desc.Features))
	for _, feature := range desc.Features {
		if !isAccountingFeature(feature.Name) {
			hostFeatures = append(hostFeatures, feature)
		}
	}
	host := backendplugin.ProtocolOffer{Major: desc.ProtocolMajor, Minor: desc.ProtocolMinor, DisableTransportRetries: true, Features: hostFeatures}
	plugin := backendplugin.ProtocolOffer{Major: desc.ProtocolMajor, Minor: desc.ProtocolMinor, DisableTransportRetries: true, Features: desc.Features}
	neg, err := backendplugin.Negotiate(host, plugin)
	if err != nil {
		return neg, false
	}
	return neg, true
}
