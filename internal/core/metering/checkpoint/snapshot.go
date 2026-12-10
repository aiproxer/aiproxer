package checkpoint

import "github.com/aiproxer/aiproxer/pkg/aipsdk/metering"

// Snapshot retains only journal-safe fields and bounded ingress evidence.
type Snapshot struct {
	Public   metering.Checkpoint
	Billable BillableFreeze
}
