package runtime

import "github.com/aiproxer/aiproxer/pkg/aipapi"

// evidenceItems returns the item trajectory that terminal-decision and pending
// action evidence read. Item-authority calls return aipapi.NormalizedItems
// unchanged.
func evidenceItems(call aipapi.Call) ([]aipapi.Item, error) {
	return aipapi.NormalizedItems(call), nil
}
