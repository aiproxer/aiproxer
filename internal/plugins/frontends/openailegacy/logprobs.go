package openailegacy

import (
	"context"
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type chatOutputStream struct {
	aipapi.EventStream
	fragments []jsoncodec.RawMessage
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
		s.fragments = append(s.fragments, append(jsoncodec.RawMessage(nil), data...))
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

func (s *chatOutputStream) result() (jsoncodec.RawMessage, error) {
	switch len(s.fragments) {
	case 0:
		return nil, nil
	case 1:
		return s.fragments[0], nil
	}
	type choiceLogprobs struct {
		Content []jsoncodec.RawMessage `json:"content"`
		Refusal []jsoncodec.RawMessage `json:"refusal"`
	}
	var merged choiceLogprobs
	for _, data := range s.fragments {
		var fragment choiceLogprobs
		if err := jsoncodec.Unmarshal(data, &fragment); err != nil {
			return nil, fmt.Errorf("openailegacy: collect logprobs: %w", err)
		}
		if fragment.Content != nil {
			if merged.Content == nil {
				merged.Content = []jsoncodec.RawMessage{}
			}
			merged.Content = append(merged.Content, fragment.Content...)
		}
		if fragment.Refusal != nil {
			if merged.Refusal == nil {
				merged.Refusal = []jsoncodec.RawMessage{}
			}
			merged.Refusal = append(merged.Refusal, fragment.Refusal...)
		}
	}
	return jsoncodec.Marshal(merged)
}
