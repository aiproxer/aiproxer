package runtime

import "github.com/aiproxer/aiproxer/pkg/aipapi"

func requiredSteerDenied() error {
	return &aipapi.PolicyDecisionError{Kind: aipapi.PolicyErrorKindDenied, Stage: "tool_call_finalization", ReasonCode: "required_steer_denied", ClientCategory: "policy_denied", ClientMessage: "Tool call denied by policy."}
}

func (a *attemptSession) requiredSteer() bool {
	if a == nil {
		return false
	}
	a.withholdMu.Lock()
	defer a.withholdMu.Unlock()
	return a.withheld.required
}
