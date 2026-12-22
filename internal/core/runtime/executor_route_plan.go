package runtime

import (
	"context"
	"errors"
	"fmt"

	"github.com/aiproxer/aiproxer/internal/core/affinity"
	"github.com/aiproxer/aiproxer/internal/core/capabilities"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type candidateFailureHistory struct {
	CapabilityReject aipapi.NegotiationResult
	TransportReject  aipapi.TransportNegotiationResult
	AdmissionErr     error
	// ContinuationRejection is an admission pin/native-lineage rejection.
	// It is reported as the terminal cause only when the route contained no
	// candidate matching the stored constraint and no more specific failure was
	// recorded; otherwise it must not mask the backend or request failure that
	// made the route fail.
	ContinuationRejection error
	ContinuationMatched   bool
	// SwallowedCapabilityReject is the last swallowed Open failure that
	// matches aipapi.ErrCapabilityReject. Unlike transient swallowed
	// failures, a capability mismatch names a request the candidate cannot
	// serve, so it is kept for the terminal error instead of being dropped
	// with the planning error.
	SwallowedCapabilityReject error
	// SwallowedUpstreamFailure is the last swallowed Open failure that names
	// an upstream fault rather than a routing verdict. A backend that opened
	// no stream is such a fault, so it is kept for the terminal error: an
	// exhausted route must report the real cause instead of a routing
	// exhaustion. It is the last verdict FinalError consults, so it never
	// masks a more specific reason the route failed.
	SwallowedUpstreamFailure error
	ContextLimit             bool
	TransformExcludes        *transformExcludeTracker
	ParallelFailure          error
	AffinityReset            string
	progress                 *recoveryController
}

func (h *candidateFailureHistory) noteAdmissionError(err error) {
	if h == nil || err == nil {
		return
	}
	if routing.IsContinuationRejection(err) {
		h.ContinuationRejection = err
		return
	}
	h.AdmissionErr = err
}

func (h *candidateFailureHistory) noteContinuationMatch(ctx context.Context, candidate routing.AttemptCandidate) {
	if h == nil {
		return
	}
	constraint, ok := routing.ContinuationConstraintFromContext(ctx)
	if !ok || routing.CheckContinuationCandidate(constraint, candidate) != nil {
		return
	}
	h.ContinuationMatched = true
}

func selectorMatchesSkippedCandidate(sel *routing.Selector, skipped func(routing.Primary) bool, constraint routing.ContinuationConstraint) bool {
	if sel == nil {
		return false
	}
	matches := func(p routing.Primary) bool {
		return skipped(p) &&
			routing.CheckContinuationCandidate(constraint, routing.AttemptCandidate{Primary: p, Key: p.String()}) == nil
	}
	for _, alt := range sel.Alternatives {
		switch {
		case alt.Primary != nil:
			if matches(*alt.Primary) {
				return true
			}
		case alt.Parallel != nil:
			for _, branch := range alt.Parallel.Branches {
				if matches(branch.Target) {
					return true
				}
			}
		case alt.Weighted != nil:
			for _, branch := range alt.Weighted.Branches {
				if branch.Parallel != nil {
					for _, leg := range branch.Parallel.Branches {
						if matches(leg.Target) {
							return true
						}
					}
					continue
				}
				if matches(branch.Target) {
					return true
				}
			}
		}
	}
	return false
}

func (h *candidateFailureHistory) FinalError(base error) error {
	if h == nil {
		return base
	}
	transformErr := h.TransformExcludes.allExcludedError()
	if h.SwallowedUpstreamFailure != nil && errors.Is(transformErr, aipapi.ErrPolicyDenied) {
		transformErr = nil
	}
	switch {
	case h.TransportReject.Kind == aipapi.NegotiationReject:
		return h.TransportReject.Err()
	case h.AdmissionErr != nil:
		return h.AdmissionErr
	case h.CapabilityReject.Kind == aipapi.NegotiationReject:
		return h.CapabilityReject.Err()
	case h.SwallowedCapabilityReject != nil:
		// A tried candidate's capability verdict outranks the request-shape
		// verdicts below: context limits and transform exclusions describe
		// the request, while this names a backend that refused it. It stays
		// below the admission-time verdicts above so no previously
		// recognized outcome changes when both are recorded.
		return h.SwallowedCapabilityReject
	case h.ContextLimit:
		return aipapi.ErrAllCandidatesContextLimitExceeded
	case transformErr != nil:
		return transformErr
	case h.SwallowedUpstreamFailure != nil:
		// An observed upstream fault outranks the parallel-race summary
		// below, because it names the exact backend and phase that failed.
		// It stays below the request-shape verdicts above: a request that no
		// candidate can serve explains the route failure better than a
		// backend fault observed on the way there.
		return h.SwallowedUpstreamFailure
	case h.ContinuationRejection != nil && !h.ContinuationMatched:
		// An unmatched continuation rejection outranks the parallel-race
		// summary: when no candidate matched the stored constraint, the
		// synthetic parallel failure only restates that pin-rejected arms
		// never opened. A matched candidate keeps the failure precedence
		// below, so a real matching-provider failure is never masked.
		return h.ContinuationRejection
	case h.ParallelFailure != nil:
		return h.ParallelFailure
	default:
		return base
	}
}

type routeFacts struct {
	sel         *routing.Selector
	requestSize routing.RequestSizeEstimate
	affinityKey affinity.Key
	affinitySet bool
	rng         routing.Rng
	failoverReq capabilities.FailoverRequirementSet
}
type routePlanState struct {
	routeFacts
	progress *recoveryController
}

// prepareRouteSelector applies this Executor's routing configuration.
// Callers keep model-resolver selection and error wrapping.
func (e *Executor) prepareRouteSelector(ctx context.Context, selector string, resolver routing.NativeModelResolver) (*routing.Selector, error) {
	return routing.PrepareSelector(selector, e.routeAliases(ctx), e.DefaultBackend,
		e.BackendExecutionResolver, e.ExecutionCompositionPolicy, resolver)
}

// ComposeRequestCandidates prepares one request's route selector under this
// executor's routing configuration and returns its initial candidates. A
// default route carrying a rejected unknown-model selection is refused here,
// exactly as buildRoutePlan refuses it.
func (e *Executor) ComposeRequestCandidates(ctx context.Context, selector string, resolver routing.NativeModelResolver) ([]routing.AttemptCandidate, *routing.Selector, error) {
	if _, err := routing.DefaultRouteFallback(ctx); err != nil {
		return nil, nil, err
	}
	sel, err := e.prepareRouteSelector(ctx, selector, resolver)
	if err != nil {
		return nil, nil, err
	}
	return routing.InitialCandidates(sel), sel, nil
}

func (e *Executor) routeAliases(ctx context.Context) *routing.AliasResolver {
	return routing.AliasesForRouteOrigin(ctx, e.SelectorAliases)
}

func (e *Executor) buildRoutePlan(ctx context.Context, prep *preparedRequest) (*routePlanState, error) {
	fallback, err := routing.DefaultRouteFallback(ctx)
	if err != nil {
		return nil, err
	}
	e.noteSelectorAuthority(ctx, prep.identity.traceID, prep.identity.routeAuth)
	sel, err := e.prepareRouteSelector(ctx, prep.call.Route.Selector, prep.nativeResolver)
	if err != nil {
		if errors.Is(err, aipapi.ErrUnresolvedModelOnlySelector) {
			return nil, fmt.Errorf("executor: %w", err)
		}
		return nil, fmt.Errorf("executor: parse route selector: %w", err)
	}
	requestSize := e.requestSizeEstimateForRouting(ctx, sel, *prep.call)
	failoverReq := capabilities.NewFailoverRequirementSet(*prep.call)
	aLegID := prep.identity.aLeg.ALegID
	weightedFirstConsumed := prep.identity.aLeg.WeightedFirstConsumed
	recvViews, recvViewsOK := prep.recvViews, prep.recvViewsOK

	affinityKey, resumeAffinityKey, affinityKeyOK, err := e.planAffinity(sel, recvViews, recvViewsOK)
	if err != nil {
		return nil, fmt.Errorf("executor: affinity identity: %w", err)
	}
	if sel != nil && sel.Affinity == routing.AffinitySession && !affinityKeyOK {
		e.noteRouteDecision(ctx, prep.traceID, "affinity_degraded", "no_usable_session_hint")
	}
	interleaved, err := e.loadInterleavedState(ctx, aLegID)
	if err != nil {
		return nil, fmt.Errorf("executor: load interleaved state: %w", err)
	}
	failures := &candidateFailureHistory{TransformExcludes: &transformExcludeTracker{}}
	budget := &attemptBudget{
		max:      e.effectiveMaxAttempts(),
		used:     0,
		failures: failures,
	}
	ttft := newTTFTBudget(e.now(), sel)
	sessionState := &routing.SessionRoutingState{FirstRequestConsumed: weightedFirstConsumed}
	excluded := map[string]struct{}{}
	rng := e.rng()
	progress := newRecoveryController(recoveryControllerInput{
		e:                 e,
		affinityStore:     e.AffinityStore,
		log:               e.Log,
		streamRecovery:    e.StreamRecovery,
		opener:            newReplacementOpener(e, prep.bus, prep.aScope),
		budget:            budget,
		ttft:              ttft,
		sel:               sel,
		requestSize:       requestSize,
		session:           sessionState,
		excluded:          excluded,
		rng:               rng,
		affinityKey:       affinityKey,
		resumeAffinityKey: resumeAffinityKey,
		affinitySet:       affinityKeyOK,
		interleaved:       interleaved,
	})
	progress.modelFallback = fallback
	rf := routeFacts{
		sel:         sel,
		requestSize: requestSize,
		affinityKey: affinityKey,
		affinitySet: affinityKeyOK,
		rng:         rng,
		failoverReq: failoverReq,
	}
	return &routePlanState{
		routeFacts: rf,
		progress:   progress,
	}, nil
}

func (p *routePlanState) facts() routeFacts {
	if p == nil {
		return routeFacts{}
	}
	return p.routeFacts
}

func (plan *routePlanState) ensureProgress(e *Executor, prep *preparedRequest) {
	if plan == nil || plan.progress != nil {
		return
	}
	plan.progress = newRecoveryController(recoveryControllerInput{
		e:              e,
		affinityStore:  e.AffinityStore,
		log:            e.Log,
		streamRecovery: e.StreamRecovery,
		opener:         newReplacementOpener(e, prep.bus, prep.aScope),
		budget:         &attemptBudget{max: e.effectiveMaxAttempts()},
		ttft:           newTTFTBudget(e.now(), plan.sel),
		sel:            plan.sel,
		requestSize:    plan.requestSize,
		session:        &routing.SessionRoutingState{FirstRequestConsumed: prep.identity.aLeg.WeightedFirstConsumed},
		excluded:       map[string]struct{}{},
		rng:            plan.rng,
		affinityKey:    plan.affinityKey,
		affinitySet:    plan.affinitySet,
	})
}
