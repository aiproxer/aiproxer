// Package limitdenial owns the rendered byte budget for the mandatory
// billed-cost limit-denial fields. The frontend renderer
// (internal/plugins/frontends/execerr) and the Enterprise budget producer
// (enterprise/internal/core/billing) must agree on this budget so every
// mandatory diagnostic survives rendering within MaxClientMessageBytes;
// boundary tests in both packages pin the two sides to the same totals.
package limitdenial

import (
	"strconv"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// BilledCostOverheadBytes is the fixed rendered overhead of the mandatory
// billed-cost denial fields: the quota message and budget-exhausted suffix,
// the limit, metric, scope, unit, currency and origin labels and values,
// and the contact-administrator recovery advice.
const BilledCostOverheadBytes = len("usage quota exceeded") +
	len("; budget exhausted") +
	len("; limit=") +
	len("; metric=") + len(string(aipapi.LimitMetricBilledCost)) +
	len("; scope=") +
	len("; unit=") + len(string(aipapi.LimitUnitMoneyNano)) +
	len("; currency=") +
	len("; origin=") + len(string(aipapi.LimitOriginTenantTier)) +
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
