package stdhttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	adminreload "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
)

type ipBlockCoordinator struct {
	isolatedCoordinator
	blocks *coregeoip.IPBlocks
}

func (c ipBlockCoordinator) IPBlocks() *coregeoip.IPBlocks { return c.blocks }

type failingIPBlockCoordinator struct {
	ipBlockCoordinator
	t *testing.T
}

func (c failingIPBlockCoordinator) TerminateIPBlock(_ context.Context, p netip.Prefix) (leglifecycle.TerminationResult, error) {
	c.t.Helper()
	if p.String() != "2001:db8::/64" || !c.blocks.Denied(netip.MustParseAddr("2001:db8::1")) {
		c.t.Fatal("termination accepted before rule publication")
	}
	return leglifecycle.TerminationResult{}, errors.New("cleanup incomplete")
}

type successIPBlockCoordinator struct {
	ipBlockCoordinator
}

func (c successIPBlockCoordinator) TerminateIPBlock(_ context.Context, _ netip.Prefix) (leglifecycle.TerminationResult, error) {
	return leglifecycle.TerminationResult{Scopes: 1}, nil
}

func TestAdminIPBlocks_CleanupFailureRetainsRule(t *testing.T) {
	blocks := coregeoip.NewIPBlocks(time.Now)
	management, err := adminreload.NewHandler(adminreload.Options{Address: "127.0.0.1:0", AuthMode: adminreload.AuthModeLocalTrust}, failingIPBlockCoordinator{ipBlockCoordinator: ipBlockCoordinator{blocks: blocks}, t: t})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("PUT", "/blocks/ips/2001:db8::1%2F64", strings.NewReader(`{"terminate_live":true}`))
	r.RemoteAddr = "127.0.0.1:4567"
	w := httptest.NewRecorder()
	management.Mux().ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "installed-termination-incomplete") || !blocks.Denied(netip.MustParseAddr("2001:db8::2")) {
		t.Fatalf("PUT=%d %s", w.Code, w.Body.String())
	}
}

func TestAdminIPBlocks_FirstPutBeforeAuthWithAdaptiveDisabled(t *testing.T) {
	blocks := coregeoip.NewIPBlocks(time.Now)
	spy := &selfDefenseAuthSpy{res: httpauth.AuthenticationResult{Type: httpauth.TypePrincipal, Principal: execview.PrincipalView{ID: "alice"}}}
	data := stackHTTPHandler(stackHTTPInput{
		Log: testkit.DiscardLogger(), TraceGen: diag.NewTraceIDGenerator(),
		Security: HTTPSecurityInput{IPBlocks: blocks, HTTPAuthProviders: []httpauth.Provider{spy}, GeoIP: GeoIPSecurityInput{Resolver: GeoIPResolverConfig{Source: "x_forwarded_for", TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}}},
		Inner:    http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }),
	})
	management, err := adminreload.NewHandler(adminreload.Options{Address: "127.0.0.1:0", AuthMode: adminreload.AuthModeBearer, BearerToken: "admin-test-secret-123"}, ipBlockCoordinator{blocks: blocks})
	if err != nil {
		t.Fatal(err)
	}
	admin := func(method, path, body, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr = "192.0.2.10:443"
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		management.Mux().ServeHTTP(w, r)
		return w
	}
	send := func(peer, forwarded string, want int) {
		t.Helper()
		r := selfDefenseRequest("/v1/models", peer)
		r.Header.Set("X-Forwarded-For", forwarded)
		w := httptest.NewRecorder()
		data.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("status=%d body=%q want=%d", w.Code, w.Body.String(), want)
		}
		if want == 403 && w.Body.String() != "Forbidden\n" {
			t.Fatalf("body=%q", w.Body.String())
		}
	}
	send("10.0.0.1:443", "192.0.2.10", 200)
	path := "/blocks/ips/192.0.2.12%2F24"
	if w := admin("PUT", path, "{}", "wrong"); w.Code != 401 {
		t.Fatalf("unauthorized PUT=%d", w.Code)
	}
	if w := admin("PUT", path, `{"ttl":"1h"}`, "admin-test-secret-123"); w.Code != 200 || !strings.Contains(w.Body.String(), "192.0.2.0/24") {
		t.Fatalf("PUT=%d %s", w.Code, w.Body.String())
	}
	send("10.0.0.1:443", "192.0.2.10", 403)
	send("10.0.0.1:443", "invalid", 403)
	if spy.calls != 1 {
		t.Fatalf("denial reached auth: %d", spy.calls)
	}
	send("203.0.113.10:443", "192.0.2.10", 200)
	if w := admin("GET", "/blocks/ips", "", "admin-test-secret-123"); w.Code != 200 {
		t.Fatalf("management blocked: %d", w.Code)
	}
	if w := admin("DELETE", "/blocks/ips/192.0.2.0%2F24", "", "admin-test-secret-123"); w.Code != 204 {
		t.Fatalf("DELETE=%d", w.Code)
	}
	send("10.0.0.1:443", "192.0.2.10", 200)
}

func TestAdminIPBlocks_TerminateLive_WrappedOutcome(t *testing.T) {
	newMgmt := func(coord adminreload.ReloadCoordinator) *adminreload.Handler {
		h, err := adminreload.NewHandler(adminreload.Options{Address: "127.0.0.1:0", AuthMode: adminreload.AuthModeLocalTrust}, coord)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	sendPUT := func(h *adminreload.Handler, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:4567"
		w := httptest.NewRecorder()
		h.Mux().ServeHTTP(w, r)
		return w
	}

	t.Run("no_terminator_gives_incomplete", func(t *testing.T) {
		blocks := coregeoip.NewIPBlocks(time.Now)
		h := newMgmt(ipBlockCoordinator{blocks: blocks})
		w := sendPUT(h, "/blocks/ips/203.0.113.0%2F24", `{"terminate_live":true}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		var resp map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v: %s", err, w.Body.String())
		}
		if _, ok := resp["rule"]; !ok {
			t.Fatalf("missing 'rule' field: %s", w.Body.String())
		}
		if _, ok := resp["termination"]; !ok {
			t.Fatalf("missing 'termination' field: %s", w.Body.String())
		}
		var outcome string
		if err := json.Unmarshal(resp["outcome"], &outcome); err != nil || outcome != "installed-termination-incomplete" {
			t.Fatalf("outcome=%q want installed-termination-incomplete", outcome)
		}
		if _, ok := resp["termination_outcome"]; ok {
			t.Fatalf("old 'termination_outcome' field must not appear: %s", w.Body.String())
		}
	})

	t.Run("successful_terminator_gives_installed", func(t *testing.T) {
		blocks := coregeoip.NewIPBlocks(time.Now)
		h := newMgmt(successIPBlockCoordinator{ipBlockCoordinator: ipBlockCoordinator{blocks: blocks}})
		w := sendPUT(h, "/blocks/ips/198.51.100.0%2F24", `{"terminate_live":true}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		var resp map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v: %s", err, w.Body.String())
		}
		if _, ok := resp["rule"]; !ok {
			t.Fatalf("missing 'rule' field: %s", w.Body.String())
		}
		var outcome string
		if err := json.Unmarshal(resp["outcome"], &outcome); err != nil || outcome != "installed" {
			t.Fatalf("outcome=%q want installed", outcome)
		}
	})
}

func TestAdminIPBlocks_PutErrorCategories(t *testing.T) {
	blocks := coregeoip.NewIPBlocks(time.Now)
	h, err := adminreload.NewHandler(adminreload.Options{Address: "127.0.0.1:0", AuthMode: adminreload.AuthModeLocalTrust}, ipBlockCoordinator{blocks: blocks})
	if err != nil {
		t.Fatal(err)
	}
	sendPUT := func(path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:4567"
		w := httptest.NewRecorder()
		h.Mux().ServeHTTP(w, r)
		return w
	}

	// ErrInvalidIPBlock: reason too long (>256 chars)
	longReason := `{"reason":"` + strings.Repeat("x", 257) + `"}`
	w := sendPUT("/blocks/ips/192.0.2.0%2F24", longReason)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid-block: status=%d body=%s", w.Code, w.Body.String())
	}
	var cat map[string]string
	if json.Unmarshal(w.Body.Bytes(), &cat) != nil || cat["category"] != "invalid-block" {
		t.Fatalf("invalid-block: body=%s", w.Body.String())
	}

	// ErrIPBlockCapacity: fill to MaxIPBlocks, then try a new entry
	for i := 0; i < coregeoip.MaxIPBlocks; i++ {
		p := netip.MustParsePrefix(fmt.Sprintf("10.%d.%d.0/24", i/256, i%256))
		if _, err := blocks.Put(p, 0, ""); err != nil {
			t.Fatalf("fill blocks[%d]: %v", i, err)
		}
	}
	w = sendPUT("/blocks/ips/198.51.100.0%2F24", "{}")
	if w.Code != http.StatusConflict {
		t.Fatalf("block-capacity: status=%d body=%s", w.Code, w.Body.String())
	}
	if json.Unmarshal(w.Body.Bytes(), &cat) != nil || cat["category"] != "block-capacity" {
		t.Fatalf("block-capacity: body=%s", w.Body.String())
	}
}
