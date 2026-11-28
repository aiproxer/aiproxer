package stdhttp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPerWriteDeadline_StreamOutlivesWriteTimeout(t *testing.T) {
	t.Parallel()
	const timeout = 300 * time.Millisecond
	stream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "writer cannot flush", http.StatusInternalServerError)
			return
		}
		rc := http.NewResponseController(w)
		// Expire the real socket deadline as if a tool had been silent for
		// longer than the timeout. Each write and flush must refresh it.
		expire := func() bool {
			if err := rc.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
				t.Error(err)
				return false
			}
			return true
		}
		for range 2 {
			if !expire() {
				return
			}
			_, _ = io.WriteString(w, "data: x\n\n")
			if !expire() {
				return
			}
			flusher.Flush()
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		// The middleware must also refresh the deadline for net/http's
		// implicit flush after the handler returns.
		expire()
	})
	srv := httptest.NewUnstartedServer(perWriteDeadline(stream, timeout))
	srv.Config.WriteTimeout = timeout
	srv.Start()
	t.Cleanup(srv.Close)

	res, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("stream cut after %d bytes: %v", len(body), err)
	}
	if got := strings.Count(string(body), "data: x"); got != 2 || !strings.HasSuffix(string(body), "data: [DONE]\n\n") {
		t.Fatalf("stream incomplete: %q", body)
	}
}
