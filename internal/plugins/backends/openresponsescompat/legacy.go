package openresponsescompat

import (
	"fmt"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// orderedItemProjectionTarget derives the explicit legacy→ordered-items projector
// target from the instance's declared capabilities and dialect support. Call-level
// extensions may be carried only when the backend declares the exact extension type.
func orderedItemProjectionTarget(spec BackendSpec) aipapi.OrderedItemProjectionTarget {
	target := aipapi.OrderedItemProjectionTargetFromCaps(spec.Caps)
	target.SupportedExtensions = append([]aipapi.ExtensionRequirement(nil), spec.DialectSupport.ExtensionTypes...)
	return target
}

// normalizeLegacyAuthority projects legacy documents once; ordered argument text is already canonical.
func normalizeLegacyAuthority(id string, spec BackendSpec, call aipapi.Call) (aipapi.Call, error) {
	if call.HasItemAuthority() {
		return call, nil
	}
	items, _, err := aipapi.ProjectLegacyToOrderedItems(call, orderedItemProjectionTarget(spec))
	if err != nil {
		return aipapi.Call{}, fmt.Errorf("%s: %w", id, err)
	}
	call.Messages = nil
	call.Instructions = nil
	out := aipapi.CloneCall(call)
	out.Items = items
	return out, nil
}
