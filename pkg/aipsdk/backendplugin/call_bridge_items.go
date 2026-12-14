package backendplugin

import (
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func applyInvocationWireToCall(call *aipapi.Call, inv Invocation) error {
	if inv.Operation != "" {
		call.Invocation.Operation = aipapi.Operation(inv.Operation)
	}
	if inv.DeliveryMode != "" {
		call.Invocation.DeliveryMode = aipapi.DeliveryMode(inv.DeliveryMode)
	}
	if inv.TransportMode != "" {
		call.Invocation.TransportMode = aipapi.TransportMode(inv.TransportMode)
	}
	if pck := strings.TrimSpace(inv.PromptCacheKey); pck != "" {
		call.PromptCacheKey = pck
	}
	items, err := itemsFromInvocationDTO(inv.Items)
	if err != nil {
		return err
	}
	call.Items = items
	return nil
}

func itemsFromInvocationDTO(in []InvocationItem) ([]aipapi.Item, error) {
	out := make([]aipapi.Item, 0, len(in))
	for i, item := range in {
		mapped, err := itemFromInvocationDTO(item, invocationItem(i))
		if err != nil {
			return nil, err
		}
		out = append(out, mapped)
	}
	return out, nil
}

func itemFromInvocationDTO(item InvocationItem, field invocationItemPath) (aipapi.Item, error) {
	out := aipapi.Item{
		Kind:   aipapi.ItemKind(item.Kind),
		ID:     item.ID,
		Status: aipapi.ItemStatus(item.Status),
		Phase:  aipapi.AssistantPhase(item.Phase),
	}
	if item.Role != "" && strings.ToLower(strings.TrimSpace(item.Kind)) != "tool_result" {
		out.Role = item.Role
	}
	if len(item.Content) > 0 {
		out.Content = make([]aipapi.ContentPart, 0, len(item.Content))
	}
	for j, cp := range item.Content {
		part, err := contentPartFromInvocationDTO(cp, field.contentPart(j))
		if err != nil {
			return aipapi.Item{}, err
		}
		out.Content = append(out.Content, part)
	}
	if item.ToolCall != nil {
		out.ToolCall = &aipapi.ToolCallItem{
			CallID:    item.ToolCall.CallID,
			Name:      item.ToolCall.Name,
			Arguments: item.ToolCall.Arguments,
		}
	}
	if item.ToolResult != nil {
		tr := &aipapi.ToolResultItem{
			CallID:    item.ToolResult.CallID,
			Name:      item.ToolResult.Name,
			RawOutput: item.ToolResult.RawOutput,
		}
		if item.ToolResult.Output != nil {
			tr.Output = *item.ToolResult.Output
		}
		if len(item.ToolResult.StructuredParts) > 0 {
			tr.Parts = make([]aipapi.ContentPart, 0, len(item.ToolResult.StructuredParts))
		}
		for j, cp := range item.ToolResult.StructuredParts {
			part, err := contentPartFromInvocationDTO(cp, field.structuredPart(j))
			if err != nil {
				return aipapi.Item{}, err
			}
			tr.Parts = append(tr.Parts, part)
		}
		out.ToolResult = tr
	}
	if item.ItemReference != nil {
		out.Reference = &aipapi.ItemReference{ID: item.ItemReference.ID}
	}
	if item.Reasoning != nil {
		out.Reasoning = &aipapi.ReasoningItem{Reasoning: reasoningPartFromInvocationItem(*item.Reasoning)}
	}
	if item.Compaction != nil {
		out.Compaction = &aipapi.CompactionItem{
			EncapsulatedID:   item.Compaction.EncapsulatedID,
			Dialect:          item.Compaction.Dialect,
			Implementor:      item.Compaction.Implementor,
			EncryptedContent: item.Compaction.EncryptedContent,
			Opaque:           item.Compaction.Opaque.Bytes(),
		}
	}
	if item.Extension != nil {
		out.Extension = &aipapi.OpaqueExtension{
			Namespace:   item.Extension.Namespace,
			Type:        item.Extension.Type,
			Implementor: item.Extension.Implementor,
			Direction:   item.Extension.Direction,
			Data:        item.Extension.Opaque.Bytes(),
		}
	}
	return out, nil
}

func contentPartFromInvocationDTO(cp InvocationContentPart, field invocationItemPath) (aipapi.ContentPart, error) {
	out := aipapi.ContentPart{Kind: mapContentPartKindToAipapi(cp.Kind)}
	switch cp.Kind {
	case PartKindText:
		if cp.Text == nil {
			return aipapi.ContentPart{}, fmt.Errorf("%w: %s requires text", ErrInvalidInvocation, field.String())
		}
		out.Text = *cp.Text
	case PartKindJSON:
		if cp.Text == nil {
			return aipapi.ContentPart{}, fmt.Errorf("%w: %s requires json text", ErrInvalidInvocation, field.String())
		}
		out.Text = *cp.Text
	case PartKindToolResult:
		if cp.Text == nil {
			return aipapi.ContentPart{}, fmt.Errorf("%w: %s requires tool result text", ErrInvalidInvocation, field.String())
		}
		out.Text = *cp.Text
	case PartKindImageRef:
		if cp.ImageRef == nil {
			return aipapi.ContentPart{}, fmt.Errorf("%w: %s requires image_ref", ErrInvalidInvocation, field.String())
		}
		out.ImageRef = *cp.ImageRef
		if cp.ImageMIME != nil {
			out.ImageMIME = *cp.ImageMIME
		}
	case PartKindFileRef:
		if cp.FileRef == nil && cp.FileData == nil {
			return aipapi.ContentPart{}, fmt.Errorf("%w: %s requires file_ref or file_data", ErrInvalidInvocation, field.String())
		}
		if cp.FileRef != nil {
			out.FileRef = *cp.FileRef
		}
		if cp.FileMIME != nil {
			out.FileMIME = *cp.FileMIME
		}
		if cp.FileName != nil {
			out.FileName = *cp.FileName
		}
		if cp.FileData != nil {
			out.FileData = *cp.FileData
		}
	case PartKindVideoRef:
		if cp.VideoRef == nil {
			return aipapi.ContentPart{}, fmt.Errorf("%w: %s requires video_ref", ErrInvalidInvocation, field.String())
		}
		out.VideoRef = *cp.VideoRef
		if cp.VideoMIME != nil {
			out.VideoMIME = *cp.VideoMIME
		}
	case PartKindRefusal:
		if cp.Refusal == nil {
			return aipapi.ContentPart{}, fmt.Errorf("%w: %s requires refusal", ErrInvalidInvocation, field.String())
		}
		out.Refusal = *cp.Refusal
	case PartKindSummary:
		if cp.Summary == nil {
			return aipapi.ContentPart{}, fmt.Errorf("%w: %s requires summary", ErrInvalidInvocation, field.String())
		}
		out.Summary = *cp.Summary
	case PartKindAssistantRef:
		if cp.AssistantRef == nil {
			return aipapi.ContentPart{}, fmt.Errorf("%w: %s requires assistant_ref", ErrInvalidInvocation, field.String())
		}
		out.AssistantRef = *cp.AssistantRef
	case PartKindReasoning:
		if cp.Reasoning == nil {
			return aipapi.ContentPart{}, fmt.Errorf("%w: %s requires reasoning", ErrInvalidInvocation, field.String())
		}
		out.Reasoning = reasoningPartFromInvocationPart(*cp.Reasoning)
	case PartKindAnnotation:
		if cp.AnnotationType == nil {
			return aipapi.ContentPart{}, fmt.Errorf("%w: %s requires annotation type", ErrInvalidInvocation, field.String())
		}
		ann := &aipapi.AnnotationPart{Type: *cp.AnnotationType}
		if cp.AnnotationData.State() == RawJSONValue {
			ann.Data = cp.AnnotationData.Bytes()
		}
		out.Annotation = ann
	case PartKindExtension:
		if cp.ExtensionType == nil {
			return aipapi.ContentPart{}, fmt.Errorf("%w: %s requires extension type", ErrInvalidInvocation, field.String())
		}
		ext := &aipapi.ExtensionContentPart{Type: *cp.ExtensionType}
		if cp.ExtensionNamespace != nil {
			ext.Namespace = *cp.ExtensionNamespace
		}
		if cp.ExtensionImplementor != nil {
			ext.Implementor = *cp.ExtensionImplementor
		}
		if cp.ExtensionData.State() == RawJSONValue {
			ext.Data = cp.ExtensionData.Bytes()
		}
		out.Extension = ext
	default:
		return aipapi.ContentPart{}, fmt.Errorf("%w: %s unsupported kind %q", ErrInvalidInvocation, field.String(), cp.Kind)
	}
	return out, nil
}

func reasoningPartFromInvocationItem(r InvocationReasoningItem) *aipapi.ReasoningPart {
	out := &aipapi.ReasoningPart{}
	if r.Dialect != nil {
		out.Dialect = aipapi.ReasoningDialect(*r.Dialect)
	}
	if r.Text != nil {
		out.Text = *r.Text
	}
	if r.Signature != nil {
		out.Signature = *r.Signature
	}
	if r.Opaque.State() == RawJSONValue {
		out.Opaque = r.Opaque.Bytes()
	}
	applyReasoningExactFields(r.Summary, r.Content, r.EncryptedContent, out)
	return out
}

// InvocationReasoningPart shares InvocationReasoningItem's field layout, so
// both DTOs map through the single implementation above; the conversion
// fails to compile if the layouts ever diverge.
func reasoningPartFromInvocationPart(r InvocationReasoningPart) *aipapi.ReasoningPart {
	return reasoningPartFromInvocationItem(InvocationReasoningItem(r))
}

func mapContentPartKindToAipapi(k PartKind) aipapi.ContentPartKind {
	switch k {
	case PartKindText:
		return aipapi.ContentPartText
	case PartKindJSON:
		return aipapi.ContentPartJSON
	case PartKindToolResult:
		return aipapi.ContentPartToolResult
	case PartKindImageRef:
		return aipapi.ContentPartImageRef
	case PartKindFileRef:
		return aipapi.ContentPartFileRef
	case PartKindVideoRef:
		return aipapi.ContentPartVideoRef
	case PartKindReasoning:
		return aipapi.ContentPartReasoning
	case PartKindRefusal:
		return aipapi.ContentPartRefusal
	case PartKindSummary:
		return aipapi.ContentPartSummary
	case PartKindAnnotation:
		return aipapi.ContentPartAnnotation
	case PartKindAssistantRef:
		return aipapi.ContentPartAssistantRef
	case PartKindExtension:
		return aipapi.ContentPartExtension
	default:
		return aipapi.ContentPartKind(k)
	}
}
