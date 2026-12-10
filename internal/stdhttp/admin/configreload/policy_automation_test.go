package configreload

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"

	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/plugins/features/policyautomation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

const policyBody = `{"url":"https://feed.invalid/list?secret=feed-canary","mode":"reputation","refresh_interval":"1m","max_stale":"2m"}`

type policyCoord struct {
	stubCoord
	serve    PolicyAutomationHandler
	accesses int
}

func (c *policyCoord) PolicyAutomation() PolicyAutomationHandler { c.accesses++; return c.serve }

type policyRoundTrip func(*http.Request) (*http.Response, error)

func (f policyRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type policyBodyTrap struct{}

func (policyBodyTrap) Read([]byte) (int, error) { panic("unauthorized body access") }
func (policyBodyTrap) Close() error             { return nil }

type policyAuth struct{ ops []management.Operation }

func (a *policyAuth) Authorize(r *http.Request, op management.Operation) (management.Grant, error) {
	a.ops = append(a.ops, op)
	switch r.Header.Get("Authorization") {
	case "Bearer global":
		return management.Grant{Actor: "frozen-operator"}, nil
	case "Bearer delegated":
		return management.Grant{Actor: "delegate", Scope: scope.Qualifier{Tenant: scope.Known("t1")}}, nil
	case "Bearer rejected-global":
		return management.Grant{Actor: "rejected-operator"}, management.ErrForbidden
	default:
		return management.Grant{}, management.ErrNotAuthenticated
	}
}

func policyCall(t *testing.T, h http.Handler, method, path, body string, want int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer global")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s %s: got %d want %d: %s", method, path, w.Code, want, w.Body)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%s response can be cached", path)
	}
	return w
}

func TestPolicyAutomation_ProtectedEvenWhenUnavailable(t *testing.T) {
	h, err := NewHandler(Options{AuthMode: AuthModeBearer, BearerToken: "management-only-test-token"}, &stubCoord{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		token string
		want  int
	}{{"", 401}, {"data-plane-key", 401}, {"management-only-test-token", 503}} {
		r := httptest.NewRequest(http.MethodGet, "/policy/automation", nil)
		r.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("token class authorized=%v: got %d want %d: %s", tc.want == 503, w.Code, tc.want, w.Body)
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("policy response can be cached")
		}
	}
}

func TestPolicyAutomation_GrantBeforeOwnerBodyAndFallback(t *testing.T) {
	a := &policyAuth{}
	c := &windowCoord{policyCoord: policyCoord{serve: func(http.ResponseWriter, *http.Request, management.Grant, ...BackendPolicyReader) {
		t.Fatal("denied adapter entered")
	}}, query: func(context.Context) ([]BackendPolicyExclusion, error) {
		t.Fatal("denied inventory query")
		return nil, nil
	}}
	fallback := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("policy reached fallback") })
	h, err := NewHandler(Options{AuthMode: AuthModeBearer, BearerToken: "legacy-bearer-overridden", Authorizer: a, ControlHandler: fallback}, c)
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{PolicyAutomationPath, PolicyAutomationPath + "/sources", PolicyAutomationPath + "/sources/a", PolicyAutomationPath + "//sources/a", PolicyAutomationPath + "/windows", PolicyAutomationPath + "/windows/a"} {
		for _, tc := range []struct {
			token string
			want  int
		}{{"", 401}, {"data-key", 401}, {"delegated", 403}, {"rejected-global", 403}} {
			r := httptest.NewRequest(http.MethodPut, route, nil)
			r.Body = policyBodyTrap{}
			r.Header.Set("Authorization", "Bearer "+tc.token)
			r.AddCookie(&http.Cookie{Name: "management", Value: "legacy-bearer-overridden"})
			w := httptest.NewRecorder()
			h.Mux().ServeHTTP(w, r)
			if w.Code != tc.want || c.accesses != 0 || c.queries != 0 {
				t.Fatalf("grant guard: status=%d owner accesses=%d", w.Code, c.accesses)
			}
		}
	}
	for _, op := range a.ops {
		if op != management.OpGlobalControl {
			t.Fatalf("wrong operation %q", op)
		}
	}
	for _, header := range []string{"Origin", "Sec-Fetch-Site"} {
		r := httptest.NewRequest(http.MethodPut, PolicyAutomationPath+"/sources/a", nil)
		r.Body = policyBodyTrap{}
		r.Header.Set("Authorization", "Bearer global")
		r.Header.Set(header, "cross-site")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 || c.accesses != 0 {
			t.Fatalf("browser guard %s: %d accesses=%d", header, w.Code, c.accesses)
		}
	}
}

func TestPolicyAutomation_StrictCRUDAndSafeAudit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		client := &http.Client{Transport: policyRoundTrip(func(r *http.Request) (*http.Response, error) { <-r.Context().Done(); return nil, r.Context().Err() })}
		service, err := policyautomation.New(policyautomation.Inputs{ParseIPBlock: coregeoip.ParseIPBlock, CriticalFailure: func() { t.Error("unexpected critical failure") }, Publish: func(policyautomation.Contributions) error { return nil }, HTTPClient: client, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := service.Close(); err != nil {
				t.Error(err)
			}
		}()
		c := &policyCoord{serve: NewPolicyAutomationHandler(service)}
		h, err := NewHandler(Options{AuthMode: AuthModeBearer, BearerToken: "legacy-bearer-overridden", Authorizer: &policyAuth{}}, c)
		if err != nil {
			t.Fatal(err)
		}
		route := PolicyAutomationPath + "/sources/a"
		policyCall(t, h, http.MethodGet, PolicyAutomationPath, "", 200)
		policyCall(t, h.Mux(), http.MethodGet, PolicyAutomationPath+"/sources", "", 200)
		policyCall(t, h, http.MethodGet, route, "", 404)
		for _, body := range []string{"null", "[]", "{}", policyBody + ` {}`, strings.Replace(policyBody, `"mode":"reputation"`, `"mode":"reputation","mode":"reputation"`, 1), strings.Replace(policyBody, `"url":`, `"URL":`, 1), strings.Replace(policyBody, `"mode":"reputation"`, `"mode":"geoip_hosts"`, 1), strings.Replace(policyBody, `"1m"`, `"999999999999999999999h"`, 1), strings.Replace(policyBody, `"1m"`, `60`, 1), strings.Replace(policyBody, `"mode":`, `"country":[],"mode":`, 1), strings.Repeat(" ", 4097) + policyBody} {
			policyCall(t, h.Mux(), http.MethodPut, route, body, 400)
		}
		if len(service.Snapshot().Sources) != 0 {
			t.Fatal("invalid body accepted policy")
		}
		for _, path := range []string{route + "?id=a", route + "?", route + "?id=a&id=a", route + "/extra", PolicyAutomationPath + "/sources/", PolicyAutomationPath + "/sources/..", PolicyAutomationPath + "//sources/a", PolicyAutomationPath + "/sources/%61", PolicyAutomationPath + "/sources/" + strings.Repeat("a", 129), PolicyAutomationPath + "/sources/api_key=canary", PolicyAutomationPath + "/sources/access_token-canary", PolicyAutomationPath + "/windowz"} {
			policyCall(t, h.Mux(), http.MethodPut, path, policyBody, 400)
		}
		w := policyCall(t, h, http.MethodPut, route, policyBody, 202)
		var row sourceStateDTO
		if json.Unmarshal(w.Body.Bytes(), &row) != nil || row.Status != "pending" || !row.Pending || row.Actor != "frozen-operator" || row.Definition.RefreshInterval != "1m0s" {
			t.Fatalf("not genuine pending/frozen state: %s", w.Body)
		}
		policyCall(t, h, http.MethodPut, route, policyBody, 202)
		policyCall(t, h, http.MethodGet, route, "", 200)
		policyCall(t, h, http.MethodGet, route, "unexpected-body", 400)
		policyCall(t, h, http.MethodPost, route, policyBody, 405)
		policyCall(t, h, http.MethodDelete, PolicyAutomationPath+"/sources", "", 405)
		policyCall(t, h, http.MethodDelete, route, "", 204)
		policyCall(t, h, http.MethodDelete, route, "", 404)
		for i := range policyautomation.MaxSources {
			policyCall(t, h, http.MethodPut, PolicyAutomationPath+"/sources/"+string(rune('a'+i)), policyBody, 202)
		}
		policyCall(t, h, http.MethodPut, PolicyAutomationPath+"/sources/overflow", policyBody, 409)
		if err := service.Close(); err != nil {
			t.Fatal(err)
		}
		policyCall(t, h, http.MethodPut, route, policyBody, 503)
		policyCall(t, h, http.MethodDelete, route, "", 503)
		w = policyCall(t, h, http.MethodGet, PolicyAutomationPath, "", 200)
		if !strings.Contains(w.Body.String(), `"lifetime":"process_local"`) || !strings.Contains(w.Body.String(), `"closed":true`) {
			t.Fatalf("dishonest process status: %s", w.Body)
		}
		text := logs.String()
		if !strings.Contains(text, "actor=frozen-operator") || !strings.Contains(text, "event=removed") {
			t.Fatalf("missing accepted/removal audit: %s", text)
		}
		for _, secret := range []string{"https://", "feed-canary", "secret=", "Bearer global", "api_key=canary", "access_token-canary"} {
			if strings.Contains(text, secret) {
				t.Fatalf("audit leaked %q", secret)
			}
		}
	})
}

func TestPolicyAutomation_ProjectionDefenseAndCategoricalErrors(t *testing.T) {
	if NewPolicyAutomationHandler(nil) != nil {
		t.Fatal("nil service projected as available")
	}
	fault := false
	service, err := policyautomation.New(policyautomation.Inputs{ParseIPBlock: coregeoip.ParseIPBlock, CriticalFailure: func() {}, Publish: func(policyautomation.Contributions) error {
		if fault {
			panic("secret raw error")
		}
		return errors.New("secret raw error")
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = service.Close() }()
	for _, grant := range []management.Grant{{}, {Actor: "delegate", Scope: scope.Qualifier{Tenant: scope.Known("tenant")}}} {
		r := httptest.NewRequest(http.MethodGet, PolicyAutomationPath, nil)
		r.Body = policyBodyTrap{}
		w := httptest.NewRecorder()
		NewPolicyAutomationHandler(service)(w, r, grant)
		if w.Code != 403 {
			t.Fatalf("unsafe projection grant: %d", w.Code)
		}
	}
	h, err := NewHandler(Options{AuthMode: AuthModeBearer, BearerToken: "legacy-bearer-overridden", Authorizer: &policyAuth{}}, &policyCoord{serve: NewPolicyAutomationHandler(service)})
	if err != nil {
		t.Fatal(err)
	}
	w := policyCall(t, h, http.MethodPut, PolicyAutomationPath+"/sources/a", policyBody, 503)
	if strings.Contains(w.Body.String(), "secret") {
		t.Fatal("publisher error escaped")
	}
	fault = true
	policyCall(t, h, http.MethodPut, PolicyAutomationPath+"/sources/a", policyBody, 503)
	w = policyCall(t, h, http.MethodGet, PolicyAutomationPath, "", 200)
	if !strings.Contains(w.Body.String(), `"closed":true`) || !strings.Contains(w.Body.String(), `"outcome":"publication_uncertain"`) {
		t.Fatalf("terminal uncertainty hidden by status: %s", w.Body)
	}
	for _, err := range []error{policyautomation.ErrInvalidSource, policyautomation.ErrSourceCapacity, management.ErrForbidden, context.Canceled} {
		w := httptest.NewRecorder()
		writePolicyError(w, err)
		if w.Code < 400 {
			t.Fatal("error reported as success")
		}
	}
}
