package standardplugins

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/identity"
	"gopkg.in/yaml.v3"
)

// TestBackendAnthropicBindsNativeCredentialRootOnlyWhenCertified proves the
// standardplugins half of the certification: the protocol family comes from the
// adapter, and the credential root that native enrolment reads is bound here
// only for an adapter that actually published the family. An uncertified
// instance must carry none, or enrolment would verify keys for a backend that
// native planning must refuse.
func TestBackendAnthropicBindsNativeCredentialRootOnlyWhenCertified(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		raw       string
		certified bool
	}{
		{"default stock origin", "", true},
		{"explicit stock origin", "base_url: https://api.anthropic.com\n", true},
		{"custom origin", "base_url: https://anthropic.example.com\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var node yaml.Node
			if err := yaml.Unmarshal([]byte(tc.raw), &node); err != nil {
				t.Fatal(err)
			}
			be, err := backendAnthropic(node, nil, UpstreamAPIKeys{Anthropic: []string{"sk-ant-test"}}, identity.Config{})
			if err != nil {
				t.Fatal(err)
			}
			if got := be.NativePlanProtocol != ""; got != tc.certified {
				t.Fatalf("certified = %t, want %t", got, tc.certified)
			}
			if tc.certified {
				if be.NativeCredentialRoot != anthropicCredentialRoot {
					t.Fatalf("certified backend bound credential root %q, want %q", be.NativeCredentialRoot, anthropicCredentialRoot)
				}
				return
			}
			if be.NativeCredentialRoot != "" {
				t.Fatalf("uncertified backend bound credential root %q; enrolment must not verify it", be.NativeCredentialRoot)
			}
		})
	}
}
