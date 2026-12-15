package codex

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

	"github.com/aiproxer/aiproxer/connectors/codex/internal/routingstub"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const (
	streamingTimeoutClientTimeout = 300 * time.Millisecond
	streamingTimeoutDripInterval  = 70 * time.Millisecond
	streamingTimeoutDripDeltas    = 12
)

// dripResponsesServer speaks the Codex HTTPS Responses SSE framing: a
// response.created frame, then one output_text delta per interval, then
// response.completed and [DONE]. The whole stream outlives a 300ms client
// timeout while events keep arriving.
func dripResponsesServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		writeFrame := func(raw string) {
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", jsonFrameType(raw), raw)
			if flusher != nil {
				flusher.Flush()
			}
		}
		writeFrame(`{"type":"response.created","sequence_number":0,"response":{"id":"resp_drip","object":"response","created_at":1715620000,"status":"in_progress","model":"gpt-5.3-codex-spark"}}`)
		for i := range streamingTimeoutDripDeltas {
			writeFrame(fmt.Sprintf(`{"type":"response.output_text.delta","sequence_number":%d,"item_id":"msg_drip","output_index":0,"content_index":0,"delta":"x"}`, i+1))
			time.Sleep(streamingTimeoutDripInterval)
		}
		writeFrame(`{"type":"response.completed","sequence_number":13,"response":{"id":"resp_drip","object":"response","created_at":1715620000,"status":"completed","model":"gpt-5.3-codex-spark","output":[{"type":"message","id":"msg_drip","status":"completed","role":"assistant","content":[{"type":"output_text","text":"x"}]}],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}`)
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func jsonFrameType(raw string) string {
	const key = `"type":"`
	_, after, ok := strings.Cut(raw, key)
	if !ok {
		return "message"
	}
	before, _, ok := strings.Cut(after, `"`)
	if !ok {
		return "message"
	}
	return before
}

func timedClientForServer(srv *httptest.Server) *http.Client {
	return &http.Client{Transport: srv.Client().Transport, Timeout: streamingTimeoutClientTimeout}
}

func TestEngineHTTPSStreamingSurvivesClientTimeout(t *testing.T) {
	t.Parallel()

	srv := dripResponsesServer(t)
	timed := timedClientForServer(srv)
	engine, err := New(Config{
		BaseURL:     srv.URL,
		AccessToken: "scenario-token",
		Transport:   TransportHTTPS,
		HTTPClient:  timed,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })

	call := nativeScenarioCall("streaming-timeout-session", []aipapi.Item{nativeText(aipapi.RoleUser, "hi")})
	start := time.Now()
	stream, err := engine.Open(context.Background(), &call, routingstub.AttemptCandidate{Primary: routingstub.Primary{Model: "gpt-5.3-codex-spark"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	events := 0
	for {
		_, err = stream.Recv(context.Background())
		if err != nil {
			break
		}
		events++
		if events > 500 {
			t.Fatalf("stream produced more than 500 events")
		}
	}
	elapsed := time.Since(start)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("codex stream died before EOF: events=%d elapsed=%v err=%v", events, elapsed, err)
	}
	if events < streamingTimeoutDripDeltas {
		t.Fatalf("events=%d want at least %d drip deltas (elapsed=%v)", events, streamingTimeoutDripDeltas, elapsed)
	}
	if elapsed < streamingTimeoutDripDeltas*streamingTimeoutDripInterval {
		t.Fatalf("stream ended too fast: elapsed=%v events=%d", elapsed, events)
	}
	if timed.Timeout != streamingTimeoutClientTimeout {
		t.Fatalf("caller client mutated: timeout=%v", timed.Timeout)
	}
}

func TestStreamingHTTPClientSharesTransportAndClearsOnlyTimeout(t *testing.T) {
	t.Parallel()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{}
	redirect := func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	base := &http.Client{Transport: transport, Jar: jar, CheckRedirect: redirect, Timeout: 42 * time.Second}

	view := streamingHTTPClient(base)
	if view == nil || view == base {
		t.Fatal("streamingHTTPClient must return a distinct clone")
	}
	if view.Timeout != 0 {
		t.Fatalf("clone timeout=%v want 0", view.Timeout)
	}
	if view.Transport != transport || view.Jar != jar {
		t.Fatal("clone must share Transport and Jar")
	}
	if view.CheckRedirect == nil || view.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("clone must share CheckRedirect")
	}
	if base.Timeout != 42*time.Second {
		t.Fatalf("caller client mutated: timeout=%v", base.Timeout)
	}
	if got := streamingHTTPClient(nil); got != nil {
		t.Fatalf("nil client = %v, want nil", got)
	}
	zero := &http.Client{}
	if got := streamingHTTPClient(zero); got != zero {
		t.Fatal("zero-timeout client must pass through unchanged")
	}
}

func TestCodexOpenEnvSplitsStreamingAndTimedClients(t *testing.T) {
	t.Parallel()

	transport := &http.Transport{}
	timed := &http.Client{Transport: transport, Timeout: 42 * time.Second}
	cfg := Config{BaseURL: "https://example.test/backend-api/codex", AccessToken: "t", Transport: TransportHTTPS, HTTPClient: timed}
	call := nativeScenarioCall("split-session", []aipapi.Item{nativeText(aipapi.RoleUser, "hi")})
	cand := routingstub.AttemptCandidate{Primary: routingstub.Primary{Model: "gpt-5.3-codex-spark"}}
	env, err := prepareCodexOpenEnv(context.Background(), &cfg, call, cand, newDowngradePolicy(cfg), nil)
	if err != nil {
		t.Fatal(err)
	}
	if env.client != timed {
		t.Fatal("env.client must stay the caller's timed client for OAuth refresh and WS transport borrow")
	}
	if env.streamClient == nil || env.streamClient == timed {
		t.Fatal("streaming attempt must use a distinct clone")
	}
	if env.streamClient.Timeout != 0 {
		t.Fatalf("streamClient timeout=%v want 0", env.streamClient.Timeout)
	}
	if env.streamClient.Transport != transport {
		t.Fatal("streamClient must share the caller's Transport")
	}
	attempt := env.newAttempt(context.Background(), &cfg, call, []byte(`{}`), nil)
	if attempt.client != env.streamClient {
		t.Fatal("HTTPS attempt must run on the streaming clone")
	}
	if timed.Timeout != 42*time.Second {
		t.Fatalf("caller client mutated: timeout=%v", timed.Timeout)
	}
}

func TestNativeContextCoordinatorKeepsTimedClientForCompaction(t *testing.T) {
	t.Parallel()

	timed := &http.Client{Timeout: 42 * time.Second}
	cfg := Config{
		BaseURL:    "https://example.test/backend-api/codex",
		HTTPClient: timed,
		NativeContext: &NativeContextConfig{
			Enabled: true,
			Compaction: NativeCompactionConfig{
				Enabled: true, TriggerTokens: 256, RetainedMessageTokens: 1, MinSavingsTokens: 1,
				StateTTL: timeHour, MaxEntries: 8, MaxEntryBytes: 1 << 20, FailureCooldown: timeMinute,
			},
		},
	}
	coordinator := newNativeContextCoordinator(cfg, "")
	if coordinator == nil {
		t.Fatal("coordinator is nil for compaction-enabled config")
	}
	defer coordinator.Close()
	compactor, ok := coordinator.compactor.(*compactionClient)
	if !ok {
		t.Fatalf("compactor type %T, want *compactionClient", coordinator.compactor)
	}
	if compactor.client != timed {
		t.Fatalf("compaction client = %p, want the caller's timed client %p", compactor.client, timed)
	}
	if compactor.client.Timeout != 42*time.Second {
		t.Fatalf("compaction client timeout=%v want 42s", compactor.client.Timeout)
	}
}

func TestOAuthRefreshRemainsBoundedByClientTimeout(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"x`)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		time.Sleep(700 * time.Millisecond)
		_, _ = io.WriteString(w, `"}`)
	}))
	t.Cleanup(srv.Close)

	timed := timedClientForServer(srv)
	cfg := Config{RefreshToken: "refresh-1", OAuthTokenURL: srv.URL}
	start := time.Now()
	_, err := refreshOAuthAccessToken(context.Background(), cfg, timed)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("oauth refresh survived the whole-body client timeout")
	}
	// The refresh context bound is 30s, so finishing well under the 700ms
	// drip can only come from the timed client killing the body read.
	if elapsed >= 700*time.Millisecond {
		t.Fatalf("oauth refresh was not bounded by client timeout: elapsed=%v err=%v", elapsed, err)
	}
	if timed.Timeout != streamingTimeoutClientTimeout {
		t.Fatalf("caller client mutated: timeout=%v", timed.Timeout)
	}
}

func TestCompactionRemainsBoundedByClientTimeout(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"r","object":"response.compaction","output":[{"type":"compaction_summary","id":"cmp","encrypted_content":"opaque"`)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		time.Sleep(700 * time.Millisecond)
		_, _ = io.WriteString(w, `}]}`)
	}))
	t.Cleanup(srv.Close)

	request, err := buildCompactionRequest(
		Payload{Model: "m", Input: []inputItem{textMessageItem{Type: "message", Role: "user", Content: "x"}}},
		[]inputItem{textMessageItem{Type: "message", Role: "user", Content: "x"}},
		Config{AccessToken: "token", BaseURL: srv.URL}, "conv", nil)
	if err != nil {
		t.Fatal(err)
	}
	timed := timedClientForServer(srv)
	client := newCompactionClient(timed, srv.URL+"/responses/compact")
	start := time.Now()
	_, err = client.Compact(context.Background(), request)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("compaction survived the whole-body client timeout")
	}
	if elapsed >= 700*time.Millisecond {
		t.Fatalf("compaction was not bounded by client timeout: elapsed=%v err=%v", elapsed, err)
	}
	if timed.Timeout != streamingTimeoutClientTimeout {
		t.Fatalf("caller client mutated: timeout=%v", timed.Timeout)
	}
}
