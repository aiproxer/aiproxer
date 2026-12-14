package acp

import (
	"context"
	"encoding/json"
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
)

const (
	streamingTimeoutClientTimeout = 300 * time.Millisecond
	streamingTimeoutDripInterval  = 70 * time.Millisecond
	streamingTimeoutDripLines     = 12
)

// dripACPServer speaks just enough ACP HTTP JSON-RPC for OpenHTTPPrompt:
// unary initialize/authenticate/session-new replies, then a session/prompt
// NDJSON stream that drips one chunk per interval before the terminal
// result. The whole prompt stream therefore outlives a 300ms client
// timeout while events keep arriving.
func dripACPServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "parse", http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "session/prompt":
			w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
			flusher, _ := w.(http.Flusher)
			for range streamingTimeoutDripLines {
				line := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"x"}}}}`
				_, _ = io.WriteString(w, line+"\n")
				if flusher != nil {
					flusher.Flush()
				}
				time.Sleep(streamingTimeoutDripInterval)
			}
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`+"\n", req.ID)
			if flusher != nil {
				flusher.Flush()
			}
		default:
			result := `{}`
			if req.Method == "session/new" {
				result = `{"sessionId":"s1"}`
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func slowUnaryServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":`)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		time.Sleep(700 * time.Millisecond)
		_, _ = io.WriteString(w, `{}}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func timedClientForServer(srv *httptest.Server) *http.Client {
	return &http.Client{Transport: srv.Client().Transport, Timeout: streamingTimeoutClientTimeout}
}

func assertTimeoutBounded(t *testing.T, elapsed time.Duration, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("call survived the whole-body client timeout")
	}
	if elapsed >= 700*time.Millisecond {
		t.Fatalf("call was not bounded by client timeout: elapsed=%v err=%v", elapsed, err)
	}
	if !strings.Contains(err.Error(), "Timeout") && !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("error not timeout-shaped: %v", err)
	}
}

func TestOpenHTTPPromptStreamingSurvivesClientTimeout(t *testing.T) {
	t.Parallel()

	srv := dripACPServer(t)
	timed := timedClientForServer(srv)
	call := aipapi.Call{
		ID:    "x",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
	}
	start := time.Now()
	stream, err := OpenHTTPPrompt(context.Background(), Config{BaseURL: srv.URL, HTTPClient: timed}, call)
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
		t.Fatalf("prompt stream died before EOF: events=%d elapsed=%v err=%v", events, elapsed, err)
	}
	if events == 0 {
		t.Fatal("prompt stream produced no events")
	}
	if elapsed < streamingTimeoutDripLines*streamingTimeoutDripInterval {
		t.Fatalf("prompt stream ended too fast: elapsed=%v events=%d", elapsed, events)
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

func TestHTTPTransportCallUnaryRemainsBoundedByClientTimeout(t *testing.T) {
	t.Parallel()

	srv := slowUnaryServer(t)
	timed := timedClientForServer(srv)
	tr, err := newHTTPTransport(srv.URL, timed)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = tr.CallUnary(context.Background(), []byte(`{}`), http.StatusOK)
	assertTimeoutBounded(t, time.Since(start), err)
	if tr.hc != timed || timed.Timeout != streamingTimeoutClientTimeout {
		t.Fatal("unary transport must keep the caller's timed client unchanged")
	}
}

func TestHTTPTransportSendJSONRPCRemainsBoundedByClientTimeout(t *testing.T) {
	t.Parallel()

	srv := slowUnaryServer(t)
	timed := timedClientForServer(srv)
	tr, err := newHTTPTransport(srv.URL, timed)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = tr.SendJSONRPC(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	assertTimeoutBounded(t, time.Since(start), err)
	if timed.Timeout != streamingTimeoutClientTimeout {
		t.Fatalf("caller client mutated: timeout=%v", timed.Timeout)
	}
}
