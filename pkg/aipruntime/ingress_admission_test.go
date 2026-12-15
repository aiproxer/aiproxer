package aipruntime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/stretchr/testify/require"
)

func TestBuild_StagedIngressResolver(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped in short mode (slow); run without -short for full coverage")
	}
	for _, source := range []string{"", "direct", "x_forwarded_for", "forwarded"} {
		t.Run("source="+source, func(t *testing.T) {
			extra := "\nauth:\n  local_attribution:\n    tenant_id: fixture\naccess:\n  self_defense: {enabled: false}\n  geoip:\n    client_ip:\n      trusted_proxies: ['192.0.2.0/24']\n"
			if source != "" {
				extra += "      source: " + source + "\n"
			}
			path := nativeDogfoodConfigPath(t, extra)
			var got netip.Addr
			staged := func(_ context.Context, in IngressAdmissionInput) (IngressReceipt, error) {
				got = in.Source
				return IngressReceipt{}, nil
			}
			rt, err := Build(t.Context(), Options{ConfigPath: path, StagedIngressAdmission: staged})
			if source == "" || source == "direct" {
				if rt != nil {
					_ = rt.Close(context.Background())
				}
				require.Error(t, err)
				legacy, err := Build(t.Context(), Options{ConfigPath: path, IngressAdmission: func(context.Context, scope.PrincipalScopeView, IngressOperation) (func(), error) { return nil, nil }})
				require.NoError(t, err)
				_ = legacy.Close(context.Background())
				return
			}
			require.NoError(t, err)
			t.Cleanup(func() { _ = rt.Close(context.Background()) })
			req := func() {
				r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{"))
				r.RemoteAddr = "192.0.2.1:3210"
				r.Header.Set("X-Forwarded-For", "198.51.100.1")
				r.Header.Set("Forwarded", "for=198.51.100.1")
				rt.serveHost.HTTPHandler().ServeHTTP(httptest.NewRecorder(), r)
				require.Equal(t, netip.MustParseAddr("198.51.100.1"), got)
			}
			req()
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path+".tmp", []byte(strings.Replace(string(raw), "source: "+source, "source: direct", 1)), 0o600))
			require.NoError(t, os.Rename(path+".tmp", path))
			require.NotEqual(t, ResultPublished, rt.Reload(t.Context(), ReloadTrigger{Kind: TriggerAPI}).Category)
			got = netip.Addr{}
			req()
		})
	}
	path := nativeDogfoodConfigPath(t, "")
	rt, err := Build(t.Context(), Options{ConfigPath: path, IngressAdmission: func(context.Context, scope.PrincipalScopeView, IngressOperation) (func(), error) { return nil, nil }, StagedIngressAdmission: func(context.Context, IngressAdmissionInput) (IngressReceipt, error) { return IngressReceipt{}, nil }})
	if rt != nil {
		_ = rt.Close(context.Background())
	}
	require.Error(t, err)
}

func TestBuild_IngressAdmissionSurvivesGenerationPublication(t *testing.T) {
	path := nativeDogfoodConfigPath(t, "\nauth:\n  local_attribution:\n    tenant_id: fixture-tenant\n")
	var calls int
	deny, err := aipapi.NewLimitDenialError(aipapi.LimitDenialDetails{
		Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonRate,
	})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := Build(t.Context(), Options{ConfigPath: path, IngressAdmission: func(_ context.Context, view scope.PrincipalScopeView, op IngressOperation) (func(), error) {
		if view.TenantID.String() != "fixture-tenant" || op != IngressInference {
			t.Errorf("scope=%+v operation=%v", view, op)
		}
		calls++
		return nil, deny
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })
	request := func() {
		t.Helper()
		resp := httptest.NewRecorder()
		rt.serveHost.HTTPHandler().ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{invalid")))
		if resp.Code != 429 {
			t.Fatalf("status = %d want 429: %s", resp.Code, resp.Body.String())
		}
	}
	request()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, []byte("\nmodel_aliases:\n  - pattern: '^admission-alias$'\n    replacement: 'dogfood-local:stub-default'\n")...)
	if err := os.WriteFile(path+".tmp", raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
	res := rt.Reload(t.Context(), ReloadTrigger{Kind: TriggerAPI})
	if res.Category != ResultPublished {
		t.Fatalf("reload did not publish: %+v", res)
	}
	request()
	if calls != 2 {
		t.Fatalf("admission calls=%d, want 2 from one startup-bound port", calls)
	}
}
