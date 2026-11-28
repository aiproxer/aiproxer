package stdhttp

import (
	"bufio"
	"bytes"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit"
)

// recoverServeHTTP runs h and returns the panic value that escaped it, if any.
func recoverServeHTTP(h http.Handler, w http.ResponseWriter, r *http.Request) (p any) {
	defer func() { p = recover() }()
	h.ServeHTTP(w, r)
	return nil
}

func TestRecoveryMiddleware_nilNext_returns500SafeBody(t *testing.T) {
	t.Parallel()
	h := RecoveryMiddleware(testkit.DiscardLogger(), nil)
	if h == nil {
		t.Fatal("RecoveryMiddleware(nil next) must not return nil")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("code=%d want %d", rec.Code, http.StatusInternalServerError)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "internal error") {
		t.Fatalf("body=%q want internal error text", body)
	}
}

func TestRecoveryMiddleware_panicBeforeCommit_returns500SafeBody(t *testing.T) {
	t.Parallel()
	h := RecoveryMiddleware(testkit.DiscardLogger(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("do not leak this string")
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("code=%d want %d", rec.Code, http.StatusInternalServerError)
	}
	body := rec.Body.String()
	if strings.Contains(body, "do not leak") {
		t.Fatalf("body leaked panic value: %q", body)
	}
	if !strings.Contains(body, "internal error") {
		t.Fatalf("body=%q want internal error text", body)
	}
}

// headerCountWriter records how many times WriteHeader was invoked on the outer writer.
type headerCountWriter struct {
	http.ResponseWriter
	n int
}

func (h *headerCountWriter) WriteHeader(code int) {
	h.n++
	h.ResponseWriter.WriteHeader(code)
}

func TestRecoveryMiddleware_panicAfterWriteHeader_abortsWithoutSecondError(t *testing.T) {
	t.Parallel()
	hc := &headerCountWriter{ResponseWriter: httptest.NewRecorder()}
	h := RecoveryMiddleware(testkit.DiscardLogger(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		panic("after commit")
	}))
	p := recoverServeHTTP(h, hc, httptest.NewRequest(http.MethodGet, "/", nil))
	if p != http.ErrAbortHandler {
		t.Fatalf("panic=%v want http.ErrAbortHandler", p)
	}
	// One WriteHeader(200) from the handler; recovery must not call http.Error (which would 500 again).
	if hc.n != 1 {
		t.Fatalf("WriteHeader calls=%d want 1 (no second error response after commit)", hc.n)
	}
}

func TestRecoveryMiddleware_panicAfterWrite_abortsWithoutSecondBody(t *testing.T) {
	t.Parallel()
	// [httptest.ResponseRecorder].Write sets status 200 on the recorder directly; a wrapper
	// that only counts [http.ResponseWriter.WriteHeader] will not see that implicit commit.
	// Assert instead that recovery aborts without appending a second error body.
	rec := httptest.NewRecorder()
	h := RecoveryMiddleware(testkit.DiscardLogger(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok")) // implicit 200; commits response
		panic("after first body bytes")
	}))
	p := recoverServeHTTP(h, rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if p != http.ErrAbortHandler {
		t.Fatalf("panic=%v want http.ErrAbortHandler", p)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d want 200 (implicit commit before panic; recovery must not ovewrite to 500)", rec.Code)
	}
	body := rec.Body.String()
	if !strings.HasPrefix(body, "ok") {
		t.Fatalf("body=%q want leading bytes from first write", body)
	}
	if strings.Contains(body, "internal error") {
		t.Fatalf("recovery must not append a second error body, got: %q", body)
	}
}

type hijackResponseRecorder struct {
	*httptest.ResponseRecorder
	hijacked     bool
	writeHeaders int
	writes       int
}

func (h *hijackResponseRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.hijacked = true
	return nil, nil, nil
}

func (h *hijackResponseRecorder) WriteHeader(code int) {
	if h.hijacked {
		h.writeHeaders++
	}
	h.ResponseRecorder.WriteHeader(code)
}

func (h *hijackResponseRecorder) Write(b []byte) (int, error) {
	if h.hijacked {
		h.writes++
	}
	return h.ResponseRecorder.Write(b)
}

func TestRecoveryMiddleware_panicAfterHijack_doesNotWriteHTTPResponse(t *testing.T) {
	t.Parallel()
	rec := &hijackResponseRecorder{ResponseRecorder: httptest.NewRecorder()}
	h := RecoveryMiddleware(testkit.DiscardLogger(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			panic("hijacker unavailable")
		}
		if _, _, err := hj.Hijack(); err != nil {
			panic(err)
		}
		panic("after hijack")
	}))
	p := recoverServeHTTP(h, rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.writeHeaders != 0 || rec.writes != 0 {
		t.Fatalf("recovery wrote to the hijacked connection (headers=%d body=%d); the owner owns the socket", rec.writeHeaders, rec.writes)
	}
	if p != http.ErrAbortHandler {
		t.Fatalf("panic=%v want http.ErrAbortHandler", p)
	}
}

func TestRecoveryMiddleware_deliberateAbortSentinel_propagatesWithoutLog(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError}))
	h := RecoveryMiddleware(log, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	p := recoverServeHTTP(h, httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if p != http.ErrAbortHandler {
		t.Fatalf("panic=%v want the deliberate http.ErrAbortHandler sentinel", p)
	}
	if buf.Len() != 0 {
		t.Fatalf("deliberate abort must not be logged as an unexpected panic: %q", buf.String())
	}
}

func TestRecoveryMiddleware_panicLogsIsolated_httpError500DoesNot(t *testing.T) {
	t.Parallel()
	t.Run("http error without isolated panic log", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError}))
		h := RecoveryMiddleware(log, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "plain", http.StatusInternalServerError)
		}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("code=%d", rec.Code)
		}
		if strings.Contains(buf.String(), "isolated_panic") || strings.Contains(buf.String(), "stdhttp: isolated") {
			t.Fatalf("expected no isolated-panic log for normal handler, got %q", buf.String())
		}
	})
	t.Run("handler panic logs isolated", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError}))
		h := RecoveryMiddleware(log, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic("boom")
		}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		s := buf.String()
		if !strings.Contains(s, "stdhttp: isolated panic in request handler") {
			t.Fatalf("expected isolated panic log, got %q", s)
		}
		if !strings.Contains(s, "panic_boundary") {
			t.Fatalf("expected panic_boundary in log, got %q", s)
		}
	})
}
