package gemini

import "testing"

// TestNewCertifiesNativePlanningOnlyAtTheStockOrigin pins the certification
// fact: a native Gemini batch may freeze a credential binding only for the
// provider's own origin. A custom origin speaks the protocol but is never
// certified, so planning refuses it instead of proving a binding it cannot.
func TestNewCertifiesNativePlanningOnlyAtTheStockOrigin(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		baseURL string
		want    bool
	}{
		{name: "default", baseURL: "", want: true},
		{name: "stock", baseURL: DefaultBaseURL, want: true},
		{name: "stock trailing slash", baseURL: DefaultBaseURL + "/", want: true},
		{name: "custom", baseURL: "https://gemini.internal.example", want: false},
		{name: "proxy", baseURL: "https://proxy.example/gemini", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			be := New(Config{BaseURL: tc.baseURL, APIKey: "synthetic"})
			certified := be.NativePlanProtocol != "" || be.NativePlanEndpoint != "" || be.NativePlanOrigin != ""
			if certified != tc.want {
				t.Fatalf("certified = %t, want %t (%+v)", certified, tc.want, be)
			}
			if !tc.want {
				return
			}
			if be.NativePlanProtocol != NativeBatchProtocol || be.NativePlanEndpoint != NativeBatchEndpoint || be.NativePlanOrigin != DefaultBaseURL || be.NativeCredentialHeader != "x-goog-api-key" {
				t.Fatalf("certification = %q %q %q", be.NativePlanProtocol, be.NativePlanEndpoint, be.NativePlanOrigin)
			}
		})
	}
}
