package runtimebundle

import (
	"errors"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"gopkg.in/yaml.v3"
)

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
