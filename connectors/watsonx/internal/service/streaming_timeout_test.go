package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func streamingTimeoutCall() aipapi.Call {
	return aipapi.Call{
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
		Invocation: aipapi.Invocation{
			Operation:     aipapi.OperationOpenAIChatCompletions,
			DeliveryMode:  aipapi.DeliveryModeStreaming,
			TransportMode: aipapi.TransportModeStreaming,
		},
	}
}

func recvStreamingTimeoutAll(t *testing.T, es aipapi.ManagedEventStream) (int, time.Duration, error) {
	t.Helper()
	start := time.Now()
	n := 0
	for {
		_, err := es.Recv(context.Background())
		if err != nil {
			return n, time.Since(start), err
		}
		n++
		if n > 500 {
			return n, time.Since(start), fmt.Errorf("too many events")
		}
	}
}

func requireStreamingSurvival(t *testing.T, es aipapi.ManagedEventStream) {
	t.Helper()
	n, elapsed, err := recvStreamingTimeoutAll(t, es)
	t.Logf("events=%d elapsed=%v err=%v", n, elapsed, err)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("stream did not survive the 300ms http client timeout: err=%v events=%d elapsed=%v", err, n, elapsed)
	}
	if elapsed < 600*time.Millisecond {
		t.Fatalf("stream ended after %v, before the 800ms drip finished (events=%d err=%v)", elapsed, n, err)
	}
	if n < 4 {
		t.Fatalf("too few events survived: %d (err=%v elapsed=%v)", n, err, elapsed)
	}
}

func streamingTimeoutDripServer(t *testing.T, frame string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		for range 8 {
			_, _ = fmt.Fprint(w, frame)
			if fl != nil {
				fl.Flush()
			}
			select {
			case <-time.After(100 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestStreamingHTTPClientClonesWithoutMutatingShared(t *testing.T) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{}
	timed := &http.Client{
		Transport: transport,
		Jar:       jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Timeout: 300 * time.Millisecond,
	}
	clone := streamingHTTPClient(timed)
	if clone == timed {
		t.Fatal("streaming client aliases the shared client")
	}
	if clone.Timeout != 0 {
		t.Fatalf("streaming Timeout=%v, want 0", clone.Timeout)
	}
	if clone.Transport != http.RoundTripper(transport) {
		t.Fatal("streaming client does not share the shared Transport")
	}
	if clone.Jar != jar {
		t.Fatal("streaming client does not share the shared Jar")
	}
	if clone.CheckRedirect == nil {
		t.Fatal("streaming client lost CheckRedirect")
	}
	if timed.Timeout != 300*time.Millisecond {
		t.Fatalf("shared client mutated: Timeout=%v, want 300ms", timed.Timeout)
	}
	if streamingHTTPClient(nil) != nil {
		t.Fatal("nil client must pass through")
	}
	zero := &http.Client{}
	if streamingHTTPClient(zero) != zero {
		t.Fatal("zero-timeout client must pass through unchanged")
	}
}

func TestOpenStreamingSurvivesHTTPTimeout(t *testing.T) {
	cases := []struct {
		name         string
		inferenceAPI string
		frame        string
	}{
		{
			name:         "chat",
			inferenceAPI: "chat",
			frame:        `data: {"choices":[{"delta":{"content":"x"}}]}` + "\n\n",
		},
		{
			name:         "generation",
			inferenceAPI: "generation",
			frame:        `data: {"results":[{"generated_text":"x"}]}` + "\n\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := streamingTimeoutDripServer(t, tc.frame)
			cfg := Config{Region: "r", ProjectID: "p", APIOrigin: srv.URL, InferenceAPI: tc.inferenceAPI, APIVersion: "2024-01-01", HTTPTimeout: "300ms"}
			hc, err := cfg.HTTPClient()
			if err != nil {
				t.Fatal(err)
			}
			cl := &Client{Config: cfg, TokenProvider: StaticTokenProvider("t"), HTTPClient: hc}
			es, err := cl.Open(context.Background(), streamingTimeoutCall(), "model-x")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = es.Close() }()
			requireStreamingSurvival(t, es)
			if hc.Timeout != 300*time.Millisecond {
				t.Fatalf("shared client mutated: Timeout=%v, want 300ms", hc.Timeout)
			}
		})
	}
}
