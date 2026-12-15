package stdhttp

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// concurrentGuardWriter is a goroutine-safe ResponseWriter whose state is
// protected by a mutex, so concurrent use of the wrapping deadlineWriter
// exercises only the wrapper's own synchronization.
type concurrentGuardWriter struct {
	mu      sync.Mutex
	body    []byte
	flushes int
	code    int
}

func (w *concurrentGuardWriter) Header() http.Header {
	w.mu.Lock()
	defer w.mu.Unlock()
	return make(http.Header)
}

func (w *concurrentGuardWriter) WriteHeader(code int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.code = code
}

func (w *concurrentGuardWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.body = append(w.body, b...)
	return len(b), nil
}

func (w *concurrentGuardWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.flushes++
}

// Concurrent Write/Flush/WriteHeader/extendNow from many goroutines must not
// deadlock or corrupt output: lastExtend is shared mutable state.
func TestPerWriteDeadline_ConcurrentWriteFlush(t *testing.T) {
	t.Parallel()
	fake := &concurrentGuardWriter{}
	dw := newDeadlineWriter(fake, 40*time.Millisecond)
	const goroutines = 8
	const iters = 250
	var writeErrs atomic.Int64
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := range iters {
				if _, err := dw.Write([]byte("x")); err != nil {
					writeErrs.Add(1)
				}
				dw.Flush()
				dw.WriteHeader(http.StatusOK)
				if (g+i)%50 == 0 {
					dw.extendNow()
				}
			}
		}(g)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent Write/Flush did not finish (deadlock?)")
	}
	if n := writeErrs.Load(); n != 0 {
		t.Fatalf("write errors = %d, want 0", n)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if got, want := len(fake.body), goroutines*iters; got != want {
		t.Fatalf("bytes written = %d, want %d", got, want)
	}
	if got, want := fake.flushes, goroutines*iters; got != want {
		t.Fatalf("flushes = %d, want %d", got, want)
	}
}

// A stream that keeps producing output outlives the write timeout: deadline
// refreshes are throttled to at most once per timeout/4 (capped at 1s), so
// writes spaced wider than the throttle keep extending the deadline while
// steady-state bursts skip redundant SetWriteDeadline calls.
func TestPerWriteDeadline_StreamOutlivesWriteTimeout(t *testing.T) {
	t.Parallel()
	const timeout = 300 * time.Millisecond
	stream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "writer cannot flush", http.StatusInternalServerError)
			return
		}
		for range 4 {
			if _, err := io.WriteString(w, "data: x\n\n"); err != nil {
				return
			}
			flusher.Flush()
			time.Sleep(timeout / 2)
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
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
	if got := strings.Count(string(body), "data: x"); got != 4 || !strings.HasSuffix(string(body), "data: [DONE]\n\n") {
		t.Fatalf("stream incomplete: %q", body)
	}
}

// A client that stops reading must still fail its blocked write within
// roughly the timeout: throttled extension never pushes the deadline past
// lastExtend+timeout.
func TestPerWriteDeadline_StalledClientWriteFailsWithinTimeout(t *testing.T) {
	t.Parallel()
	const timeout = 300 * time.Millisecond
	writeErr := make(chan error, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Write in chunks until the write fails: a single large Write can
		// be absorbed entirely by socket buffers on some platforms
		// (Windows loopback), which would let it succeed instead of
		// stalling at the deadline.
		chunk := make([]byte, 1<<20)
		var err error
		for range 512 {
			if _, err = w.Write(chunk); err != nil {
				break
			}
		}
		writeErr <- err
	})
	srv := httptest.NewUnstartedServer(perWriteDeadline(handler, timeout))
	srv.Config.WriteTimeout = timeout
	srv.Start()
	t.Cleanup(srv.Close)

	addr := srv.Listener.Addr().String()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: "+addr+"\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	// Deliberately do not read: the handler's large write blocks once socket
	// buffers fill and must fail at the per-write deadline.
	start := time.Now()
	select {
	case err := <-writeErr:
		if err == nil {
			t.Fatal("stalled write unexpectedly succeeded")
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("stalled write took %v to fail, want within ~timeout", elapsed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("stalled write did not fail within 10s")
	}
}
