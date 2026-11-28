package stdhttp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	coreconfig "github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/infra/metrics"
	"github.com/aiproxer/aiproxer/internal/testkit"
)

func flushNow(w http.ResponseWriter) {
	fl, ok := w.(http.Flusher)
	if !ok {
		panic("response writer does not implement http.Flusher")
	}
	fl.Flush()
}

func abortStackConfig(accessLog bool) *coreconfig.Config {
	return &coreconfig.Config{
		Logging:       coreconfig.LoggingConfig{AccessLog: accessLog},
		Observability: coreconfig.ObservabilityConfig{Tracing: coreconfig.TracingConfig{Enabled: false}},
	}
}

func newAbortTestServer(t *testing.T, cfg *coreconfig.Config, logger *slog.Logger, prom *metrics.HTTPMetrics, inner http.Handler) *httptest.Server {
	t.Helper()
	h := stackHTTPHandler(stackHTTPInput{
		Cfg: cfg, Log: logger, Security: HTTPSecurityInput{}, TraceGen: diag.NewTraceIDGenerator(), Inner: inner, HTTPProm: prom,
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	srv.Client().Timeout = 5 * time.Second
	return srv
}

func TestStackHTTPHandler_partialSSEPanic_abortsHTTP1Transport(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("/sse", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"delta\":\"partial\"}\n\n")
		flushNow(w)
		panic("after partial SSE")
	})
	mux.HandleFunc("/ok", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	srv := newAbortTestServer(t, abortStackConfig(false), testkit.DiscardLogger(), nil, mux)

	res, err := srv.Client().Get(srv.URL + "/sse")
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status=%d want committed 200", res.StatusCode)
	}
	body, readErr := io.ReadAll(res.Body)
	if closeErr := res.Body.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if readErr == nil {
		t.Fatalf("client read the aborted stream to a clean EOF; want premature termination (body=%q)", body)
	}
	if !strings.Contains(string(body), `"delta":"partial"`) {
		t.Fatalf("body=%q want the committed partial SSE event", body)
	}
	if strings.Contains(string(body), "[DONE]") || strings.Contains(string(body), "internal error") {
		t.Fatalf("aborted SSE must not carry a success terminal or a second error body, got %q", body)
	}

	res2, err := srv.Client().Get(srv.URL + "/ok")
	if err != nil {
		t.Fatalf("server did not survive the abort: %v", err)
	}
	if closeErr := res2.Body.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if res2.StatusCode != http.StatusNoContent {
		t.Fatalf("subsequent request status=%d want 204", res2.StatusCode)
	}
}

func TestStackHTTPHandler_postHeaderPanic_abortsHTTP1Transport(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("/headers", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		flushNow(w)
		panic("after headers")
	})
	srv := newAbortTestServer(t, abortStackConfig(false), testkit.DiscardLogger(), nil, mux)

	res, err := srv.Client().Get(srv.URL + "/headers")
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(res.Body)
	if closeErr := res.Body.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if readErr == nil {
		t.Fatalf("client read the aborted header-only response to a clean EOF; want premature termination (body=%q)", body)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status=%d want committed 200", res.StatusCode)
	}
	if len(body) != 0 {
		t.Fatalf("body=%q want no bytes after the committed header", body)
	}
}

func TestStackHTTPHandler_partialSSEPanic_abortsHTTP2Stream(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("/sse", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"delta\":\"partial\"}\n\n")
		flushNow(w)
		panic("after partial SSE")
	})
	mux.HandleFunc("/ok", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	h := stackHTTPHandler(stackHTTPInput{
		Cfg: abortStackConfig(false), Log: testkit.DiscardLogger(), Security: HTTPSecurityInput{},
		TraceGen: diag.NewTraceIDGenerator(), Inner: mux, HTTPProm: nil,
	})
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	client := srv.Client()
	client.Timeout = 5 * time.Second

	res, err := client.Get(srv.URL + "/sse")
	if err != nil {
		t.Fatal(err)
	}
	if res.ProtoMajor != 2 {
		t.Fatalf("proto=%s want HTTP/2", res.Proto)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status=%d want committed 200", res.StatusCode)
	}
	body, readErr := io.ReadAll(res.Body)
	if closeErr := res.Body.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if readErr == nil {
		t.Fatalf("HTTP/2 client read the aborted stream to a clean EOF; want stream reset (body=%q)", body)
	}
	if !strings.Contains(string(body), `"delta":"partial"`) {
		t.Fatalf("body=%q want the committed partial SSE event", body)
	}

	res2, err := client.Get(srv.URL + "/ok")
	if err != nil {
		t.Fatalf("HTTP/2 connection did not survive the stream abort: %v", err)
	}
	if closeErr := res2.Body.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if res2.StatusCode != http.StatusNoContent {
		t.Fatalf("subsequent HTTP/2 request status=%d want 204", res2.StatusCode)
	}
}

func TestStackHTTPHandler_panicBeforeFinalCommit_returnsSafe500(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		writeBefore func(http.ResponseWriter)
		want102     bool
	}{
		{name: "precommit"},
		{name: "after102", writeBefore: func(w http.ResponseWriter) { w.WriteHeader(http.StatusProcessing) }, want102: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mux := http.NewServeMux()
			mux.HandleFunc("/panic", func(w http.ResponseWriter, _ *http.Request) {
				if tc.writeBefore != nil {
					tc.writeBefore(w)
				}
				panic("private panic detail")
			})
			mux.HandleFunc("/ok", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})
			srv := newAbortTestServer(t, abortStackConfig(false), testkit.DiscardLogger(), nil, mux)

			informational := 0
			req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
				Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
					if code == http.StatusProcessing {
						informational++
					}
					return nil
				},
			}), http.MethodGet, srv.URL+"/panic", nil)
			if err != nil {
				t.Fatal(err)
			}
			res, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("pre-final-commit panic must return a safe response, got transport error: %v", err)
			}
			body, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatal(err)
			}
			if closeErr := res.Body.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if res.StatusCode != http.StatusInternalServerError {
				t.Fatalf("status=%d want 500", res.StatusCode)
			}
			if string(body) != "internal error\n" {
				t.Fatalf("body=%q want the safe internal error envelope", body)
			}
			if strings.Contains(string(body), "private panic detail") {
				t.Fatalf("body leaked the panic value: %q", body)
			}
			if tc.want102 && informational != 1 {
				t.Fatalf("observed %d informational responses, want one 102 before the final 500", informational)
			}

			res2, err := srv.Client().Get(srv.URL + "/ok")
			if err != nil {
				t.Fatal(err)
			}
			if closeErr := res2.Body.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if res2.StatusCode != http.StatusNoContent {
				t.Fatalf("subsequent request status=%d want 204", res2.StatusCode)
			}
		})
	}
}

func TestStackHTTPHandler_committedPanic_leavesConcurrentStreamIntact(t *testing.T) {
	t.Parallel()
	for _, protocol := range []string{"http1", "http2"} {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			release := make(chan struct{})
			releaseStream := sync.OnceFunc(func() { close(release) })
			mux := http.NewServeMux()
			mux.HandleFunc("/hold", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: first\n\n")
				flushNow(w)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				_, _ = io.WriteString(w, "data: last\n\n")
			})
			mux.HandleFunc("/crash", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "data: partial\n\n")
				flushNow(w)
				panic("after partial SSE")
			})
			h := stackHTTPHandler(stackHTTPInput{
				Cfg: abortStackConfig(false), Log: testkit.DiscardLogger(), TraceGen: diag.NewTraceIDGenerator(), Inner: mux,
			})
			srv := httptest.NewUnstartedServer(h)
			if protocol == "http2" {
				srv.EnableHTTP2 = true
				srv.StartTLS()
			} else {
				srv.Start()
			}
			t.Cleanup(srv.Close)
			t.Cleanup(releaseStream)
			client := srv.Client()
			client.Timeout = 5 * time.Second

			get := func(path string) (*http.Response, net.Conn) {
				t.Helper()
				var conn net.Conn
				ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
					GotConn: func(info httptrace.GotConnInfo) { conn = info.Conn },
				})
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = res.Body.Close() })
				return res, conn
			}

			hold, holdConn := get("/hold")
			crash, crashConn := get("/crash")
			if protocol == "http2" && (hold.ProtoMajor != 2 || crash.ProtoMajor != 2 || holdConn == nil || holdConn != crashConn) {
				t.Fatal("expected two active HTTP/2 streams on the same connection")
			}
			body, err := io.ReadAll(crash.Body)
			if err == nil || string(body) != "data: partial\n\n" {
				t.Fatalf("crashed stream: body=%q error=%v; want partial data and a transport error", body, err)
			}

			if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
				t.Fatalf("crashed stream reached the test deadline instead of aborting: %v", err)
			}
			releaseStream()
			body, err = io.ReadAll(hold.Body)
			if err != nil || string(body) != "data: first\n\ndata: last\n\n" {
				t.Fatalf("unrelated stream: body=%q error=%v; want complete stream", body, err)
			}
		})
	}
}

func TestStackHTTPHandler_committedPanic_accessLogRecordsAbortedCommittedStatus(t *testing.T) {
	t.Parallel()
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	mux := http.NewServeMux()
	mux.HandleFunc("/sse", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: partial\n\n")
		flushNow(w)
		panic("after partial SSE")
	})
	srv := newAbortTestServer(t, abortStackConfig(true), logger, nil, mux)

	res, err := srv.Client().Get(srv.URL + "/sse")
	if err != nil {
		t.Fatal(err)
	}
	if _, readErr := io.ReadAll(res.Body); readErr == nil {
		t.Fatal("aborted stream read to a clean EOF; want premature termination")
	}
	if closeErr := res.Body.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}

	srv.Close()

	var access map[string]any
	accessLines, innerCrashes, outerCrashes := 0, 0, 0
	scan := bufio.NewScanner(&logBuf)
	for scan.Scan() {
		var m map[string]any
		if err := json.Unmarshal(scan.Bytes(), &m); err != nil {
			t.Fatalf("log line: %v", err)
		}
		switch m["msg"] {
		case "http.access":
			accessLines++
			access = m
		case "stdhttp: isolated panic in request handler":
			innerCrashes++
		case "stdhttp: isolated panic in outer HTTP handler":
			outerCrashes++
		}
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	if accessLines != 1 {
		t.Fatalf("access log lines=%d want 1, logs=%q", accessLines, logBuf.String())
	}
	if status, ok := access["status"].(float64); !ok || status != http.StatusOK {
		t.Fatalf("access status=%v want committed 200 (no rewritten status)", access["status"])
	}
	if aborted, ok := access["aborted"].(bool); !ok || !aborted {
		t.Fatalf("access aborted=%v want true crash classification", access["aborted"])
	}
	if innerCrashes != 1 || outerCrashes != 0 {
		t.Fatalf("crash logs inner=%d outer=%d want exactly one inner log; logs=%q", innerCrashes, outerCrashes, logBuf.String())
	}
}

func TestStackHTTPHandler_deliberateAbortSentinel_terminatesWithoutCrashLog(t *testing.T) {
	t.Parallel()
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelError}))
	mux := http.NewServeMux()
	mux.HandleFunc("/abort", func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	})
	srv := newAbortTestServer(t, abortStackConfig(false), logger, nil, mux)

	res, err := srv.Client().Get(srv.URL + "/abort")
	if err == nil {
		_ = res.Body.Close()
		t.Fatal("deliberate abort returned a response; want a terminated transport")
	}
	srv.Close()
	if strings.Contains(logBuf.String(), "isolated panic") {
		t.Fatalf("deliberate http.ErrAbortHandler must not be logged as an unexpected crash: %q", logBuf.String())
	}
}

func TestStackHTTPHandler_panicAfterHijack_ownerClosesSocket(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("/hijack", func(w http.ResponseWriter, _ *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			panic("hijacker unavailable")
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			panic(err)
		}
		defer func() { _ = conn.Close() }()
		_, _ = conn.Write([]byte("hijacked"))
		panic("after hijack")
	})
	srv := newAbortTestServer(t, abortStackConfig(false), testkit.DiscardLogger(), nil, mux)

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "GET /hijack HTTP/1.1\r\nHost: test\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("owner did not close the hijacked connection cleanly: %v", err)
	}
	if string(got) != "hijacked" {
		t.Fatalf("connection bytes=%q want only the owner's bytes (no recovery response)", got)
	}
}
