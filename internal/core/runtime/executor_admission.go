package runtime

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/affinity"
	"github.com/aiproxer/aiproxer/internal/core/capabilities"
	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/modelcatalog"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type candidateAdmissionOutcome struct {
	admitRes      aipapi.CandidateAdmissionResult
	facts         modelcatalog.EffectiveFacts
	transportMode aipapi.TransportMode
	// The post-hook recheck must not report the automatic cache downgrade twice.
	automaticCacheReported bool
	generationControls     generationControlProjection
}

type candidateSupportResolver interface {
	DescribeSupport(context.Context, routing.AttemptCandidate, aipapi.Call) execbackend.SupportObservation
}

func (e *Executor) observeCandidateSupport(ctx context.Context, be execbackend.Backend, attempt aipapi.Call, wire routing.AttemptCandidate) (support execbackend.SupportObservation, legacyCapsOnly bool) {
	var resolver capabilities.Resolver
	if e != nil {
		resolver = e.CapsResolver
	}
	switch resolver := resolver.(type) {
	case candidateSupportResolver:
		return resolver.DescribeSupport(ctx, wire, attempt), false
	case nil:
		return execbackend.EffectiveSupport(ctx, be, attempt, wire), false
	default:
		// A caps-only injection shadows backend caps, even when it returns nil.
		return execbackend.SupportObservation{Caps: resolver.DescribeCandidate(ctx, wire, attempt)}, true
	}
}

func (e *Executor) evaluateCandidateAdmission(
	ctx context.Context,
	traceID string,
	attempt aipapi.Call,
	c routing.AttemptCandidate,
	be execbackend.Backend,
	failoverReq capabilities.FailoverRequirementSet,
	orderedCacheUnresolved bool,
) candidateAdmissionOutcome {
	wire := routing.BackendFacingCandidate(c)
	support, legacyCapsOnly := e.observeCandidateSupport(ctx, be, attempt, wire)
	facts := e.effectiveFactsWithCaps(ctx, attempt, c, support.Caps)
	if constraint, ok := routing.ContinuationConstraintFromContext(ctx); ok {
		if err := routing.CheckContinuationCandidate(constraint, c); err != nil {
			return candidateAdmissionOutcome{
				admitRes: aipapi.CandidateAdmissionResult{Kind: aipapi.NegotiationReject, ProjectionError: err},
				facts:    facts,
			}
		}
	}
	if legacyCapsOnly {
		support.Replay = execbackend.EffectiveReplaySupport(ctx, be, attempt, wire)
	}
	generationControls, projectionErr := projectGenerationControls(ctx, attempt, be, wire)
	if _, supportsEffort := facts.EffectiveCaps[aipapi.CapabilityReasoning]; !supportsEffort {
		generationControls.effort = ""
		generationControls.effortExact = false
	}
	if projectionErr == nil && e.ProtocolCompatibility.RejectsLoss() {
		projectionErr = generationControls.reject()
	}
	if projectionErr != nil {
		return candidateAdmissionOutcome{
			admitRes: aipapi.CandidateAdmissionResult{Kind: aipapi.NegotiationReject, ProjectionError: projectionErr},
			facts:    facts,
		}
	}
	generationControls.applyToCall(&attempt)
	transportCaps := e.transportCapsForAttempt(ctx, be, attempt, c)
	if legacyCapsOnly {
		support.Dialect = execbackend.EffectiveDialectSupport(ctx, be, attempt, wire)
	}
	replay, dialect := support.Replay, support.Dialect
	target := aipapi.LegacyProjectionTargetFromCaps(facts.EffectiveCaps, replay)
	target.SupportedExtensions = append([]aipapi.ExtensionRequirement(nil), dialect.ExtensionTypes...)
	frozen := failoverReq.Required
	admitRes := capabilities.AdmitCandidate(ctx, attempt, attempt.Invocation, c, capabilities.CandidateFacts{
		Caps:                          facts.EffectiveCaps,
		TransportCaps:                 transportCaps,
		ReplaySupport:                 replay,
		DialectSupport:                dialect,
		ProjectionTarget:              target,
		FrozenRequirements:            &frozen,
		IgnoreOptionalClientTools:     be.IgnoreOptionalClientTools,
		BaselineOptionalClientTools:   failoverReq.OptionalClientTools,
		AttemptPolicy:                 e.attemptPolicy(),
		ProtocolCompatibility:         e.ProtocolCompatibility,
		StrictCacheControl:            capabilities.StrictCacheControl(ctx),
		OrderedCacheAnchorsUnresolved: orderedCacheUnresolved,
	})
	mode := admitRes.Transport.Selected
	if mode == "" {
		mode = admitRes.Transport.Mode
	}
	return candidateAdmissionOutcome{
		admitRes:               admitRes,
		facts:                  facts,
		transportMode:          mode,
		automaticCacheReported: hasAutomaticCacheDowngrade(admitRes.Capability),
		generationControls:     generationControls,
	}
}

// stripUnresolvableOrderedCache removes a carrier whose anchors no longer name
// the same canonical content after a transform or hook. The caller must treat
// this attempt as lacking ordered support: serve downgrades once, strict
// excludes the candidate before preflight, count, or send.
func stripUnresolvableOrderedCache(baseline aipapi.Call, attempt *aipapi.Call) bool {
	if attempt == nil {
		return false
	}
	_, present, err := attempt.OrderedCacheBreakpoints()
	if err != nil || !present || aipapi.ResolveOrderedCacheBreakpointsAfterMutation(baseline, *attempt) == nil {
		return false
	}
	return aipapi.StripOrderedCacheBreakpoints(attempt)
}

func hasAutomaticCacheDowngrade(res aipapi.NegotiationResult) bool {
	return res.Kind == aipapi.NegotiationDowngrade && slices.Contains(res.Downgraded, aipapi.CapabilityAutomaticCacheControl)
}

func hasOrderedCacheDowngrade(res aipapi.NegotiationResult) bool {
	return res.Kind == aipapi.NegotiationDowngrade && slices.Contains(res.Downgraded, aipapi.CapabilityOrderedCacheBreakpoints)
}

type candidateFieldLoss struct {
	orderedCacheBreakpoints bool
	optionalClientTools     []aipapi.ToolDef
	customTools             bool
}

func applyCandidateDowngrades(attempt *aipapi.Call, res aipapi.NegotiationResult, orderedUnresolved bool) candidateFieldLoss {
	loss := candidateFieldLoss{customTools: slices.Contains(res.Downgraded, aipapi.CapabilityCustomTools)}
	if hasOrderedCacheDowngrade(res) {
		loss.orderedCacheBreakpoints = orderedUnresolved || aipapi.StripOrderedCacheBreakpoints(attempt)
	}
	aipapi.ApplyNegotiatedDowngrades(attempt, res)
	tools := attempt.Tools
	if capabilities.StripOptionalClientTools(attempt, res) {
		loss.optionalClientTools = tools
	}
	return loss
}

func (e *Executor) noteCandidateProtocolDegradation(ctx context.Context, traceID string, c routing.AttemptCandidate, phase string, degradation diag.ProtocolDegradation) {
	logger := diag.LoggerOrDefault(e.Log).With(
		slog.String("call_id", traceID),
		slog.String("decision", "downgrade"),
		slog.String("candidate_key", c.Key),
		slog.String("backend", strings.TrimSpace(c.Primary.Backend)),
		slog.String("phase", phase),
	)
	diag.ReportProtocolDegradation(ctx, logger, e, degradation)
}

type candidateFieldLossReport struct {
	orderedCachePhase  string
	optionalToolsPhase string
	customToolsPhase   string
	customGrammar      bool
}

func deriveCandidateFieldLossReport(wireCall aipapi.Call, initial, postHook candidateFieldLoss) candidateFieldLossReport {
	var report candidateFieldLossReport
	if initial.orderedCacheBreakpoints || postHook.orderedCacheBreakpoints {
		if _, present, err := wireCall.OrderedCacheBreakpoints(); !present && err == nil {
			report.orderedCachePhase = fieldLossPhase(initial.orderedCacheBreakpoints)
		}
	}
	if (initial.customTools || postHook.customTools) && slices.Contains(aipapi.RequiredCapabilities(wireCall), aipapi.CapabilityCustomTools) {
		report.customToolsPhase = fieldLossPhase(initial.customTools)
		for _, tool := range wireCall.Tools {
			if tool.Custom != nil && tool.Custom.Type == "grammar" {
				report.customGrammar = true
				break
			}
		}
	}
	initialToolLoss := lostClientTool(initial.optionalClientTools, wireCall.Tools)
	if initialToolLoss || lostClientTool(postHook.optionalClientTools, wireCall.Tools) {
		report.optionalToolsPhase = fieldLossPhase(initialToolLoss)
	}
	return report
}

func (e *Executor) reportCandidateFieldLoss(ctx context.Context, traceID string, c routing.AttemptCandidate, report candidateFieldLossReport) {
	if report.orderedCachePhase != "" {
		e.noteCandidateProtocolDegradation(ctx, traceID, c, report.orderedCachePhase, diag.DegradedAnthropicOrderedCacheBreakpoints)
	}
	if report.customToolsPhase != "" {
		e.noteCandidateProtocolDegradation(ctx, traceID, c, report.customToolsPhase, diag.DegradedResponsesCustomToolProjection)
		if report.customGrammar {
			e.noteCandidateProtocolDegradation(ctx, traceID, c, report.customToolsPhase, diag.DegradedResponsesCustomToolGrammar)
		}
	}
	if report.optionalToolsPhase != "" {
		e.noteCandidateProtocolDegradation(ctx, traceID, c, report.optionalToolsPhase, diag.DegradedOptionalClientTools)
	}
}

func lostClientTool(stripped, kept []aipapi.ToolDef) bool {
	if len(stripped) == 0 {
		return false
	}
	if len(stripped) > len(kept) {
		return true
	}
	type declaration struct {
		name, description, schema string
	}
	identity := func(tool aipapi.ToolDef) declaration {
		canonical, err := conversationprojection.CanonicalJSON(tool.Parameters)
		if err != nil {
			canonical = tool.Parameters
		}
		return declaration{tool.Name, tool.Description, string(canonical)}
	}
	available := make(map[declaration]int, len(kept))
	for _, tool := range kept {
		available[identity(tool)]++
	}
	for _, tool := range stripped {
		definition := identity(tool)
		if available[definition] == 0 {
			return true
		}
		available[definition]--
	}
	return false
}

func fieldLossPhase(initial bool) string {
	if initial {
		return "initial_admission"
	}
	return "post_request_hooks"
}

// restoreOrderedCacheBreakpointsFromBaseline makes the client's ordered
// carrier the sole authority for this semantic at re-admission points. An
// initial strip or a hook-added carrier cannot become final policy.
func restoreOrderedCacheBreakpointsFromBaseline(baseline aipapi.Call, attempt *aipapi.Call) {
	if attempt == nil {
		return
	}
	_, present, err := baseline.OrderedCacheBreakpoints()
	if err != nil || !present {
		aipapi.StripOrderedCacheBreakpoints(attempt)
		return
	}
	want := aipapi.OrderedCacheBreakpointRequirement()
	var carrier aipapi.SemanticExtension
	found := false
	for _, ext := range baseline.SemanticExtensions {
		if ext.Namespace != want.Namespace || ext.Type != want.Type || ext.Implementor != want.Implementor {
			continue
		}
		carrier = ext
		carrier.Data = append(jsoncodec.RawMessage(nil), ext.Data...)
		found = true
		break
	}
	if !found {
		aipapi.StripOrderedCacheBreakpoints(attempt)
		return
	}
	idx := orderedCacheCarrierIndex(*attempt, carrier)
	aipapi.StripOrderedCacheBreakpoints(attempt)
	if idx < 0 || idx > len(attempt.SemanticExtensions) {
		idx = len(attempt.SemanticExtensions)
	}
	attempt.SemanticExtensions = append(attempt.SemanticExtensions, aipapi.SemanticExtension{})
	copy(attempt.SemanticExtensions[idx+1:], attempt.SemanticExtensions[idx:])
	attempt.SemanticExtensions[idx] = carrier
}

func orderedCacheCarrierIndex(call aipapi.Call, carrier aipapi.SemanticExtension) int {
	want := aipapi.OrderedCacheBreakpointRequirement()
	for i, ext := range call.SemanticExtensions {
		if ext.Namespace == want.Namespace && ext.Type == want.Type && ext.Implementor == want.Implementor && ext.Direction == carrier.Direction {
			return i
		}
	}
	return -1
}

// restoreAutomaticCacheControlFromBaseline makes the original client directive
// the sole authority for this semantic at the post-hook admission point. An
// initial strip or a hook-added directive cannot become final policy; unrelated
// semantic extensions are left untouched.
func restoreAutomaticCacheControlFromBaseline(baseline aipapi.Call, attempt *aipapi.Call) {
	if attempt == nil {
		return
	}
	ttl, ok, err := baseline.AutomaticCacheControl()
	if err != nil || !ok {
		aipapi.StripAutomaticCacheControl(attempt)
		return
	}
	ext, err := aipapi.NewAutomaticCacheControl(ttl)
	if err != nil {
		return
	}
	idx := automaticCacheCarrierIndex(*attempt, ext)
	aipapi.StripAutomaticCacheControl(attempt)
	if idx < 0 || idx > len(attempt.SemanticExtensions) {
		idx = len(attempt.SemanticExtensions)
	}
	attempt.SemanticExtensions = append(attempt.SemanticExtensions, aipapi.SemanticExtension{})
	copy(attempt.SemanticExtensions[idx+1:], attempt.SemanticExtensions[idx:])
	attempt.SemanticExtensions[idx] = ext
}

func automaticCacheCarrierIndex(call aipapi.Call, carrier aipapi.SemanticExtension) int {
	for i, ext := range call.SemanticExtensions {
		if ext.Namespace == carrier.Namespace && ext.Type == carrier.Type &&
			ext.Implementor == carrier.Implementor && ext.Direction == carrier.Direction {
			return i
		}
	}
	return -1
}

func (e *Executor) noteCandidateAdmissionReject(
	ctx context.Context,
	traceID string,
	affinityKey affinity.Key,
	affinitySet bool,
	c routing.AttemptCandidate,
	stickyBackendID string,
	stickyBinding bool,
	out candidateAdmissionOutcome,
	phase string,
	failures *candidateFailureHistory,
) {
	reason := "admission_reject"
	if out.admitRes.Transport.Kind == aipapi.NegotiationReject {
		reason = "transport_reject"
		e.recordTransportNegotiation(out.admitRes.Transport.Operation, out.admitRes.Transport.Mode, "reject")
		if failures != nil {
			failures.TransportReject = out.admitRes.Transport
		}
	} else if out.admitRes.Capability.Kind == aipapi.NegotiationReject {
		reason = "capability_reject"
		if failures != nil {
			failures.CapabilityReject = out.admitRes.Capability
		}
	} else if out.admitRes.Requirements.Kind == aipapi.NegotiationReject {
		reason = "requirements_reject"
		failures.noteAdmissionError(out.admitRes.Requirements.Err())
	} else if out.admitRes.ProjectionError != nil {
		reason = "projection_reject"
		failures.noteAdmissionError(out.admitRes.ProjectionError)
	}
	if stickyBinding && c.Primary.Backend == stickyBackendID {
		e.clearAffinityBinding(ctx, traceID, affinityKey, affinitySet, reason)
	}
	diag.LogDecision(
		ctx, e.Log, reason, diag.AttrOpts{CallID: traceID},
		slog.String("decision", "exclude_candidate"),
		slog.String("candidate_key", c.Key),
		slog.String("backend", c.Primary.Backend),
		slog.String("phase", phase),
	)
	cat := catalogRouteTraceIfEnabled(e, out.facts, out.admitRes.Capability, nil, false)
	e.notePlanCandidate(ctx, traceID, c.Key, cat)
	if failures != nil {
		failures.TransformExcludes.noteOther()
	}
}

// attemptPolicy resolves the per-attempt policy for unrepresentable
// client-sent reasoning. Empty resolves to the standard-distribution default
// (log_skip); explicit reject keeps today's hard refusal. Unknown values fail
// closed to reject (config validation rejects them at load).
func (e *Executor) attemptPolicy() aipapi.AttemptPolicy {
	if e == nil {
		return aipapi.DefaultAttemptPolicy
	}
	switch aipapi.AttemptPolicy(strings.TrimSpace(strings.ToLower(string(e.AttemptPolicy)))) {
	case aipapi.AttemptLogSkip, "":
		return aipapi.AttemptLogSkip
	case aipapi.AttemptReject:
		return aipapi.AttemptReject
	default:
		return aipapi.AttemptReject
	}
}

// stripDowngradedReasoningReplay removes unrepresentable client-sent reasoning
// from the per-attempt clone after a reasoning_replay downgrade and records
// one skip per stripped attempt. It never touches the shared call: callers
// pass the attempt clone. A second call on an already-stripped attempt is a
// no-op and records nothing, so restored and client-sent reasoning share one
// accounting entry per attempt.
func (e *Executor) stripDowngradedReasoningReplay(ctx context.Context, traceID string, attempt *aipapi.Call, c routing.AttemptCandidate, res aipapi.NegotiationResult) {
	if res.Kind != aipapi.NegotiationDowngrade || !slices.Contains(res.Downgraded, aipapi.CapabilityReasoningReplay) {
		return
	}
	if !aipapi.StripReasoningForAttempt(attempt) {
		return
	}
	e.noteReasoningReplaySkip(ctx, traceID, c, e.attemptPolicy())
}

// noteReasoningReplaySkip records one bounded skip observation plus one
// content-safe decision entry per stripped attempt. Only the candidate key,
// backend, and policy are logged: never reasoning bodies, opaque envelopes,
// signatures, or session partitions.
func (e *Executor) noteReasoningReplaySkip(ctx context.Context, traceID string, c routing.AttemptCandidate, policy aipapi.AttemptPolicy) {
	backend := strings.TrimSpace(c.Primary.Backend)
	e.recordReasoningReplaySkipped(backend)
	diag.LogDecision(
		ctx, e.Log, "reasoning_replay_skipped", diag.AttrOpts{CallID: traceID},
		slog.String("candidate_key", c.Key),
		slog.String("backend", backend),
		slog.String("policy", string(policy)),
	)
}
