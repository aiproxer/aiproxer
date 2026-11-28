package openailegacy

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/aiproxer/aiproxer/internal/core/jsonpresence"
	frontendlimits "github.com/aiproxer/aiproxer/internal/plugins/frontends/limits"
)

type chatRequestControls struct {
	seed             *int64
	presencePenalty  *float64
	frequencyPenalty *float64
	logitBias        *map[string]int64
	suffix           *string
}

func (c *chatRequestControls) decode(fields map[string]json.RawMessage) error {
	for _, field := range []struct {
		name string
		dest any
	}{
		{"seed", &c.seed},
		{"presence_penalty", &c.presencePenalty},
		{"frequency_penalty", &c.frequencyPenalty},
		{"suffix", &c.suffix},
	} {
		raw := fields[field.name]
		if !jsonpresence.IsPresentNonNullJSON(raw) {
			continue
		}
		if err := frontendlimits.Bytes(field.name, len(raw), frontendlimits.MaxRawJSONPayload); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, field.dest); err != nil {
			return fmt.Errorf("openailegacy: %s: %w", field.name, err)
		}
	}
	var err error
	c.logitBias, err = decodeLogitBias(fields["logit_bias"])
	return err
}

func decodeLogitBias(raw json.RawMessage) (*map[string]int64, error) {
	if !jsonpresence.IsPresentNonNullJSON(raw) {
		return nil, nil
	}
	if err := frontendlimits.Bytes("logit_bias", len(raw), frontendlimits.MaxRawJSONPayload); err != nil {
		return nil, err
	}
	var entries map[string]*int64
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("openailegacy: logit_bias: %w", err)
	}
	bias := make(map[string]int64, len(entries))
	for token, value := range entries {
		if value == nil {
			return nil, fmt.Errorf("openailegacy: logit_bias values must be integers")
		}
		bias[token] = *value
	}
	return &bias, nil
}

func decodeStop(raw json.RawMessage) ([]string, bool, error) {
	raw = bytes.TrimSpace(raw)
	if !jsonpresence.IsPresentNonNullJSON(raw) {
		return nil, false, nil
	}
	if err := frontendlimits.Bytes("stop", len(raw), frontendlimits.MaxRawJSONPayload); err != nil {
		return nil, false, err
	}
	if raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, false, fmt.Errorf("openailegacy: stop: %w", err)
		}
		return []string{text}, true, nil
	}
	var entries []*string
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, false, fmt.Errorf("openailegacy: stop: %w", err)
	}
	sequences := make([]string, len(entries))
	for i, entry := range entries {
		if entry == nil {
			return nil, false, fmt.Errorf("openailegacy: stop array entries must be strings")
		}
		sequences[i] = *entry
	}
	return sequences, false, nil
}

func decodeParticipantName(message json.RawMessage, foldedName json.RawMessage) (*string, error) {
	if len(foldedName) == 0 {
		return nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(message, &fields); err != nil {
		return nil, err
	}
	var name *string
	if raw := fields["name"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &name); err != nil {
			return nil, fmt.Errorf("openailegacy: name: %w", err)
		}
	}
	return name, nil
}
