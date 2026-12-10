package selfdefense

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execctx"
	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/core/ingressdefense"
	geoipingress "github.com/aiproxer/aiproxer/internal/stdhttp/geoip"
)

func TestMiddleware_AutomaticBlocksUseTrustedSourceAndHardRefusal(t *testing.T) {
	prefix := netip.MustParsePrefix("198.51.100.0/24")
	end := testNow.Add(time.Hour)
	blocks := coregeoip.NewIPBlocks(func() time.Time { return testNow })
	prepared, err := coregeoip.PrepareAutomaticIPBlocks([]coregeoip.IPBlock{{Prefix: prefix, ExpiresAt: &end}})
	if err != nil {
		t.Fatal(err)
	}
	blocks.InstallAutomatic(prepared)
	for _, tc := range []struct {
		name, remote, forwarded string
		trusted, adaptive       bool
		upstream                netip.Addr
		want                    int
	}{
		{name: "disabled mapped", remote: "[::ffff:198.51.100.10]:443", want: http.StatusForbidden},
		{name: "adaptive exemption", remote: testPeer, adaptive: true, want: http.StatusForbidden},
		{name: "unknown", remote: "invalid", want: http.StatusForbidden},
		{name: "trusted forwarded", remote: testTrustee, forwarded: "198.51.100.10", trusted: true, want: http.StatusForbidden},
		{name: "spoofed forwarded", remote: testClient, forwarded: "198.51.100.10", trusted: true, want: http.StatusNoContent},
		{name: "normalized upstream wins", remote: testPeer, upstream: netip.MustParseAddr("203.0.113.10"), want: http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called, probed := false, false
			in := Input{
				IPBlocks: blocks,
				Policy:   &ingressdefense.Policy{Enabled: tc.adaptive, AdaptiveExemptCIDRs: []netip.Prefix{prefix}},
				Resolver: geoipingress.ResolverConfig{Source: geoipingress.SourceDirect},
				Probe:    func(*http.Request) bool { probed = true; return true },
			}
			if tc.trusted {
				in.Resolver = geoipingress.ResolverConfig{Source: geoipingress.SourceXForwardedFor, TrustedProxies: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}}
			}
			req := newRequest(t, http.MethodGet, "/v1/models", tc.remote)
			req.Header.Set("X-Forwarded-For", tc.forwarded)
			if tc.upstream.IsValid() {
				req = req.WithContext(execctx.WithSourceAddr(req.Context(), tc.upstream))
			}
			w := httptest.NewRecorder()
			Middleware(in, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusNoContent)
			})).ServeHTTP(w, req)
			if w.Code != tc.want || called != (tc.want == http.StatusNoContent) || probed {
				t.Fatalf("status=%d next=%v probe=%v, want status=%d", w.Code, called, probed, tc.want)
			}
		})
	}
}
