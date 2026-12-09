package geoip

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execctx"
	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
)

type middlewareLookup struct {
	err error
}

func (l middlewareLookup) LookupCountry(netip.Addr) (string, bool, error) {
	if l.err != nil {
		return "", false, l.err
	}
	return "RU", true, nil
}

type middlewareObserver struct {
	reason coregeoip.Reason
	allow  bool
	calls  int
}

func (o *middlewareObserver) Decision(reason coregeoip.Reason, allow bool) {
	o.reason, o.allow, o.calls = reason, allow, o.calls+1
}

func TestMiddlewareDeniesBeforeDownstreamWithGeneric403(t *testing.T) {
	t.Parallel()

	policy, err := coregeoip.Compile(coregeoip.CompileInput{
		Order: coregeoip.OrderDenyAllow,
		Deny:  coregeoip.RuleConfig{Countries: []string{"RU"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	observer := new(middlewareObserver)
	downstreamCalls := 0
	h := Middleware(Input{
		Policy: policy,
		Lookup: middlewareLookup{},
		Resolver: ResolverConfig{
			Source: SourceDirect,
		},
		Observer: observer,
	}, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { downstreamCalls++ }))

	req := httptest.NewRequest("GET", "http://example.test", nil)
	req.RemoteAddr = "198.51.100.10:443"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || rec.Body.String() != "Forbidden\n" {
		t.Fatalf("response = %d %q, want generic 403", rec.Code, rec.Body.String())
	}
	if downstreamCalls != 0 {
		t.Fatalf("downstream calls = %d, want 0", downstreamCalls)
	}
	if observer.calls != 1 || observer.allow || observer.reason != coregeoip.ReasonCountryDeny {
		t.Fatalf("observer = %+v, want country deny", *observer)
	}
}

func TestMiddlewareAllowsAndPreservesDownstreamResponse(t *testing.T) {
	t.Parallel()

	policy, err := coregeoip.Compile(coregeoip.CompileInput{Order: coregeoip.OrderDenyAllow})
	if err != nil {
		t.Fatal(err)
	}
	downstreamCalls := 0
	h := Middleware(Input{Policy: policy, Resolver: ResolverConfig{Source: SourceDirect}}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downstreamCalls++
		w.Header().Set("X-Downstream", "yes")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("ok"))
	}))
	req := httptest.NewRequest("GET", "http://example.test", nil)
	req.RemoteAddr = "198.51.100.10:443"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || rec.Body.String() != "ok" || rec.Header().Get("X-Downstream") != "yes" {
		t.Fatalf("response = %d %q headers=%v", rec.Code, rec.Body.String(), rec.Header())
	}
	if downstreamCalls != 1 {
		t.Fatalf("downstream calls = %d, want 1", downstreamCalls)
	}
}

func TestMiddlewareClientIPAndLookupFailuresDeny(t *testing.T) {
	t.Parallel()

	policy, err := coregeoip.Compile(coregeoip.CompileInput{
		Order: coregeoip.OrderDenyAllow,
		Deny:  coregeoip.RuleConfig{Countries: []string{"RU"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		remote string
		lookup coregeoip.CountryLookup
		want   coregeoip.Reason
	}{
		{name: "client ip", remote: "not-an-ip:443", lookup: middlewareLookup{}, want: coregeoip.ReasonClientIPError},
		{name: "lookup", remote: "198.51.100.10:443", lookup: middlewareLookup{err: errors.New("decode")}, want: coregeoip.ReasonLookupError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			observer := new(middlewareObserver)
			h := Middleware(Input{Policy: policy, Lookup: tc.lookup, Resolver: ResolverConfig{Source: SourceDirect}, Observer: observer}, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Fatal("downstream was called")
			}))
			req := httptest.NewRequest("GET", "http://example.test", nil)
			req.RemoteAddr = tc.remote
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || observer.reason != tc.want {
				t.Fatalf("response=%d observer=%+v, want 403/%s", rec.Code, *observer, tc.want)
			}
		})
	}
}

func TestMiddlewareAndSnapshotSourcePreserveAuthoritativeSnapshot(t *testing.T) {
	policy, err := coregeoip.Compile(coregeoip.CompileInput{Order: coregeoip.OrderDenyAllow})
	if err != nil {
		t.Fatal(err)
	}
	resolver := ResolverConfig{Source: SourceXForwardedFor, TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
	want := netip.MustParseAddr("192.0.2.1")
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addr, ok := execctx.SourceAddr(r.Context())
		if !ok || addr != want {
			t.Fatalf("snapshot=%v %v", addr, ok)
		}
		w.WriteHeader(204)
	})
	for _, h := range []http.Handler{Middleware(Input{Policy: policy, Resolver: resolver}, next), SnapshotSource(resolver, next)} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = "10.0.0.1:1234"
		// An outer gate already resolved the source; never re-parse mutable headers.
		r.Header.Set("X-Forwarded-For", "203.0.113.5")
		r = r.WithContext(execctx.WithSourceAddr(r.Context(), want))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 204 {
			t.Fatalf("status=%d", w.Code)
		}
	}
}

func TestMiddlewareNilPolicyIsDisabledFastPath(t *testing.T) {
	t.Parallel()

	called := false
	h := Middleware(Input{}, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	req := httptest.NewRequest("GET", "http://example.test", nil)
	req.RemoteAddr = "invalid hostname"
	h.ServeHTTP(httptest.NewRecorder(), req)
	if !called {
		t.Fatal("disabled middleware did not delegate")
	}
}
