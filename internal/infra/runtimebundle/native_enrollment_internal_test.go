package runtimebundle

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"gopkg.in/yaml.v3"
)

func TestCompileNativeBindingsPresentsCredentialInCertifiedHeader(t *testing.T) {
	for _, header := range []string{"", "x-goog-api-key"} {
		t.Run(header, func(t *testing.T) {
			wantHeader, wantValue := header, "synthetic"
			if header == "" {
				wantHeader, wantValue = "Authorization", "Bearer synthetic"
			}
			var calls atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Header.Get(wantHeader) != wantValue || header != "" && r.Header.Get("Authorization") != "" {
					t.Error("request did not use the certified authentication header")
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			now := time.Now()
			backends := map[string]execbackend.Backend{"backend": {
				NativePlanProtocol: "test", NativePlanEndpoint: "/v1/models", NativePlanOrigin: server.URL,
				NativeCredentialRoot: "TEST_KEY", NativeCredentialHeader: header,
			}}
			verify := func(_ yaml.Node, _, _ string, _ []string, _ time.Time) (NativeEnrollment, error) {
				return NativeEnrollment{Reference: "scope", Origin: server.URL, Expires: now.Add(time.Hour), Allows: func(string, string) bool { return true }}, nil
			}
			snapshot := pluginreg.HostCredentialSnapshot{ByRoot: map[string][]string{"TEST_KEY": {"synthetic"}}}
			bindings, err := compileNativeBindings(yaml.Node{Kind: yaml.MappingNode}, verify, backends, snapshot, server.Client(), now)
			if err != nil {
				t.Fatal(err)
			}
			requester := bindings["backend"].requester
			resp, err := requester.Do(t.Context(), NativeHTTPRequest{Method: http.MethodPost, Path: "v1/models/test:customMethod"})
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if _, err := requester.Do(t.Context(), NativeHTTPRequest{Method: http.MethodPost, Path: "v1/models/test:customMethod", Header: http.Header{wantHeader: {"foreign"}}}); !errors.Is(err, httpclient.ErrBoundRequestRefused) {
				t.Fatalf("caller-supplied credential = %v, want refusal", err)
			}
			if calls.Load() != 1 {
				t.Fatalf("provider saw %d requests, want one", calls.Load())
			}
		})
	}
}

func TestCompileNativeBindings_RequiresSelectedSnapshotCredentialAndBackendOrigin(t *testing.T) {
	t.Parallel()
	now := time.Unix(2000, 0)
	const origin = "https://example.invalid/v1"
	backends := map[string]execbackend.Backend{
		"certified":   {NativePlanProtocol: "test", NativePlanEndpoint: "/v1/inference", NativePlanOrigin: origin, NativeCredentialRoot: "TEST_KEY"},
		"uncertified": {},
	}
	snapshot := pluginreg.HostCredentialSnapshot{ByRoot: map[string][]string{"TEST_KEY": {"synthetic"}}}
	for _, tc := range []struct {
		name   string
		origin string
		index  int
		want   bool
	}{
		{"matches", origin, 0, true},
		{"origin drift", "https://other.invalid/v1", 0, false},
		{"no snapshot entry", origin, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			verify := func(_ yaml.Node, id, protocol string, keys []string, at time.Time) (NativeEnrollment, error) {
				calls++
				if id != "certified" || protocol != "test" || len(keys) != 1 || keys[0] != "synthetic" || !at.Equal(now) {
					t.Fatal("verifier did not receive the selected backend snapshot")
				}
				return NativeEnrollment{Reference: "scope", Origin: tc.origin, Index: tc.index, Expires: now.Add(time.Hour), Allows: func(string, string) bool { return false }}, nil
			}
			bindings, err := compileNativeBindings(yaml.Node{Kind: yaml.MappingNode}, verify, backends, snapshot, nil, now)
			if calls != 1 {
				t.Fatalf("verifier calls = %d, want one", calls)
			}
			if tc.want {
				if err != nil || len(bindings) != 1 || !bindings["certified"].valid("scope", now) {
					t.Fatalf("certified binding unavailable: %v", err)
				}
			} else if len(bindings) != 0 || !errors.Is(err, httpclient.ErrBoundBindingUnproven) {
				t.Fatalf("unproven enrollment published a binding: %v", err)
			}
		})
	}
}
