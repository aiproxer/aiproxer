package frontendpipe_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type operatorFailureStream struct {
	events []aipapi.Event
	cause  error
}

func (s *operatorFailureStream) Recv(context.Context) (aipapi.Event, error) {
	if len(s.events) == 0 {
		return aipapi.Event{}, s.cause
	}
	ev := s.events[0]
	s.events = s.events[1:]
	return ev, nil
}
func (s *operatorFailureStream) Close() error { return nil }

func TestOperatorTerminate_ProtocolFailureAfterCommit(t *testing.T) {
	call := &aipapi.Call{Route: aipapi.RouteIntent{Selector: "provider:model"}}
	for _, tc := range []struct {
		name, terminal, forbidden string
		write                     func(context.Context, http.ResponseWriter, *aipapi.Call, aipapi.EventStream) error
	}{
		{"chat", `"error":`, "[DONE]", func(ctx context.Context, w http.ResponseWriter, c *aipapi.Call, s aipapi.EventStream) error {
			return openailegacy.WriteStreamSSE(ctx, w, c, s, openailegacy.EncodeOptions{})
		}},
		{"responses", "event: response.failed", "response.completed", func(ctx context.Context, w http.ResponseWriter, c *aipapi.Call, s aipapi.EventStream) error {
			return openairesponses.WriteStreamSSE(ctx, w, c, s, openairesponses.EncodeOptions{})
		}},
		{"anthropic", "event: error", "event: message_stop", func(ctx context.Context, w http.ResponseWriter, c *aipapi.Call, s aipapi.EventStream) error {
			return anthropic.WriteStreamSSE(ctx, w, c, s, anthropic.EncodeOptions{})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, events := range [][]aipapi.Event{nil, {{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "visible"}}} {
				w := httptest.NewRecorder()
				err := tc.write(t.Context(), w, call, &operatorFailureStream{events: events, cause: leglifecycle.ErrOperatorTerminated})
				body := w.Body.String()
				if !errors.Is(err, leglifecycle.ErrOperatorTerminated) || w.Code != 200 || strings.Count(body, tc.terminal) != 1 || !strings.Contains(body, "call terminated by operator") || strings.Contains(body, tc.forbidden) || strings.Contains(body, "[DONE]") {
					t.Fatalf("error=%v status=%d body=%s", err, w.Code, body)
				}
				if tc.name == "responses" && !strings.Contains(body, `"code":"server_error"`) {
					t.Fatalf("invalid error code: %s", body)
				}
			}
		})
	}
}

func TestOperatorTerminate_PreCommitHTTPMapping(t *testing.T) {
	out := execerr.ClassifyExecute(leglifecycle.ErrOperatorTerminated)
	w := httptest.NewRecorder()
	if err := (frontendpipe.OpenAIWire{}).WriteExecuteError(w, out); err != nil {
		t.Fatal(err)
	}
	if w.Code != 500 || !strings.Contains(w.Body.String(), "call terminated by operator") {
		t.Fatalf("OpenAI: %d %s", w.Code, w.Body.String())
	}
	status, msg, kind := frontendpipe.MapAnthropicExecuteError(out)
	if status != 500 || msg != "call terminated by operator" || kind != "api_error" {
		t.Fatalf("Anthropic: %d %s %s", status, msg, kind)
	}
}
