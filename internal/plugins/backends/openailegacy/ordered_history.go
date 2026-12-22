package openailegacy

import (
	"fmt"

	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/openai/openai-go/v3"
)

func buildOrderedChatMessages(call *aipapi.Call) ([]openai.ChatCompletionMessageParamUnion, error) {
	if err := call.Validate(); err != nil {
		return nil, err
	}
	out := make([]openai.ChatCompletionMessageParamUnion, 0, len(call.Instructions)+len(call.Items))
	if hasNamedInstructions(call.Instructions) {
		for _, message := range call.Instructions {
			param, err := messageToChatParam(message)
			if err != nil {
				return nil, err
			}
			out = append(out, param)
		}
	} else if instruction := aipapi.JoinInstructionText(call.Instructions); instruction != "" {
		out = append(out, openai.SystemMessage(instruction))
	}
	var pendingReasoning []aipapi.Part
	emitPendingReasoning := func() error {
		if len(pendingReasoning) == 0 {
			return nil
		}
		param, err := assistantChatMessageWithCalls(aipapi.Message{Role: aipapi.RoleAssistant, Parts: pendingReasoning}, nil)
		if err != nil {
			return err
		}
		out = append(out, param)
		pendingReasoning = nil
		return nil
	}
	for i := 0; i < len(call.Items); {
		count := 1
		if envelope := call.Items[i].MessageEnvelope; envelope != nil {
			count = envelope.Count
		}
		group := call.Items[i : i+count]
		message, calls, err := orderedChatGroup(group)
		if err != nil {
			return nil, fmt.Errorf("openailegacy: Items[%d]: %w", i, err)
		}
		if isBareReasoningGroup(group) || (group[0].MessageEnvelope == nil && isReasoningOnlyAssistantMessage(message, calls)) {
			// An unenveloped reasoning-only assistant group (for
			// example a Responses reasoning input item decoded by
			// the frontend as an embedded reasoning-only assistant
			// message) defers exactly like a bare reasoning item:
			// its parts fold onto the following assistant turn
			// below, emit as their own turn before a non-assistant
			// group, or stay their own turn at the tail. Mixed
			// groups never reach this branch. Envelope-grouped
			// reasoning-only turns keep their own turn: the
			// envelope is original-message provenance, not a
			// bare item awaiting its assistant turn.
			pendingReasoning = append(pendingReasoning, message.Parts...)
			i += count
			continue
		}
		if message.Role == aipapi.RoleAssistant && len(pendingReasoning) > 0 && message.Name == nil {
			// A bare reasoning item carries no original-message provenance:
			// it is a restored or native reasoning item whose turn is the
			// following assistant group. Chat spells reasoning as a field
			// on that turn's assistant message (strict thinking-mode
			// backends require reasoning_content on the tool-calling
			// message itself), so fold instead of inventing a separate
			// reasoning-only turn. Envelope-grouped reasoning-only
			// turns never defer into pendingReasoning, so they
			// never reach this fold as the folded side.
			message.Parts = append(append([]aipapi.Part{}, pendingReasoning...), message.Parts...)
			pendingReasoning = nil
		} else if err := emitPendingReasoning(); err != nil {
			return nil, fmt.Errorf("openailegacy: Items[%d]: %w", i, err)
		}
		if message.Role == aipapi.RoleAssistant {
			param, err := assistantChatMessageWithCalls(message, calls)
			if err != nil {
				return nil, err
			}
			out = append(out, param)
		} else {
			for _, separated := range protocols.SeparateLeadingUserToolResults([]aipapi.Message{message}) {
				param, err := messageToChatParam(separated)
				if err != nil {
					return nil, err
				}
				out = append(out, param)
			}
		}
		i += count
	}
	if err := emitPendingReasoning(); err != nil {
		return nil, err
	}
	return out, nil
}

func isBareReasoningGroup(group []aipapi.Item) bool {
	return len(group) == 1 && group[0].Kind == aipapi.ItemKindReasoning && group[0].MessageEnvelope == nil
}

func isReasoningOnlyAssistantMessage(message aipapi.Message, calls []openai.ChatCompletionMessageToolCallUnionParam) bool {
	if message.Role != aipapi.RoleAssistant || message.Name != nil || len(calls) != 0 || len(message.Parts) == 0 {
		return false
	}
	for _, part := range message.Parts {
		if part.Kind != aipapi.PartReasoning {
			return false
		}
	}
	return true
}

func orderedChatGroup(group []aipapi.Item) (aipapi.Message, []openai.ChatCompletionMessageToolCallUnionParam, error) {
	message := aipapi.Message{Role: group[0].Role}
	if envelope := group[0].MessageEnvelope; envelope != nil {
		message.Role, message.Name = envelope.Role, envelope.Name
	}
	var calls []openai.ChatCompletionMessageToolCallUnionParam
	for _, item := range group {
		if item.Phase != "" {
			return message, nil, fmt.Errorf("assistant phase is not supported by Chat")
		}
		switch item.Kind {
		case aipapi.ItemKindToolCall:
			message.Role = aipapi.RoleAssistant
			tool := item.ToolCall
			arguments := tool.Arguments
			if tool.CustomTool {
				wrapped, err := jsoncodec.Marshal(customToolInput{Input: arguments})
				if err != nil {
					return message, nil, err
				}
				arguments = string(wrapped)
			}
			calls = append(calls, openai.ChatCompletionMessageToolCallUnionParam{OfFunction: &openai.ChatCompletionMessageFunctionToolCallParam{
				ID: tool.CallID, Function: openai.ChatCompletionMessageFunctionToolCallFunctionParam{Name: tool.Name, Arguments: arguments},
			}})
		case aipapi.ItemKindToolResult:
			if message.Role == "" {
				message.Role = aipapi.RoleTool
			}
			result := item.ToolResult
			part := aipapi.Part{Kind: aipapi.PartToolResult, ToolCallID: result.CallID, ToolName: result.Name}
			switch {
			case result.CustomOutputLen() > 0:
				part.CustomTool, part.Content = true, result.CustomOutput
			case result.RawOutput:
				part.Content = jsoncodec.RawMessage(result.Output)
			case len(result.Parts) == 0 || result.Output != "":
				part.Text = result.Output
			default:
				for _, content := range result.Parts {
					if content.Kind != aipapi.ContentPartText {
						return message, nil, fmt.Errorf("structured tool result is not supported by Chat")
					}
					part.Text += content.Text
				}
			}
			message.Parts = append(message.Parts, part)
		case aipapi.ItemKindMessage, aipapi.ItemKindReasoning:
			// Reuse ordinary content conversion, never tool-call argument conversion.
			item.MessageEnvelope = nil
			target := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityAssistantRefusal), aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIChatTextV1}})
			view, err := aipapi.ProjectItemsToLegacyView(aipapi.Call{Items: []aipapi.Item{item}}, target)
			if err != nil {
				return message, nil, err
			}
			converted := append(view.Instructions, view.Messages...)
			if len(converted) != 1 {
				return message, nil, fmt.Errorf("item has no single Chat message representation")
			}
			if message.Role == "" {
				message.Role = converted[0].Role
			}
			message.Parts = append(message.Parts, converted[0].Parts...)
		default:
			return message, nil, fmt.Errorf("item kind %q is not supported by Chat", item.Kind)
		}
	}
	return message, calls, nil
}
