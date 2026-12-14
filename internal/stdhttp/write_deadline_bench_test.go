package stdhttp

import (
	"net/http"
	"testing"
	"time"
)

type discardResponseWriter struct{ header http.Header }

func (w *discardResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *discardResponseWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *discardResponseWriter) WriteHeader(int)             {}

var _ http.ResponseWriter = (*discardResponseWriter)(nil)

// BenchmarkPerWriteDeadline_SSELoop measures the per-event cost of the
// deadline writer on the SSE pump shape: one Write plus one Flush per event.
func BenchmarkPerWriteDeadline_SSELoop(b *testing.B) {
	dw := newDeadlineWriter(&discardResponseWriter{}, 30*time.Second)
	payload := []byte("data: 0123456789abcdefghijklmnopqrstuvwxyzABCD\n\n")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := dw.Write(payload); err != nil {
			b.Fatal(err)
		}
		dw.Flush()
	}
}
