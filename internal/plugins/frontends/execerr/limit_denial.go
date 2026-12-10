package execerr

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// A limit also matches ErrPolicyDenied for runtime control. A failed or
// malformed policy decision's diagnostic cause is not a selected refusal.
func classifyLimitDenial(err error) (Outcome, bool) {
	policy := aipapi.PolicyDecisionErrorFrom(err)
	policyUnavailable := policy != nil && (policy.Kind == aipapi.PolicyErrorKindFailure || policy.Kind == aipapi.PolicyErrorKindMalformed)
	var denial *aipapi.LimitDenialError
	if !policyUnavailable {
		denial, _ = errors.AsType[*aipapi.LimitDenialError](err)
		if denial == nil || denial.Unwrap() == nil {
			return Outcome{}, false
		}
	}
	// Keep the legacy billing precedence for ordinary errors where it was, but
	// never let the new limit class mask a financial identity in a joined cause.
	if out, ok := legacyBillingOutcome(err); ok {
		return out, true
	}
	// An ordinary policy denial's diagnostic cause is not a selected limit.
	if policy != nil && policy.Kind == aipapi.PolicyErrorKindDenied {
		return Outcome{}, false
	}
	if aipapi.IsPolicyFailure(err) {
		return Outcome{Kind: KindPolicyFailure, Status: http.StatusServiceUnavailable, Message: clientSafePolicyMessage(err, PolicyFailureWireMessage), Err: err}, true
	}
	if aipapi.IsPolicyMalformed(err) {
		return Outcome{Kind: KindPolicyMalformed, Status: http.StatusInternalServerError, Message: clientSafePolicyMessage(err, PolicyMalformedWireMessage), Err: err}, true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, leglifecycle.ErrALegCanceled) {
		return Outcome{Kind: KindInternalError, Status: http.StatusInternalServerError, Message: InternalWireMessage, Err: err}, true
	}
	if errors.Is(err, usagelimit.ErrReservationConflict) {
		return Outcome{Kind: KindInternalError, Status: http.StatusInternalServerError, Message: InternalWireMessage, Err: err}, true
	}
	details := denial.Details()
	status := http.StatusTooManyRequests
	if details.Class == aipapi.LimitClassOverload {
		status = http.StatusServiceUnavailable
	}
	return Outcome{Kind: KindLimitDenied, Status: status, Message: limitMessage(denial, details), Err: err, LimitDenial: denial}, true
}

// attributionGuidance names only the finite trusted-dimension category;
// normalization has already dropped unknown values, so no scope value or
// producer text can reach the message.
func attributionGuidance(d aipapi.LimitDenialDetails) string {
	if d.Reason != aipapi.LimitReasonAttributionRequired {
		return ""
	}
	word := ""
	switch d.AttributionDimension {
	case aipapi.LimitAttributionProject:
		word = "project"
	case aipapi.LimitAttributionDepartment:
		word = "department"
	case aipapi.LimitAttributionCostCenter:
		word = "cost center"
	}
	if word == "" {
		return "; attach trusted attribution"
	}
	return "; attach trusted " + word + " attribution"
}

func limitMessage(denial *aipapi.LimitDenialError, d aipapi.LimitDenialDetails) string {
	message := denial.Error()
	if d.Advice == aipapi.LimitAdviceBudgetExhausted {
		message += "; budget exhausted"
	}
	// Guidance and recovery share the reserved suffix so both stay
	// complete-or-absent within the client message bound.
	recovery := attributionGuidance(d)
	if d.RetryAfterSeconds > 0 {
		recovery += "; retry after " + strconv.FormatInt(d.RetryAfterSeconds, 10) + "s"
		if d.RetryEstimated {
			recovery += " (estimated)"
		}
	} else if d.Advice == aipapi.LimitAdviceBudgetExhausted {
		recovery += "; contact administrator"
	}
	// All input values are from the normalized snapshot. Reserve space for
	// recovery advice and append complete optional fields, never truncated IDs.
	var b strings.Builder
	add := func(label, value string) {
		if value == "" || max(len(message), b.Len())+len(label)+len(value)+len(recovery) > aipapi.MaxClientMessageBytes {
			return
		}
		if b.Len() == 0 {
			b.Grow(aipapi.MaxClientMessageBytes)
			b.WriteString(message)
		}
		b.WriteString(label)
		b.WriteString(value)
	}
	add("; limit=", d.PublicLimitID)
	add("; model_scope=", d.ModelScope)
	add("; metric=", string(d.Metric))
	add("; scope=", string(d.Scope))
	add("; unit=", string(d.Unit))
	add("; currency=", d.Currency)
	if d.RollingSeconds > 0 {
		add("; rolling=", strconv.FormatInt(d.RollingSeconds, 10)+"s")
	} else if d.CalendarPeriod != "" {
		add("; calendar=", string(d.CalendarPeriod)+" "+d.Timezone)
	}
	if d.Metric == aipapi.LimitMetricBilledCost {
		add("; origin=", string(d.Origin))
	}
	if d.ThresholdPresent {
		add("; threshold=", strconv.FormatInt(d.Threshold, 10))
	}
	if d.ObservedPresent {
		add("; observed=", strconv.FormatInt(d.Observed, 10)+" ("+string(d.MeasurementQuality)+")")
	}
	if d.Metric != aipapi.LimitMetricBilledCost {
		add("; origin=", string(d.Origin))
	}
	if b.Len() == 0 {
		return message + recovery
	}
	b.WriteString(recovery)
	return b.String()
}
