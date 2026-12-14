package catalog

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFetchRemoteModelEntriesRemainsBoundedByClientTimeout(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"m1"`)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		time.Sleep(700 * time.Millisecond)
		_, _ = io.WriteString(w, `}]}`)
	}))
	t.Cleanup(srv.Close)

	timed := &http.Client{Timeout: 300 * time.Millisecond}
	start := time.Now()
	_, err := FetchRemoteModelEntries(context.Background(), ModelLoaderConfig{
		BaseURL:     srv.URL,
		Kind:        BackendGo,
		Credentials: []string{"k"},
		HTTPClient:  timed,
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("catalog discovery survived the whole-body client timeout")
	}
	if elapsed >= 700*time.Millisecond {
		t.Fatalf("catalog discovery was not bounded by client timeout: elapsed=%v err=%v", elapsed, err)
	}
	if !strings.Contains(err.Error(), "Timeout") && !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("error not timeout-shaped: %v", err)
	}
	if timed.Timeout != 300*time.Millisecond {
		t.Fatalf("caller client mutated: timeout=%v", timed.Timeout)
	}
}
