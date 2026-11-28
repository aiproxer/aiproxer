package capabilities

import (
	"slices"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func canOmitClientTools(call aipapi.Call) bool {
	tc := call.ToolChoice
	if (tc.Mode != "" && tc.Mode != aipapi.ToolChoiceAuto) || tc.Name != "" || len(tc.AllowedTools) != 0 {
		return false
	}
	for _, item := range call.Items {
		if item.Kind == aipapi.ItemKindToolCall || item.Kind == aipapi.ItemKindToolResult || item.ToolCall != nil || item.ToolResult != nil {
			return false
		}
		for _, part := range item.Content {
			if part.Kind == aipapi.ContentPartToolResult {
				return false
			}
		}
	}
	for _, messages := range [][]aipapi.Message{call.Instructions, call.Messages} {
		for _, message := range messages {
			if message.Role == aipapi.RoleTool {
				return false
			}
			for _, part := range message.Parts {
				if part.Kind == aipapi.PartToolResult || part.ToolCallID != "" {
					return false
				}
			}
		}
	}
	return true
}

func waiveOptionalClientTools(in *aipapi.CandidateAdmissionInput, baselineOptional bool) bool {
	if _, supported := in.BackendCaps[aipapi.CapabilityTools]; supported {
		return false
	}
	frozenToolRequirement := in.FrozenRequirements != nil && slices.Contains(in.FrozenRequirements.Capabilities, aipapi.CapabilityTools)
	if (frozenToolRequirement && !baselineOptional) || (!frozenToolRequirement && len(in.Call.Tools) == 0) || !canOmitClientTools(in.Call) {
		return false
	}
	if frozenToolRequirement {
		frozen := *in.FrozenRequirements
		frozen.Capabilities = slices.DeleteFunc(slices.Clone(frozen.Capabilities), func(c aipapi.Capability) bool {
			return c == aipapi.CapabilityTools
		})
		in.FrozenRequirements = &frozen
	}
	return stripClientToolDeclarations(&in.Call)
}

func withOptionalClientToolsDowngrade(res aipapi.CandidateAdmissionResult, dropped bool) aipapi.CandidateAdmissionResult {
	if dropped && res.Kind != aipapi.NegotiationReject {
		res.Kind = aipapi.NegotiationDowngrade
		res.Capability.Kind = aipapi.NegotiationDowngrade
		res.Capability.Downgraded = append(res.Capability.Downgraded, aipapi.CapabilityTools)
	}
	return res
}

// StripOptionalClientTools applies a negotiated omission to an attempt copy.
func StripOptionalClientTools(call *aipapi.Call, res aipapi.NegotiationResult) bool {
	return res.Kind == aipapi.NegotiationDowngrade && slices.Contains(res.Downgraded, aipapi.CapabilityTools) && stripClientToolDeclarations(call)
}

func stripClientToolDeclarations(call *aipapi.Call) bool {
	if len(call.Tools) == 0 {
		return false
	}
	call.Tools = nil
	call.ToolChoice = aipapi.ToolChoice{}
	return true
}
