package runtimebundle_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	mgmt "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	"github.com/aiproxer/aiproxer/internal/testkit/localstubreg"
)

func TestPolicyCountry_ConfiguredReaderWithStaticDenialOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture, err := filepath.Abs("../geoip/testdata/country.mmdb")
		if err != nil {
			t.Fatal(err)
		}
		cfg := strings.Replace(policyStockConfig, "    enabled: false\n    client_ip:", "    enabled: false\n    database:\n      source: local\n      local_path: "+fixture+"\n    client_ip:", 1)
		path := filepath.Join(t.TempDir(), "country.yaml")
		if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		feed := policyFeedTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("::ffff:198.51.100.1\n"))}, nil
		})
		host, err := runtimebundle.BuildPolicyAutomationHostForTest(t.Context(), runtimebundle.BuildHostInput{ConfigPath: path, LogWriter: io.Discard, HandlerComposer: stdhttp.ComposeStandardHTTP, RegistrySetup: func(reg *pluginreg.Registry) error { return localstubreg.RegisterInProcess(reg) }}, &http.Client{Transport: &feed})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := host.Close(context.Background()); err != nil {
				t.Error(err)
			}
		}()
		ps := runtimebundle.HostProcess(host)
		if ps.GeoIP == nil || !ps.GeoIP.Ready() {
			t.Fatal("configured local reader is not ready")
		}
		for _, ip := range []string{"198.51.100.1", "198.51.100.2"} {
			country, found, err := ps.GeoIP.LookupCountry(netip.MustParseAddr(ip))
			if err != nil || !found || country != "CA" {
				t.Fatalf("actual fixture %s: %s %t %v", ip, country, found, err)
			}
		}
		admin, err := mgmt.New(mgmt.Options{AuthMode: mgmt.AuthModeBearer, BearerToken: "management-policy-global"}, host)
		if err != nil {
			t.Fatal(err)
		}
		const route = mgmt.PolicyAutomationPath + "/sources/country"
		body := `{"url":"https://feed.invalid/list","mode":"geoip_hosts","refresh_interval":"1m","max_stale":"2m","countries":["ca"],"promotion_ttl":"30s"}`
		policyManagementCall(t, admin.Handler(), http.MethodPut, route, body, 202)
		synctest.Wait()
		state := policyManagementCall(t, admin.Handler(), http.MethodGet, route, "", 200).Body.String()
		if !strings.Contains(state, `"status":"current"`) || !strings.Contains(state, `"198.51.100.1/32"`) {
			t.Fatalf("no actual country promotion: %s", state)
		}
		for _, tc := range []struct {
			remote, forwarded string
			want              int
		}{
			{"198.51.100.1:42", "", 403}, {"[::ffff:198.51.100.1]:42", "", 403}, {"10.1.2.3:42", "198.51.100.1", 403}, {"198.51.100.2:42", "198.51.100.1", 200},
		} {
			r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			r.RemoteAddr = tc.remote
			r.Header.Set("X-Forwarded-For", tc.forwarded)
			r.Header.Set("Authorization", "Bearer sk-policy-data-key-canary-12345")
			w := httptest.NewRecorder()
			host.HTTPHandler().ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("country admission %s: %d want %d: %s", tc.remote, w.Code, tc.want, w.Body)
			}
		}
		policyManagementCall(t, admin.Handler(), http.MethodDelete, route, "", 204)
		if host.IPBlocks().Denied(netip.MustParseAddr("198.51.100.1")) {
			t.Fatal("country delete retained its promotion")
		}
		if err := host.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if ps.GeoIP.Ready() {
			t.Fatal("process close failed to close its configured reader")
		}
		policyManagementCall(t, admin.Handler(), http.MethodPut, route, body, 503)
	})
}
