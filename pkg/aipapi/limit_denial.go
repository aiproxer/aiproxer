package aipapi

import (
	"errors"
	"strings"
)

// LimitDenialClass distinguishes caller exhaustion from local host overload.
type LimitDenialClass string

const (
	LimitClassCaller   LimitDenialClass = "caller_limit"
	LimitClassOverload LimitDenialClass = "overload"
)

// LimitDenialReason is the bounded explanation of an actual blocking limit.
type LimitDenialReason string

const (
	LimitReasonGeneric             LimitDenialReason = "limit"
	LimitReasonRate                LimitDenialReason = "rate"
	LimitReasonConcurrency         LimitDenialReason = "concurrency"
	LimitReasonQuota               LimitDenialReason = "quota"
	LimitReasonSourceCount         LimitDenialReason = "source_count"
	LimitReasonAttributionRequired LimitDenialReason = "attribution_required"
	LimitReasonHostPressure        LimitDenialReason = "host_pressure"
	LimitReasonHostCapacity        LimitDenialReason = "host_capacity"
)

// LimitAttributionDimension names a trusted-scope dimension category the
// caller must attach, never a dimension value.
type LimitAttributionDimension string

const (
	LimitAttributionProject    LimitAttributionDimension = "project"
	LimitAttributionDepartment LimitAttributionDimension = "department"
	LimitAttributionCostCenter LimitAttributionDimension = "cost_center"
)

// LimitMetric identifies the neutral quantity being constrained.
type LimitMetric string

const (
	LimitMetricRequests       LimitMetric = "requests"
	LimitMetricTokens         LimitMetric = "tokens"
	LimitMetricActiveRequests LimitMetric = "active_requests"
	LimitMetricConnections    LimitMetric = "connections"
	LimitMetricSourcePrefixes LimitMetric = "source_prefixes"
	LimitMetricHostPressure   LimitMetric = "host_pressure"
	LimitMetricBilledCost     LimitMetric = "billed_cost"
)

// LimitUnit identifies the measured quantity's unit, never a vendor label.
type LimitUnit string

const (
	LimitUnitRequests         LimitUnit = "requests"
	LimitUnitInputTokens      LimitUnit = "input_tokens"
	LimitUnitOutputTokens     LimitUnit = "output_tokens"
	LimitUnitCacheReadTokens  LimitUnit = "cache_read_tokens"
	LimitUnitCacheWriteTokens LimitUnit = "cache_write_tokens"
	LimitUnitReasoningTokens  LimitUnit = "reasoning_tokens"
	LimitUnitTotalTokens      LimitUnit = "total_tokens"
	LimitUnitActiveRequests   LimitUnit = "active_requests"
	LimitUnitConnections      LimitUnit = "connections"
	LimitUnitSourcePrefixes   LimitUnit = "source_prefixes"
	LimitUnitHostPressure     LimitUnit = "host_pressure"
	LimitUnitMoneyNano        LimitUnit = "money_nano"
)

// LimitScope is a category, not a principal, tenant or policy identifier.
type LimitScope string

const (
	LimitScopeHost       LimitScope = "host"
	LimitScopeSource     LimitScope = "source"
	LimitScopeTenant     LimitScope = "tenant"
	LimitScopeOU         LimitScope = "ou"
	LimitScopeUser       LimitScope = "user"
	LimitScopeKey        LimitScope = "key"
	LimitScopeSharedPool LimitScope = "shared_pool"
	LimitScopeBackend    LimitScope = "backend"
)

// LimitOrigin identifies the source category of the policy, not its version or ID.
type LimitOrigin string

const (
	LimitOriginOperator          LimitOrigin = "operator"
	LimitOriginTenantTier        LimitOrigin = "tenant_tier"
	LimitOriginExistingAuthority LimitOrigin = "existing_authority"
)

// LimitCalendarPeriod names a calendar window in an approved IANA timezone.
type LimitCalendarPeriod string

const (
	LimitCalendarDay   LimitCalendarPeriod = "day"
	LimitCalendarWeek  LimitCalendarPeriod = "week"
	LimitCalendarMonth LimitCalendarPeriod = "month"
	LimitCalendarYear  LimitCalendarPeriod = "year"
)

// LimitMeasurementQuality qualifies a present observed quantity.
type LimitMeasurementQuality string

const (
	LimitMeasurementExact     LimitMeasurementQuality = "exact"
	LimitMeasurementEstimated LimitMeasurementQuality = "estimated"
)

// LimitAdvice distinguishes short-term throttling from an explicitly exhausted budget.
type LimitAdvice string

const (
	LimitAdviceWait            LimitAdvice = "wait"
	LimitAdviceBudgetExhausted LimitAdvice = "budget_exhausted"
	// LimitAdviceDoNotRetry signals that retrying the unchanged request
	// cannot succeed; only a corrected request is a new attempt.
	LimitAdviceDoNotRetry LimitAdvice = "do_not_retry"
)

// LimitDisclosure defaults to coarse information. Only an admission owner that
// authorizes disclosure for the recipient may use LimitDisclosureScoped.
type LimitDisclosure string

const (
	LimitDisclosureCoarse LimitDisclosure = ""
	LimitDisclosureScoped LimitDisclosure = "scoped"
)

// LimitDenialDetails carries one selected denial snapshot. It has no raw cause,
// private identifiers, maps or mutable reference fields. Optional quantities use
// presence bits; a known zero is distinct from absence. RetryAfterSeconds is
// advice, not guaranteed availability.
//
// Producers must authorize PublicLimitID, ModelScope, Timezone and quantities
// before use; syntactic validation cannot establish authorization or the
// existence of a timezone. Pre-authentication callers receive only coarse
// details; shared-pool quantities may be supplied only as authorized aggregate
// values.
type LimitDenialDetails struct {
	Class         LimitDenialClass
	Reason        LimitDenialReason
	Disclosure    LimitDisclosure
	PublicLimitID string
	Metric        LimitMetric
	Unit          LimitUnit
	Currency      string `json:",omitempty"`

	// ModelScope is an operator-authorized stable model or model-family label
	// for the refused scope. It is never a raw client model string.
	ModelScope string `json:",omitempty"`

	Scope              LimitScope
	Origin             LimitOrigin
	RollingSeconds     int64
	CalendarPeriod     LimitCalendarPeriod
	Timezone           string
	Threshold          int64
	ThresholdPresent   bool
	Observed           int64
	ObservedPresent    bool
	MeasurementQuality LimitMeasurementQuality
	RetryAfterSeconds  int64
	RetryEstimated     bool
	Advice             LimitAdvice

	// AttributionDimension is the finite trusted-dimension category a
	// caller must attach for an attribution-required refusal. It is kept
	// only with LimitReasonAttributionRequired and stays absent otherwise.
	AttributionDimension LimitAttributionDimension `json:",omitempty"`
}

// LimitDenialError is a normalized, client-safe refusal. Construct it using
// NewLimitDenialError; its zero value does not represent a denial.
type LimitDenialError struct {
	details LimitDenialDetails
}

// NewLimitDenialError validates the class, drops invalid optional fields and
// copies one denial snapshot. An invalid class is not a refusal.
func NewLimitDenialError(details LimitDenialDetails) (*LimitDenialError, error) {
	if details.Class != LimitClassCaller && details.Class != LimitClassOverload {
		return nil, errors.New("aipapi: invalid limit denial class")
	}
	if !validLimitReason(details.Class, details.Reason) {
		details.Reason = LimitReasonGeneric
		details.Disclosure = LimitDisclosureCoarse
	}
	details.normalizeCommon()
	if details.Class == LimitClassOverload || details.Disclosure != LimitDisclosureScoped {
		details = LimitDenialDetails{
			Class: details.Class, Reason: details.Reason,
			Metric: details.Metric, Unit: details.Unit, Scope: details.Scope,
			RetryAfterSeconds: details.RetryAfterSeconds, RetryEstimated: details.RetryEstimated,
			Advice: details.Advice, AttributionDimension: details.AttributionDimension,
		}
	} else {
		details.normalizeScoped()
	}
	return &LimitDenialError{details: details}, nil
}

// Details returns the safe value, independent of the producer's snapshot.
func (e *LimitDenialError) Details() LimitDenialDetails {
	if e == nil {
		return LimitDenialDetails{}
	}
	return e.details
}

func (e *LimitDenialError) Error() string {
	d := e.Details()
	switch d.Reason {
	case LimitReasonRate:
		return "request rate limit reached"
	case LimitReasonConcurrency:
		return "active request limit reached"
	case LimitReasonQuota:
		return "usage quota exceeded"
	case LimitReasonAttributionRequired:
		return "trusted attribution required"
	case LimitReasonSourceCount:
		return "source limit reached"
	case LimitReasonHostPressure:
		return "host pressure: service unavailable"
	case LimitReasonHostCapacity:
		return "host capacity exhausted"
	}
	if d.Class == LimitClassOverload {
		return "service overloaded"
	}
	if d.Class == LimitClassCaller {
		return "request limit reached"
	}
	return "invalid limit denial"
}

// Unwrap preserves the existing admission-policy control identity without
// wrapping any producer error text or diagnostic cause.
func (e *LimitDenialError) Unwrap() error {
	if e != nil && (e.details.Class == LimitClassCaller || e.details.Class == LimitClassOverload) {
		return ErrPolicyDenied
	}
	return nil
}

func validLimitReason(class LimitDenialClass, reason LimitDenialReason) bool {
	switch reason {
	case LimitReasonGeneric:
		return true
	case LimitReasonRate, LimitReasonConcurrency, LimitReasonQuota, LimitReasonSourceCount, LimitReasonAttributionRequired:
		return class == LimitClassCaller
	case LimitReasonHostPressure, LimitReasonHostCapacity:
		return class == LimitClassOverload
	default:
		return false
	}
}

func (d *LimitDenialDetails) normalizeCommon() {
	switch d.Metric {
	case LimitMetricRequests, LimitMetricTokens, LimitMetricActiveRequests, LimitMetricConnections, LimitMetricSourcePrefixes, LimitMetricHostPressure, LimitMetricBilledCost:
	default:
		d.Metric = ""
	}
	if !validLimitUnit(d.Metric, d.Unit) {
		d.Unit = ""
	}
	switch d.Scope {
	case LimitScopeHost, LimitScopeSource, LimitScopeTenant, LimitScopeOU, LimitScopeUser, LimitScopeKey, LimitScopeSharedPool, LimitScopeBackend:
	default:
		d.Scope = ""
	}
	if d.Metric == LimitMetricBilledCost || d.RetryAfterSeconds <= 0 || d.RetryAfterSeconds > 86400 {
		d.RetryAfterSeconds, d.RetryEstimated = 0, false
	}
	if d.Advice != LimitAdviceWait {
		switch {
		case d.Advice == LimitAdviceBudgetExhausted && d.Reason == LimitReasonQuota:
		case d.Advice == LimitAdviceDoNotRetry && d.Reason == LimitReasonAttributionRequired:
			// A retry-after hint would contradict do-not-retry advice.
			d.RetryAfterSeconds, d.RetryEstimated = 0, false
		default:
			d.Advice = ""
		}
	}
	switch d.AttributionDimension {
	case LimitAttributionProject, LimitAttributionDepartment, LimitAttributionCostCenter:
		if d.Reason != LimitReasonAttributionRequired {
			d.AttributionDimension = ""
		}
	default:
		d.AttributionDimension = ""
	}
}

func validLimitUnit(metric LimitMetric, unit LimitUnit) bool {
	if unit == LimitUnitMoneyNano {
		return metric == LimitMetricBilledCost
	}
	var expected LimitMetric
	switch unit {
	case LimitUnitRequests:
		expected = LimitMetricRequests
	case LimitUnitInputTokens, LimitUnitOutputTokens, LimitUnitCacheReadTokens, LimitUnitCacheWriteTokens, LimitUnitReasoningTokens, LimitUnitTotalTokens:
		expected = LimitMetricTokens
	case LimitUnitActiveRequests:
		expected = LimitMetricActiveRequests
	case LimitUnitConnections:
		expected = LimitMetricConnections
	case LimitUnitSourcePrefixes:
		expected = LimitMetricSourcePrefixes
	case LimitUnitHostPressure:
		expected = LimitMetricHostPressure
	default:
		return false
	}
	return metric == "" || metric == expected
}

func (d *LimitDenialDetails) normalizeScoped() {
	if !validLimitToken(d.PublicLimitID, false) {
		d.PublicLimitID = ""
	} else {
		d.PublicLimitID = strings.Clone(d.PublicLimitID)
	}
	if !validLimitToken(d.ModelScope, false) {
		d.ModelScope = ""
	} else {
		d.ModelScope = strings.Clone(d.ModelScope)
	}
	switch d.Origin {
	case LimitOriginOperator, LimitOriginTenantTier, LimitOriginExistingAuthority:
	default:
		d.Origin = ""
	}
	if !d.validWindow() {
		d.RollingSeconds, d.CalendarPeriod, d.Timezone = 0, "", ""
	} else {
		d.Timezone = strings.Clone(d.Timezone)
	}
	if d.Metric == LimitMetricBilledCost && d.Unit == LimitUnitMoneyNano && len(d.Currency) <= 16 && validLimitToken(d.Currency, false) {
		d.Currency = strings.Clone(d.Currency)
	} else {
		d.Currency = ""
	}
	if d.Metric == LimitMetricBilledCost && (d.Currency == "" || (d.Scope != LimitScopeUser && d.Scope != LimitScopeKey)) {
		d.ThresholdPresent, d.ObservedPresent = false, false
	}
	if d.Metric == LimitMetricBilledCost && (d.CalendarPeriod == "" || d.MeasurementQuality != LimitMeasurementExact) {
		d.ObservedPresent = false
	}
	if d.Unit == "" || !d.ThresholdPresent || d.Threshold < 0 {
		d.Threshold, d.ThresholdPresent = 0, false
	}
	if d.Unit == "" || !d.ObservedPresent || d.Observed < 0 ||
		(d.MeasurementQuality != LimitMeasurementExact && d.MeasurementQuality != LimitMeasurementEstimated) {
		d.Observed, d.ObservedPresent, d.MeasurementQuality = 0, false, ""
	}
}

func (d LimitDenialDetails) validWindow() bool {
	if d.Reason == LimitReasonConcurrency || d.Metric == LimitMetricActiveRequests || d.Metric == LimitMetricConnections ||
		d.Unit == LimitUnitActiveRequests || d.Unit == LimitUnitConnections {
		return false
	}
	if d.RollingSeconds != 0 {
		return d.RollingSeconds > 0 && d.RollingSeconds <= 366*24*60*60 && d.CalendarPeriod == "" && d.Timezone == ""
	}
	switch d.CalendarPeriod {
	case LimitCalendarDay, LimitCalendarWeek, LimitCalendarMonth, LimitCalendarYear:
		return validLimitToken(d.Timezone, true)
	default:
		return false
	}
}

// Check length before scanning; accepted timezone syntax is not a timezone lookup.
func validLimitToken(s string, timezone bool) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-':
		case !timezone && c == '.', timezone && c == '+':
		case timezone && c == '/' && i > 0 && i < len(s)-1 && s[i-1] != '/':
		default:
			return false
		}
	}
	return true
}
