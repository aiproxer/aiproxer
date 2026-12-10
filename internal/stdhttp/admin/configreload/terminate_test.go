package configreload

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type terminationTestCoordinator struct {
	ReloadCoordinator
	*leglifecycle.Coordinator
}

func (c terminationTestCoordinator) LiveCalls() []leglifecycle.LiveCall { return c.Snapshot() }

func TestOperatorTerminate_AuditAndPartialCleanup(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	scope := coord.StartObservedALeg("live", true, leglifecycle.LiveFacts{})
	defer scope.End()
	_, permit, err := scope.BeginBLegLaunch(t.Context(), "pending")
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Abort()
	const bearer = "management-secret-abc123"
	h, err := NewHandler(Options{Address: "127.0.0.1:0", AuthMode: AuthModeBearer, BearerToken: bearer}, terminationTestCoordinator{Coordinator: coord})
	if err != nil {
		t.Fatal(err)
	}
	var audit bytes.Buffer
	h.log = slog.New(slog.NewJSONHandler(&audit, nil))
	post := func(id, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/calls/"+id+"/terminate", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		h.Mux().ServeHTTP(w, req)
		return w
	}
	if w := post("missing", `{"reason":"secret-note"}`); w.Code != 404 {
		t.Fatalf("missing: %d %s", w.Code, w.Body.String())
	}
	if w := post("live", `{"reason":`+`"`+strings.Repeat("x", 257)+`"}`); w.Code != 400 {
		t.Fatalf("oversized: %d", w.Code)
	}
	w := post("live", `{"reason":"secret-note"}`)
	var result leglifecycle.TerminationResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if w.Code != 202 || !result.Partial || result.Scopes != 1 || len(result.BLegIDs) != 1 || result.BLegIDs[0] != "pending" {
		t.Fatalf("partial: %d %+v", w.Code, result)
	}
	log := audit.String()
	for _, token := range []string{`"outcome":"missing"`, `"outcome":"partial"`, `"actor":"management-api"`, `"auth_mode":"bearer"`, `"a_leg_ids":["live"]`, `"b_leg_ids":["pending"]`, `"reason_category":"provided"`} {
		if !strings.Contains(log, token) {
			t.Fatalf("missing audit %s: %s", token, log)
		}
	}
	for _, secret := range []string{bearer, "secret-note"} {
		if strings.Contains(log, secret) || strings.Contains(w.Body.String(), secret) {
			t.Fatal("audit/response leaked secret")
		}
	}
}

const bulkTestBearer = "management-secret-abc123"

func bulkTestHandler(t *testing.T, coord *leglifecycle.Coordinator) (*Handler, *bytes.Buffer) {
	t.Helper()
	h, err := NewHandler(Options{Address: "127.0.0.1:0", AuthMode: AuthModeBearer, BearerToken: bulkTestBearer}, terminationTestCoordinator{Coordinator: coord})
	if err != nil {
		t.Fatal(err)
	}
	audit := new(bytes.Buffer)
	h.log = slog.New(slog.NewJSONHandler(audit, nil))
	return h, audit
}

func bulkTestRequest(h *Handler, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+bulkTestBearer)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func bulkTestResult(t *testing.T, w *httptest.ResponseRecorder, status, scopes int) leglifecycle.TerminationResult {
	t.Helper()
	var result leglifecycle.TerminationResult
	if w.Code != status || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Scopes != scopes || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("termination: %d %s (want status=%d scopes=%d no-store)", w.Code, w.Body, status, scopes)
	}
	return result
}

func TestTerminationRequestDecoderPreservesRouteContracts(t *testing.T) {
	h, _ := bulkTestHandler(t, leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{}))
	for _, path := range []string{"/calls/missing/terminate", "/calls/terminate", selectedTestPath} {
		t.Run(path, func(t *testing.T) {
			strict := path == selectedTestPath
			wantInvalid := "invalid-reason"
			wantDuplicate := http.StatusNotFound
			if strict {
				wantInvalid = "invalid-body"
				wantDuplicate = http.StatusBadRequest
			}
			w := bulkTestRequest(h, http.MethodPost, path, `{"reason":null}`)
			var body map[string]string
			if w.Code != http.StatusBadRequest || json.Unmarshal(w.Body.Bytes(), &body) != nil || body["category"] != wantInvalid {
				t.Fatalf("reason error: %d %s, want category %s", w.Code, w.Body, wantInvalid)
			}
			w = bulkTestRequest(h, http.MethodPost, path, `{"reason":"first","reason":"second"}`)
			if w.Code != wantDuplicate {
				t.Fatalf("duplicate reason: %d %s, want %d", w.Code, w.Body, wantDuplicate)
			}
		})
	}
}

type bulkTestAttempt struct {
	aipapi.EventStream
	cancels atomic.Int32
	closes  atomic.Int32
	cause   leglifecycle.CancelCause
	started chan struct{}
	done    chan struct{}
	err     error
}

func (b *bulkTestAttempt) Cancel(ctx context.Context, cause leglifecycle.CancelCause) leglifecycle.CancelResult {
	b.cancels.Add(1)
	b.cause = cause
	if b.started != nil {
		close(b.started)
		<-ctx.Done()
		b.err = ctx.Err()
		close(b.done)
	}
	return leglifecycle.CancelResult{Mode: leglifecycle.CancelModeProvider, Err: b.err}
}

func (b *bulkTestAttempt) Close() error { b.closes.Add(1); return nil }

func TestBulkTerminate_InventorySelectionPreservesSiblings(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h, _ := bulkTestHandler(t, coord)
	alice := coord.StartObservedALeg("shared", false, leglifecycle.LiveFacts{Principal: "alice", Tenant: "one", Department: "dept", ClientIP: "192.0.2.1"})
	bob := coord.StartObservedALeg("shared", false, leglifecycle.LiveFacts{Principal: "bob", Tenant: "two"})
	defer alice.End()
	defer bob.End()
	add := func(a *leglifecycle.ALeg, id, backend, model string) *bulkTestAttempt {
		t.Helper()
		_, permit, err := a.BeginBLegLaunch(t.Context(), id, leglifecycle.LiveCandidate{Backend: backend, Model: model})
		if err != nil {
			t.Fatal(err)
		}
		attempt := new(bulkTestAttempt)
		if result, err := permit.Commit(attempt); err != nil || result.Canceled {
			t.Fatalf("commit: %+v %v", result, err)
		}
		return attempt
	}
	first := add(alice, "first", "target", "m1")
	second := add(alice, "second", "other", "m2")
	sibling := add(bob, "sibling", "target", "m2")
	alice.MarkBridged("second")
	bob.MarkBridged("sibling")
	for _, query := range []string{
		"principal=alice&tenant=two",
		"principal=alice&backend=target&model=m2",
		"principal=alice&state=unbridged",
	} {
		bulkTestResult(t, bulkTestRequest(h, http.MethodPost, "/calls/terminate?"+query, `{}`), 404, 0)
		if alice.Err() != nil || bob.Err() != nil || first.cancels.Load()+second.cancels.Load()+sibling.cancels.Load() != 0 {
			t.Fatal("false match canceled an execution")
		}
	}
	w := bulkTestRequest(h, http.MethodPost, "/calls/terminate?principal=alice&tenant=one&department=dept&client_ip=::ffff:192.0.2.1&backend=target&model=m1&state=bridged", `{"reason":"private-note"}`)
	result := bulkTestResult(t, w, 200, 1)
	if result.Partial || len(result.ALegIDs) != 1 || result.ALegIDs[0] != "shared" || len(result.BLegIDs) != 2 || result.BLegIDs[0] != "first" || result.BLegIDs[1] != "second" {
		t.Fatalf("accepted identities: %+v", result)
	}
	if !errors.Is(alice.Err(), leglifecycle.ErrOperatorTerminated) || bob.Err() != nil || sibling.cancels.Load() != 0 {
		t.Fatal("selection widened to unmatched same-A-leg sibling")
	}
	for _, b := range []*bulkTestAttempt{first, second} {
		if b.cancels.Load() != 1 || b.closes.Load() != 1 || b.cause != leglifecycle.OperatorCancelCause() {
			t.Fatal("matching execution attempts were not cleaned once with fixed cause")
		}
	}
	ctx, permit, err := bob.BeginBLegLaunch(t.Context(), "next")
	if err != nil || ctx.Err() != nil {
		t.Fatalf("surviving sibling cannot launch: %v", err)
	}
	permit.Abort()
}

func TestBulkTerminate_CurrentExecutionsNotListedGroups(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h, audit := bulkTestHandler(t, coord)
	old := coord.ObserveLocalCall("reused", leglifecycle.LiveFacts{Principal: "secret-filter"})
	bulkTestResult(t, bulkTestRequest(h, http.MethodPost, "/calls/terminate?tenant=later", `{}`), 404, 0)
	listed := bulkTestRequest(h, http.MethodGet, "/calls?principal=secret-filter&limit=1", "")
	if listed.Code != 200 || !strings.Contains(listed.Body.String(), `"a_leg_id":"reused"`) {
		t.Fatalf("inventory: %d %s", listed.Code, listed.Body)
	}
	old.End()
	unmatched := coord.StartObservedALeg("reused", false, leglifecycle.LiveFacts{Principal: "unmatched"})
	defer unmatched.End()
	for i := range 501 {
		o := coord.ObserveLocalCall(fmt.Sprintf("live-%03d", i), leglifecycle.LiveFacts{Principal: "secret-filter", Tenant: "later"})
		defer o.End()
	}
	duplicate := coord.ObserveLocalCall("live-000", leglifecycle.LiveFacts{Principal: "secret-filter", Tenant: "later"})
	defer duplicate.End()
	audit.Reset()
	w := bulkTestRequest(h, http.MethodPost, "/calls/terminate?principal=secret-filter", `{"reason":"private-note"}`)
	result := bulkTestResult(t, w, 200, 502)
	if result.Partial || len(result.ALegIDs) != 501 || len(result.BLegIDs) != 0 || unmatched.Err() != nil {
		t.Fatalf("capped selection or stale lineage expansion: %+v", result)
	}
	var entry struct {
		Action, Actor, Outcome string
		AuthMode               string   `json:"auth_mode"`
		Reason                 string   `json:"reason_category"`
		ALegIDs                []string `json:"a_leg_ids"`
		ALegCount              int      `json:"a_leg_count"`
		Scopes                 int
	}
	if err := json.Unmarshal(audit.Bytes(), &entry); err != nil {
		t.Fatal(err)
	}
	if entry.Action != "bulk-terminate" || entry.Actor != "management-api" || entry.AuthMode != "bearer" || entry.Outcome != "accepted" || entry.Reason != "provided" || entry.Scopes != 502 || entry.ALegCount != 501 || len(entry.ALegIDs) != 32 {
		t.Fatalf("audit: %s", audit)
	}
	for _, secret := range []string{"secret-filter", "private-note", bulkTestBearer} {
		if strings.Contains(audit.String(), secret) || strings.Contains(w.Body.String(), secret) {
			t.Fatalf("audit/response leaked %q", secret)
		}
	}
	bulkTestResult(t, bulkTestRequest(h, http.MethodPost, "/calls/terminate?principal=secret-filter", `{}`), 404, 0)
	later := coord.StartObservedALeg("live-000", false, leglifecycle.LiveFacts{Principal: "secret-filter", Tenant: "later"})
	defer later.End()
	if later.Err() != nil {
		t.Fatal("missing/accepted action reserved future work")
	}
	bulkTestResult(t, bulkTestRequest(h, http.MethodPost, "/calls/terminate", `{}`), 200, 2)
	if !errors.Is(unmatched.Err(), leglifecycle.ErrOperatorTerminated) || !errors.Is(later.Err(), leglifecycle.ErrOperatorTerminated) {
		t.Fatal("empty filters did not select all current work")
	}
}

func TestBulkTerminate_RejectsBeforeWithdrawal(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h, audit := bulkTestHandler(t, coord)
	a := coord.StartObservedALeg("live", false, leglifecycle.LiveFacts{Principal: "alice"})
	defer a.End()
	for _, query := range []string{"limit=1", "limit=500", "limit=", "principal=alice&principal=alice", "unknown=x", "state=opening", "client_ip=invalid", "client_ip=fe80::1%25eth0", "backend=", "principal=%zz", "principal=alice;tenant=x"} {
		w := bulkTestRequest(h, http.MethodPost, "/calls/terminate?"+query, `{}`)
		if w.Code != 400 || a.Err() != nil || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("invalid query %q: %d %s, live=%v", query, w.Code, w.Body, a.Err())
		}
	}
	for _, body := range []string{"", `null`, `[]`, `{} {}`, `{"reason":null}`, `{"reason":1}`, `{"reason":"` + strings.Repeat("x", 257) + `"}`, `{"block_session":true}`, `{"ttl":"1m"}`, `{"unknown":true}`, `{"reason":"` + strings.Repeat("x", 4096) + `"}`, strings.Repeat(" ", 4095) + `{}`} {
		w := bulkTestRequest(h, http.MethodPost, "/calls/terminate", body)
		if w.Code != 400 || a.Err() != nil {
			t.Fatalf("invalid body: %d %s, live=%v", w.Code, w.Body, a.Err())
		}
	}
	for _, tc := range []struct {
		method, header, value string
		want                  int
	}{
		{http.MethodPost, "Authorization", "Bearer wrong", 401},
		{http.MethodPost, "Origin", "https://untrusted.example", 403},
		{http.MethodPost, "Sec-Fetch-Site", "none", 403},
		{http.MethodOptions, "", "", 405},
		{http.MethodGet, "", "", 405},
		{http.MethodPost, "Content-Type", "text/plain", 415},
		{http.MethodPost, "Content-Type", "application/json; broken", 415},
	} {
		r := httptest.NewRequest(tc.method, "/calls/terminate", strings.NewReader(`{}`))
		r.Header.Set("Authorization", "Bearer "+bulkTestBearer)
		if tc.header != "" {
			r.Header.Set(tc.header, tc.value)
		}
		w := httptest.NewRecorder()
		h.Mux().ServeHTTP(w, r)
		if w.Code != tc.want || a.Err() != nil || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("guard %s %s: %d %s, live=%v", tc.method, tc.header, w.Code, w.Body, a.Err())
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := httptest.NewRequest(http.MethodPost, "/calls/terminate", strings.NewReader(`{}`)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+bulkTestBearer)
	w := httptest.NewRecorder()
	h.Mux().ServeHTTP(w, r)
	bulkTestResult(t, w, 503, 0)
	if a.Err() != nil || !strings.Contains(audit.String(), `"outcome":"rejected"`) || !strings.Contains(audit.String(), `"outcome":"not-accepted"`) {
		t.Fatalf("unaccepted action mutated or lacked audit: live=%v audit=%s", a.Err(), audit)
	}
	body := `{"reason":"` + strings.Repeat("x", 256) + `"}`
	body += strings.Repeat(" ", 4096-len(body))
	bulkTestResult(t, bulkTestRequest(h, http.MethodPost, "/calls/terminate", body), 200, 1)
}

func TestBulkTerminate_BoundedCleanupAfterDisconnect(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{CancelTimeout: 50 * time.Millisecond})
	h, audit := bulkTestHandler(t, coord)
	a := coord.StartObservedALeg("live", false, leglifecycle.LiveFacts{})
	defer a.End()
	blocked := &bulkTestAttempt{started: make(chan struct{}), done: make(chan struct{})}
	if err := a.RegisterBLeg(t.Context(), leglifecycle.BLegHandle{ID: "blocked", Attempt: blocked}); err != nil {
		t.Fatal(err)
	}
	_, permit, err := a.BeginBLegLaunch(t.Context(), "opening")
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Abort()
	ctx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	r := httptest.NewRequest(http.MethodPost, "/calls/terminate", strings.NewReader(`{"reason":"private-note"}`)).WithContext(ctx)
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
		t.Fatal("cleanup exceeded its bounded lifetime")
	}
	<-blocked.done
	result := bulkTestResult(t, w, 202, 1)
	if !result.Partial || len(result.BLegIDs) != 2 || result.BLegIDs[0] != "blocked" || result.BLegIDs[1] != "opening" || !errors.Is(blocked.err, context.DeadlineExceeded) || blocked.cause != leglifecycle.OperatorCancelCause() || blocked.cancels.Load() != 1 || blocked.closes.Load() != 1 || !errors.Is(a.Err(), leglifecycle.ErrOperatorTerminated) {
		t.Fatalf("cleanup: %+v, error=%v cancel=%d close=%d cause=%+v", result, blocked.err, blocked.cancels.Load(), blocked.closes.Load(), blocked.cause)
	}
	if strings.Contains(audit.String(), "private-note") || !strings.Contains(audit.String(), `"outcome":"partial"`) {
		t.Fatalf("partial audit: %s", audit)
	}
	bulkTestResult(t, bulkTestRequest(h, http.MethodPost, "/calls/terminate", `{}`), 404, 0)
}
