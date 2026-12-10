package runtime

import (
	"slices"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type chatControlFields uint8

const (
	chatSeed chatControlFields = 1 << iota
	chatPresencePenalty
	chatFrequencyPenalty
	chatLogitBias
	chatSuffix
	chatParticipantName
	chatToolName
)

func requestedChatControls(call aipapi.Call) chatControlFields {
	var fields chatControlFields
	if call.Options.Seed != nil {
		fields |= chatSeed
	}
	if call.Options.PresencePenalty != nil {
		fields |= chatPresencePenalty
	}
	if call.Options.FrequencyPenalty != nil {
		fields |= chatFrequencyPenalty
	}
	if call.Options.LogitBias != nil {
		fields |= chatLogitBias
	}
	if call.Options.Suffix != nil {
		fields |= chatSuffix
	}
	for _, messages := range [][]aipapi.Message{call.Instructions, call.Messages} {
		for _, message := range messages {
			if message.Name == nil {
				continue
			}
			if message.Role == aipapi.RoleTool {
				fields |= chatToolName
			} else {
				fields |= chatParticipantName
			}
		}
	}
	for _, item := range call.Items {
		envelope := item.MessageEnvelope
		if envelope == nil || envelope.Name == nil {
			continue
		}
		role := envelope.Role
		if role == "" {
			role = item.Role
		}
		if role == aipapi.RoleTool {
			fields |= chatToolName
		} else {
			fields |= chatParticipantName
		}
	}
	return fields
}

func (fields chatControlFields) unsupported(support execbackend.GenerationControlSupport) chatControlFields {
	if support.Seed {
		fields &^= chatSeed
	}
	if support.PresencePenalty {
		fields &^= chatPresencePenalty
	}
	if support.FrequencyPenalty {
		fields &^= chatFrequencyPenalty
	}
	if support.LogitBias {
		fields &^= chatLogitBias
	}
	if support.MessageNames {
		fields &^= chatParticipantName
	}
	return fields
}

func (fields chatControlFields) dropFrom(call *aipapi.Call) {
	if fields&chatSeed != 0 {
		call.Options.Seed = nil
	}
	if fields&chatPresencePenalty != 0 {
		call.Options.PresencePenalty = nil
	}
	if fields&chatFrequencyPenalty != 0 {
		call.Options.FrequencyPenalty = nil
	}
	if fields&chatLogitBias != 0 {
		call.Options.LogitBias = nil
	}
	if fields&chatSuffix != 0 {
		call.Options.Suffix = nil
	}
	if fields&(chatParticipantName|chatToolName) != 0 {
		clientChat := call.Invocation.Operation == aipapi.OperationOpenAIChatCompletions
		call.Instructions = fields.dropNames(call.Instructions, clientChat)
		call.Messages = fields.dropNames(call.Messages, clientChat)
		call.Items = fields.dropItemEnvelopeNames(call.Items, clientChat)
	}
}

func (fields chatControlFields) dropNames(messages []aipapi.Message, clientChat bool) []aipapi.Message {
	var projected []aipapi.Message
	for i, message := range messages {
		if message.Name == nil {
			continue
		}
		field := chatParticipantName
		if message.Role == aipapi.RoleTool {
			field = chatToolName
		}
		if fields&field == 0 {
			continue
		}
		if projected == nil {
			projected = slices.Clone(messages)
		}
		projected[i].Name = nil
		if clientChat && message.Role == aipapi.RoleDeveloper {
			projected[i].Role = aipapi.RoleSystem
		}
	}
	if projected == nil {
		return messages
	}
	return projected
}

// dropItemEnvelopeNames clears participant/tool names carried on item
// message envelopes, mirroring dropNames on the legacy authority. Every
// fragment of an enveloped group carries the name, so every fragment is
// cleared (and its envelope cloned) to keep the group consistent.
func (fields chatControlFields) dropItemEnvelopeNames(items []aipapi.Item, clientChat bool) []aipapi.Item {
	var projected []aipapi.Item
	for i, item := range items {
		envelope := item.MessageEnvelope
		if envelope == nil || envelope.Name == nil {
			continue
		}
		role := envelope.Role
		if role == "" {
			role = item.Role
		}
		field := chatParticipantName
		if role == aipapi.RoleTool {
			field = chatToolName
		}
		if fields&field == 0 {
			continue
		}
		if projected == nil {
			projected = slices.Clone(items)
		}
		owned := *envelope
		owned.Name = nil
		if clientChat && role == aipapi.RoleDeveloper {
			owned.Role = aipapi.RoleSystem
			if projected[i].Kind == aipapi.ItemKindMessage {
				projected[i].Role = aipapi.RoleSystem
			}
		}
		projected[i].MessageEnvelope = &owned
	}
	if projected == nil {
		return items
	}
	return projected
}

func (fields chatControlFields) degradations() []diag.ProtocolDegradation {
	var losses []diag.ProtocolDegradation
	for _, field := range []struct {
		mask chatControlFields
		loss diag.ProtocolDegradation
	}{
		{chatSeed, diag.DegradedChatSeed},
		{chatPresencePenalty, diag.DegradedChatPresencePenalty},
		{chatFrequencyPenalty, diag.DegradedChatFrequencyPenalty},
		{chatLogitBias, diag.DegradedChatLogitBias},
		{chatSuffix, diag.DegradedChatSuffix},
		{chatParticipantName | chatToolName, diag.DegradedChatMessageName},
	} {
		if fields&field.mask != 0 {
			losses = append(losses, field.loss)
		}
	}
	return losses
}
