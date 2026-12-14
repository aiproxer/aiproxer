package openresponsescompat

import (
	"fmt"
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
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
	normalized := call
	if !normalized.HasItemAuthority() && normalized.Decision == nil && len(aipapi.NormalizedItems(normalized)) > len(normalized.Instructions) {
		proj := normalized
		proj.Instructions = nil
		adapted, err := aipapi.AdaptCallForCandidate(proj, aipapi.LegacyProjectionTarget{
			Caps:                     aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems, aipapi.CapabilityOpaqueExtensions),
			SupportsOpaqueExtensions: true,
		})
		if err != nil {
			return aipapi.Call{}, fmt.Errorf("%s: %w", id, err)
		}
		adapted.Instructions = normalized.Instructions
		normalized = adapted
	}
	if !normalized.HasItemAuthority() {
		return aipapi.Call{}, fmt.Errorf("%s: %w", id, &aipapi.ValidationError{Field: "Messages", Message: "at least one message is required"})
	}
	target := orderedItemProjectionTarget(spec)
	if err := checkCallExtensions(target, call.Extensions); err != nil {
		return aipapi.Call{}, fmt.Errorf("%s: %w", id, err)
	}
	// The established projection folded Instructions as leading message
	// items with one shared ID sequence. NormalizedItems after entry
	// normalization preserves that item order; renumbering keeps the
	// established wire IDs byte-identical for legacy inputs.
	items := aipapi.NormalizedItems(normalized)
	for i := range items {
		items[i].MessageEnvelope = nil
		switch items[i].Kind {
		case aipapi.ItemKindToolCall:
			items[i].ID = fmt.Sprintf("tool-call-%d", i)
		case aipapi.ItemKindToolResult:
			items[i].ID = fmt.Sprintf("tool-result-%d", i)
		default:
			items[i].ID = fmt.Sprintf("msg-%d", i)
		}
	}
	out := normalized
	out.Instructions = nil
	out.Items = items
	return out, nil
}

// checkCallExtensions replicates the checked projection's call-extension
// admission: internal and frontend-wire keys are not protocol extensions,
// and every remaining key must be carried by the target. The refusal
// keeps the projection identity (OpaqueExtension at Extensions[.key]).
func checkCallExtensions(target aipapi.OrderedItemProjectionTarget, extensions map[string]jsoncodec.RawMessage) error {
	var keys []string
	for key := range extensions {
		if isNonProtocolExtensionKey(key) {
			continue
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil
	}
	slices.Sort(keys)
	if !target.SupportsCallExtensions {
		return &aipapi.ProjectionError{Reason: aipapi.ProjectionReasonOpaqueExtension, Field: "Extensions", Detail: "call extensions not supported"}
	}
	for _, key := range keys {
		if !callExtensionSupported(target, key) {
			detail := fmt.Sprintf("unsupported extension call/%s", strings.ToLower(strings.TrimSpace(key)))
			return &aipapi.ProjectionError{Reason: aipapi.ProjectionReasonOpaqueExtension, Field: "Extensions." + key, Detail: detail}
		}
	}
	return nil
}

func callExtensionSupported(target aipapi.OrderedItemProjectionTarget, key string) bool {
	wantType := strings.ToLower(strings.TrimSpace(key))
	for _, supported := range target.SupportedExtensions {
		if strings.TrimSpace(supported.Namespace) == "call" &&
			strings.ToLower(strings.TrimSpace(supported.Type)) == wantType &&
			strings.ToLower(strings.TrimSpace(supported.Implementor)) == "" {
			return true
		}
	}
	return false
}

func isNonProtocolExtensionKey(key string) bool {
	key = strings.TrimSpace(key)
	if strings.HasPrefix(key, "aip.") {
		return true
	}
	switch key {
	case "openairesponses.model", "openailegacy.model", "gemini.model", "anthropic.model",
		"openailegacy.stream_options":
		return true
	}
	return strings.HasPrefix(key, "nvidia.extra_body.") || strings.HasPrefix(key, "openrouter.")
}
