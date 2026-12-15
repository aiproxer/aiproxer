package httpclient

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func shortTimeoutClient(t *testing.T, clientTimeout, headerTimeout time.Duration) *http.Client {
	t.Helper()
	tune := DefaultTransportTune()
	tune.ClientTimeout = clientTimeout
	tune.ResponseHeaderTimeout = headerTimeout
	return StandardWithTune(false, tune)
}

func dripServer(t *testing.T, chunks []string, gap time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		for i, chunk := range chunks {
			if i > 0 {
				select {
				case <-time.After(gap):
				case <-r.Context().Done():
					return
				}
			}
			_, _ = io.WriteString(w, chunk)
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestStreamingClient_sharesTransportAndClearsOnlyTimeout(t *testing.T) {
	t.Parallel()
	base := Standard()
	view := StreamingClient(base)
	if view == nil {
		t.Fatal("StreamingClient returned nil for non-nil client")
	}
	if view.Timeout != 0 {
		t.Fatalf("streaming view Timeout: got %v, want 0", view.Timeout)
	}
	if view.Transport != base.Transport {
		t.Fatal("streaming view must share the exact Transport instance (connection pooling)")
	}
	if base.Timeout != defaultClientTimeout {
		t.Fatalf("base client Timeout mutated: got %v, want %v", base.Timeout, defaultClientTimeout)
	}
}

func TestStreamingClient_nilAndZeroTimeoutPassThrough(t *testing.T) {
	t.Parallel()
	if got := StreamingClient(nil); got != nil {
		t.Fatalf("nil client: got %v, want nil", got)
	}
	zero := &http.Client{Transport: http.DefaultTransport}
	if got := StreamingClient(zero); got != zero {
		t.Fatal("zero-timeout client should be returned unchanged")
	}
}

func TestStreamingClient_streamOutlivesClientTimeout(t *testing.T) {
	t.Parallel()
	chunks := []string{"data: a\n\n", "data: b\n\n", "data: c\n\n"}
	srv := dripServer(t, chunks, 120*time.Millisecond)
	client := shortTimeoutClient(t, 80*time.Millisecond, 5*time.Second)

	control, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("control request: %v", err)
	}
	_, controlErr := io.ReadAll(control.Body)
	_ = control.Body.Close()
	if controlErr == nil {
		t.Fatal("control: plain short-timeout client unexpectedly survived the drip; test setup cannot prove the fix")
	}

	resp, err := StreamingClient(client).Get(srv.URL)
	if err != nil {
		t.Fatalf("streaming request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("streaming body read: %v", err)
	}
	if got, want := string(body), strings.Join(chunks, ""); got != want {
		t.Fatalf("streaming body: got %q, want %q", got, want)
	}
}

func TestStreamingClient_preHeaderStallStillBoundedByTransport(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: late\n\n")
	}))
	t.Cleanup(srv.Close)
	client := shortTimeoutClient(t, 30*time.Second, 80*time.Millisecond)

	start := time.Now()
	_, err := StreamingClient(client).Get(srv.URL)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected response-header timeout error")
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("header stall not bounded by ResponseHeaderTimeout: elapsed %v", elapsed)
	}
}

func TestStreamingClient_contextCancelAbortsDrip(t *testing.T) {
	t.Parallel()
	srv := dripServer(t, []string{"data: a\n\n", "data: b\n\n", "data: c\n\n", "data: d\n\n"}, 500*time.Millisecond)
	client := StreamingClient(shortTimeoutClient(t, 30*time.Second, 5*time.Second))

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	buf := make([]byte, 64)
	if _, err := resp.Body.Read(buf); err != nil {
		t.Fatalf("first read: %v", err)
	}
	cancel()
	done := make(chan error, 1)
	go func() {
		_, err := io.ReadAll(resp.Body)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected read error after context cancel")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("body read did not unblock after context cancel")
	}
}
