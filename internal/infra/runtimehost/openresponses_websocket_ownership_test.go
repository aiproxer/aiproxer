package runtimehost_test

// Production-wiring ownership evidence for CS03 (issue #2074): a WebSocket turn
// that panics inside its executor cleanup must still return the request
// generation to its ownership baseline and must not prevent that generation from
// being retired afterwards. Unlike the frontend package's focused worker
// matrix, this test composes the real dispatcher, lease, generation executor
// facade, OpenResponses WebSocket handler and session runner.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openresponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/gorilla/websocket"
)

// ownershipPlane is an immutable published request plane: one handler and the
// generation executor facade it serves turns through, plus observable release.
type ownershipPlane struct {
	handler  http.Handler
	exec     *ownershipExecutor
	quiesces atomic.Int32
	closes   atomic.Int32
}

func (p *ownershipPlane) Handler() http.Handler             { return p.handler }
func (p *ownershipPlane) ExecutorView() aipsdk.ExecutorView { return p.exec }
func (p *ownershipPlane) Quiesce(context.Context) error     { p.quiesces.Add(1); return nil }
func (p *ownershipPlane) Close() error                      { p.closes.Add(1); return nil }

// panicCloseStream is a complete turn whose Close panics before releasing. The
// panic therefore escapes the turn runner, not a completed cleanup.
type panicCloseStream struct {
	inner aipapi.EventStream
}

func (s *panicCloseStream) Recv(ctx context.Context) (aipapi.Event, error) { return s.inner.Recv(ctx) }

func (s *panicCloseStream) Close() error {
	panic("turn stream cleanup panic")
}

type ownershipExecutor struct{ streams atomic.Int32 }

func (e *ownershipExecutor) Execute(context.Context, *aipapi.Call) (aipapi.EventStream, error) {
	e.streams.Add(1)
	return &panicCloseStream{inner: aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "before return"},
		{Kind: aipapi.EventResponseFinished},
	})}, nil
}

func (e *ownershipExecutor) CancelALeg(context.Context, aipapi.ALegCancelRequest) error { return nil }

func (e *ownershipExecutor) WallClock() func() time.Time { return nil }

func newOwnershipPlane(m *runtimehost.Manager, handlerInvocations *atomic.Int32) *ownershipPlane {
	exec := &ownershipExecutor{}
	ws := openresponses.NewWebSocketHandler(openresponses.WebSocketHandlerConfig{
		AllowUnauthenticated: true,
		Runner: openresponses.NewSessionRunner(openresponses.SessionRunnerConfig{
			Executor: runtimehost.NewGenerationExecutor(m),
		}),
	})
	return &ownershipPlane{
		exec: exec,
		handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handlerInvocations.Add(1)
			ws.ServeHTTP(w, r)
		}),
	}
}

// TestGenerationOwnership_RestoredAfterWebSocketTurnPanic proves the production
// path releases the request lease and any provider pin after an isolated turn
// panic: the generation refcount returns to baseline, the handler returns, and
// the affected generation still retires (quiesce + close exactly once). It also
// keeps serving from the replacement generation afterwards.
func TestGenerationOwnership_RestoredAfterWebSocketTurnPanic(t *testing.T) {
	m := runtimehost.NewManager(4, nil)
	var handlerInvocations atomic.Int32
	handlerReturned := make(chan struct{}, 1)
	first := newOwnershipPlane(m, &handlerInvocations)

	dispatcher := runtimehost.NewGenerationDispatcher(m)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /responses", func(w http.ResponseWriter, r *http.Request) {
		dispatcher.ServeHTTP(w, r)
		handlerReturned <- struct{}{}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	gen1 := m.PrepareRequestPlane("gen1", first)
	if err := m.Publish(gen1); err != nil {
		t.Fatalf("publish gen1: %v", err)
	}
	if got := gen1.Refs(); got != 0 {
		t.Fatalf("baseline refs=%d want 0 before any request", got)
	}

	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	conn, _, err := dialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/responses", nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-4o","input":"hello"}`)); err != nil {
		t.Fatalf("write turn: %v", err)
	}
	// The session must end abnormally instead of crashing or hanging; the panic
	// payload never reaches the wire.
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var closeErr error
	for {
		if _, _, closeErr = conn.ReadMessage(); closeErr != nil {
			break
		}
	}
	_ = conn.Close()
	if !websocket.IsCloseError(closeErr, websocket.CloseAbnormalClosure) {
		t.Fatalf("expected abnormal closure after isolated panic, got %v", closeErr)
	}
	if strings.Contains(closeErr.Error(), "turn stream cleanup panic") {
		t.Fatalf("panic payload leaked to the peer: %v", closeErr)
	}
	if got := first.exec.streams.Load(); got != 1 {
		t.Fatalf("executor calls=%d want 1", got)
	}

	// The dispatcher's deferred lease release and the executor facade's pin
	// release must both finish before the handler returns.
	select {
	case <-handlerReturned:
	case <-time.After(10 * time.Second):
		t.Fatal("WebSocket handler did not return after the isolated turn panic")
	}
	if got := gen1.Refs(); got != 0 {
		t.Fatalf("generation refs=%d after handler return, want baseline 0", got)
	}
	if got := handlerInvocations.Load(); got != 1 {
		t.Fatalf("handler invocations=%d want 1", got)
	}

	// Retirement of the panic-affected generation must still complete.
	replacement := m.PrepareRequestPlane("gen2", newOwnershipPlane(m, &handlerInvocations))
	if err := m.Publish(replacement); err != nil {
		t.Fatalf("publish gen2: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := m.RetireGeneration(ctx, gen1); err != nil && !errors.Is(err, runtimehost.ErrAlreadyClosed) {
		t.Fatalf("retire gen1: %v (lifecycle=%v)", err, gen1.Lifecycle())
	}
	if got := gen1.Lifecycle(); got != runtimehost.GenClosed {
		t.Fatalf("gen1 lifecycle=%v want %v", got, runtimehost.GenClosed)
	}
	if got := first.quiesces.Load(); got != 1 {
		t.Fatalf("gen1 quiesces=%d want 1", got)
	}
	if got := first.closes.Load(); got != 1 {
		t.Fatalf("gen1 closes=%d want 1", got)
	}

	// The replacement still serves a healthy handshake after the panic.
	healthy, _, err := dialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/responses", nil)
	if err != nil {
		t.Fatalf("dial after retirement: %v", err)
	}
	_ = healthy.Close()
	if got := m.Active(); got == nil || got.ID() != replacement.ID() {
		t.Fatalf("active generation changed unexpectedly")
	}
}
