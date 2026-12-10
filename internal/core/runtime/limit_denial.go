package runtime

import (
	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	compatibleadmission "github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/compatible"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

func normalizeLimitDenial(details *aipapi.LimitDenialDetails) *aipapi.LimitDenialError {
	if details == nil {
		return nil
	}
	denial, _ := aipapi.NewLimitDenialError(*details)
	return denial
}

func usageLimitDenial(result usagelimit.AdmissionResult) *aipapi.LimitDenialError {
	if result.Allowed || result.Outcome != usagelimit.DecisionOutcomeDeny || result.Reserved ||
		result.ReservationID != "" || len(result.Reservations) != 0 {
		return nil
	}
	if result.PolicyRecord.Outcome != "" && result.PolicyRecord.Outcome != policydecision.OutcomeDeny {
		return nil
	}
	reason := policydecision.AccountingReasonCode(result.PolicyRecord.ReasonCode)
	switch reason {
	case policydecision.AccountingReasonUnavailable, policydecision.AccountingReasonError, policydecision.AccountingReasonReservationFailed:
		return nil
	}
	if denial := normalizeLimitDenial(result.LimitDenial); denial != nil {
		return denial
	}
	var details aipapi.LimitDenialDetails
	details.Class = aipapi.LimitClassCaller
	switch reason {
	case policydecision.AccountingReasonRateLimited:
		details.Reason = aipapi.LimitReasonRate
	case policydecision.AccountingReasonQuotaExceeded:
		details.Reason = aipapi.LimitReasonQuota
	default:
		return nil
	}
	return normalizeLimitDenial(&details)
}

func coordinatorLimitDenial(err error, stage authority.Stage) *aipapi.LimitDenialError {
	// Admit returns the selected required denial directly. Do not extract one
	// from a provider's unavailable error or another independent failure.
	denied, ok := err.(*authoritycoord.DeniedError)
	if !ok || denied == nil {
		return nil
	}
	d := denied.Decision
	// The coordinator validates decisions before emitting DeniedError, except
	// for its historical malformed deny-with-holds compensation path.
	if d.Kind != authority.DecisionDeny || len(d.Reservations) != 0 || d.CompensationHandle != "" ||
		d.Readiness == authority.ReadinessUnavailable || d.Readiness == authority.ReadinessDisabled {
		return nil
	}
	if denial := normalizeLimitDenial(d.Evidence.LimitDenial); denial != nil {
		return denial
	}
	legacyLease := stage == authority.StageRequestAdmit && denied.ProviderID == "concurrency" && d.Stage == authority.StageLeaseAdmit
	legacyAttempt := stage == authority.StageAttemptAdmit && (denied.ProviderID == compatibleadmission.ProviderID ||
		(d.Evidence.Category == "concurrency_limit" && d.Evidence.Code == "capacity_exceeded"))
	if !legacyLease && !legacyAttempt {
		return nil
	}
	details := aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonConcurrency,
		Metric: aipapi.LimitMetricActiveRequests, Unit: aipapi.LimitUnitActiveRequests,
	}
	if legacyAttempt && denied.ProviderID == compatibleadmission.ProviderID {
		details.Scope = aipapi.LimitScopeBackend
	}
	return normalizeLimitDenial(&details)
}
