package modelcatalog

import (
	"context"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// EligibilityDecision is the routing-time outcome for context limits before backend open.
type EligibilityDecision struct {
	IsEligible bool              `json:"eligible"`
	Reason     EligibilityReason `json:"reason,omitempty"`
	Facts      EffectiveFacts    `json:"facts,omitzero"`
	Estimate   SizeEstimate      `json:"estimate,omitzero"`
}

// EligibilityResolverImpl decides context-limit eligibility from already-resolved [EffectiveFacts]
// (design §EligibilityResolver). Wire it into [github.com/aiproxer/aiproxer/internal/core/runtime.Executor.EligibilityResolver].
type EligibilityResolverImpl struct {
	est sizeEstimator
}

// NewEligibilityResolver returns a resolver that never performs capability negotiation;
// it only compares a conservative size estimate to a known context limit from facts.
func NewEligibilityResolver(est sizeEstimator) *EligibilityResolverImpl {
	if est == nil {
		est = DefaultSizeEstimator{}
	}
	return &EligibilityResolverImpl{est: est}
}

// UsesLocalEstimator reports whether the resolver uses the built-in estimator,
// not an injected callback. Native planning requires this no-I/O authority.
func (e *EligibilityResolverImpl) UsesLocalEstimator() bool {
	if e == nil {
		return false
	}
	switch est := e.est.(type) {
	case DefaultSizeEstimator:
		return true
	case *DefaultSizeEstimator:
		return est != nil
	default:
		return false
	}
}

// Check implements the executor eligibility contract.
func (e *EligibilityResolverImpl) Check(
	ctx context.Context,
	candidate routing.AttemptCandidate,
	call aipapi.Call,
	facts EffectiveFacts,
) EligibilityDecision {
	_ = candidate
	est := e.est.Estimate(ctx, call)

	if facts.Facts.ContextLimit.State != LimitPresent {
		return EligibilityDecision{IsEligible: true, Reason: EligibilityEligible, Facts: facts, Estimate: est}
	}
	if !est.Available {
		return EligibilityDecision{IsEligible: true, Reason: EligibilityEligible, Facts: facts, Estimate: est}
	}
	if est.Input > facts.Facts.ContextLimit.Tokens {
		return EligibilityDecision{IsEligible: false, Reason: EligibilityContextLimitExceeded, Facts: facts, Estimate: est}
	}
	return EligibilityDecision{IsEligible: true, Reason: EligibilityEligible, Facts: facts, Estimate: est}
}
