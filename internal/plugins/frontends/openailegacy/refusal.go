package openailegacy

import (
	"errors"
	"slices"

	"github.com/aiproxer/aiproxer/internal/core/jsonpresence"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	frontendlimits "github.com/aiproxer/aiproxer/internal/plugins/frontends/limits"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

var errRefusalRequiresCanonicalDecode = errors.New("assistant refusal requires canonical decode")

func refusalPart(raw jsoncodec.RawMessage, field string) (aipapi.Part, error) {
	var value *string
	if err := jsoncodec.UnmarshalValidated(raw, &value); err != nil || value == nil {
		return aipapi.Part{}, frontendpipe.DecodeFieldError(field + " must be a string")
	}
	if len(*value) > aipapi.MaxPartTextBytes {
		return aipapi.Part{}, frontendpipe.DecodeFieldError(field + " exceeds the text byte limit")
	}
	return aipapi.Part{Kind: aipapi.PartRefusal, Text: *value}, nil
}

func topLevelAssistantRefusal(raw, content jsoncodec.RawMessage) (*aipapi.Part, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return nil, nil
	}
	part, err := refusalPart(raw, "refusal")
	if err != nil {
		return nil, err
	}
	switch {
	case len(content) == 0:
		part.ChatRefusalContent = aipapi.ChatRefusalContentOmitted
	case jsonpresence.IsAbsentOrJSONNull(content):
		part.ChatRefusalContent = aipapi.ChatRefusalContentNull
	case content[0] == '"':
		part.ChatRefusalContent = aipapi.ChatRefusalContentText
	case content[0] == '[':
		part.ChatRefusalContent = aipapi.ChatRefusalContentArray
	default:
		return nil, frontendpipe.DecodeFieldError("assistant content with refusal must be a string, array, or null")
	}
	return &part, nil
}

func parseAssistantContentArena(raw jsoncodec.RawMessage, topRefusal *aipapi.Part, arena *chatFieldArena) ([]aipapi.Part, error) {
	if topRefusal != nil && topRefusal.ChatRefusalContent == aipapi.ChatRefusalContentText {
		var text string
		if err := jsoncodec.UnmarshalValidated(raw, &text); err != nil {
			return nil, frontendpipe.DecodeFieldError("assistant content must be a string")
		}
		if err := frontendlimits.StringBytes("assistant content", text, aipapi.MaxPartTextBytes); err != nil {
			return nil, err
		}
		if text == "" {
			return nil, errEmptyChatContent
		}
		return []aipapi.Part{aipapi.TextPart(text)}, nil
	}
	if topRefusal == nil || topRefusal.ChatRefusalContent != aipapi.ChatRefusalContentArray {
		return checkAssistantRefusalParts(parseChatContentArena(raw, arena))
	}
	parts, err := parseChatContentArray(raw, true, arena)
	if err == nil && len(parts) == 0 {
		return nil, frontendpipe.DecodeFieldError("assistant content array must contain at least one part")
	}
	return checkAssistantRefusalParts(parts, err)
}

func checkAssistantRefusalParts(parts []aipapi.Part, err error) ([]aipapi.Part, error) {
	if err == nil && hasRefusal(parts) && len(parts) != 1 {
		return nil, frontendpipe.DecodeFieldError("assistant content must contain text parts or one refusal part")
	}
	return parts, err
}

func hasRefusal(parts []aipapi.Part) bool {
	return slices.ContainsFunc(parts, func(p aipapi.Part) bool { return p.Kind == aipapi.PartRefusal })
}
