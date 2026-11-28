package stdhttp

import (
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type panicRecoveryLogWriter struct{}

func (panicRecoveryLogWriter) Write(p []byte) (int, error) { panic("synthetic log writer fault") }

func TestRecoveryMiddleware_DiagnosticPanicPreservesSafeResponse(t *testing.T) {
	t.Parallel()
	logger := slog.New(slog.NewTextHandler(panicRecoveryLogWriter{}, nil))
	mux := http.NewServeMux()
	mux.HandleFunc("/fault", func(http.ResponseWriter, *http.Request) { panic("synthetic handler fault") })
	mux.HandleFunc("/healthy", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	srv := httptest.NewUnstartedServer(outerRecoveryMiddleware(logger, RecoveryMiddleware(logger, mux), true))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.Start()
	t.Cleanup(srv.Close)
	client := srv.Client()
	client.Timeout = 2 * time.Second
	failed, err := client.Get(srv.URL + "/fault")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = failed.Body.Close() }()
	body, err := io.ReadAll(failed.Body)
	if err != nil {
		t.Fatal(err)
	}
	if failed.StatusCode != http.StatusInternalServerError || string(body) != internalErrorMessage+"\n" {
		t.Fatalf("faulted request: status=%d body=%q", failed.StatusCode, body)
	}
	response, err := client.Get(srv.URL + "/healthy")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("healthy request: status=%d", response.StatusCode)
	}
}
