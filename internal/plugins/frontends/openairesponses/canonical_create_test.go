package openairesponses_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestCreateAlwaysExecutesCanonicalCall(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "json"
		if stream {
			name = "sse"
		}
		t.Run(name, func(t *testing.T) {
			input := strings.Repeat("canonical-input", 8192)
			var call *aipapi.Call
			opens := 0
			exec := &lane1CreateExecutor{canonicalExecFunc: func(_ context.Context, got *aipapi.Call) (aipapi.EventStream, error) {
				call = got
				opens++
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventMessageStarted},
					{Kind: aipapi.EventTextDelta, Delta: "canonical execution"},
					{Kind: aipapi.EventResponseFinished},
				}), nil
			}}
			r := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(buildLane1CreateBody("gpt-4o", input, stream)))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			frontendpipe.ServeHTTP(newLane1TestSpec(t, exec), w, r)
			if opens != 1 || call == nil {
				t.Fatalf("canonical Execute called %d times (HTTP %d), want once", opens, w.Code)
			}
			if !call.HasItemAuthority() || len(call.Items) != 1 || call.Items[0].Kind != aipapi.ItemKindMessage || call.Items[0].Role != aipapi.RoleUser || len(call.Items[0].Content) != 1 || call.Items[0].Content[0].Kind != aipapi.ContentPartText || call.Items[0].Content[0].Text != input || call.Items[0].Content[0].TextBlob != nil {
				t.Fatal("canonical Execute did not receive the original inline input")
			}
			wantType := "application/json"
			if stream {
				wantType = "text/event-stream"
			}
			if got := w.Header().Get("Content-Type"); !strings.HasPrefix(got, wantType) {
				t.Fatalf("Content-Type = %q, want %s", got, wantType)
			}
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "canonical execution") {
				t.Fatalf("HTTP %d, response %s", w.Code, w.Body)
			}
		})
	}
}
