package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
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

type streamingTimeoutDA struct{}

func (streamingTimeoutDA) GetDirectAccessToken(context.Context, bool) (DirectAccessToken, error) {
	return DirectAccessToken{Token: "t"}, nil
}

func streamingTimeoutDripServer(t *testing.T) *httptest.Server {
	t.Helper()
	anthropicFrame := `data: {"type":"message_start","message":{"id":"m1","usage":{"input_tokens":1,"output_tokens":0}}}` + "\n\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}` + "\n\n"
	openAIFrame := `data: {"choices":[{"delta":{"content":"x"}}]}` + "\n\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		frame := anthropicFrame
		if strings.Contains(r.URL.Path, "/openai/") {
			frame = openAIFrame
		}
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

func TestExecuteStreamingSurvivesHTTPTimeout(t *testing.T) {
	cases := []struct {
		name  string
		model string
	}{
		{name: "anthropic", model: ModelHaiku45},
		{name: "openai", model: "gpt-streaming-timeout-test"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := streamingTimeoutDripServer(t)
			cfg := Config{AIGatewayURL: srv.URL, HTTPTimeout: "300ms"}
			hc, err := cfg.HTTPClient()
			if err != nil {
				t.Fatal(err)
			}
			cl := &Client{Config: cfg, DirectAccessManager: streamingTimeoutDA{}, HTTPClient: hc}
			inv := backendplugin.Invocation{DeliveryMode: string(aipapi.DeliveryModeStreaming)}
			es, err := cl.Execute(context.Background(), inv, streamingTimeoutCall(), tc.model)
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
