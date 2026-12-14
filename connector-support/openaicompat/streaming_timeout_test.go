package openaicompat_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/connector-support/openaicompat"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Adapted from the audit #3055 Tier-A repro
// (/tmp/aip2555-repro3055/tierA/openaicompat.go.txt): a timed 350ms client
// died at 350.10ms after 7 events while the Timeout:0 control completed.

type countingRoundTripper struct {
	next  http.RoundTripper
	calls atomic.Int32
}

func (c *countingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return c.next.RoundTrip(req)
}

func dripSSEServer(t *testing.T) *httptest.Server {
	t.Helper()
	frame := `data: {"id":"x","choices":[{"delta":{"content":"x"}}]}` + "\n\n"
	final := `data: {"id":"x","choices":[{}],"usage":{"prompt_tokens":1,"completion_tokens":1}}` + "\n\n" + "data: [DONE]\n\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		for range 18 {
			_, _ = fmt.Fprint(w, frame)
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(70 * time.Millisecond)
		}
		_, _ = fmt.Fprint(w, final)
		if fl != nil {
			fl.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestClient_StreamingSurvivesWholeBodyTimeout(t *testing.T) {
	t.Parallel()
	srv := dripSSEServer(t)
	rt := &countingRoundTripper{next: http.DefaultTransport}
	const timeout = 350 * time.Millisecond
	hc := &http.Client{Transport: rt, Timeout: timeout}
	c := &openaicompat.Client{
		BaseURL: srv.URL, APIKey: "k", HTTPClient: hc,
		Transport: openaicompat.TransportChatAndResponses,
	}

	start := time.Now()
	es, err := c.Open(context.Background(), sampleCall(), "m", openaicompat.FlavorChat)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = es.Close() }()

	textDeltas := 0
	for {
		ev, err := es.Recv(context.Background())
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("stream died after %v with %d text deltas: %v", time.Since(start), textDeltas, err)
		}
		if ev.Kind == aipapi.EventTextDelta {
			textDeltas++
		}
	}
	elapsed := time.Since(start)
	if elapsed <= timeout {
		t.Fatalf("stream ended too soon: elapsed=%v textDeltas=%d", elapsed, textDeltas)
	}
	if textDeltas < 12 {
		t.Fatalf("expected frames past the %v timeout, got %d text deltas in %v", timeout, textDeltas, elapsed)
	}
	if rt.calls.Load() == 0 {
		t.Fatal("streaming request did not go through the caller's Transport")
	}
	if hc.Timeout != timeout {
		t.Fatalf("caller client mutated: Timeout=%v want %v", hc.Timeout, timeout)
	}
	if c.HTTPClient != hc {
		t.Fatal("caller client replaced")
	}
}

func TestClient_NonStreamingStillHonorsWholeBodyTimeout(t *testing.T) {
	t.Parallel()
	body := `{"id":"x","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		half := len(body) / 2
		_, _ = fmt.Fprint(w, body[:half])
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		time.Sleep(800 * time.Millisecond)
		_, _ = fmt.Fprint(w, body[half:])
	}))
	t.Cleanup(srv.Close)

	const timeout = 350 * time.Millisecond
	hc := &http.Client{Timeout: timeout}
	c := &openaicompat.Client{BaseURL: srv.URL, APIKey: "k", HTTPClient: hc}

	call := sampleCall()
	call.Invocation.DeliveryMode = aipapi.DeliveryModeNonStreaming
	call.Invocation.TransportMode = aipapi.TransportModeNonStreaming

	start := time.Now()
	_, err := c.Open(context.Background(), call, "m", openaicompat.FlavorChat)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("non-streaming read past the %v timeout succeeded in %v", timeout, elapsed)
	}
	if !strings.Contains(err.Error(), "Timeout") && !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("expected whole-body timeout error, got %v after %v", err, elapsed)
	}
	if elapsed >= 800*time.Millisecond {
		t.Fatalf("non-streaming read was not bounded by the %v timeout: %v (%v)", timeout, elapsed, err)
	}
	if hc.Timeout != timeout {
		t.Fatalf("caller client mutated: Timeout=%v want %v", hc.Timeout, timeout)
	}
}
