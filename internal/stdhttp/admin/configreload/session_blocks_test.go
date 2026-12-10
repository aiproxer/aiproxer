package configreload

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
)

func TestSessionBlockManagement_ActiveOnlyAndReversible(t *testing.T) {
	now := time.Unix(100, 0)
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{Now: func() time.Time { return now }})
	h, err := NewHandler(Options{Address: "127.0.0.1:0", AuthMode: AuthModeBearer, BearerToken: "management-secret-abc123"}, terminationTestCoordinator{Coordinator: coord})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if auth != "" {
			r.Header.Set("Authorization", "Bearer "+auth)
		}
		w := httptest.NewRecorder()
		h.Mux().ServeHTTP(w, r)
		return w
	}
	const token = "management-secret-abc123"
	if r := call(http.MethodPost, "/calls/missing/terminate", `{"block_session":true}`, token); r.Code != 404 || coord.SessionBlocked("missing") {
		t.Fatalf("missing: %d %s", r.Code, r.Body.String())
	}
	a := coord.StartObservedALeg("live", true, leglifecycle.LiveFacts{})
	defer a.End()
	if r := call(http.MethodPost, "/calls/live/terminate", `{"block_session":true,"ttl":"0s"}`, token); r.Code != 400 || a.Err() != nil {
		t.Fatalf("invalid TTL mutated scope: %d %v", r.Code, a.Err())
	}
	if r := call(http.MethodPost, "/calls/live/terminate", `{"block_session":true,"ttl":"1m","reason":"private note"}`, token); r.Code != 200 {
		t.Fatalf("block: %d %s", r.Code, r.Body.String())
	}
	if !errors.Is(a.Err(), leglifecycle.ErrOperatorTerminated) || coord.StartObservedALeg("live", true, leglifecycle.LiveFacts{}) != nil {
		t.Fatal("withdrawal and block not installed")
	}
	if r := call(http.MethodGet, "/blocks/sessions", "", ""); r.Code != 401 {
		t.Fatalf("unauthenticated read: %d", r.Code)
	}
	if r := call(http.MethodGet, "/blocks/sessions/live", "", token); r.Code != 200 || !strings.Contains(r.Body.String(), `"a_leg_id":"live"`) || strings.Contains(r.Body.String(), "private note") {
		t.Fatalf("list: %d %s", r.Code, r.Body.String())
	}
	if r := call(http.MethodDelete, "/blocks/sessions/live", "", token); r.Code != 204 || coord.SessionBlocked("live") {
		t.Fatalf("delete: %d %s", r.Code, r.Body.String())
	}
}
