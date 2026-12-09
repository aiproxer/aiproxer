package configreload

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
)

const selectedTestPath = "/calls/live/b-legs/selected/terminate"

func selectedTestResult(t *testing.T, w *httptest.ResponseRecorder, status int, accepted bool) leglifecycle.BLegTerminationResult {
	t.Helper()
	var result leglifecycle.BLegTerminationResult
	if w.Code != status || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Accepted != accepted || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("selected termination: %d %s (want %d accepted=%t no-store)", w.Code, w.Body, status, accepted)
	}
	return result
}

func TestSelectedTerminate_ExactAcceptedTargetAndMissAudit(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h, audit := bulkTestHandler(t, coord)
	a := coord.StartObservedALeg("live", false, leglifecycle.LiveFacts{})
	defer a.End()
	sibling := coord.StartObservedALeg("live", false, leglifecycle.LiveFacts{})
	defer sibling.End()
	selected, other := new(bulkTestAttempt), new(bulkTestAttempt)
	for i, scope := range []*leglifecycle.ALeg{a, sibling} {
		id, stream := "selected", selected
		if i == 1 {
			id, stream = "sibling", other
		}
		if err := scope.RegisterBLeg(t.Context(), leglifecycle.BLegHandle{ID: id, Attempt: stream}); err != nil {
			t.Fatal(err)
		}
		scope.MarkBridged(id)
	}
	for _, path := range []string{"/calls/wrong/b-legs/selected/terminate", "/calls/live/b-legs/untrusted-secret-target/terminate"} {
		result := selectedTestResult(t, bulkTestRequest(h, http.MethodPost, path, `{}`), 404, false)
		if result.ALegID != "" || result.BLegID != "" {
			t.Fatalf("miss echoed IDs: %+v", result)
		}
	}
	result := selectedTestResult(t, bulkTestRequest(h, http.MethodPost, selectedTestPath, `{"reason":"private-note"}`), 200, true)
	if result.ALegID != "live" || result.BLegID != "selected" || result.Partial || selected.cancels.Load() != 1 || selected.closes.Load() != 1 || selected.cause != leglifecycle.OperatorCancelCause() || other.cancels.Load() != 0 || a.Err() != nil || sibling.Err() != nil {
		t.Fatalf("selected result=%+v selected cancel=%d close=%d sibling=%d scope=%v/%v", result, selected.cancels.Load(), selected.closes.Load(), other.cancels.Load(), a.Err(), sibling.Err())
	}
	selectedTestResult(t, bulkTestRequest(h, http.MethodPost, selectedTestPath, `{}`), 404, false)
	// A miss must not reserve the ID against a later incarnation.
	if err := a.RegisterBLeg(t.Context(), leglifecycle.BLegHandle{ID: "selected", Attempt: new(bulkTestAttempt)}); err != nil {
		t.Fatal(err)
	}
	selectedTestResult(t, bulkTestRequest(h, http.MethodPost, selectedTestPath, `{}`), 200, true)
	for _, want := range []string{`"action":"terminate-b-leg"`, `"actor":"management-api"`, `"auth_mode":"bearer"`, `"a_leg_id":"live"`, `"b_leg_id":"selected"`, `"reason_category":"provided"`, `"outcome":"accepted"`, `"outcome":"missing"`} {
		if !strings.Contains(audit.String(), want) {
			t.Fatalf("missing %s: %s", want, audit)
		}
	}
	for _, secret := range []string{"private-note", "untrusted-secret-target", bulkTestBearer} {
		if strings.Contains(audit.String(), secret) {
			t.Fatalf("audit leaked %s", secret)
		}
	}
}

func TestSelectedTerminate_RejectsBeforeWithdrawal(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h, audit := bulkTestHandler(t, coord)
	a := coord.StartObservedALeg("live", false, leglifecycle.LiveFacts{})
	defer a.End()
	attempt := new(bulkTestAttempt)
	if err := a.RegisterBLeg(t.Context(), leglifecycle.BLegHandle{ID: "selected", Attempt: attempt}); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"", `null`, `[]`, `{} {}`, `{"reason":null}`, `{"reason":1}`, `{"reason":"` + strings.Repeat("x", 257) + `"}`, `{"block_session":true}`, `{"ttl":"1m"}`, `{"unknown":true}`, `{"reason":"a","reason":"b"}`, `{"reason":"` + strings.Repeat("x", 4096) + `"}`, strings.Repeat(" ", 4095) + `{}`} {
		w := bulkTestRequest(h, http.MethodPost, selectedTestPath, body)
		if w.Code != 400 || attempt.cancels.Load() != 0 {
			t.Fatalf("invalid body accepted: %d %s", w.Code, w.Body)
		}
	}
	for _, path := range []string{selectedTestPath + "?reason=raw-secret", selectedTestPath + "?", "/calls/" + strings.Repeat("x", 257) + "/b-legs/selected/terminate", "/calls/live/b-legs/" + strings.Repeat("x", 257) + "/terminate"} {
		if w := bulkTestRequest(h, http.MethodPost, path, `{}`); w.Code != 400 {
			t.Fatalf("invalid target: %d %s", w.Code, w.Body)
		}
	}
	for _, tc := range []struct {
		method, header, value string
		want                  int
	}{
		{http.MethodPost, "Authorization", "Bearer wrong", 401}, {http.MethodPost, "Origin", "https://untrusted.example", 403}, {http.MethodPost, "Sec-Fetch-Site", "none", 403}, {http.MethodOptions, "", "", 405}, {http.MethodGet, "", "", 405}, {http.MethodPost, "Content-Type", "text/plain", 415}, {http.MethodPost, "Content-Type", "application/json; broken", 415},
	} {
		r := httptest.NewRequest(tc.method, selectedTestPath, strings.NewReader(`{}`))
		r.Header.Set("Authorization", "Bearer "+bulkTestBearer)
		if tc.header != "" {
			r.Header.Set(tc.header, tc.value)
		}
		w := httptest.NewRecorder()
		h.Mux().ServeHTTP(w, r)
		if w.Code != tc.want || attempt.cancels.Load() != 0 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("guard %s %s: %d %s", tc.method, tc.header, w.Code, w.Body)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := httptest.NewRequest(http.MethodPost, selectedTestPath, strings.NewReader(`{}`)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+bulkTestBearer)
	w := httptest.NewRecorder()
	h.Mux().ServeHTTP(w, r)
	selectedTestResult(t, w, 503, false)
	if attempt.cancels.Load() != 0 || !strings.Contains(audit.String(), `"outcome":"rejected"`) || !strings.Contains(audit.String(), `"outcome":"not-accepted"`) {
		t.Fatalf("rejected action mutated or lacked audit: %s", audit)
	}
	body := `{"reason":"` + strings.Repeat("x", 256) + `"}`
	body += strings.Repeat(" ", 4096-len(body))
	selectedTestResult(t, bulkTestRequest(h, http.MethodPost, selectedTestPath, body), 200, true)
}

func TestSelectedTerminate_BoundedCleanupAfterDisconnect(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{CancelTimeout: 50 * time.Millisecond})
	h, _ := bulkTestHandler(t, coord)
	a := coord.StartObservedALeg("live", false, leglifecycle.LiveFacts{})
	defer a.End()
	blocked := &bulkTestAttempt{started: make(chan struct{}), done: make(chan struct{})}
	if err := a.RegisterBLeg(t.Context(), leglifecycle.BLegHandle{ID: "selected", Attempt: blocked}); err != nil {
		t.Fatal(err)
	}
	ctx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	r := httptest.NewRequest(http.MethodPost, selectedTestPath, strings.NewReader(`{"reason":"private-note"}`)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+bulkTestBearer)
	w := httptest.NewRecorder()
	finished := make(chan struct{})
	go func() { h.Mux().ServeHTTP(w, r); close(finished) }()
	select {
	case <-blocked.started:
	case <-time.After(time.Second):
		t.Fatal("accepted cleanup did not start")
	}
	disconnect()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("cleanup not bounded")
	}
	<-blocked.done
	result := selectedTestResult(t, w, 202, true)
	if !result.Partial || result.ALegID != "live" || result.BLegID != "selected" || !errors.Is(blocked.err, context.DeadlineExceeded) || blocked.cause != leglifecycle.OperatorCancelCause() || blocked.cancels.Load() != 1 || blocked.closes.Load() != 1 || a.Err() != nil {
		t.Fatalf("cleanup=%+v err=%v scope=%v", result, blocked.err, a.Err())
	}
}

func TestSelectedTerminate_CapabilityMount(t *testing.T) {
	h, err := NewHandler(Options{Address: "127.0.0.1:0", AuthMode: AuthModeBearer, BearerToken: bulkTestBearer}, terminationTestCoordinator{})
	if err != nil {
		t.Fatal(err)
	}
	// Embed only the reload interface, not the lifecycle capability.
	h.coord = struct{ ReloadCoordinator }{h.coord}
	w := bulkTestRequest(h, http.MethodPost, selectedTestPath, `{}`)
	if w.Code != 404 {
		t.Fatalf("unsupported capability mounted: %d", w.Code)
	}
}
