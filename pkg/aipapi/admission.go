package aipapi

import (
	"errors"
	"slices"
)

// CandidateAdmissionInput carries everything required to reject incompatible candidates before upstream work.
type CandidateAdmissionInput struct {
	Call              Call
	Invocation        Invocation
	BackendCaps       BackendCaps
	TransportCaps     BackendTransportCaps
	TransportPolicy   TransportFallbackPolicy
	ReplaySupport     ReasoningReplaySupport
	DialectSupport    DialectSupport
	ProjectionTarget  LegacyProjectionTarget
	RequireProjection bool
	// FrozenRequirements, when set, is the immutable baseline requirement set every
	// candidate must satisfy; transforms must not weaken it during failover. A
	// legacy-projected candidate keeps every frozen obligation except the item
	// dialect spelling of a reasoning obligation the baseline also states as a
	// reasoning dialect, which the projection re-expresses in that authority.
	FrozenRequirements *ProtocolRequirements
	// AttemptPolicy gates the per-attempt strip of unrepresentable
	// client-sent reasoning. Empty (or reject) preserves today's hard reject.
	// log_skip converts a reject caused solely by unrepresentable client-sent
	// reasoning into a downgrade; the executor strips the attempt clone and
	// records the decision. The legacy hard path is unchanged for callers
	// that leave this unset.
	AttemptPolicy AttemptPolicy
}

// CandidateAdmissionResult is the deterministic admission outcome for one candidate.
type CandidateAdmissionResult struct {
	Kind            NegotiationKind
	Capability      NegotiationResult
	Transport       TransportNegotiationResult
	Requirements    RequirementsMatchResult
	ProjectionError error
}

// AdmitCandidate evaluates operation/transport, semantic capability, exact dialect, and projector feasibility.
func AdmitCandidate(in CandidateAdmissionInput) CandidateAdmissionResult {
	out := CandidateAdmissionResult{}

	out.Transport = NegotiateTransport(in.Invocation, in.TransportCaps, in.TransportPolicy)
	if out.Transport.Kind == NegotiationReject {
		out.Kind = NegotiationReject
		return out
	}

	target := in.ProjectionTarget
	target.Caps = in.BackendCaps
	target.ReplaySupport = in.ReplaySupport

	var req ProtocolRequirements
	if in.FrozenRequirements != nil {
		frozen := admissionFrozenRequirements(in)
		current, curErr := DeriveCandidateRequirements(in.Call, in.BackendCaps, target)
		if curErr != nil {
			return restateCapabilityProjectionReject(in, curErr)
		}
		req = UnionProtocolRequirements(frozen, current)
		out.Capability = NegotiateWithAttemptPolicy(admissionCapabilityRequirements(in.Call, in.BackendCaps, target, req), in.BackendCaps, in.AttemptPolicy)
		if out.Capability.Kind == NegotiationReject {
			out.Kind = NegotiationReject
			return maybeDowngradeUnrepresentableReasoning(in, out)
		}
	} else {
		candReq, candErr := DeriveCandidateRequirements(in.Call, in.BackendCaps, target)
		if candErr != nil {
			return restateCapabilityProjectionReject(in, candErr)
		}
		out.Capability = NegotiateWithAttemptPolicy(admissionCapabilityRequirements(in.Call, in.BackendCaps, target, candReq), in.BackendCaps, in.AttemptPolicy)
		if out.Capability.Kind == NegotiationReject {
			out.Kind = NegotiationReject
			return maybeDowngradeUnrepresentableReasoning(in, out)
		}
		req = candReq
	}
	req.Capabilities = nil // semantic capabilities were evaluated above; requirements match dialects/extensions only.
	supported := ProtocolRequirements{Capabilities: capabilitySlice(in.BackendCaps)}
	supported.ItemDialects = append([]DialectRequirement(nil), in.DialectSupport.ItemDialects...)
	supported.ReasoningDialects = append([]DialectRequirement(nil), in.DialectSupport.ReasoningDialects...)
	supported.CompactionDialects = append([]DialectRequirement(nil), in.DialectSupport.CompactionDialects...)
	supported.ExtensionTypes = append([]ExtensionRequirement(nil), in.DialectSupport.ExtensionTypes...)
	out.Requirements = MatchRequirements(req, supported, in.ReplaySupport)
	if out.Requirements.Kind == NegotiationReject {
		out.Kind = NegotiationReject
		return maybeDowngradeUnrepresentableReasoning(in, out)
	}

	// Projection feasibility is already established by DeriveCandidateRequirements
	// above, which projects the call into the candidate view and returns the
	// projection error on failure. Re-running CheckProjectionFeasibility here
	// would repeat the full projection (per-item field formatting, content
	// conversion, and clones) once per candidate with a discarded result.

	if out.Capability.Kind == NegotiationDowngrade {
		out.Kind = NegotiationDowngrade
		return out
	}
	out.Kind = NegotiationLossless
	return out
}

// restateCapabilityProjectionReject preserves the capability-reject surface
// for content a legacy candidate cannot represent. Deriving candidate
// requirements projects item-authority calls into the candidate view first,
// so a missing refusal or reasoning-replay capability surfaces there as a
// projection error instead of the capability negotiation reject legacy calls
// produce for the same incapability. Restating those two reasons as the
// missing-capability reject keeps the client-visible verdict identical
// across authorities. Reasoning-replay restatements route through the
// log_skip downgrade so the existing strip semantics apply exactly as they
// do for legacy twins; refusal has no strip mechanism and stays a hard
// reject. Every other projection failure keeps its projection surface.
func restateCapabilityProjectionReject(in CandidateAdmissionInput, deriveErr error) CandidateAdmissionResult {
	var projErr *ProjectionError
	if !errors.As(deriveErr, &projErr) || projErr == nil {
		return CandidateAdmissionResult{Kind: NegotiationReject, ProjectionError: deriveErr}
	}
	var missing Capability
	switch projErr.Reason {
	case ProjectionReasonReasoningReplay:
		missing = CapabilityReasoningReplay
	case ProjectionReasonRefusal:
		missing = CapabilityAssistantRefusal
	default:
		return CandidateAdmissionResult{Kind: NegotiationReject, ProjectionError: deriveErr}
	}
	// Negotiate the full required set exactly as the legacy twin path
	// does, so mixed incapability (e.g. refusal plus reasoning replay)
	// reports the same Missing/Downgraded split regardless of which
	// projection failure surfaced first. A lossless negotiation here
	// means the capability exists but the dialect failed projection;
	// fall back to naming that single capability.
	target := in.ProjectionTarget
	target.Caps = in.BackendCaps
	target.ReplaySupport = in.ReplaySupport
	req := DeriveProtocolRequirements(in.Call)
	if in.FrozenRequirements != nil {
		req = UnionProtocolRequirements(admissionFrozenRequirements(in), req)
	}
	capsReq := admissionCapabilityRequirements(in.Call, in.BackendCaps, target, req)
	// RequiredCapabilities only counts top-level refusal forms; a native
	// in-array refusal part still fails legacy projection without the
	// capability (and the legacy twin counts it), so union it here.
	if !slices.Contains(capsReq, CapabilityAssistantRefusal) && callCarriesRefusalPart(in.Call) {
		capsReq = append(capsReq, CapabilityAssistantRefusal)
	}
	capRes := NegotiateWithAttemptPolicy(capsReq, in.BackendCaps, in.AttemptPolicy)
	if capRes.Kind == NegotiationLossless {
		capRes = NegotiationResult{Kind: NegotiationReject, Missing: []Capability{missing}}
	}
	// Order Missing/Downgraded as the normalized requirement set does
	// (the legacy twin negotiates from normalized, sorted capabilities).
	slices.Sort(capRes.Missing)
	slices.Sort(capRes.Downgraded)
	out := CandidateAdmissionResult{
		Kind:       NegotiationReject,
		Transport:  NegotiateTransport(in.Invocation, in.TransportCaps, in.TransportPolicy),
		Capability: capRes,
	}
	if missing == CapabilityReasoningReplay {
		return maybeDowngradeUnrepresentableReasoning(in, out)
	}
	return out
}

// callCarriesRefusalPart reports whether any normalized content part is
// a refusal, in any form (including native in-array parts).
func callCarriesRefusalPart(c Call) bool {
	for _, item := range NormalizedItems(c) {
		for _, cp := range item.Content {
			if cp.Kind == ContentPartRefusal {
				return true
			}
		}
	}
	return false
}

// Err returns the first hard reject error, if any.
func (r CandidateAdmissionResult) Err() error {
	if r.Kind != NegotiationReject {
		return nil
	}
	if r.ProjectionError != nil {
		return r.ProjectionError
	}
	if err := r.Requirements.Err(); err != nil {
		return err
	}
	if err := r.Transport.Err(); err != nil {
		return err
	}
	return r.Capability.Err()
}

// admissionFrozenRequirements returns the immutable baseline requirement set
// expressed in the candidate's authority. A candidate without ordered-item
// authority receives a projected legacy call, which re-derives each reasoning
// item's dialect as a reasoning obligation on the adapted trajectory. A frozen
// item dialect that the frozen baseline already states as that same reasoning
// obligation is one spelling of one requirement, not a second unmatchable set,
// so only that alias is waived. Every other frozen item dialect stays exact and
// still rejects: compaction, item_reference, and extension items have no legacy
// projection, including when only a superset baseline records them.
func admissionFrozenRequirements(in CandidateAdmissionInput) ProtocolRequirements {
	frozen := NormalizeProtocolRequirements(*in.FrozenRequirements)
	if !candidateRequiresLegacyProjection(in.Call, in.BackendCaps) {
		return frozen
	}
	frozen.ItemDialects = slices.DeleteFunc(frozen.ItemDialects, func(item DialectRequirement) bool {
		return slices.ContainsFunc(frozen.ReasoningDialects, func(reasoning DialectRequirement) bool {
			return reasoning.Kind == "reasoning" && reasoning.Dialect == item.Dialect && reasoning.Implementor == item.Implementor
		})
	})
	return frozen
}

// maybeDowngradeUnrepresentableReasoning converts a hard reject caused solely
// by unrepresentable client-sent reasoning into a single downgrade under the
// log_skip attempt policy. It replays admission on a scratch stripped clone
// (never the caller's call), waiving only the reasoning obligations removed
// by the strip, so unrelated frozen requirements remain exact.
// Anything the strip cannot fix stays rejected. Under reject (or unset) the
// input is returned unchanged: the legacy hard path is untouched.
func maybeDowngradeUnrepresentableReasoning(in CandidateAdmissionInput, rejected CandidateAdmissionResult) CandidateAdmissionResult {
	if !in.AttemptPolicy.allowsSkip() {
		return rejected
	}
	if rejected.Transport.Kind == NegotiationReject || rejected.ProjectionError != nil {
		return rejected
	}
	scratch := CloneCall(in.Call)
	if !StripReasoningForAttempt(&scratch) {
		return rejected
	}
	remaining := DeriveProtocolRequirements(scratch)
	if in.FrozenRequirements != nil {
		before := DeriveProtocolRequirements(in.Call)
		frozen := admissionFrozenRequirements(in)
		frozen.Capabilities = slices.DeleteFunc(frozen.Capabilities, func(c Capability) bool {
			return c == CapabilityReasoningReplay && !slices.Contains(remaining.Capabilities, c)
		})
		removed := func(d DialectRequirement) bool {
			return slices.Contains(before.ReasoningDialects, d) && !slices.Contains(remaining.ReasoningDialects, d)
		}
		frozen.ReasoningDialects = slices.DeleteFunc(frozen.ReasoningDialects, removed)
		frozen.ItemDialects = slices.DeleteFunc(frozen.ItemDialects, func(d DialectRequirement) bool {
			if !slices.Contains(before.ItemDialects, d) || slices.Contains(remaining.ItemDialects, d) {
				return false
			}
			return removed(DialectRequirement{Kind: "reasoning", Dialect: d.Dialect})
		})
		remaining = UnionProtocolRequirements(frozen, remaining)
	}
	recheck := AdmitCandidate(CandidateAdmissionInput{
		Call:               scratch,
		Invocation:         in.Invocation,
		BackendCaps:        in.BackendCaps,
		TransportCaps:      in.TransportCaps,
		TransportPolicy:    in.TransportPolicy,
		ReplaySupport:      in.ReplaySupport,
		DialectSupport:     in.DialectSupport,
		ProjectionTarget:   in.ProjectionTarget,
		RequireProjection:  in.RequireProjection,
		FrozenRequirements: &remaining,
	})
	if recheck.Kind == NegotiationReject || recheck.ProjectionError != nil {
		return rejected
	}
	downgraded := append([]Capability(nil), recheck.Capability.Downgraded...)
	hasReplay := slices.Contains(downgraded, CapabilityReasoningReplay)
	if !hasReplay {
		downgraded = append(downgraded, CapabilityReasoningReplay)
	}
	return CandidateAdmissionResult{
		Kind:            NegotiationDowngrade,
		Capability:      NegotiationResult{Kind: NegotiationDowngrade, Downgraded: downgraded},
		Transport:       recheck.Transport,
		Requirements:    recheck.Requirements,
		ProjectionError: nil,
	}
}

func capabilitySlice(caps BackendCaps) []Capability {
	if len(caps) == 0 {
		return nil
	}
	out := make([]Capability, 0, len(caps))
	for c := range caps {
		out = append(out, c)
	}
	return out
}
