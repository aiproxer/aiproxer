package stdhttp

import (
	"bufio"
	"net"
	"net/http"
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
		dw := &deadlineWriter{ResponseWriter: w, rc: http.NewResponseController(w), timeout: timeout}
		// net/http flushes buffered output after the handler returns.
		defer dw.extend()
		next.ServeHTTP(dw, r)
	})
}

type deadlineWriter struct {
	http.ResponseWriter
	rc      *http.ResponseController
	timeout time.Duration
}

func (w *deadlineWriter) extend() {
	_ = w.rc.SetWriteDeadline(time.Now().Add(w.timeout))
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
