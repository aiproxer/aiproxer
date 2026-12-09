package openresponses

// Transport-release teardown faults. Every injected panic happens before the
// resource is released, so these tests distinguish a cleanup callback that was
// attempted from a transport that is actually closed: the fault wrapper records
// whether the underlying socket reached a closed state and the peer observes the
// connection ending, not merely a joined pump.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/gorilla/websocket"
)

const (
	faultNone int32 = iota
	faultTransportClose
	faultCloseFrame

	// maxControlPayload bounds a WebSocket control frame payload (RFC 6455 5.5).
	maxControlPayload = 125
)

// faultConn injects teardown faults into a delegated net.Conn. A panic fault
// fires before the delegated operation runs, so a faulted call can never release
// the socket.
type faultConn struct {
	net.Conn
	fault        int32
	closeFails   int32
	panicOnAbort bool
	readStarted  chan struct{}
	readTimedOut atomic.Bool

	closeCalls atomic.Int32
	released   atomic.Bool
}

func (c *faultConn) Read(p []byte) (int, error) {
	if c.readStarted != nil {
		select {
		case c.readStarted <- struct{}{}:
		default:
		}
	}
	n, err := c.Conn.Read(p)
	if isReadTimeout(err) {
		c.readTimedOut.Store(true)
	}
	return n, err
}

func (c *faultConn) Close() error {
	n := c.closeCalls.Add(1)
	if c.fault == faultTransportClose && (c.closeFails < 0 || n <= c.closeFails) {
		panic(wsPanicSecret)
	}
	err := c.Conn.Close()
	if !errors.Is(err, net.ErrClosed) {
		c.released.Store(true)
	}
	return err
}

func (c *faultConn) SetDeadline(t time.Time) error {
	if c.panicOnAbort && !t.IsZero() && time.Until(t) < time.Second {
		panic(wsPanicSecret)
	}
	return c.Conn.SetDeadline(t)
}

func (c *faultConn) Write(b []byte) (int, error) {
	// A FIN close frame starts with 0x88; the upgrade response bytes never do.
	if c.fault == faultCloseFrame && len(b) > 1 && b[0] == 0x88 && b[1] <= maxControlPayload {
		panic(wsPanicSecret)
	}
	return c.Conn.Write(b)
}

// tcpFaultWSPair establishes a real WebSocket pair over loopback TCP whose
// server-side transport is the fault wrapper.
func tcpFaultWSPair(t *testing.T, fault *faultConn) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("tcp listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	upgrader := &websocket.Upgrader{HandshakeTimeout: 5 * time.Second, CheckOrigin: func(*http.Request) bool { return true }}
	type upResult struct {
		c   *websocket.Conn
		err error
	}
	upCh := make(chan upResult, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			upCh <- upResult{err: err}
			return
		}
		fault.Conn = conn
		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			upCh <- upResult{err: err}
			return
		}
		c, err := upgrader.Upgrade(&pipeHijacker{conn: fault}, req, nil)
		upCh <- upResult{c: c, err: err}
	}()
	client, _, err := websocket.DefaultDialer.Dial("ws://"+ln.Addr().String()+"/", nil)
	if err != nil {
		t.Fatalf("client dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	res := <-upCh
	if res.err != nil {
		t.Fatalf("server upgrade: %v", res.err)
	}
	return res.c, client
}

// TestWSSessionTransportReleaseTearsDownTransport proves the teardown outcome is
// observable rather than assumed from an invocation count: a transport whose
// first Close panics before releasing is still released by the bounded fallback,
// a transport that can never be released is reported as not released, and a
// panicking close frame still ends with a released transport. Every case also
// requires the joined session to return within a bounded window.
func TestWSSessionTransportReleaseTearsDownTransport(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		fault       *faultConn
		wantPanicOp string
		wantRelease bool
	}{
		{
			name:        "first_close_panics_before_release",
			fault:       &faultConn{fault: faultTransportClose, closeFails: 1},
			wantPanicOp: "websocket_transport_close",
			wantRelease: true,
		},
		{
			name:        "close_and_abort_always_panic",
			fault:       &faultConn{fault: faultTransportClose, closeFails: -1, panicOnAbort: true, readStarted: make(chan struct{}, 1)},
			wantPanicOp: "websocket_transport_close",
			wantRelease: false,
		},
		{
			name:        "close_frame_panics_before_release",
			fault:       &faultConn{fault: faultCloseFrame},
			wantPanicOp: "websocket_close_frame",
			wantRelease: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server, client := tcpFaultWSPair(t, tc.fault)
			t.Cleanup(func() { _ = tc.fault.Conn.Close() })
			session := newWSSession(server, wsBounds{
				maxAge: time.Minute, idleTimeout: time.Second, maxMessageBytes: 4096,
				maxQueuedTurns: 1, maxQueuedBytes: 8192,
			}, &WSCounters{}, sdkauth.Decision{}, "", nil)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			defer cancel()
			go func() { done <- session.run(ctx, nil, nil, nil) }()
			if tc.fault.readStarted != nil {
				awaitWSFaultSignal(t, tc.fault.readStarted)
			}
			cancel()

			var err error
			select {
			case err = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("session did not terminate and join its workers")
			}
			var pe *safety.PanicError
			if !errors.As(err, &pe) || pe.Operation() != tc.wantPanicOp {
				t.Fatalf("expected the isolated %s teardown panic, got %v", tc.wantPanicOp, err)
			}
			if got := errors.Is(err, errWSTransportNotReleased); got == tc.wantRelease {
				t.Fatalf("unconfirmed-release marker=%v for released=%v: %v", got, tc.wantRelease, err)
			}
			if got := tc.fault.released.Load(); got != tc.wantRelease {
				t.Fatalf("socket closed=%v, want %v", got, tc.wantRelease)
			}

			if tc.wantRelease {
				_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
				var endErr error
				for {
					if _, _, endErr = client.ReadMessage(); endErr != nil {
						break
					}
				}
				if isReadTimeout(endErr) {
					t.Fatalf("peer connection did not end after transport release: %v", endErr)
				}
			} else if !tc.fault.readTimedOut.Load() {
				t.Fatal("the live peer's read must end at its existing deadline")
			}
			// Repeated Close is harmless: the release decision is made once.
			_ = session.Close()
			if got := errors.Is(session.closeErr, errWSTransportNotReleased); got == tc.wantRelease {
				t.Fatalf("repeated Close changed the unconfirmed-release marker to %v", got)
			}
		})
	}
}

func awaitWSFaultSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for WebSocket fault test")
	}
}

type wsFaultHijacker struct {
	http.ResponseWriter
	fault *faultConn
}

func (w wsFaultHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	w.fault.Conn = conn
	return w.fault, rw, nil
}

func TestWebSocketHandlerLogsTeardownFailures(t *testing.T) {
	for _, tc := range []struct {
		name, operation string
		workerPanic     bool
		closeFails      int32
	}{
		{name: "joined teardown panic", operation: "websocket_transport_close", closeFails: 1},
		{name: "worker panic and unconfirmed release", operation: "websocket_shutdown_watcher", workerPanic: true, closeFails: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(old) })
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			shutdown := ctx
			trigger := make(chan struct{})
			if tc.workerPanic {
				shutdown = wsPanicShutdownContext{Context: ctx, trigger: trigger}
			}
			fault := &faultConn{fault: faultTransportClose, closeFails: tc.closeFails, panicOnAbort: true, readStarted: make(chan struct{}, 1)}
			handler := NewWebSocketHandler(WebSocketHandlerConfig{
				AllowUnauthenticated: true,
				ShutdownCtx:          shutdown,
				Config:               Config{WebSocket: WebSocketConfig{IdleTimeout: "1s"}},
			})
			returned := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(returned)
				handler.ServeHTTP(wsFaultHijacker{ResponseWriter: w, fault: fault}, r)
			}))
			defer srv.Close()
			client := dialWSPanicTest(t, srv)
			defer func() { _ = client.Close() }()
			awaitWSFaultSignal(t, fault.readStarted)
			defer func() { _ = fault.Conn.Close() }()
			if tc.workerPanic {
				close(trigger)
			} else {
				cancel()
			}
			awaitWSFaultSignal(t, returned)

			got := logs.String()
			if !strings.Contains(got, `"operation":"`+tc.operation+`"`) || strings.Contains(got, wsPanicSecret) {
				t.Fatalf("expected sanitized %s diagnostic, got %q", tc.operation, got)
			}
			if strings.Contains(got, `"transport_release_confirmed":false`) != tc.workerPanic {
				t.Fatalf("unexpected release diagnostic: %q", got)
			}
			if tc.workerPanic && strings.Index(got, `"operation":"websocket_transport_close"`) <=
				strings.Index(got, `"operation":"`+tc.operation+`"`) {
				t.Fatalf("expected primary panic before secondary teardown panic: %q", got)
			}
		})
	}
}
