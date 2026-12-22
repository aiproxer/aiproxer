// Package legacyview derives the adapter-local legacy message view of a
// canonical call for connectors whose wire format is message-shaped. The
// view is never retained.
package legacyview

import (
	"fmt"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Target returns the default legacy projection target admitting the
// automatic-cache-control and ordered-cache-breakpoint extension carriers.
func Target(replay aipapi.ReasoningReplaySupport) aipapi.LegacyProjectionTarget {
	target := aipapi.DefaultLegacyProjectionTarget(nil, replay)
	target.SupportedExtensions = []aipapi.ExtensionRequirement{aipapi.AutomaticCacheControlRequirement(), aipapi.OrderedCacheBreakpointRequirement()}
	return target
}

// ForCall projects an item-authority call through checked projection, so
// unrepresentable items are rejected before any upstream I/O; a call
// without item authority returns its instructions only. Errors are
// wrapped as "<label>: project ordered call: %w".
func ForCall(label string, call aipapi.Call, target aipapi.LegacyProjectionTarget) (aipapi.LegacyProjectionResult, error) {
	if !call.HasItemAuthority() {
		return aipapi.LegacyProjectionResult{Instructions: call.Instructions}, nil
	}
	normalized := call
	if len(normalized.SemanticExtensions) > 0 {
		if err := aipapi.CheckProjectionFeasibility(normalized, target); err != nil {
			return aipapi.LegacyProjectionResult{}, fmt.Errorf("%s: project ordered call: %w", label, err)
		}
		normalized.SemanticExtensions = nil
	}
	view, err := aipapi.ProjectItemsToLegacyView(normalized, target)
	if err != nil {
		return aipapi.LegacyProjectionResult{}, fmt.Errorf("%s: project ordered call: %w", label, err)
	}
	return view, nil
}
