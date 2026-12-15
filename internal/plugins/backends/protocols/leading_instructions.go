package protocols

import (
	"fmt"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// SplitOpenAILeadingInstructions projects the leading Chat, Responses or
// OpenResponses system messages for backends with a separate instruction
// field. The decoders map client developer messages to RoleSystem. Canonical
// RoleDeveloper may carry proxy-owned steering and stays in the history;
// SplitLeadingSystemInstructions lifts only the leading system prefix, so a
// mid-history system message still reaches the backend reject path unchanged.
//
// The item-authority projection is the live path for all three operations.
// The legacy non-item switch below remains a pre-validation reject path for
// the legacy Chat/Responses decode forms; those calls never carry a message
// trajectory to split.
func SplitOpenAILeadingInstructions(call *aipapi.Call) ([]aipapi.Message, []string, error) {
	normalized := *call
	if !normalized.HasItemAuthority() && normalized.Decision == nil && len(aipapi.NormalizedItems(normalized)) > len(normalized.Instructions) {
		proj := normalized
		proj.Instructions = nil
		adapted, err := aipapi.AdaptCallForCandidate(proj, aipapi.LegacyProjectionTarget{
			Caps:                     aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems, aipapi.CapabilityOpaqueExtensions),
			SupportsOpaqueExtensions: true,
		})
		if err != nil {
			return nil, nil, err
		}
		normalized = adapted
		if !normalized.HasItemAuthority() {
			return nil, nil, &aipapi.ValidationError{Field: "Messages", Message: "at least one message is required"}
		}
	}
	if normalized.HasItemAuthority() {
		return splitOrderedLeadingInstructions(&normalized)
	}
	switch normalized.Invocation.Operation {
	case aipapi.OperationOpenAIChatCompletions, aipapi.OperationOpenAIResponses:
		return SplitLeadingSystemInstructions(nil)
	default:
		return nil, nil, nil
	}
}

// splitOrderedLeadingInstructions consumes an item-authority call through
// a checked per-call legacy view. Only the item trajectory is projected:
// call.Instructions remains the caller's separate field, mirroring the
// legacy branch which splits Messages only. The view is never retained.
func splitOrderedLeadingInstructions(call *aipapi.Call) ([]aipapi.Message, []string, error) {
	view, err := legacyViewForOrderedCall(*call)
	if err != nil {
		return nil, nil, err
	}
	switch call.Invocation.Operation {
	case aipapi.OperationOpenAIChatCompletions, aipapi.OperationOpenAIResponses, aipapi.OperationOpenResponsesCreate:
		trajectory := append(append([]aipapi.Message(nil), view.Instructions...), view.Messages...)
		return SplitLeadingSystemInstructions(trajectory)
	default:
		trajectory := append(append([]aipapi.Message(nil), view.Instructions...), view.Messages...)
		return trajectory, nil, nil
	}
}

// legacyViewForOrderedCall derives the checked legacy view for one split
// from the item trajectory only. The target admits the reasoning dialects
// and extension types the call itself requires, so representability is
// enforced structurally without coupling this shared helper to any one
// adapter's capabilities.
func legacyViewForOrderedCall(call aipapi.Call) (aipapi.LegacyProjectionResult, error) {
	requirements := aipapi.DeriveProtocolRequirements(call)
	target := aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{})
	for _, r := range requirements.ReasoningDialects {
		target.ReplaySupport.Dialects = append(target.ReplaySupport.Dialects, aipapi.ReasoningDialect(r.Dialect))
	}
	target.SupportedExtensions = append([]aipapi.ExtensionRequirement(nil), requirements.ExtensionTypes...)
	target.SupportedExtensions = append(target.SupportedExtensions,
		aipapi.AutomaticCacheControlRequirement(), aipapi.OrderedCacheBreakpointRequirement())
	proj := aipapi.CloneCall(call)
	proj.Instructions = nil
	if !proj.HasItemAuthority() && proj.Decision == nil && len(aipapi.NormalizedItems(proj)) > 0 {
		adapted, err := aipapi.AdaptCallForCandidate(proj, aipapi.LegacyProjectionTarget{
			Caps:                     aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems, aipapi.CapabilityOpaqueExtensions),
			SupportsOpaqueExtensions: true,
		})
		if err != nil {
			return aipapi.LegacyProjectionResult{}, fmt.Errorf("protocols: project ordered call: %w", err)
		}
		proj = adapted
		if !proj.HasItemAuthority() {
			return aipapi.LegacyProjectionResult{}, fmt.Errorf("protocols: project ordered call: %w", &aipapi.ValidationError{Field: "Messages", Message: "at least one message is required"})
		}
	}
	if len(proj.SemanticExtensions) > 0 {
		if err := aipapi.CheckProjectionFeasibility(proj, target); err != nil {
			return aipapi.LegacyProjectionResult{}, fmt.Errorf("protocols: project ordered call: %w", err)
		}
		proj.SemanticExtensions = nil
	}
	view, err := aipapi.ProjectItemsToLegacyView(proj, target)
	if err != nil {
		return aipapi.LegacyProjectionResult{}, fmt.Errorf("protocols: project ordered call: %w", err)
	}
	return view, nil
}

// SplitLeadingSystemInstructions projects the contiguous leading system
// prefix into separate instruction blocks without moving later directives.
func SplitLeadingSystemInstructions(messages []aipapi.Message) ([]aipapi.Message, []string, error) {
	var text []string
	for i, message := range messages {
		if message.Role != aipapi.RoleSystem {
			return messages[i:], text, nil
		}
		for _, part := range message.Parts {
			if part.Kind != aipapi.PartText {
				return nil, nil, &aipapi.RejectError{Reason: "leading system message supports text parts only"}
			}
			if part.Text != "" {
				text = append(text, part.Text)
			}
		}
	}
	return nil, nil, &aipapi.RejectError{Reason: "conversation requires at least one non-system message"}
}
