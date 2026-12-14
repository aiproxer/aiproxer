package openresponsescompat

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"gopkg.in/yaml.v3"
)

func compatRespTimeoutClient(clientTimeout time.Duration) *http.Client {
	tune := httpclient.DefaultTransportTune()
	tune.ClientTimeout = clientTimeout
	tune.ResponseHeaderTimeout = 5 * time.Second
	return httpclient.StandardWithTune(false, tune)
}

// The generic OpenResponses backend shares one HTTP client between its
// streaming create, non-streaming create, and compaction calls; only the
// streaming attempt may drop Client.Timeout (#3042).
func TestStreaming_outlivesClientTimeout(t *testing.T) {
	t.Parallel()
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		for _, rec := range textRecords() {
			select {
			case <-time.After(60 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, "event: "+rec.eventType+"\n"+"data: "+string(rec.data)+"\n\n")
			if fl != nil {
				fl.Flush()
			}
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if fl != nil {
			fl.Flush()
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(srv.Close)

	raw := "backend_prefix: drip-or\nbase_url: " + srv.URL + "\n"
	var n yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &n); err != nil {
		t.Fatal(err)
	}
	be, err := Build("drip-inst", n, compatRespTimeoutClient(100*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	es, err := be.Open(context.Background(), streamingCreateCall(), streamingCandidate())
	if err != nil {
		t.Fatalf("opening drip stream killed by client timeout: %v", err)
	}
	events := drainManagedEvents(t, es)
	if !hasTextDelta(events, "Hello") || !hasTextDelta(events, " world") {
		t.Fatalf("expected drip deltas, got %+v", events)
	}
	if !hasEventKind(events, aipapi.EventResponseFinished) {
		t.Fatalf("expected terminal finished event, got %+v", events)
	}
}

// The same shared client serves the non-streaming create; clearing its
// timeout globally (instead of only for the streaming attempt) would lose
// whole-body protection there.
func TestNonStreaming_stillHonorsClientTimeout(t *testing.T) {
	t.Parallel()
	handler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fl, _ := w.(http.Flusher)
		w.WriteHeader(http.StatusOK)
		if fl != nil {
			fl.Flush()
		}
		select {
		case <-time.After(400 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}
	srv := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(srv.Close)

	raw := "backend_prefix: drip-or\nbase_url: " + srv.URL + "\n"
	var n yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &n); err != nil {
		t.Fatal(err)
	}
	be, err := Build("drip-inst", n, compatRespTimeoutClient(100*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := be.Open(context.Background(), itemAuthorityCreateCall(), streamingCandidate()); err == nil {
		t.Fatal("non-streaming call unexpectedly succeeded past ClientTimeout; whole-body timeout protection must remain")
	}
}
