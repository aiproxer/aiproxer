package aipapi

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// ErrProjectionNotRepresentable is returned when a projector cannot represent call semantics in the target view.
var ErrProjectionNotRepresentable = errors.New("aipapi: projection not representable")

// ProjectionReason identifies stable projector rejection causes.
type ProjectionReason string

const (
	ProjectionReasonConflictingAuthority ProjectionReason = "conflicting_authority"
	ProjectionReasonAssistantPhase       ProjectionReason = "assistant_phase"
	ProjectionReasonItemReference        ProjectionReason = "item_reference"
	ProjectionReasonCompaction           ProjectionReason = "compaction"
	ProjectionReasonOpaqueExtension      ProjectionReason = "opaque_extension"
	ProjectionReasonVideoInput           ProjectionReason = "video_input"
	ProjectionReasonAnnotation           ProjectionReason = "annotation"
	ProjectionReasonAssistantMediaRef    ProjectionReason = "assistant_media_ref"
	ProjectionReasonReasoningReplay      ProjectionReason = "reasoning_replay"
	ProjectionReasonUnsupportedContent   ProjectionReason = "unsupported_content"
	ProjectionReasonUnsupportedItemKind  ProjectionReason = "unsupported_item_kind"
	ProjectionReasonRefusal              ProjectionReason = "refusal"
	ProjectionReasonSummary              ProjectionReason = "summary"
)

// ProjectionError records a deterministic all-or-nothing projector failure.
type ProjectionError struct {
	Reason ProjectionReason
	Field  string
	Detail string
}

func (e *ProjectionError) Error() string {
	if e == nil {
		return ErrProjectionNotRepresentable.Error()
	}
	msg := string(e.Reason)
	if e.Field != "" {
		msg = fmt.Sprintf("%s at %s", msg, e.Field)
	}
	if e.Detail != "" {
		msg = fmt.Sprintf("%s: %s", msg, e.Detail)
	}
	return msg
}

func (e *ProjectionError) Unwrap() error { return ErrProjectionNotRepresentable }

// IsProjectionError reports whether err is or wraps a ProjectionError.
func IsProjectionError(err error) bool {
	var pe *ProjectionError
	return errors.As(err, &pe)
}

func projectionErr(reason ProjectionReason, field, detail string) error {
	return &ProjectionError{Reason: reason, Field: field, Detail: detail}
}

// LegacyProjectionTarget describes the portable intersection a legacy-message backend can consume.
type LegacyProjectionTarget struct {
	Caps                     BackendCaps
	ReplaySupport            ReasoningReplaySupport
	SupportsPhase            bool
	SupportsItemReferences   bool
	SupportsCompaction       bool
	SupportsVideoInput       bool
	SupportsOpaqueExtensions bool
	SupportsAnnotations      bool
	SupportsAssistantRefs    bool
	SupportsSummaries        bool
	SupportedExtensions      []ExtensionRequirement
}

// LegacyProjectionResult is the deterministic legacy-message view produced from item authority.
type LegacyProjectionResult struct {
	Instructions []Message
	Messages     []Message
	Requirements ProtocolRequirements
}

// OrderedItemProjectionTarget describes the ordered-item surface an OpenResponses-style backend accepts.
type OrderedItemProjectionTarget struct {
	SupportsCallExtensions bool
	SupportedExtensions    []ExtensionRequirement
}

// DefaultLegacyProjectionTarget returns the portable intersection shared by existing legacy backends.
func DefaultLegacyProjectionTarget(caps BackendCaps, replay ReasoningReplaySupport) LegacyProjectionTarget {
	return LegacyProjectionTargetFromCaps(caps, replay)
}

// LegacyProjectionTargetFromCaps derives projection feature flags from backend capabilities.
func LegacyProjectionTargetFromCaps(caps BackendCaps, replay ReasoningReplaySupport) LegacyProjectionTarget {
	return LegacyProjectionTarget{
		Caps:          caps,
		ReplaySupport: replay,
		// Legacy message projection has no phase carrier; never advertise phase support.
		SupportsPhase:            false,
		SupportsItemReferences:   capsHas(caps, CapabilityItemReferences),
		SupportsCompaction:       capsHas(caps, CapabilityCompaction),
		SupportsVideoInput:       capsHas(caps, CapabilityVideoInput),
		SupportsOpaqueExtensions: capsHas(caps, CapabilityOpaqueExtensions),
		SupportsAnnotations:      capsHas(caps, CapabilityAnnotations),
		SupportsAssistantRefs:    capsHas(caps, CapabilityAssistantMediaRefs),
		SupportsSummaries:        capsHas(caps, CapabilityStructuredOutputs),
	}
}

func capsHas(caps BackendCaps, targetCap Capability) bool {
	if caps == nil {
		return false
	}
	_, ok := caps[targetCap]
	return ok
}

// DefaultOrderedItemProjectionTarget returns the default OpenResponses ordered-item constructor target.
func DefaultOrderedItemProjectionTarget() OrderedItemProjectionTarget {
	return OrderedItemProjectionTarget{}
}

// OrderedItemProjectionTargetFromCaps derives ordered-item constructor flags from backend capabilities.
func OrderedItemProjectionTargetFromCaps(caps BackendCaps) OrderedItemProjectionTarget {
	return OrderedItemProjectionTarget{
		SupportsCallExtensions: capsHas(caps, CapabilityOpaqueExtensions),
	}
}

// ProjectItemsToLegacyView projects an item-authority call into a legacy message-authority view.
// It returns a complete representation or an error; partial results are forbidden.
func ProjectItemsToLegacyView(call Call, target LegacyProjectionTarget) (LegacyProjectionResult, error) {
	return projectItemsToLegacyView(call, target, false, nil)
}

func projectItemsToLegacyView(call Call, target LegacyProjectionTarget, retainsSidecar bool, positions *[]AuthorityPosition) (LegacyProjectionResult, error) {
	if !call.HasItemAuthority() {
		return LegacyProjectionResult{}, projectionErr(ProjectionReasonConflictingAuthority, "Items", "item authority required")
	}
	if err := call.Validate(); err != nil {
		return LegacyProjectionResult{}, err
	}
	if err := validateProjectionSemanticExtensions(call, target.SupportedExtensions, retainsSidecar); err != nil {
		return LegacyProjectionResult{}, err
	}
	instructions := cloneMessages(call.Instructions)
	var messages []Message
	inLeadingInstructions := len(call.Instructions) == 0
	if positions != nil {
		for i := range call.Instructions {
			*positions = append(*positions, AuthorityPosition{AuthorityInstructions, i})
		}
	}
	for i, item := range call.Items {
		field := fmt.Sprintf("Items[%d]", i)
		if err := checkItemLegacyRepresentable(item, field, target); err != nil {
			return LegacyProjectionResult{}, err
		}
		var msg Message
		switch item.Kind {
		case ItemKindMessage:
			msg.Role = item.Role
			parts, err := contentPartsToLegacyParts(item.Content)
			if errors.Is(err, ErrContentBlobRead) {
				return LegacyProjectionResult{}, fmt.Errorf("%s: %w", field, err)
			}
			if err != nil {
				return LegacyProjectionResult{}, projectionErr(ProjectionReasonUnsupportedContent, field, err.Error())
			}
			msg.Parts = parts
		case ItemKindToolCall:
			if item.ToolCall == nil {
				return LegacyProjectionResult{}, projectionErr(ProjectionReasonUnsupportedItemKind, field, "missing tool call payload")
			}
			arguments := jsoncodec.RawMessage(item.ToolCall.Arguments)
			if item.ToolCall.CustomTool {
				if item.ToolCall.CustomArgumentJSON != "" {
					arguments = jsoncodec.RawMessage(item.ToolCall.CustomArgumentJSON)
				} else {
					arguments, _ = jsoncodec.Marshal(item.ToolCall.Arguments)
				}
			} else if !jsoncodec.Valid(arguments) {
				return LegacyProjectionResult{}, projectionErr(ProjectionReasonUnsupportedContent, field+".ToolCall.Arguments", "argument text has no legacy JSON document representation")
			}
			part := Part{
				Kind:               PartJSON,
				ToolCallID:         item.ToolCall.CallID,
				ToolName:           item.ToolCall.Name,
				Content:            arguments,
				CustomTool:         item.ToolCall.CustomTool,
				ProviderToolItemID: item.ToolCall.ProviderItemID,
			}
			msg = Message{Role: RoleAssistant, Parts: []Part{part}}
		case ItemKindToolResult:
			if item.ToolResult == nil {
				return LegacyProjectionResult{}, projectionErr(ProjectionReasonUnsupportedItemKind, field, "missing tool result payload")
			}
			parts, err := toolResultToLegacyParts(*item.ToolResult)
			if err != nil {
				return LegacyProjectionResult{}, projectionErr(ProjectionReasonUnsupportedContent, field+".ToolResult", err.Error())
			}
			msg = Message{Role: RoleTool, Parts: parts}
		case ItemKindReasoning:
			if item.Reasoning == nil || item.Reasoning.Reasoning == nil {
				return LegacyProjectionResult{}, projectionErr(ProjectionReasonUnsupportedItemKind, field, "missing reasoning payload")
			}
			msg = Message{
				Role:  RoleAssistant,
				Parts: []Part{{Kind: PartReasoning, Reasoning: cloneReasoningPart(item.Reasoning.Reasoning)}},
			}
		default:
			return LegacyProjectionResult{}, projectionErr(ProjectionReasonUnsupportedItemKind, field, string(item.Kind))
		}
		origin := AuthorityMessages
		if envelope := item.MessageEnvelope; envelope != nil {
			msg.Role = envelope.Role
			if envelope.Origin == MessageOriginInstructions {
				origin = AuthorityInstructions
			}
			if envelope.Index == 0 {
				owned := cloneMessageEnvelope(envelope)
				msg.Name, msg.Metadata = owned.Name, owned.Metadata
			}
			if envelope.Count > 1 && positions != nil {
				*positions = nil
				positions = nil
			}
		} else if inLeadingInstructions && (msg.Role == RoleSystem || msg.Role == RoleDeveloper) {
			origin = AuthorityInstructions
		}
		destination := &messages
		if origin == AuthorityInstructions {
			destination = &instructions
		} else {
			inLeadingInstructions = false
		}
		if item.MessageEnvelope != nil && item.MessageEnvelope.Index > 0 {
			last := &(*destination)[len(*destination)-1]
			last.Parts = append(last.Parts, msg.Parts...)
		} else {
			*destination = append(*destination, msg)
		}
		if item.MessageEnvelope == nil || item.MessageEnvelope.Index == item.MessageEnvelope.Count-1 {
			if err := checkRefusalMessage((*destination)[len(*destination)-1], field); err != nil {
				return LegacyProjectionResult{}, err
			}
		}
		if positions != nil {
			*positions = append(*positions, AuthorityPosition{origin, len(*destination) - 1})
		}
	}
	out := LegacyProjectionResult{
		Instructions: append([]Message(nil), instructions...),
		Messages:     append([]Message(nil), messages...),
		Requirements: DeriveProtocolRequirements(call),
	}
	return out, nil
}

// ProjectLegacyToOrderedItems constructs native ordered items from a legacy message-authority call.
// It leaves message provenance unmarked; only candidate authority adaptation assigns envelopes.
func ProjectLegacyToOrderedItems(call Call, target OrderedItemProjectionTarget) ([]Item, ProtocolRequirements, error) {
	return projectLegacyToOrderedItems(call, target, orderedItemProjectionOptions{}, nil)
}

type orderedItemProjectionOptions struct {
	retainsSidecar           bool
	preserveMessageEnvelopes bool
}

func projectLegacyToOrderedItems(call Call, target OrderedItemProjectionTarget, options orderedItemProjectionOptions, positions *[]AuthorityPosition) ([]Item, ProtocolRequirements, error) {
	if call.HasItemAuthority() {
		return nil, ProtocolRequirements{}, projectionErr(ProjectionReasonConflictingAuthority, "Items", "legacy authority required")
	}
	if err := validateProjectionSemanticExtensions(call, target.SupportedExtensions, options.retainsSidecar); err != nil {
		return nil, ProtocolRequirements{}, err
	}
	if len(call.Messages) == 0 && len(call.Instructions) == 0 {
		return nil, ProtocolRequirements{}, &ValidationError{Field: "Messages", Message: "at least one message is required"}
	}
	if err := call.Validate(); err != nil {
		return nil, ProtocolRequirements{}, err
	}
	filteredExt := filterInternalExtensions(call.Extensions)
	if len(filteredExt) > 0 && !target.SupportsCallExtensions {
		return nil, ProtocolRequirements{}, projectionErr(ProjectionReasonOpaqueExtension, "Extensions", "call extensions not supported")
	}
	extKeys := sortedMapKeys(filteredExt)
	for _, key := range extKeys {
		if err := matchExtensionRequirement(ExtensionRequirement{Namespace: "call", Type: key}, target.SupportedExtensions); err != nil {
			return nil, ProtocolRequirements{}, projectionErr(ProjectionReasonOpaqueExtension, "Extensions."+key, err.Error())
		}
	}

	var items []Item
	seq := 0
	nextID := func(prefix string) string {
		id := fmt.Sprintf("%s-%d", prefix, seq)
		seq++
		return id
	}
	seenCalls := make(map[string]int)
	appendToolResult := func(p Part, field string) (bool, error) {
		result, err := toolResultFromLegacyPart(p)
		if err != nil {
			return false, fmt.Errorf("%s: %w", field, err)
		}
		items = append(items, Item{
			Kind: ItemKindToolResult, ID: nextID("tool-result"),
			Status: ItemStatusCompleted, ToolResult: result,
		})
		return seenCalls[result.CallID] != 1, nil
	}
	appendMessageItem := func(role Role, parts []Part, field string, base int) error {
		for i, p := range parts {
			if p.ContentBlob != nil {
				return projectionErr(ProjectionReasonUnsupportedContent, fmt.Sprintf("%s.Parts[%d]", field, base+i), "raw tool-result blobs require a tool message for ordered projection")
			}
		}
		items = append(items, Item{
			Kind:    ItemKindMessage,
			ID:      nextID("msg"),
			Status:  ItemStatusCompleted,
			Role:    role,
			Content: partsToContentParts(parts),
		})
		return nil
	}
	// appendSplitMessage emits one message's parts as message items split
	// around tool-result items, preserving order. base offsets in segment
	// error fields always name source part indices, never segment-relative
	// ones.
	appendSplitMessage := func(role Role, parts []Part, field string) (bool, error) {
		var unavailable bool
		var msgParts []Part
		segStart := 0
		flush := func() error {
			if len(msgParts) == 0 {
				return nil
			}
			err := appendMessageItem(role, msgParts, field, segStart)
			msgParts = nil
			return err
		}
		for pi, p := range parts {
			if p.Kind != PartToolResult {
				if len(msgParts) == 0 {
					segStart = pi
				}
				msgParts = append(msgParts, p)
				continue
			}
			if err := flush(); err != nil {
				return false, err
			}
			u, err := appendToolResult(p, fmt.Sprintf("%s.Parts[%d]", field, pi))
			if err != nil {
				return false, err
			}
			unavailable = unavailable || u
		}
		return unavailable, flush()
	}
	for i, msg := range call.Instructions {
		start := len(items)
		if positions != nil {
			*positions = append(*positions, AuthorityPosition{AuthorityItems, len(items)})
		}
		if err := appendMessageItem(msg.Role, msg.Parts, fmt.Sprintf("Instructions[%d]", i), 0); err != nil {
			return nil, ProtocolRequirements{}, err
		}
		if options.preserveMessageEnvelopes {
			SetMessageEnvelopes(items[start:], msg, MessageOriginInstructions)
		}
	}
	for mi, msg := range call.Messages {
		start := len(items)
		groupUnavailable := false
		field := fmt.Sprintf("Messages[%d]", mi)
		switch msg.Role {
		case RoleTool:
			for pi, p := range msg.Parts {
				if p.Kind != PartToolResult {
					return nil, ProtocolRequirements{}, projectionErr(ProjectionReasonUnsupportedContent, field, "tool role requires tool_result parts")
				}
				unavailable, err := appendToolResult(p, fmt.Sprintf("%s.Parts[%d]", field, pi))
				if err != nil {
					return nil, ProtocolRequirements{}, err
				}
				groupUnavailable = groupUnavailable || unavailable
			}
		case RoleUser:
			// User-role tool results (Anthropic tool_result blocks, Gemini
			// functionResponse parts) split into correlated items at any
			// position, mirroring the assistant split below; the remaining
			// parts keep their order as message items.
			unavailable, err := appendSplitMessage(msg.Role, msg.Parts, field)
			if err != nil {
				return nil, ProtocolRequirements{}, err
			}
			groupUnavailable = groupUnavailable || unavailable
		case RoleAssistant:
			var msgParts []Part
			segStart := 0
			for pi, p := range msg.Parts {
				pf := fmt.Sprintf("%s.Parts[%d]", field, pi)
				switch p.Kind {
				case PartJSON:
					if p.ToolCallID == "" || p.ToolName == "" {
						return nil, ProtocolRequirements{}, projectionErr(ProjectionReasonUnsupportedContent, pf, "tool call part requires id and name")
					}
					if len(msgParts) > 0 {
						if err := appendMessageItem(RoleAssistant, msgParts, field, segStart); err != nil {
							return nil, ProtocolRequirements{}, err
						}
						msgParts = nil
					}
					arguments := string(p.Content)
					var customArgumentJSON string
					if p.CustomTool {
						decoded, err := decodeCustomArgumentText(p.Content)
						if err != nil {
							return nil, ProtocolRequirements{}, projectionErr(ProjectionReasonUnsupportedContent, pf, err.Error())
						}
						arguments = decoded
						customArgumentJSON = string(p.Content)
					}
					items = append(items, Item{
						Kind:   ItemKindToolCall,
						ID:     nextID("tool-call"),
						Status: ItemStatusCompleted,
						ToolCall: &ToolCallItem{
							CallID:             p.ToolCallID,
							Name:               p.ToolName,
							Arguments:          arguments,
							CustomArgumentJSON: customArgumentJSON,
							CustomTool:         p.CustomTool,
							ProviderItemID:     p.ProviderToolItemID,
						},
					})
					if seenCalls[p.ToolCallID] != 0 {
						groupUnavailable = true
					}
					seenCalls[p.ToolCallID]++
				case PartToolResult:
					if len(msgParts) > 0 {
						if err := appendMessageItem(RoleAssistant, msgParts, field, segStart); err != nil {
							return nil, ProtocolRequirements{}, err
						}
						msgParts = nil
					}
					unavailable, err := appendToolResult(p, pf)
					if err != nil {
						return nil, ProtocolRequirements{}, err
					}
					groupUnavailable = groupUnavailable || unavailable
				default:
					if len(msgParts) == 0 {
						segStart = pi
					}
					msgParts = append(msgParts, p)
				}
			}
			if len(msgParts) > 0 {
				if err := appendMessageItem(RoleAssistant, msgParts, field, segStart); err != nil {
					return nil, ProtocolRequirements{}, err
				}
			}
		default:
			// System/developer (and any other) messages split tool results
			// exactly like user messages. The instructions region above is
			// deliberately unchanged: tool results there are semantically
			// orphaned, and splitting would manufacture invalid items.
			unavailable, err := appendSplitMessage(msg.Role, msg.Parts, field)
			if err != nil {
				return nil, ProtocolRequirements{}, err
			}
			groupUnavailable = groupUnavailable || unavailable
		}
		if options.preserveMessageEnvelopes {
			SetMessageEnvelopes(items[start:], msg, MessageOriginMessages)
			if groupUnavailable {
				for j := start; j < len(items); j++ {
					items[j].MessageEnvelope.ToolCorrelationUnavailable = true
				}
			}
		}
		if positions != nil {
			if len(items) != start+1 || items[start].Kind != ItemKindMessage || items[start].Role != msg.Role {
				*positions = nil
				positions = nil
			} else {
				*positions = append(*positions, AuthorityPosition{AuthorityItems, start})
			}
		}
	}
	req := DeriveProtocolRequirements(call)
	return items, req, nil
}

func checkItemLegacyRepresentable(item Item, field string, target LegacyProjectionTarget) error {
	switch item.Kind {
	case ItemKindItemReference:
		if !target.SupportsItemReferences {
			return projectionErr(ProjectionReasonItemReference, field, "item references not supported")
		}
	case ItemKindCompaction:
		if !target.SupportsCompaction {
			return projectionErr(ProjectionReasonCompaction, field, "compaction not supported")
		}
	case ItemKindExtension:
		if !target.SupportsOpaqueExtensions {
			return projectionErr(ProjectionReasonOpaqueExtension, field, "opaque extensions not supported")
		}
		if err := matchExtensionRequirement(extensionFromItem(item.Extension), target.SupportedExtensions); err != nil {
			return projectionErr(ProjectionReasonOpaqueExtension, field, err.Error())
		}
	}
	if item.Phase != "" {
		return projectionErr(ProjectionReasonAssistantPhase, field+".Phase", string(item.Phase))
	}
	for j, cp := range item.Content {
		cf := fmt.Sprintf("%s.Content[%d]", field, j)
		switch cp.Kind {
		case ContentPartVideoRef:
			if !target.SupportsVideoInput {
				return projectionErr(ProjectionReasonVideoInput, cf, "video input not supported")
			}
		case ContentPartExtension:
			return projectionErr(ProjectionReasonOpaqueExtension, cf, "opaque extension content parts have no legacy carrier")
		case ContentPartAnnotation:
			if !target.SupportsAnnotations {
				return projectionErr(ProjectionReasonAnnotation, cf, "annotations not supported")
			}
		case ContentPartAssistantRef:
			if !target.SupportsAssistantRefs {
				return projectionErr(ProjectionReasonAssistantMediaRef, cf, "assistant media refs not supported")
			}
		case ContentPartRefusal:
			if !capsHas(target.Caps, CapabilityAssistantRefusal) {
				return projectionErr(ProjectionReasonRefusal, cf, "target cannot preserve assistant refusal content")
			}
		case ContentPartSummary:
			return projectionErr(ProjectionReasonSummary, cf, "summary has no legacy carrier")
		case ContentPartReasoning:
			if cp.Reasoning != nil {
				if err := checkReasoningReplay(cp.Reasoning.Dialect, target.ReplaySupport); err != nil {
					return projectionErr(ProjectionReasonReasoningReplay, cf+".Reasoning", err.Error())
				}
			}
		default:
		}
	}
	if item.Reasoning != nil && item.Reasoning.Reasoning != nil {
		if err := checkReasoningReplay(item.Reasoning.Reasoning.Dialect, target.ReplaySupport); err != nil {
			return projectionErr(ProjectionReasonReasoningReplay, field+".Reasoning", err.Error())
		}
	}
	if item.ToolResult != nil {
		for j, cp := range item.ToolResult.Parts {
			if cp.Kind == ContentPartReasoning && cp.Reasoning != nil {
				cf := fmt.Sprintf("%s.ToolResult.Parts[%d].Reasoning", field, j)
				if err := checkReasoningReplay(cp.Reasoning.Dialect, target.ReplaySupport); err != nil {
					return projectionErr(ProjectionReasonReasoningReplay, cf, err.Error())
				}
			}
		}
	}
	return nil
}

func checkReasoningReplay(d ReasoningDialect, replay ReasoningReplaySupport) error {
	d = NormalizeReasoningDialect(d)
	if d == "" {
		return errors.New("reasoning dialect required")
	}
	if slices.Contains(NormalizeReasoningDialects(replay.Dialects), d) {
		return nil
	}
	return fmt.Errorf("unsupported reasoning dialect %q", d)
}

func extensionFromItem(ext *OpaqueExtension) ExtensionRequirement {
	if ext == nil {
		return ExtensionRequirement{}
	}
	return ExtensionRequirement{
		Namespace:   ext.Namespace,
		Type:        ext.Type,
		Implementor: ext.Implementor,
	}
}

// validateProjectionSemanticExtensions permits the two request-side cache
// sidecars only when the target declares each exact identity. The adapted call
// retains semantic extensions through CloneCall; every other semantic residual
// still makes the projection all-or-nothing.
func validateProjectionSemanticExtensions(call Call, supported []ExtensionRequirement, retainsSidecar bool) error {
	for _, ext := range call.SemanticExtensions {
		var requirement ExtensionRequirement
		switch {
		case isAutomaticCacheControlExtension(ext):
			requirement = AutomaticCacheControlRequirement()
		case isOrderedCacheBreakpointsExtension(ext):
			requirement = OrderedCacheBreakpointRequirement()
		default:
			return projectionErr(ProjectionReasonOpaqueExtension, "SemanticExtensions", "semantic residual has no projection authority")
		}
		if !retainsSidecar {
			return projectionErr(ProjectionReasonOpaqueExtension, "SemanticExtensions", "semantic residual has no projection authority")
		}
		if err := matchExtensionRequirement(requirement, supported); err != nil {
			return projectionErr(ProjectionReasonOpaqueExtension, "SemanticExtensions", err.Error())
		}
	}
	return nil
}

func matchExtensionRequirement(req ExtensionRequirement, supported []ExtensionRequirement) error {
	norm := normalizeExtensionRequirements([]ExtensionRequirement{req})
	if len(norm) == 0 {
		return errors.New("invalid extension requirement")
	}
	req = norm[0]
	for _, s := range normalizeExtensionRequirements(supported) {
		if extensionKey(s) == extensionKey(req) {
			return nil
		}
	}
	return fmt.Errorf("unsupported extension %s/%s", req.Namespace, req.Type)
}

func contentPartsToLegacyParts(parts []ContentPart) ([]Part, error) {
	out := make([]Part, 0, len(parts))
	for i, cp := range parts {
		field := fmt.Sprintf("Content[%d]", i)
		switch cp.Kind {
		case ContentPartText:
			out = append(out, Part{Kind: PartText, Text: cp.Text, TextBlob: cp.TextBlob})
		case ContentPartImageRef:
			p := Part{Kind: PartImageRef, ImageRef: cp.ImageRef, ImageMIME: cp.ImageMIME}
			if cp.Annotation != nil && len(cp.Annotation.Data) > 0 {
				p.Content = append(jsoncodec.RawMessage(nil), cp.Annotation.Data...)
			}
			out = append(out, p)
		case ContentPartFileRef:
			if cp.FileRef == "" {
				return nil, fmt.Errorf("%s: inline file data has no legacy carrier", field)
			}
			out = append(out, FilePart(cp.FileRef, cp.FileMIME, cp.FileName))
		case ContentPartRefusal:
			out = append(out, Part{Kind: PartRefusal, Text: cp.Refusal, TextBlob: cp.RefusalBlob, ChatRefusalContent: cp.ChatRefusalContent})
		case ContentPartReasoning:
			out = append(out, Part{Kind: PartReasoning, Reasoning: cloneReasoningPart(cp.Reasoning)})
		case ContentPartJSON:
			raw := jsoncodec.RawMessage(cp.Text)
			if err := loadBlob(&raw, &cp.TextBlob, "ContentPart.Text"); err != nil {
				return nil, err
			}
			out = append(out, Part{Kind: PartJSON, Content: raw})
		case ContentPartSummary:
			return nil, fmt.Errorf("%s: summary has no legacy carrier", field)
		case ContentPartToolResult:
			out = append(out, Part{Kind: PartToolResult, Text: cp.Text, TextBlob: cp.TextBlob})
		case ContentPartExtension:
			return nil, fmt.Errorf("%s: opaque extension content part has no legacy carrier", field)
		default:
			return nil, fmt.Errorf("%s: unsupported content kind %q", field, cp.Kind)
		}
	}
	return out, nil
}

func toolResultToLegacyParts(tr ToolResultItem) ([]Part, error) {
	if tr.CustomOutputLen() > 0 {
		return []Part{{
			Kind: PartToolResult, ToolCallID: tr.CallID, ToolName: tr.Name,
			CustomTool: true, ProviderToolItemID: tr.ProviderItemID,
			Content: append(jsoncodec.RawMessage(nil), tr.CustomOutput...), ContentBlob: tr.CustomOutputBlob,
		}}, nil
	}
	if tr.RawOutput {
		content := []byte(tr.Output)
		if tr.OutputBlob != nil {
			content = nil
		}
		return []Part{{Kind: PartToolResult, ToolCallID: tr.CallID, ToolName: tr.Name, Content: content, ContentBlob: tr.OutputBlob}}, nil
	}
	if tr.OutputLen() > 0 || len(tr.Parts) == 0 {
		return []Part{{Kind: PartToolResult, ToolCallID: tr.CallID, ToolName: tr.Name, Text: tr.Output, TextBlob: tr.OutputBlob}}, nil
	}
	var out []Part
	for i, cp := range tr.Parts {
		switch cp.Kind {
		case ContentPartText:
			out = append(out, Part{Kind: PartToolResult, ToolCallID: tr.CallID, ToolName: tr.Name, Text: cp.Text, TextBlob: cp.TextBlob})
		default:
			return nil, fmt.Errorf("toolresult.parts[%d]: unsupported structured tool output kind %q", i, cp.Kind)
		}
	}
	return out, nil
}

// RequiresProjectionAdaptation reports whether call authority differs from the candidate view.
func RequiresProjectionAdaptation(call Call, caps BackendCaps) bool {
	return call.HasItemAuthority() != capsHas(caps, CapabilityOrderedItems)
}

// AdaptCallForCandidate projects the call into the candidate's authority/view when required.
func AdaptCallForCandidate(call Call, target LegacyProjectionTarget) (Call, error) {
	return adaptCallWithPositions(call, target.Caps, target, nil)
}

// AdaptCallForCandidateWithPositions returns the same adapted call and, when
// conversion preserves a one-to-one occurrence correspondence, the destination
// of each source occurrence in source order. Nil means no such correspondence.
func AdaptCallForCandidateWithPositions(call Call, target LegacyProjectionTarget) (Call, []AuthorityPosition, error) {
	var positions []AuthorityPosition
	out, err := adaptCallWithPositions(call, target.Caps, target, &positions)
	if err != nil {
		return Call{}, nil, err
	}
	return out, positions, nil
}

func adaptCallWithPositions(call Call, caps BackendCaps, target LegacyProjectionTarget, positions *[]AuthorityPosition) (Call, error) {
	view, err := projectCandidateView(call, caps, target, positions)
	if err != nil || !RequiresProjectionAdaptation(call, caps) {
		return view, err
	}
	call.Instructions, call.Messages, call.Items = nil, nil, nil
	out := CloneCall(call)
	out.Instructions, out.Messages, out.Items = view.Instructions, view.Messages, view.Items
	return out, nil
}

// projectCandidateView borrows the envelope for synchronous read-only checks.
func projectCandidateView(call Call, caps BackendCaps, target LegacyProjectionTarget, positions *[]AuthorityPosition) (Call, error) {
	if !RequiresProjectionAdaptation(call, caps) {
		return call, nil
	}
	if call.HasItemAuthority() {
		proj, err := projectItemsToLegacyView(call, target, true, positions)
		if err != nil {
			return Call{}, err
		}
		call.Items, call.Instructions, call.Messages = nil, proj.Instructions, proj.Messages
		return call, nil
	}
	orderedTarget := OrderedItemProjectionTargetFromCaps(caps)
	orderedTarget.SupportedExtensions = append([]ExtensionRequirement(nil), target.SupportedExtensions...)
	orderedTarget.SupportsCallExtensions = target.SupportsOpaqueExtensions
	items, _, err := projectLegacyToOrderedItems(call, orderedTarget, orderedItemProjectionOptions{
		retainsSidecar: true, preserveMessageEnvelopes: true,
	}, positions)
	if err != nil {
		return Call{}, err
	}
	call.Instructions, call.Messages, call.Items = nil, nil, items
	return call, nil
}

// CheckProjectionFeasibility verifies that call semantics can be projected into target before upstream work.
func CheckProjectionFeasibility(call Call, target LegacyProjectionTarget) error {
	_, err := projectCandidateView(call, target.Caps, target, nil)
	return err
}

func sortedMapKeys(m map[string]jsoncodec.RawMessage) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func filterInternalExtensions(m map[string]jsoncodec.RawMessage) map[string]jsoncodec.RawMessage {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]jsoncodec.RawMessage, len(m))
	for k, v := range m {
		if isNonProtocolExtensionKey(k) {
			continue
		}
		out[k] = v
	}
	return out
}

// RequirementsRejectError records hard rejects from exact requirement matching.
type RequirementsRejectError struct {
	MissingCaps       []Capability
	MissingDialects   []DialectRequirement
	MissingExtensions []ExtensionRequirement
}

func (e *RequirementsRejectError) Error() string {
	parts := []string{"protocol requirements not satisfied"}
	if len(e.MissingCaps) > 0 {
		names := make([]string, 0, len(e.MissingCaps))
		for _, c := range e.MissingCaps {
			names = append(names, string(c))
		}
		slices.Sort(names)
		parts = append(parts, "missing capabilities: "+strings.Join(names, ", "))
	}
	if len(e.MissingDialects) > 0 {
		parts = append(parts, fmt.Sprintf("missing dialects: %d", len(e.MissingDialects)))
	}
	if len(e.MissingExtensions) > 0 {
		parts = append(parts, fmt.Sprintf("missing extensions: %d", len(e.MissingExtensions)))
	}
	return strings.Join(parts, "; ")
}

func (e *RequirementsRejectError) Unwrap() error { return ErrCapabilityReject }

// decodeCustomArgumentText decodes the freeform custom-tool carrier without
// forcing the caller's common-path string to escape through a pointer.
func decodeCustomArgumentText(content []byte) (string, error) {
	if !utf8.Valid(content) {
		return "", errors.New("custom tool argument text contains invalid UTF-8")
	}
	var decoded string
	if err := jsoncodec.Unmarshal(content, &decoded); err != nil {
		return "", err
	}
	return decoded, nil
}
