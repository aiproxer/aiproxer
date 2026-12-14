package metaai_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/metaai"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// keyedEmulator fails failKey with a scripted OpenAI-shaped error and serves a
// valid completed Responses body to every other key, recording observed keys.
type keyedEmulator struct {
	mu         sync.Mutex
	seen       []string
	failKey    string
	status     int
	body       string
	retryAfter string
	attempts   atomic.Int32
}

func (e *keyedEmulator) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.attempts.Add(1)
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		e.mu.Lock()
		e.seen = append(e.seen, key)
		e.mu.Unlock()
		if key == e.failKey {
			if e.retryAfter != "" {
				w.Header().Set("Retry-After", e.retryAfter)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(e.status)
			_, _ = io.WriteString(w, e.body)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, responsesJSON)
	})
}

func (e *keyedEmulator) seenKeys() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.seen...)
}

func openMetaAI(t *testing.T, srv *httptest.Server, threshold time.Duration, keys ...string) (string, error) {
	t.Helper()
	zero := 0
	var apiKey string
	var apiKeys []string
	if len(keys) > 0 {
		apiKey = keys[0]
		apiKeys = keys
	}
	be := backend.New(backend.Config{
		BaseURL:              srv.URL + "/v1",
		APIKey:               apiKey,
		APIKeys:              apiKeys,
		HTTPClient:           srv.Client(),
		SDKMaxRetries:        &zero,
		QuotaSwitchThreshold: threshold,
	})
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: backend.ID, Model: "muse-spark-1.3"}}
	stream, err := be.Open(context.Background(), responsesCall(false), cand)
	if err != nil {
		return "", err
	}
	collected, err := aipapi.Collect(context.Background(), stream)
	if err != nil {
		return "", err
	}
	return collected.Text.String(), nil
}

const (
	invalidKeyBody  = `{"error":{"message":"invalid api key","type":"invalid_request_error","code":"invalid_api_key"}}`
	rateLimitBody   = `{"error":{"message":"rate limited","type":"rate_limit_error","code":"rate_limit_exceeded"}}`
	forbiddenBody   = `{"error":{"message":"forbidden","type":"permission_error","code":"forbidden"}}`
	wantSuccessText = "hello from meta"
)

func TestCredentialPolicy_unauthorizedAdvancesToSecondKey(t *testing.T) {
	t.Parallel()
	emu := &keyedEmulator{failKey: "k1", status: http.StatusUnauthorized, body: invalidKeyBody}
	srv := httptest.NewServer(emu.handler())
	t.Cleanup(srv.Close)

	text, err := openMetaAI(t, srv, 0, "k1", "k2")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if text != wantSuccessText {
		t.Fatalf("text = %q, want %q", text, wantSuccessText)
	}
	if seen := emu.seenKeys(); len(seen) != 2 || seen[0] != "k1" || seen[1] != "k2" {
		t.Fatalf("credential order = %v, want [k1 k2]", seen)
	}
}

func TestCredentialPolicy_longThrottleAdvancesToSecondKey(t *testing.T) {
	t.Parallel()
	emu := &keyedEmulator{failKey: "k1", status: http.StatusTooManyRequests, body: rateLimitBody, retryAfter: "7200"}
	srv := httptest.NewServer(emu.handler())
	t.Cleanup(srv.Close)

	text, err := openMetaAI(t, srv, 0, "k1", "k2")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if text != wantSuccessText {
		t.Fatalf("text = %q, want %q", text, wantSuccessText)
	}
	if seen := emu.seenKeys(); len(seen) != 2 || seen[0] != "k1" || seen[1] != "k2" {
		t.Fatalf("credential order = %v, want [k1 k2]", seen)
	}
}

func TestCredentialPolicy_shortThrottleDoesNotRotate(t *testing.T) {
	t.Parallel()
	emu := &keyedEmulator{failKey: "k1", status: http.StatusTooManyRequests, body: rateLimitBody, retryAfter: "30"}
	srv := httptest.NewServer(emu.handler())
	t.Cleanup(srv.Close)

	_, err := openMetaAI(t, srv, 0, "k1", "k2")
	if err == nil {
		t.Fatal("expected short-throttle error")
	}
	if !aipapi.IsRecoverablePreOutput(err) {
		t.Fatalf("short throttle must be recoverable pre-output, got: %v", err)
	}
	if n := emu.attempts.Load(); n != 1 {
		t.Fatalf("upstream attempts = %d, want 1 (no rotation on 30s throttle)", n)
	}
}

func TestCredentialPolicy_forbiddenDoesNotRotate(t *testing.T) {
	t.Parallel()
	emu := &keyedEmulator{failKey: "k1", status: http.StatusForbidden, body: forbiddenBody}
	srv := httptest.NewServer(emu.handler())
	t.Cleanup(srv.Close)

	_, err := openMetaAI(t, srv, 0, "k1", "k2")
	if err == nil {
		t.Fatal("expected 403 error")
	}
	if aipapi.IsRecoverablePreOutput(err) {
		t.Fatalf("403 must not be a rotation signal: %v", err)
	}
	if n := emu.attempts.Load(); n != 1 {
		t.Fatalf("upstream attempts = %d, want 1 (no rotation on 403)", n)
	}
}

func TestCredentialPolicy_configuredThresholdHonored(t *testing.T) {
	t.Parallel()
	emu := &keyedEmulator{failKey: "k1", status: http.StatusTooManyRequests, body: rateLimitBody, retryAfter: "2700"}
	srv := httptest.NewServer(emu.handler())
	t.Cleanup(srv.Close)

	text, err := openMetaAI(t, srv, 30*time.Minute, "k1", "k2")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if text != wantSuccessText {
		t.Fatalf("text = %q, want %q", text, wantSuccessText)
	}
	if seen := emu.seenKeys(); len(seen) != 2 || seen[0] != "k1" || seen[1] != "k2" {
		t.Fatalf("credential order = %v, want [k1 k2] (45m hint > 30m threshold)", seen)
	}
}
