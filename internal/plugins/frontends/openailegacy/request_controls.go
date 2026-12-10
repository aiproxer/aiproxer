package openailegacy

import (
	"bytes"
	"fmt"

	"github.com/aiproxer/aiproxer/internal/core/jsonpresence"
	frontendlimits "github.com/aiproxer/aiproxer/internal/plugins/frontends/limits"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type chatRequestControls struct {
	seed             *int64
	presencePenalty  *float64
	frequencyPenalty *float64
	logitBias        *map[string]int64
	suffix           *string
}

func (c *chatRequestControls) decode(fields map[string]jsoncodec.RawMessage) error {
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
		if err := jsoncodec.UnmarshalValidated(raw, field.dest); err != nil {
			return fmt.Errorf("openailegacy: %s: %w", field.name, err)
		}
	}
	var err error
	c.logitBias, err = decodeLogitBias(fields["logit_bias"])
	return err
}

func decodeLogitBias(raw jsoncodec.RawMessage) (*map[string]int64, error) {
	if !jsonpresence.IsPresentNonNullJSON(raw) {
		return nil, nil
	}
	if err := frontendlimits.Bytes("logit_bias", len(raw), frontendlimits.MaxRawJSONPayload); err != nil {
		return nil, err
	}
	var entries map[string]*int64
	if err := jsoncodec.UnmarshalValidated(raw, &entries); err != nil {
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

func decodeStop(raw jsoncodec.RawMessage) ([]string, bool, error) {
	raw = bytes.TrimSpace(raw)
	if !jsonpresence.IsPresentNonNullJSON(raw) {
		return nil, false, nil
	}
	if err := frontendlimits.Bytes("stop", len(raw), frontendlimits.MaxRawJSONPayload); err != nil {
		return nil, false, err
	}
	if raw[0] == '"' {
		var text string
		if err := jsoncodec.UnmarshalValidated(raw, &text); err != nil {
			return nil, false, fmt.Errorf("openailegacy: stop: %w", err)
		}
		return []string{text}, true, nil
	}
	var entries []*string
	if err := jsoncodec.UnmarshalValidated(raw, &entries); err != nil {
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

func decodeParticipantName(message jsoncodec.RawMessage, foldedName jsoncodec.RawMessage) (*string, error) {
	if len(foldedName) == 0 {
		return nil, nil
	}
	var fields map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(message, &fields); err != nil {
		return nil, err
	}
	var name *string
	if raw := fields["name"]; len(raw) != 0 {
		if err := jsoncodec.UnmarshalValidated(raw, &name); err != nil {
			return nil, fmt.Errorf("openailegacy: name: %w", err)
		}
	}
	return name, nil
}
