package openairesponses

import (
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openairesponsesitem"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func canonExactResponsesReasoning(part *aipapi.ReasoningPart) (jsoncodec.RawMessage, error) {
	if part == nil {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	if aipapi.NormalizeReasoningDialect(part.Dialect) != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
		return nil, errReasoningDialectSkip
	}
	if len(part.Opaque) == 0 {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	canon, err := openairesponsesitem.CanonizeReasoningItemOpaque(part.Opaque)
	if err != nil {
		return nil, err
	}
	return canon, nil
}

var errReasoningDialectSkip = fmt.Errorf("openairesponses: reasoning dialect not representable")

func exactReasoningWireObject(part *aipapi.ReasoningPart) (map[string]any, error) {
	canon, err := canonExactResponsesReasoning(part)
	if err != nil {
		return nil, err
	}
	var obj map[string]any
	if err := jsoncodec.Unmarshal(canon, &obj); err != nil {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	if obj == nil {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	return obj, nil
}

func exactReasoningAddedShell(canon jsoncodec.RawMessage) (jsoncodec.RawMessage, error) {
	var obj map[string]jsoncodec.RawMessage
	if err := jsoncodec.Unmarshal(canon, &obj); err != nil {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	id := obj["id"]
	typ := obj["type"]
	if len(id) == 0 || len(typ) == 0 {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	shell := map[string]jsoncodec.RawMessage{
		"id":      id,
		"type":    typ,
		"summary": jsoncodec.RawMessage("[]"),
	}
	if status, ok := obj["status"]; ok {
		shell["status"] = status
	}
	raw, err := openairesponsesitem.MarshalEnvelope(shell)
	if err != nil {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	return jsoncodec.RawMessage(raw), nil
}

func summaryTextsFromCanon(canon jsoncodec.RawMessage) ([]string, error) {
	var wire struct {
		Summary []struct {
			Text string `json:"text"`
		} `json:"summary"`
	}
	if err := jsoncodec.Unmarshal(canon, &wire); err != nil {
		return nil, fmt.Errorf("openairesponses: invalid reasoning item")
	}
	out := make([]string, 0, len(wire.Summary))
	for _, s := range wire.Summary {
		out = append(out, s.Text)
	}
	return out, nil
}

func reasoningIDFromCanon(canon jsoncodec.RawMessage) (string, error) {
	var wire struct {
		ID string `json:"id"`
	}
	if err := jsoncodec.Unmarshal(canon, &wire); err != nil {
		return "", fmt.Errorf("openairesponses: invalid reasoning item")
	}
	id := strings.TrimSpace(wire.ID)
	if id == "" {
		return "", fmt.Errorf("openairesponses: invalid reasoning item")
	}
	return id, nil
}
