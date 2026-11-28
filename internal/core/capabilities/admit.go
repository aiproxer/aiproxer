package capabilities

import (
	"context"
	"maps"
	"slices"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// CandidateFacts carries resolved backend facts used for pre-network candidate admission.
type CandidateFacts struct {
	Caps                        aipapi.BackendCaps
	TransportCaps               aipapi.BackendTransportCaps
	ReplaySupport               aipapi.ReasoningReplaySupport
	DialectSupport              aipapi.DialectSupport
	ProjectionTarget            aipapi.LegacyProjectionTarget
	FrozenRequirements          *aipapi.ProtocolRequirements
	IgnoreOptionalClientTools   bool
	BaselineOptionalClientTools bool
	// AttemptPolicy gates the per-attempt log_skip strip of
	// unrepresentable client-sent reasoning. Empty stays hard (reject).
	AttemptPolicy         aipapi.AttemptPolicy
	ProtocolCompatibility config.ProtocolCompatibility
	// StrictCacheControl refuses candidates that cannot represent the client
	// automatic cache directive. The zero value keeps the default serve policy
	// for this semantic alone: an attempt-local, classified downgrade.
	StrictCacheControl bool
	// OrderedCacheAnchorsUnresolved marks a carrier that no longer names its
	// original canonical content after a transform or hook. It is an
	// attempt-local loss, not a client layout error, and is handled by the
	// same serve-downgrade / strict-exclusion policy as an incapable candidate.
	OrderedCacheAnchorsUnresolved bool
}

// AdmitCandidate evaluates one candidate against call requirements before upstream work.
// Automatic top-level control and ordered block breakpoints are independent
// semantics: either one may be downgraded or strictly excluded without
// touching the other.
func AdmitCandidate(ctx context.Context, call aipapi.Call, inv aipapi.Invocation, cand routing.AttemptCandidate, facts CandidateFacts) aipapi.CandidateAdmissionResult {
	_ = ctx
	_ = cand
	in := candidateAdmissionInput(call, inv, facts)
	projectedCustom := admitCustomToolProjection(&in, facts.ProtocolCompatibility)
	droppedTools := facts.IgnoreOptionalClientTools && waiveOptionalClientTools(&in, facts.BaselineOptionalClientTools)
	_, autoPresent, err := call.AutomaticCacheControl()
	if err != nil {
		return aipapi.CandidateAdmissionResult{Kind: aipapi.NegotiationReject, ProjectionError: err}
	}
	_, orderedPresent, err := call.OrderedCacheBreakpoints()
	if err != nil {
		return aipapi.CandidateAdmissionResult{Kind: aipapi.NegotiationReject, ProjectionError: err}
	}
	orderedRequired := orderedPresent || facts.OrderedCacheAnchorsUnresolved
	if orderedPresent && !facts.OrderedCacheAnchorsUnresolved {
		if err := aipapi.ValidateOrderedCacheBreakpoints(call); err != nil {
			return aipapi.CandidateAdmissionResult{Kind: aipapi.NegotiationReject, ProjectionError: err}
		}
	}
	autoSupported := !autoPresent || aipapi.SupportsAutomaticCacheControl(facts.Caps, facts.DialectSupport)
	orderedSupported := !orderedRequired ||
		(!facts.OrderedCacheAnchorsUnresolved &&
			aipapi.SupportsOrderedCacheBreakpoints(facts.Caps, facts.DialectSupport) &&
			aipapi.ResolveOrderedCacheBreakpoints(call) == nil)
	if autoSupported && orderedSupported {
		return withToolDowngrades(aipapi.AdmitCandidate(in), droppedTools, projectedCustom)
	}
	if facts.StrictCacheControl {
		out := aipapi.CandidateAdmissionResult{
			Kind:      aipapi.NegotiationReject,
			Transport: aipapi.NegotiateTransport(inv, in.TransportCaps, in.TransportPolicy),
		}
		if out.Transport.Kind != aipapi.NegotiationReject {
			var missing []aipapi.Capability
			if !autoSupported {
				missing = append(missing, aipapi.CapabilityAutomaticCacheControl)
			}
			if !orderedSupported {
				missing = append(missing, aipapi.CapabilityOrderedCacheBreakpoints)
			}
			out.Capability = aipapi.NegotiationResult{Kind: aipapi.NegotiationReject, Missing: missing}
		}
		return out
	}
	return withToolDowngrades(downgradeCacheSemantics(in, !autoSupported, !orderedSupported), droppedTools, projectedCustom)
}

func candidateAdmissionInput(call aipapi.Call, inv aipapi.Invocation, facts CandidateFacts) aipapi.CandidateAdmissionInput {
	target := facts.ProjectionTarget
	target.Caps = facts.Caps
	target.ReplaySupport = facts.ReplaySupport
	return aipapi.CandidateAdmissionInput{
		Call:               call,
		Invocation:         inv,
		BackendCaps:        facts.Caps,
		TransportCaps:      facts.TransportCaps,
		TransportPolicy:    aipapi.TransportFallbackCompatibility,
		ReplaySupport:      facts.ReplaySupport,
		DialectSupport:     facts.DialectSupport,
		ProjectionTarget:   target,
		FrozenRequirements: facts.FrozenRequirements,
		AttemptPolicy:      facts.AttemptPolicy,
	}
}

func downgradeCacheSemantics(in aipapi.CandidateAdmissionInput, dropAutomatic, dropOrdered bool) aipapi.CandidateAdmissionResult {
	in.Call.SemanticExtensions = slices.Clone(in.Call.SemanticExtensions)
	if dropAutomatic {
		aipapi.StripAutomaticCacheControl(&in.Call)
	}
	if dropOrdered {
		aipapi.StripOrderedCacheBreakpoints(&in.Call)
	}
	if in.FrozenRequirements != nil {
		waived := *in.FrozenRequirements
		if dropAutomatic {
			waived = aipapi.WithoutAutomaticCacheControl(waived)
		}
		if dropOrdered {
			waived = aipapi.WithoutOrderedCacheBreakpoints(waived)
		}
		in.FrozenRequirements = &waived
	}
	res := aipapi.AdmitCandidate(in)
	if res.Kind == aipapi.NegotiationReject {
		return res
	}
	res.Kind = aipapi.NegotiationDowngrade
	res.Capability.Kind = aipapi.NegotiationDowngrade
	if dropAutomatic && !slices.Contains(res.Capability.Downgraded, aipapi.CapabilityAutomaticCacheControl) {
		res.Capability.Downgraded = append(res.Capability.Downgraded, aipapi.CapabilityAutomaticCacheControl)
	}
	if dropOrdered && !slices.Contains(res.Capability.Downgraded, aipapi.CapabilityOrderedCacheBreakpoints) {
		res.Capability.Downgraded = append(res.Capability.Downgraded, aipapi.CapabilityOrderedCacheBreakpoints)
	}
	return res
}

// FailoverRequirementSet retains the complete requirement set that every failover candidate must satisfy.
type FailoverRequirementSet struct {
	Required            aipapi.ProtocolRequirements
	OptionalClientTools bool
}

// NewFailoverRequirementSet derives the requirement set from the baseline call.
func NewFailoverRequirementSet(call aipapi.Call) FailoverRequirementSet {
	return FailoverRequirementSet{
		Required:            aipapi.DeriveProtocolRequirements(call),
		OptionalClientTools: len(call.Tools) > 0 && canOmitClientTools(call),
	}
}

// NewFailoverRequirementSetFromRequirements constructs a FailoverRequirementSet directly
// from static metadata ProtocolRequirements without requiring a aipapi.Call (Requirements 7, 8, 19).
func NewFailoverRequirementSetFromRequirements(req aipapi.ProtocolRequirements) FailoverRequirementSet {
	return FailoverRequirementSet{Required: req}
}

// CandidateMatchesFailoverRequirements reports whether candidate support satisfies the baseline requirement set.
func (f FailoverRequirementSet) CandidateMatchesFailoverRequirements(supported aipapi.ProtocolRequirements, replay aipapi.ReasoningReplaySupport) bool {
	res := aipapi.MatchRequirements(f.Required, supported, replay)
	return res.Kind != aipapi.NegotiationReject
}

func admitCustomToolProjection(in *aipapi.CandidateAdmissionInput, policy config.ProtocolCompatibility) bool {
	if policy.RejectsLoss() {
		return false
	}
	if _, native := in.BackendCaps[aipapi.CapabilityCustomTools]; native {
		return false
	}
	if _, projected := in.BackendCaps[aipapi.CapabilityCustomToolProjection]; !projected {
		return false
	}
	required := in.FrozenRequirements != nil && slices.Contains(in.FrozenRequirements.Capabilities, aipapi.CapabilityCustomTools)
	if !required && !slices.Contains(aipapi.RequiredCapabilities(in.Call), aipapi.CapabilityCustomTools) {
		return false
	}
	in.BackendCaps = maps.Clone(in.BackendCaps)
	in.BackendCaps[aipapi.CapabilityCustomTools] = struct{}{}
	return true
}

func withToolDowngrades(res aipapi.CandidateAdmissionResult, optional, custom bool) aipapi.CandidateAdmissionResult {
	res = withOptionalClientToolsDowngrade(res, optional)
	if custom && res.Kind != aipapi.NegotiationReject {
		res.Kind = aipapi.NegotiationDowngrade
		res.Capability.Kind = aipapi.NegotiationDowngrade
		res.Capability.Downgraded = append(res.Capability.Downgraded, aipapi.CapabilityCustomTools)
	}
	return res
}
