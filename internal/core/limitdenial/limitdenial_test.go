package limitdenial_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/limitdenial"
	"github.com/stretchr/testify/require"
)

// The overhead is the fixed rendered text of the mandatory billed-cost
// fields: quota message, budget-exhausted suffix, limit/metric/scope/unit/
// currency/origin labels and values, and the contact-administrator advice.
func TestBilledCostOverheadBytes_DerivedFromMandatoryFragments(t *testing.T) {
	t.Parallel()
	require.Equal(t, 145, limitdenial.BilledCostOverheadBytes)
}

// Variable fields add their rendered label and value bytes on top of the
// overhead; expected totals are hand-derived from the fragment grammar.
func TestBilledCostMandatoryBytes_CalendarAndRollingWindows(t *testing.T) {
	t.Parallel()
	// 145 overhead + 11 scope + 12 "; calendar= " + 5 "month" + 30 timezone
	// + 10 public ID + 3 currency.
	got := limitdenial.BilledCostMandatoryBytes("shared_pool", 0, "month", "America/Argentina/Buenos_Aires", "0123456789", "USD")
	require.Equal(t, 216, got)
	// 145 overhead + 4 scope + 10 "; rolling=" + 7 digits + 1 "s"
	// + 10 public ID + 3 currency.
	got = limitdenial.BilledCostMandatoryBytes("user", 2592000, "", "", "0123456789", "USD")
	require.Equal(t, 180, got)
}
