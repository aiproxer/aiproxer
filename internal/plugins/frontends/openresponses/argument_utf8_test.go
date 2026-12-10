package openresponses_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openresponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type fixedStreamExecutor struct{ events []aipapi.Event }

func (e fixedStreamExecutor) Execute(context.Context, *aipapi.Call) (aipapi.EventStream, error) {
	return aipapi.NewFixedEventStream(e.events), nil
}

func TestFrontendHTTP_RejectsInvalidArgumentUTF8(t *testing.T) {
	for _, stream := range []bool{false, true} {
		exec := fixedStreamExecutor{events: []aipapi.Event{
			{Kind: aipapi.EventResponseStarted},
			{Kind: aipapi.EventToolCallStarted, ToolCallID: "c", ToolName: "f"},
			{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c", Delta: string([]byte{0xff})},
			{Kind: aipapi.EventToolCallFinished, ToolCallID: "c"},
			{Kind: aipapi.EventResponseFinished},
		}}
		handler := openresponses.NewHandler(openresponses.HandlerConfig{AllowUnauthenticated: true, Executor: exec})
		body := `{"model":"gpt-4o","input":"hello","stream":false}`
		if stream {
			body = `{"model":"gpt-4o","input":"hello","stream":true}`
		}
		req := httptest.NewRequest(http.MethodPost, "/openresponses/v1/responses", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if stream {
			if strings.Contains(rec.Body.String(), "response.completed") {
				t.Fatalf("stream=true emitted a successful terminal for invalid UTF-8: %s", rec.Body.String())
			}
		} else if rec.Code < 400 {
			t.Fatalf("stream=false status=%d for invalid UTF-8 (body=%s)", rec.Code, rec.Body.String())
		}
	}
}
