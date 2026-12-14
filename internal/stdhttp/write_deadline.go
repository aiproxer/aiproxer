package stdhttp

import (
	"bufio"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// perWriteDeadline makes server.write_timeout bound each response write
// rather than the whole response. [http.Server.WriteTimeout] sets one deadline
// when the request arrives, which cuts off any stream longer than the timeout
// even while it is still delivering output. Extending the deadline before each
// write keeps long streams open and still fails a write the client stops reading.
func perWriteDeadline(next http.Handler, timeout time.Duration) http.Handler {
	if timeout <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dw := newDeadlineWriter(w, timeout)
		// net/http flushes buffered output after the handler returns.
		defer dw.extendNow()
		next.ServeHTTP(dw, r)
	})
}

type deadlineWriter struct {
	http.ResponseWriter
	rc      *http.ResponseController
	timeout time.Duration
	// refresh is the minimum interval between deadline extensions.
	// A write blocked by a stalled client still fails at most timeout
	// after the last extension, so throttling cannot widen the bound.
	refresh time.Duration
	// lastExtend is the unix-nano time of the last deadline extension
	// (zero = never). Writers may be used from multiple goroutines, so
	// every access is atomic.
	lastExtend atomic.Int64
}

func newDeadlineWriter(w http.ResponseWriter, timeout time.Duration) *deadlineWriter {
	refresh := timeout / 4
	if refresh > time.Second {
		refresh = time.Second
	}
	return &deadlineWriter{
		ResponseWriter: w,
		rc:             http.NewResponseController(w),
		timeout:        timeout,
		refresh:        refresh,
	}
}

func (w *deadlineWriter) extend() {
	now := time.Now()
	if last := w.lastExtend.Load(); last != 0 && now.Sub(time.Unix(0, last)) <= w.refresh {
		return
	}
	w.lastExtend.Store(now.UnixNano())
	_ = w.rc.SetWriteDeadline(now.Add(w.timeout))
}

// extendNow forces an extension regardless of the throttle; used for the
// post-handler flush net/http performs when the handler returns.
func (w *deadlineWriter) extendNow() {
	now := time.Now()
	w.lastExtend.Store(now.UnixNano())
	_ = w.rc.SetWriteDeadline(now.Add(w.timeout))
}

func (w *deadlineWriter) WriteHeader(code int) {
	w.extend()
	w.ResponseWriter.WriteHeader(code)
}

func (w *deadlineWriter) Write(b []byte) (int, error) {
	w.extend()
	return w.ResponseWriter.Write(b)
}

// Flush is required because streaming encoders type-assert [http.Flusher].
func (w *deadlineWriter) Flush() {
	w.extend()
	_ = w.rc.Flush()
}

// Hijack is required because outer writers type-assert [http.Hijacker].
func (w *deadlineWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.rc.Hijack()
}

func (w *deadlineWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
