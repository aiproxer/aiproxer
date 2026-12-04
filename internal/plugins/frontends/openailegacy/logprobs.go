package openailegacy

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type chatOutputStream struct {
	aipapi.EventStream
	fragments []json.RawMessage
	bytes     int
	refusal   strings.Builder
}

func (s *chatOutputStream) Recv(ctx context.Context) (aipapi.Event, error) {
	event, err := s.EventStream.Recv(ctx)
	if err != nil {
		return event, err
	}
	if data := openaicontrols.ChatLogprobsFromEvent(event); len(data) != 0 {
		if len(data) > aipapi.MaxExtensionDataBytes-s.bytes {
			return aipapi.Event{}, fmt.Errorf("%w: Chat logprobs exceed %d bytes", aipapi.ErrCollectLimitExceeded, aipapi.MaxExtensionDataBytes)
		}
		s.fragments = append(s.fragments, append(json.RawMessage(nil), data...))
		s.bytes += len(data)
	}
	refusal, err := openaicontrols.ChatRefusalFromEvent(event)
	if err != nil {
		return aipapi.Event{}, err
	}
	if len(refusal) > aipapi.DefaultCollectLimits().MaxTextBytes-s.refusal.Len() {
		return aipapi.Event{}, fmt.Errorf("%w: Chat refusal exceeds text limit", aipapi.ErrCollectLimitExceeded)
	}
	s.refusal.WriteString(refusal)
	return event, nil
}

func (s *chatOutputStream) result() (json.RawMessage, error) {
	switch len(s.fragments) {
	case 0:
		return nil, nil
	case 1:
		return s.fragments[0], nil
	}
	type choiceLogprobs struct {
		Content []json.RawMessage `json:"content"`
		Refusal []json.RawMessage `json:"refusal"`
	}
	var merged choiceLogprobs
	for _, data := range s.fragments {
		var fragment choiceLogprobs
		if err := json.Unmarshal(data, &fragment); err != nil {
			return nil, fmt.Errorf("openailegacy: collect logprobs: %w", err)
		}
		if fragment.Content != nil {
			if merged.Content == nil {
				merged.Content = []json.RawMessage{}
			}
			merged.Content = append(merged.Content, fragment.Content...)
		}
		if fragment.Refusal != nil {
			if merged.Refusal == nil {
				merged.Refusal = []json.RawMessage{}
			}
			merged.Refusal = append(merged.Refusal, fragment.Refusal...)
		}
	}
	return json.Marshal(merged)
}
