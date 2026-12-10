package openresponses_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOperatorTerminate_OpenResponsesHTTP(t *testing.T) {
	for _, committed := range []bool{false, true} {
		stream := &streamingEventStream{err: leglifecycle.ErrOperatorTerminated}
		if committed {
			stream.events = []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}
		}
		executor := &streamingExecutor{stream: stream}
		w := newStreamingResponseWriter()
		newStreamingHandler(executor).ServeHTTP(w, streamingRequest(t.Context()))
		body, status, _, _ := w.snapshot()
		if !strings.Contains(body, "call terminated by operator") || !strings.Contains(body, `"code":"server_error"`) || strings.Contains(body, "[DONE]") || strings.Contains(body, "response.completed") {
			t.Fatalf("operator HTTP failure: %d %s", status, body)
		}
		if committed {
			if status != http.StatusOK || strings.Count(body, "event: response.failed") != 1 {
				t.Fatalf("committed: %d %s", status, body)
			}
		} else if status != 500 || strings.Contains(body, "event:") {
			t.Fatalf("uncommitted: %d %s", status, body)
		}
		if executor.calls != 1 || stream.closeCount() != 1 {
			t.Fatalf("execution=%d closes=%d", executor.calls, stream.closeCount())
		}
	}
}

func TestOperatorTerminate_OpenResponsesWebSocket(t *testing.T) {
	exec := &wsTurnExecutor{streams: []aipapi.EventStream{
		&streamingEventStream{err: leglifecycle.ErrOperatorTerminated},
		&streamingEventStream{events: []aipapi.Event{{Kind: aipapi.EventResponseStarted}}, err: leglifecycle.ErrOperatorTerminated},
		fixedStream(aipapi.Event{Kind: aipapi.EventResponseStarted}, aipapi.Event{Kind: aipapi.EventMessageStarted}, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "new-turn"}, aipapi.Event{Kind: aipapi.EventResponseFinished}),
	}}
	srv, _ := newWSTurnServer(t, exec, deterministicResponseMetadata{id: "resp_operator", now: time.Unix(1_700_001_000, 0)}, nil)
	conn := wsDial(t, srv, nil)
	defer func() { _ = conn.Close() }()
	const request = `{"type":"response.create","model":"gpt-4o","input":"hi"}`
	wsText(t, conn, request)
	first := wsReadTextFrame(t, conn, 3*time.Second)
	code, _ := wsErrorEnvelope(t, first)
	if code != "server_error" || !strings.Contains(string(first.raw), "call terminated by operator") {
		t.Fatalf("pre-commit: %s", first.raw)
	}
	wsText(t, conn, request)
	frames := wsReadUntilTerminal(t, conn, 3*time.Second)
	if countFrameType(frames, "response.failed") != 1 || countFrameType(frames, "response.completed") != 0 || !strings.Contains(string(frames[len(frames)-1].raw), "call terminated by operator") || !strings.Contains(string(frames[len(frames)-1].raw), `"code":"server_error"`) {
		t.Fatalf("committed: %v %s", frameTypes(frames), frames[len(frames)-1].raw)
	}
	wsText(t, conn, request)
	if frames := wsReadUntilTerminal(t, conn, 3*time.Second); !containsDelta(frames, "new-turn") {
		t.Fatalf("subsequent turn failed: %v", frameTypes(frames))
	}
	if exec.count() != 3 {
		t.Fatalf("executes=%d", exec.count())
	}
}
