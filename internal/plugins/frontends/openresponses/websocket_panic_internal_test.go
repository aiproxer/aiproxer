package openresponses

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/gorilla/websocket"
)

const (
	wsPanicSecret = "unexpected-secret-in-websocket-panic"
	wsPanicTurn   = `{"type":"response.create","model":"gpt-4o","input":"hello"}`
)

func TestWebSocketSessionPanicIsolation(t *testing.T) {
	const child = "AIP_WS_PANIC_TEST_CHILD"
	if os.Getenv(child) == "" {
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWebSocketSessionPanicIsolation$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("session panic escaped containment or failed verification: %v\n%s", err, out)
		}
		if strings.Contains(string(out), wsPanicSecret) {
			t.Fatal("panic payload leaked to process output")
		}
		return
	}

	// Keep actual OpenResponses WS and HTTP streaming requests in flight
	// throughout the affected sessions, then finish both in this same process.
	healthy := make(chan struct{})
	healthyExec := wsPanicExecutor(func() aipapi.EventStream { return newWSPanicStream(healthy) })
	mux := http.NewServeMux()
	mux.Handle("GET /responses", NewWebSocketHandler(WebSocketHandlerConfig{
		AllowUnauthenticated: true,
		Runner:               NewSessionRunner(SessionRunnerConfig{Executor: healthyExec}),
	}))
	mux.Handle("POST /responses", NewHandler(HandlerConfig{
		AllowUnauthenticated: true,
		Executor:             healthyExec,
	}))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	other := dialWSPanicTest(t, srv)
	defer func() { _ = other.Close() }()
	writeWSPanicTurn(t, other)
	readWSPanicEvent(t, other, "response.output_text.delta")

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/responses",
		strings.NewReader(`{"model":"gpt-4o","input":"hello","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected HTTP SSE, got %s (%s)", resp.Status, resp.Header.Get("Content-Type"))
	}

	sse := bufio.NewReader(resp.Body)
	for {
		line, err := sse.ReadString('\n')
		if err != nil {
			t.Fatalf("healthy SSE did not begin: %v", err)
		}
		if strings.HasPrefix(line, "event: response.output_text.delta") {
			break
		}
	}

	for _, operation := range []string{"websocket_read_pump", "websocket_ping_pump", "websocket_age_timer", "websocket_peer_watcher", "websocket_shutdown_watcher", "websocket_continuation_close"} {
		for _, phase := range []string{"idle", "streaming"} {
			t.Run(operation+"/"+phase, func(t *testing.T) {
				testWSPanicSession(t, operation, phase == "streaming")
			})
		}
	}
	t.Run("stream_close/streaming", func(t *testing.T) {
		testWSPanicSession(t, "websocket_turn", true)
	})
	close(healthy)
	readWSPanicEvent(t, other, "response.completed")
	body, err := io.ReadAll(sse)
	if err != nil || !bytes.Contains(body, []byte("response.completed")) {
		t.Fatalf("healthy SSE did not finish: %v, %s", err, body)
	}
	later := dialWSPanicTest(t, srv)
	defer func() { _ = later.Close() }()
	writeWSPanicTurn(t, later)
	readWSPanicEvent(t, later, "response.completed")
}

func testWSPanicSession(t *testing.T, operation string, inFlight bool) {
	t.Helper()
	server, client := tcpWSPair(t, &websocket.Upgrader{})
	defer func() { _ = server.Close() }()
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	trigger := make(chan struct{})
	stream := newWSPanicStream(nil)
	stream.panicOnClose = operation == "websocket_turn"
	var calls atomic.Int32
	runner := NewSessionRunner(SessionRunnerConfig{Executor: wsPanicExecutor(func() aipapi.EventStream {
		calls.Add(1)
		return stream
	})})
	session := newWSSession(server, wsBounds{
		maxAge: time.Minute, idleTimeout: time.Minute, maxMessageBytes: 4096,
		maxQueuedTurns: 1, maxQueuedBytes: 8192,
	}, &WSCounters{}, sdkauth.Decision{}, "", nil)
	store := &wsPanicStore{MemoryStore: aipcont.NewMemoryStoreWithLimits(aipcont.StorageLimits{MaxRecords: 10}), panicBeforeClose: operation == "websocket_continuation_close"}
	session.SetLocalContinuation(store, wsContinuationScope(sdkauth.Decision{}, "panic-test"))
	if operation == "websocket_age_timer" {
		session.bounds.maxAge = 0
	}
	if operation == "websocket_read_pump" {
		server.SetCloseHandler(func(int, string) error { panic(wsPanicSecret) })
	}
	var shutdown context.Context
	if operation == "websocket_shutdown_watcher" {
		shutdown = wsPanicShutdownContext{Context: ctx, trigger: trigger}
	}
	done := make(chan error, 1)
	go func() {
		done <- session.run(ctx, shutdown, runner, func(op string) {
			if op == operation && op != "websocket_read_pump" && op != "websocket_shutdown_watcher" {
				select {
				case <-trigger:
					panic(wsPanicSecret)
				case <-ctx.Done():
				}
			}
		})
	}()
	if inFlight {
		writeWSPanicTurn(t, client)
		readWSPanicEvent(t, client, "response.output_text.delta")
		writeWSPanicTurn(t, client)
		eventuallyInternal(t, time.Second, func() bool { return session.byteBudget.buffered() == 2*int64(len(wsPanicTurn)) })
	}

	switch operation {
	case "websocket_read_pump":
		if err := client.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
	case "websocket_continuation_close", "websocket_turn":
		cancel()
	default:
		close(trigger)
	}

	_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, frame, wireErr := client.ReadMessage()
	wantCode := websocket.CloseAbnormalClosure
	if operation == "websocket_continuation_close" {
		wantCode = websocket.CloseInternalServerErr
	}
	if !websocket.IsCloseError(wireErr, wantCode) || strings.Contains(wireErr.Error(), wsPanicSecret) {
		t.Fatalf("expected safe WS close %d, got %v (%s)", wantCode, wireErr, frame)
	}

	select {
	case err := <-done:
		var pe *safety.PanicError
		boundary := safety.BoundaryWorker
		if operation == "websocket_turn" {
			boundary = safety.BoundaryStream
		}
		if !errors.As(err, &pe) || pe.Operation() != operation || pe.Boundary() != boundary || strings.Contains(err.Error(), wsPanicSecret) {
			t.Fatalf("expected safe failure for %s, got %v", operation, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("session did not terminate and join its workers")
	}
	snapshot := session.counters.Snapshot()
	if b := session.byteBudget.buffered(); b != 0 || snapshot.AgeExpired != 0 || snapshot.IdleClosed != 0 {
		t.Fatalf("buffered=%d, counters=%+v after panic", b, snapshot)
	}
	wantCalls := int32(0)
	if inFlight {
		wantCalls = 1
	}
	if calls.Load() != wantCalls || stream.closes.Load() != wantCalls {
		t.Fatalf("upstream calls=%d, closes=%d, want %d each", calls.Load(), stream.closes.Load(), wantCalls)
	}
	// Release is the stream's own state, not the close-attempt count: an
	// interrupted stream cleanup is reported once and never retried.
	wantStreamReleased := wantCalls == 1 && operation != "websocket_turn"
	if got := stream.released.Load(); got != wantStreamReleased {
		t.Fatalf("upstream stream released=%v, want %v", got, wantStreamReleased)
	}
	if got := store.closes.Load(); got != 1 {
		t.Fatalf("local store close attempts=%d, want 1", got)
	}
	// The injector panics before the store releases. Cleanup completion is the
	// store's own state, not the attempt count, and an interrupted release is
	// reported instead of retried.
	wantReleased := operation != "websocket_continuation_close"
	if got := store.closed.Load(); got != wantReleased {
		t.Fatalf("local store released=%v, want %v", got, wantReleased)
	}
	if wantReleased {
		_ = session.Close()
		return
	}
	err := session.Close()
	var pe *safety.PanicError
	if !errors.As(err, &pe) || pe.Operation() != "websocket_continuation_close" {
		t.Fatalf("interrupted store release must be reported, got %v", err)
	}
	if got := store.closes.Load(); got != 1 {
		t.Fatalf("reported store failure retried: attempts=%d", got)
	}
}

type wsPanicShutdownContext struct {
	context.Context
	trigger <-chan struct{}
}

func (c wsPanicShutdownContext) Done() <-chan struct{} {
	select {
	case <-c.trigger:
		panic(wsPanicSecret)
	case <-c.Context.Done():
		return c.Context.Done()
	}
}

type wsPanicExecutor func() aipapi.EventStream

func (f wsPanicExecutor) Execute(context.Context, *aipapi.Call) (aipapi.EventStream, error) {
	return f(), nil
}

type wsPanicStream struct {
	aipapi.EventStream
	release      <-chan struct{}
	pos          int
	closes       atomic.Int32
	released     atomic.Bool
	panicOnClose bool
}

func newWSPanicStream(release <-chan struct{}) *wsPanicStream {
	return &wsPanicStream{release: release, EventStream: aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "before return"},
		{Kind: aipapi.EventResponseFinished},
	})}
}

func (s *wsPanicStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if s.pos == 3 {
		select {
		case <-s.release:
		case <-ctx.Done():
			return aipapi.Event{}, ctx.Err()
		}
	}
	s.pos++
	return s.EventStream.Recv(ctx)
}

func (s *wsPanicStream) Close() error {
	s.closes.Add(1)
	if s.panicOnClose {
		// Interrupted before the underlying stream is released: the session must
		// report the failure, must not retry, and must not claim release.
		panic(wsPanicSecret)
	}
	err := s.EventStream.Close()
	s.released.Store(true)
	return err
}

type wsPanicStore struct {
	*aipcont.MemoryStore
	closes           atomic.Int32
	closed           atomic.Bool
	panicBeforeClose bool
}

func (s *wsPanicStore) Close() error {
	if s.closes.Add(1) == 1 && s.panicBeforeClose {
		panic(wsPanicSecret)
	}
	err := s.MemoryStore.Close()
	s.closed.Store(true)
	return err
}

func dialWSPanicTest(t *testing.T, srv *httptest.Server) *websocket.Conn {
	t.Helper()
	d := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	conn, _, err := d.DialContext(t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func writeWSPanicTurn(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
	if err := conn.WriteMessage(websocket.TextMessage, []byte(wsPanicTurn)); err != nil {
		t.Fatal(err)
	}
}

func readWSPanicEvent(t *testing.T, conn *websocket.Conn, eventType string) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		var msg struct{ Type string }
		if err := conn.ReadJSON(&msg); err != nil {
			t.Fatalf("reading %s: %v", eventType, err)
		}
		if msg.Type == eventType {
			return
		}
	}
}
