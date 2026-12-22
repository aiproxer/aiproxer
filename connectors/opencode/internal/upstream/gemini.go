package upstream

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type anthropicSSEStream struct {
	resp    *http.Response
	sc      *bufio.Scanner
	pending []aipapi.Event
	closed  bool
	mu      sync.Mutex
}

func newAnthropicSSEStream(resp *http.Response) aipapi.EventStream {
	sc := bufio.NewScanner(resp.Body)
	buf := make([]byte, 0, 64*1024)
	sc.Buffer(buf, maxSSEFrameLineBytes)
	return &anthropicSSEStream{resp: resp, sc: sc}
}

func (s *anthropicSSEStream) Recv(ctx context.Context) (aipapi.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return aipapi.Event{}, fmt.Errorf("opencode: stream closed")
	}
	for {
		if err := ctx.Err(); err != nil {
			return aipapi.Event{}, err
		}
		if len(s.pending) > 0 {
			ev := s.pending[0]
			s.pending = s.pending[1:]
			return ev, nil
		}
		data, err := nextSSEDataFrame(s.sc)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return aipapi.Event{}, io.EOF
			}
			return aipapi.Event{}, err
		}
		if data == "" {
			continue
		}
		var payload struct {
			Type  string `json:"type"`
			Delta struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
		}
		if err := decodeSSEFrame([]byte(data), &payload); err != nil {
			if errors.Is(err, errSSEFrameTooLarge) {
				return aipapi.Event{}, err
			}
			continue
		}
		if payload.Type == "content_block_delta" && payload.Delta.Text != "" {
			return aipapi.Event{Kind: aipapi.EventTextDelta, Delta: payload.Delta.Text}, nil
		}
	}
}

func (s *anthropicSSEStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.resp.Body.Close()
}

func openGemini(ctx context.Context, hc *http.Client, baseURL, apiKey string, call aipapi.Call, model string, logger *slog.Logger) (aipapi.ManagedEventStream, error) {
	endpoint := geminiEndpoint(baseURL, model, streaming(call))
	body, err := geminiRequestBody(call, logger)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", apiKey)
	if sid := resolveSessionID(call); sid != "" {
		req.Header.Set(HeaderOpenCodeSession, sid)
	}
	if streaming(call) {
		req.Header.Set("Accept", "text/event-stream")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("opencode gemini HTTP %d", resp.StatusCode)
	}
	if streaming(call) {
		return aipapi.CloseOnlyManagedStream{Stream: newGeminiSSEStream(resp)}, nil
	}
	s, err := newGeminiJSONStream(resp)
	if err != nil {
		return nil, err
	}
	return aipapi.CloseOnlyManagedStream{Stream: s}, nil
}

func geminiEndpoint(baseURL, model string, stream bool) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.Contains(base, "/models/") {
		if stream {
			return base + ":streamGenerateContent?alt=sse"
		}
		return base + ":generateContent"
	}
	path := fmt.Sprintf("/v1beta/models/%s", model)
	if stream {
		return base + path + ":streamGenerateContent?alt=sse"
	}
	return base + path + ":generateContent"
}

type geminiPart struct {
	Text string `json:"text"`
}

// geminiContent is one Gemini content: a turn role with its text parts.
// The system instruction reuses it with Role omitted.
type geminiContent struct {
	Parts []geminiPart `json:"parts"`
	Role  string       `json:"role,omitempty"`
}

func geminiRequestBody(call aipapi.Call, logger *slog.Logger) ([]byte, error) {
	projection, err := textOnlyProjection(call, logger)
	if err != nil {
		return nil, err
	}
	// Gemini requires strict user/model alternation, so consecutive turns
	// with the same wire role merge into one content with separate parts.
	contents := make([]geminiContent, 0, len(projection.turns))
	for _, turn := range projection.turns {
		role := "user"
		if turn.role == aipapi.RoleAssistant {
			role = "model"
		}
		if len(contents) > 0 && contents[len(contents)-1].Role == role {
			contents[len(contents)-1].Parts = append(contents[len(contents)-1].Parts, geminiPart{Text: turn.text})
			continue
		}
		contents = append(contents, geminiContent{Parts: []geminiPart{{Text: turn.text}}, Role: role})
	}
	payload := struct {
		Contents          []geminiContent `json:"contents"`
		SystemInstruction *geminiContent  `json:"systemInstruction,omitempty"`
	}{Contents: contents}
	if projection.system != "" {
		payload.SystemInstruction = &geminiContent{Parts: []geminiPart{{Text: projection.system}}}
	}
	return jsoncodec.Marshal(payload)
}

func newGeminiJSONStream(resp *http.Response) (aipapi.EventStream, error) {
	defer func() { _ = resp.Body.Close() }()
	raw, err := readNonStreamResponse(resp.Body)
	if err != nil {
		return nil, err
	}
	text, err := geminiTextFromJSON(raw)
	if err != nil {
		return nil, err
	}
	return newSliceStream([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: text}}), nil
}

type geminiPayload struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
}

func geminiTextFromJSON(raw []byte) (string, error) {
	var payload geminiPayload
	if err := jsoncodec.Unmarshal(raw, &payload); err != nil {
		return "", fmt.Errorf("opencode gemini decode: %w", err)
	}
	return geminiText(payload)
}

// geminiText concatenates every text part of the first candidate that has
// any text; non-text parts carry no text. The non-stream and SSE paths
// share it so both materialize through the same payload shape.
func geminiText(payload geminiPayload) (string, error) {
	var b strings.Builder
	for _, cand := range payload.Candidates {
		b.Reset()
		for _, part := range cand.Content.Parts {
			b.WriteString(part.Text)
		}
		if b.Len() > 0 {
			return b.String(), nil
		}
	}
	return "", fmt.Errorf("opencode gemini: empty response")
}

type geminiSSEStream struct {
	resp   *http.Response
	sc     *bufio.Scanner
	closed bool
	mu     sync.Mutex
}

func newGeminiSSEStream(resp *http.Response) aipapi.EventStream {
	sc := bufio.NewScanner(resp.Body)
	buf := make([]byte, 0, 64*1024)
	sc.Buffer(buf, maxSSEFrameLineBytes)
	return &geminiSSEStream{resp: resp, sc: sc}
}

func (s *geminiSSEStream) Recv(ctx context.Context) (aipapi.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return aipapi.Event{}, fmt.Errorf("opencode: stream closed")
	}
	for {
		if err := ctx.Err(); err != nil {
			return aipapi.Event{}, err
		}
		data, err := nextSSEDataFrame(s.sc)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return aipapi.Event{}, io.EOF
			}
			return aipapi.Event{}, err
		}
		if data == "" {
			continue
		}
		var payload geminiPayload
		if err := decodeSSEFrame([]byte(data), &payload); err != nil {
			if errors.Is(err, errSSEFrameTooLarge) {
				return aipapi.Event{}, err
			}
			continue
		}
		text, err := geminiText(payload)
		if err != nil || text == "" {
			continue
		}
		return aipapi.Event{Kind: aipapi.EventTextDelta, Delta: text}, nil
	}
}

func (s *geminiSSEStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	return s.resp.Body.Close()
}

type sliceStream struct {
	mu     sync.Mutex
	events []aipapi.Event
	idx    int
	closed bool
}

func newSliceStream(events []aipapi.Event) aipapi.EventStream {
	return &sliceStream{events: events}
}

func (s *sliceStream) Recv(context.Context) (aipapi.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return aipapi.Event{}, fmt.Errorf("opencode: stream closed")
	}
	if s.idx >= len(s.events) {
		return aipapi.Event{}, io.EOF
	}
	ev := s.events[s.idx]
	s.idx++
	return ev, nil
}

func (s *sliceStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}
