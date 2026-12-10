package configreload_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mgmtreload "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
)

type backendStateCoordinator struct {
	*fakeCoordinator
}

func (c backendStateCoordinator) BackendStates(_ context.Context) ([]mgmtreload.BackendState, error) {
	return nil, nil
}

func (c backendStateCoordinator) SetBackendDisabled(_ context.Context, _ string, _ bool, _, _ string) (bool, error) {
	return true, nil
}

type backendExclusionCoordinator struct {
	*fakeCoordinator
	calls int
	err   error
	found bool
}

func (c *backendExclusionCoordinator) BackendExclusions(context.Context) (mgmtreload.BackendExclusionList, error) {
	return mgmtreload.BackendExclusionList{Durability: "process-local", Rules: []mgmtreload.BackendExclusionRule{}}, c.err
}

func (c *backendExclusionCoordinator) SetBackendExclusion(_ context.Context, _ mgmtreload.BackendExclusionRule, _ bool, _ string) (mgmtreload.BackendExclusionList, bool, error) {
	c.calls++
	list, err := c.BackendExclusions(context.Background())
	return list, c.found, err
}

func TestBackendExclusions_HTTPContract(t *testing.T) {
	coord := &backendExclusionCoordinator{fakeCoordinator: newFakeCoordinator("/fixed/config.yaml", nil), found: true}
	h, err := mgmtreload.NewHandler(mgmtreload.Options{Address: "127.0.0.1:0", AuthMode: mgmtreload.AuthModeBearer, BearerToken: "scoped-management-token-12345"}, coord)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, method, query, body, contentType, auth, origin string
		status                                               int
		mutation                                             bool
		err                                                  error
		missing                                              bool
	}{
		{name: "list", method: "GET", status: 200},
		{name: "pair", body: `{"backend":"a","model":"m","disabled":true}`, status: 200, mutation: true},
		{name: "kind", body: `{"factory_kind":"k","disabled":false}`, status: 200, mutation: true},
		{name: "body at limit", body: strings.Repeat(" ", 4096-len(`{"factory_kind":"k","disabled":false}`)) + `{"factory_kind":"k","disabled":false}`, status: 200, mutation: true},
		{name: "invalid UTF8", body: "{\"factory_kind\":\"\xff\",\"disabled\":true}", status: 400},
		{name: "missing bool", body: `{"factory_kind":"k"}`, status: 400},
		{name: "null bool", body: `{"factory_kind":"k","disabled":null}`, status: 400},
		{name: "enable reason presence", body: `{"factory_kind":"k","disabled":false,"reason":""}`, status: 400},
		{name: "null reason", body: `{"factory_kind":"k","disabled":true,"reason":null}`, status: 400},
		{name: "mixed", body: `{"backend":"a","model":"m","factory_kind":"k","disabled":true}`, status: 400},
		{name: "empty field", body: `{"backend":"","factory_kind":"k","disabled":true}`, status: 400},
		{name: "unknown", body: `{"factory_kind":"k","disabled":true,"extra":1}`, status: 400},
		{name: "duplicate", body: `{"factory_kind":"k","disabled":true,"disabled":false}`, status: 400},
		{name: "case", body: `{"Factory_Kind":"k","disabled":true}`, status: 400},
		{name: "unsafe", body: `{"backend":"a","model":"m\n","disabled":true}`, status: 400},
		{name: "oversize", body: strings.Repeat(" ", 4096) + `{}`, status: 400},
		{name: "trailing", body: `{"factory_kind":"k","disabled":true}{}`, status: 400},
		{name: "null", body: `null`, status: 400},
		{name: "empty", status: 400},
		{name: "query", method: "GET", query: "?x=1", status: 400},
		{name: "raw query", body: `{"factory_kind":"k","disabled":true}`, query: "?", status: 400},
		{name: "content type", body: `{}`, contentType: "application/json-bogus", status: 400},
		{name: "unauthorized", method: "GET", auth: "bad", status: 401},
		{name: "browser", body: `{"factory_kind":"k","disabled":true}`, origin: "https://evil.example", status: 403},
		{name: "method", method: "POST", status: 405},
		{name: "unknown target", body: `{"factory_kind":"k","disabled":true}`, missing: true, status: 404, mutation: true},
		{name: "capacity", body: `{"factory_kind":"k","disabled":true}`, err: mgmtreload.ErrBackendExclusionsFull, status: 409, mutation: true},
		{name: "invalid owner", body: `{"factory_kind":"k","disabled":true}`, err: mgmtreload.ErrInvalidBackendExclusion, status: 400, mutation: true},
		{name: "publication", body: `{"factory_kind":"k","disabled":true}`, err: errors.New("private details"), status: 503, mutation: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coord.err, coord.found = tc.err, !tc.missing
			before := coord.calls
			method := tc.method
			if method == "" {
				method = "PUT"
			}
			r := httptest.NewRequest(method, "/backends/exclusions"+tc.query, strings.NewReader(tc.body))
			r.Header.Set("Authorization", "Bearer scoped-management-token-12345")
			if tc.auth != "" {
				r.Header.Set("Authorization", tc.auth)
			}
			if tc.contentType != "" {
				r.Header.Set("Content-Type", tc.contentType)
			}
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			h.Mux().ServeHTTP(w, r)
			if w.Code != tc.status || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d body=%s headers=%v", w.Code, w.Body, w.Header())
			}
			want := before
			if tc.mutation {
				want++
			}
			if coord.calls != want {
				t.Fatalf("mutations=%d want %d", coord.calls, want)
			}
			if strings.Contains(w.Body.String(), "private details") {
				t.Fatal("raw error exposed")
			}
			if tc.status == 200 && w.Body.String() != "{\"durability\":\"process-local\",\"rules\":[]}\n" {
				t.Fatalf("envelope %s", w.Body)
			}
		})
	}
}

func TestBackends_MethodNotAllowed_JSON(t *testing.T) {
	coord := backendStateCoordinator{fakeCoordinator: newFakeCoordinator("/fixed/startup/config.yaml", nil)}
	h, err := mgmtreload.NewHandler(mgmtreload.Options{
		Address:  "127.0.0.1:0",
		AuthMode: mgmtreload.AuthModeLocalTrust,
	}, coord)
	if err != nil {
		t.Fatal(err)
	}
	send := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		w := httptest.NewRecorder()
		h.Mux().ServeHTTP(w, req)
		return w
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, mgmtreload.BackendsPath},
		{http.MethodGet, mgmtreload.BackendsPath + "/x/disable"},
	} {
		w := send(tc.method, tc.path)
		if w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: status=%d", tc.method, tc.path, w.Code)
		}
		ct := w.Header().Get("Content-Type")
		if !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("%s %s: Content-Type=%q want application/json", tc.method, tc.path, ct)
		}
		var body map[string]string
		if json.Unmarshal(w.Body.Bytes(), &body) != nil || body["category"] != "method-not-allowed" {
			t.Fatalf("%s %s: body=%s", tc.method, tc.path, w.Body.String())
		}
	}
}
