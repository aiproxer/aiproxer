package testkit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

// PausedChatProvider serves a scripted stream that waits after its first content
// event for prompts with a non-nil gate. Other prompts in the map stream immediately.
// Requests outside the script go to fallback with their body intact.
func PausedChatProvider(model string, gates map[string]<-chan struct{}, fallback http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var turn struct {
			Stream   bool
			Messages []struct{ Content string }
		}
		if json.Unmarshal(body, &turn) == nil && turn.Stream && len(turn.Messages) == 1 {
			prompt := turn.Messages[0].Content
			if release, ok := gates[prompt]; ok {
				writePausedChat(w, req, release, model, prompt)
				return
			}
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		fallback.ServeHTTP(w, req)
	})
}

func writePausedChat(w http.ResponseWriter, req *http.Request, release <-chan struct{}, model, prompt string) {
	const event = "data: {\"id\":%q,\"model\":%q,\"object\":\"chat.completion.chunk\",\"created\":1700000000,"
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprintf(w, event+"\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":%q},\"finish_reason\":null}]}\n\n", "chatcmpl-"+prompt, model, prompt+"-before")
	if err := http.NewResponseController(w).Flush(); err != nil {
		return
	}
	if release != nil {
		select {
		case <-release:
		case <-req.Context().Done():
			return
		}
	}
	_, _ = fmt.Fprintf(w, event+"\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}],"+
		"\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":7,\"total_tokens\":18,\"cost\":0.000125}}\n\ndata: [DONE]\n\n", "chatcmpl-"+prompt, model, prompt+"-after")
}

// PausedChat carries the server-issued A-leg and the remaining stream check.
type PausedChat struct {
	ALegID string
	Finish func()
}

// OpenPausedChat waits for the first content event through the real frontend.
// Finish drains and checks the stream after the caller releases the fake.
func OpenPausedChat(ctx context.Context, t *testing.T, client *http.Client, baseURL, model, prompt, bearer string) PausedChat {
	t.Helper()
	body := fmt.Sprintf(`{"model":%q,"stream":true,"max_tokens":512,"messages":[{"role":"user","content":%q}]}`, model, prompt)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s: open chat stream: %v", prompt, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
		t.Fatalf("%s: expected SSE, got status %d, body %q, error %v", prompt, resp.StatusCode, body, err)
	}

	stream := &pausedChat{scan: bufio.NewScanner(resp.Body), prompt: prompt}
	first := stream.nextContent(t)
	if first != prompt+"-before" || stream.stops != 0 || stream.done {
		t.Fatalf("%s: invalid first content %q, stops=%d, done=%t", prompt, first, stream.stops, stream.done)
	}
	return PausedChat{
		ALegID: resp.Header.Get(aipsdk.HeaderALegID),
		Finish: func() {
			t.Helper()
			defer func() { _ = resp.Body.Close() }()
			var tail strings.Builder
			for {
				payload, ok := stream.nextEvent(t)
				if !ok {
					break
				}
				tail.WriteString(stream.readEvent(t, payload))
			}
			if tail.String() != prompt+"-after" || stream.stops != 1 || !stream.done {
				t.Fatalf("%s: tail=%q, stops=%d, done=%t", prompt, tail.String(), stream.stops, stream.done)
			}
		},
	}
}

type pausedChat struct {
	scan   *bufio.Scanner
	prompt string
	stops  int
	done   bool
}

func (s *pausedChat) nextContent(t *testing.T) string {
	t.Helper()
	for {
		payload, ok := s.nextEvent(t)
		if !ok {
			break
		}
		if content := s.readEvent(t, payload); content != "" {
			return content
		}
	}
	t.Fatalf("%s: stream ended before first content", s.prompt)
	return ""
}

func (s *pausedChat) nextEvent(t *testing.T) (string, bool) {
	t.Helper()
	var data []string
	for s.scan.Scan() {
		line := s.scan.Text()
		if line == "" && len(data) != 0 {
			return strings.Join(data, "\n"), true
		}
		field, value, _ := strings.Cut(line, ":")
		if field == "data" {
			data = append(data, strings.TrimPrefix(value, " "))
		}
	}
	if err := s.scan.Err(); err != nil {
		t.Fatalf("%s: read SSE: %v", s.prompt, err)
	}
	if len(data) != 0 {
		t.Fatalf("%s: unfinished SSE frame at EOF", s.prompt)
	}
	return "", false
}

func (s *pausedChat) readEvent(t *testing.T, payload string) string {
	t.Helper()
	if s.done {
		t.Fatalf("%s: received a data event after [DONE]", s.prompt)
	}
	if payload == "[DONE]" {
		s.done = true
		return ""
	}
	var chunk struct {
		Error   json.RawMessage
		Choices []struct {
			Delta        struct{ Content string }
			FinishReason string `json:"finish_reason"`
		}
	}
	if err := json.Unmarshal([]byte(payload), &chunk); err != nil || len(chunk.Error) != 0 {
		t.Fatalf("%s: invalid or failed chat chunk (decode error: %v)", s.prompt, err)
	}
	var content strings.Builder
	for _, choice := range chunk.Choices {
		switch choice.FinishReason {
		case "stop":
			s.stops++
		case "":
		default:
			t.Fatalf("%s: unexpected finish reason %q", s.prompt, choice.FinishReason)
		}
		content.WriteString(choice.Delta.Content)
	}
	return content.String()
}
