package limitdenial

import "strconv"

// MaxClientMessageBytes is the wire-safe client-message byte cap. It
// duplicates pkg/aipapi.MaxClientMessageBytes because this package must
// stay importable by the Enterprise billing domain, which must not depend
// on aipapi even transitively (enterprise archtest guard). Boundary tests
// pin this value and the label values below to the aipapi contract.
const MaxClientMessageBytes = 256

// Rendered label values for the mandatory billed-cost denial fields.
// These duplicate the pkg/aipapi wire values (LimitMetricBilledCost,
// LimitUnitMoneyNano, LimitOriginTenantTier) for the reason above; the
// package tests pin them to aipapi so drift fails loudly.
const (
	billedCostMetric = "billed_cost"
	billedCostUnit   = "money_nano"
	billedCostOrigin = "tenant_tier"
)

// BilledCostOverheadBytes is the fixed rendered overhead of the mandatory
// billed-cost denial fields: the quota message and budget-exhausted suffix,
// the limit, metric, scope, unit, currency and origin labels and values,
// and the contact-administrator recovery advice.
const BilledCostOverheadBytes = len("usage quota exceeded") +
	len("; budget exhausted") +
	len("; limit=") +
	len("; metric=") + len(billedCostMetric) +
	len("; scope=") +
	len("; unit=") + len(billedCostUnit) +
	len("; currency=") +
	len("; origin=") + len(billedCostOrigin) +
	len("; contact administrator")

// BilledCostMandatoryBytes returns the rendered length of the mandatory
// billed-cost denial message for the given variable fields. Exactly one
// window is rendered: a positive rollingSeconds wins over the calendar
// period, mirroring the frontend renderer.
func BilledCostMandatoryBytes(scope string, rollingSeconds int64, calendar, timezone, publicID, currency string) int {
	n := BilledCostOverheadBytes + len(scope) + len(publicID) + len(currency)
	if rollingSeconds > 0 {
		return n + len("; rolling=") + len(strconv.FormatInt(rollingSeconds, 10)) + len("s")
	}
	return n + len("; calendar=") + len(calendar) + len(" ") + len(timezone)
}
