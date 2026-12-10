package openairesponses

import (
	"context"
	"slices"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/jsonpresence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func projectStatelessCodexControls(fields map[string]jsoncodec.RawMessage, wire *wireCreate) ([]diag.ProtocolDegradation, error) {
	var losses []diag.ProtocolDegradation
	if raw := fields["client_metadata"]; jsonpresence.IsPresentNonNullJSON(raw) {
		var metadata map[string]jsoncodec.RawMessage
		if err := jsoncodec.UnmarshalValidated(raw, &metadata); err != nil {
			return nil, unsupportedControlError("client_metadata must be an object")
		}
		losses = append(losses, diag.DegradedResponsesClientMetadata)
	}
	delete(fields, "client_metadata")

	if raw := fields["include"]; jsonpresence.IsPresentNonNullJSON(raw) {
		var include []string
		if err := jsoncodec.UnmarshalValidated(raw, &include); err != nil {
			return nil, unsupportedControlError("include must be an array of strings")
		}
		remaining := slices.DeleteFunc(include, func(field string) bool { return field == "reasoning.encrypted_content" })
		if len(remaining) != len(include) {
			if len(remaining) == 0 {
				delete(fields, "include")
			} else {
				fields["include"], _ = jsoncodec.Marshal(remaining)
			}
			losses = append(losses, diag.DegradedResponsesEncryptedReasoning)
		}
	}

	if raw := fields["reasoning"]; jsonpresence.IsPresentNonNullJSON(raw) {
		var reasoning map[string]jsoncodec.RawMessage
		if err := jsoncodec.UnmarshalValidated(raw, &reasoning); err != nil {
			return nil, unsupportedControlError("reasoning must be an object")
		}
		if jsonpresence.IsPresentNonNullJSON(reasoning["summary"]) {
			delete(reasoning, "summary")
			fields["reasoning"], _ = jsoncodec.Marshal(reasoning)
			losses = append(losses, diag.DegradedResponsesReasoningSummary)
		}
	}

	if wire.PromptCacheKey != "" {
		wire.PromptCacheKey = ""
		losses = append(losses, diag.DegradedResponsesPromptCacheKey)
	}
	return losses, nil
}

// Stateless Codex replays completed output items verbatim. Reasoning deltas
// without a Responses artifact cannot produce a replayable item.
type statelessCodexStream struct {
	aipapi.EventStream
	reportLoss func(context.Context)
}

func (s *statelessCodexStream) Recv(ctx context.Context) (aipapi.Event, error) {
	for {
		event, err := s.EventStream.Recv(ctx)
		if err != nil || !unreplayableReasoning(event) {
			return event, err
		}
		if s.reportLoss != nil {
			s.reportLoss(ctx)
			s.reportLoss = nil
		}
	}
}

func unreplayableReasoning(event aipapi.Event) bool {
	switch event.Kind {
	case aipapi.EventReasoningDelta, aipapi.EventReasoningSignatureDelta, aipapi.EventReasoningOpaqueDelta:
		return true
	case aipapi.EventReasoningPart:
		return event.Reasoning != nil && aipapi.NormalizeReasoningDialect(event.Reasoning.Dialect) != aipapi.ReasoningDialectOpenAIResponsesItemV1
	default:
		return false
	}
}
