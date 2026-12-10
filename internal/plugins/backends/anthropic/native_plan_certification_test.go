package anthropic

import "testing"

// TestNew_CertifiesNativePlanningOnlyAtTheStockOrigin pins the certification
// boundary: a native plan may only resolve a backend whose admission facts and
// credential binding are the provider's own. A custom origin or a
// compatible-auth instance speaks the Messages protocol but must never publish
// the family, or planning would issue a frozen binding for an unverified
// upstream.
func TestNew_CertifiesNativePlanningOnlyAtTheStockOrigin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		cfg       Config
		certified bool
	}{
		{"default origin", Config{}, true},
		{"explicit stock origin", Config{BaseURL: DefaultBaseURL}, true},
		{"trailing slash", Config{BaseURL: DefaultBaseURL + "/"}, true},
		{"custom origin", Config{BaseURL: "https://anthropic.example.com"}, false},
		{"origin with a path", Config{BaseURL: DefaultBaseURL + "/v1"}, false},
		{"lookalike origin", Config{BaseURL: "https://api.anthropic.com.example"}, false},
		{"compatible auth at the stock origin", Config{CompatibleModeAuth: true}, false},
		{"compatible auth at a custom origin", Config{BaseURL: "https://anthropic.example.com", CompatibleModeAuth: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			backend := New(tc.cfg)
			if got := backend.NativePlanProtocol != ""; got != tc.certified {
				t.Fatalf("native planning certified = %t, want %t (protocol %q)", got, tc.certified, backend.NativePlanProtocol)
			}
			if !tc.certified {
				if backend.NativePlanEndpoint != "" || backend.NativePlanOrigin != "" {
					t.Fatalf("an uncertified backend published native facts: endpoint %q origin %q",
						backend.NativePlanEndpoint, backend.NativePlanOrigin)
				}
				return
			}
			if backend.NativePlanProtocol != nativeMessagesProtocol || backend.NativePlanEndpoint != NativeMessagesEndpoint ||
				backend.NativePlanOrigin != DefaultBaseURL {
				t.Fatalf("certified facts = (%q, %q, %q), want (%q, %q, %q)",
					backend.NativePlanProtocol, backend.NativePlanEndpoint, backend.NativePlanOrigin,
					nativeMessagesProtocol, NativeMessagesEndpoint, DefaultBaseURL)
			}
		})
	}
}

// TestNew_NativeCredentialRootIsBoundByTheStandardFactory is covered where the
// root is available: the plugin package cannot import standardplugins.
func TestNativePlanProtocolIsDistinctFromOtherFamilies(t *testing.T) {
	t.Parallel()
	if nativeMessagesProtocol == "openai" {
		t.Fatal("the Anthropic family must not share the OpenAI protocol name, or a plan would resolve a backend certified for another provider")
	}
}
