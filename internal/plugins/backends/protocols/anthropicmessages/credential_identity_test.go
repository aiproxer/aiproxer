package anthropicmessages

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/credpool"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type identityTransportFunc func(*http.Request) (*http.Response, error)

func (f identityTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// clearAnthropicAuthEnv makes the SDK's environment autoload deterministic:
// positive identity cases must not depend on the developer's shell or on a
// profile stored under the real config directory.
func clearAnthropicAuthEnv(t *testing.T) {
	t.Helper()
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_PROFILE", "")
	t.Setenv("ANTHROPIC_CONFIG_DIR", t.TempDir())
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "")
	t.Setenv("ANTHROPIC_FEDERATION_RULE_ID", "")
	t.Setenv("ANTHROPIC_ORGANIZATION_ID", "")
	t.Setenv("ANTHROPIC_IDENTITY_TOKEN_FILE", "")
	t.Setenv("ANTHROPIC_IDENTITY_TOKEN", "")
	t.Setenv("ANTHROPIC_SERVICE_ACCOUNT_ID", "")
	t.Setenv("ANTHROPIC_WORKSPACE_ID", "")
}

func identitySSE(r *http.Request) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(credentialRotationSuccessSSE)),
		Request:    r,
	}
}

func identityAuthFailure(r *http.Request) *http.Response {
	return &http.Response{
		StatusCode: http.StatusUnauthorized,
		Status:     "401 Unauthorized",
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"type":"error","error":{"type":"authentication_error","message":"invalid key"}}`)),
		Request:    r,
	}
}

func identityConfig(client *http.Client) Config {
	return Config{
		BackendID:     "anthropic-identity-test",
		BaseURL:       "https://api.anthropic.com",
		APIKey:        "pool-key",
		HTTPClient:    client,
		SDKMaxRetries: new(int),
	}
}

func openWithIdentityCollector(t *testing.T, cfg Config) (aipapi.ManagedEventStream, *execbackend.AttemptIdentityCollector, error) {
	t.Helper()
	call, cand := rotationTestCall()
	ctx, collector := execbackend.WithAttemptIdentityCollector(context.Background())
	stream, err := NewBackend(cfg).Open(ctx, call, cand)
	return stream, collector, err
}

func collectIdentityStream(t *testing.T, stream aipapi.ManagedEventStream) string {
	t.Helper()
	collected, err := aipapi.Collect(context.Background(), stream)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	return collected.Text.String()
}

func officialMessagesRequest() *http.Request {
	req := httptest.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", nil)
	req.Header.Set("X-Api-Key", "test-key")
	return req
}

func TestVerifiedDirectMessagesRequest(t *testing.T) {
	const expectedKey = "test-key"
	for _, tc := range []struct {
		name    string
		request func() *http.Request
		want    bool
	}{
		{
			name:    "official endpoint with one matching key",
			request: officialMessagesRequest,
			want:    true,
		},
		{
			name: "default https port",
			request: func() *http.Request {
				req := officialMessagesRequest()
				req.URL.Host = "api.anthropic.com:443"
				return req
			},
			want: true,
		},
		{
			name: "different api key",
			request: func() *http.Request {
				req := officialMessagesRequest()
				req.Header.Set("X-Api-Key", "other-key")
				return req
			},
		},
		{
			name: "missing api key",
			request: func() *http.Request {
				req := officialMessagesRequest()
				req.Header.Del("X-Api-Key")
				return req
			},
		},
		{
			name: "two api key values",
			request: func() *http.Request {
				req := officialMessagesRequest()
				req.Header.Add("X-Api-Key", "test-key")
				return req
			},
		},
		{
			name: "duplicate differently cased api key headers",
			request: func() *http.Request {
				req := officialMessagesRequest()
				req.Header["x-api-key"] = []string{"test-key"}
				return req
			},
		},
		{
			name: "api key plus bearer authorization",
			request: func() *http.Request {
				req := officialMessagesRequest()
				req.Header.Set("Authorization", "Bearer test-bearer")
				return req
			},
		},
		{
			name: "api key plus empty authorization header",
			request: func() *http.Request {
				req := officialMessagesRequest()
				req.Header["Authorization"] = nil
				return req
			},
		},
		{
			name: "api key plus workspace selector",
			request: func() *http.Request {
				req := officialMessagesRequest()
				req.Header.Set("anthropic-workspace-id", "ws-test")
				return req
			},
		},
		{
			name: "http rather than https",
			request: func() *http.Request {
				req := officialMessagesRequest()
				req.URL.Scheme = "http"
				return req
			},
		},
		{
			name: "nonofficial host",
			request: func() *http.Request {
				req := officialMessagesRequest()
				req.URL.Host = "anthropic.example.test"
				return req
			},
		},
		{
			name: "alternate port",
			request: func() *http.Request {
				req := officialMessagesRequest()
				req.URL.Host = "api.anthropic.com:8443"
				return req
			},
		},
		{
			name: "wrong method",
			request: func() *http.Request {
				req := officialMessagesRequest()
				req.Method = http.MethodGet
				return req
			},
		},
		{
			name: "wrong path",
			request: func() *http.Request {
				req := officialMessagesRequest()
				req.URL.Path = "/v1/complete"
				return req
			},
		},
		{
			name:    "nil request",
			request: func() *http.Request { return nil },
		},
		{
			name: "nil url",
			request: func() *http.Request {
				req := officialMessagesRequest()
				req.URL = nil
				return req
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := verifiedDirectMessagesRequest(tc.request(), expectedKey); got != tc.want {
				t.Fatalf("verified = %v, want %v", got, tc.want)
			}
		})
	}
	if verifiedDirectMessagesRequest(officialMessagesRequest(), "") {
		t.Fatal("empty expected key must not verify")
	}
}

func TestDirectAnthropicIdentity_VerifiedConfiguredKey(t *testing.T) {
	clearAnthropicAuthEnv(t)
	requests := 0
	keyMatched, sawAuthorization := false, false
	client := &http.Client{Transport: identityTransportFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		keyMatched = r.Header.Get("X-Api-Key") == "pool-key"
		sawAuthorization = r.Header.Get("Authorization") != ""
		return identitySSE(r), nil
	})}

	stream, collector, err := openWithIdentityCollector(t, identityConfig(client))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := collectIdentityStream(t, stream); got != "rotated-ok" {
		t.Fatalf("text = %q, want rotated-ok", got)
	}
	if !keyMatched {
		t.Fatal("outbound X-Api-Key did not match the configured pool key")
	}
	if sawAuthorization {
		t.Fatal("unexpected bearer Authorization on a direct API-key request")
	}
	if requests != 1 {
		t.Fatalf("provider requests = %d, want 1", requests)
	}
	if got, want := collector.Identity().Credential, "anthropic:verified-api-key:c0"; got != want {
		t.Fatalf("credential identity = %q, want %q", got, want)
	}
}

func TestDirectAnthropicIdentity_PreOutputRotationReportsSuccessfulKey(t *testing.T) {
	clearAnthropicAuthEnv(t)
	requests := 0
	var keys []string
	client := &http.Client{Transport: identityTransportFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		key := r.Header.Get("X-Api-Key")
		keys = append(keys, key)
		if key == "key-a" {
			return identityAuthFailure(r), nil
		}
		return identitySSE(r), nil
	})}
	cfg := identityConfig(client)
	cfg.APIKey = "key-a"
	cfg.APIKeys = []string{"key-a", "key-b"}

	stream, collector, err := openWithIdentityCollector(t, cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := collectIdentityStream(t, stream); got != "rotated-ok" {
		t.Fatalf("text = %q, want rotated-ok from the successful attempt", got)
	}
	if requests != 2 {
		t.Fatalf("provider requests = %d, want 2", requests)
	}
	if len(keys) != 2 || keys[0] != "key-a" || keys[1] != "key-b" {
		t.Fatal("credential order did not match the configured rotation order")
	}
	if got, want := collector.Identity().Credential, "anthropic:verified-api-key:c1"; got != want {
		t.Fatalf("credential identity = %q, want the successfully opened credential %q", got, want)
	}
}

func TestDirectAnthropicIdentity_AllCredentialsFail(t *testing.T) {
	clearAnthropicAuthEnv(t)
	requests := 0
	client := &http.Client{Transport: identityTransportFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		return identityAuthFailure(r), nil
	})}
	cfg := identityConfig(client)
	cfg.APIKey = "key-a"
	cfg.APIKeys = []string{"key-a", "key-b"}

	stream, collector, err := openWithIdentityCollector(t, cfg)
	if err == nil {
		if stream != nil {
			_ = stream.Close()
		}
		t.Fatal("expected every credential to fail")
	}
	if stream != nil {
		t.Fatal("failed open returned a usable stream")
	}
	if requests != 2 {
		t.Fatalf("provider requests = %d, want 2", requests)
	}
	if got := collector.Identity().Credential; got != "" {
		t.Fatalf("credential identity = %q, want empty after failed authentication", got)
	}
}

func TestDirectAnthropicIdentity_HTTP200WithoutUsableStream(t *testing.T) {
	clearAnthropicAuthEnv(t)
	client := &http.Client{Transport: identityTransportFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("event: message_start\ndata: not-json\n\n")),
			Request:    r,
		}, nil
	})}

	stream, collector, err := openWithIdentityCollector(t, identityConfig(client))
	if err == nil {
		if stream != nil {
			_ = stream.Close()
		}
		t.Fatal("expected the unusable first event to fail the open")
	}
	if stream != nil {
		t.Fatal("failed open returned a usable stream")
	}
	if got := collector.Identity().Credential; got != "" {
		t.Fatalf("credential identity = %q, want empty without a usable first event", got)
	}
}

func TestDirectAnthropicIdentity_WhitespaceSecretPreservesNoCredentialFailure(t *testing.T) {
	clearAnthropicAuthEnv(t)
	requests := 0
	client := &http.Client{Transport: identityTransportFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		return identitySSE(r), nil
	})}
	cfg := identityConfig(client)
	cfg.APIKey = ""
	cfg.APIKeys = nil
	cfg.Credentials = []credpool.Credential{{Secret: "   "}}

	stream, collector, err := openWithIdentityCollector(t, cfg)
	if err == nil {
		if stream != nil {
			_ = stream.Close()
		}
		t.Fatal("expected the SDK's no-credential failure to be preserved")
	}
	if requests != 0 {
		t.Fatalf("provider requests = %d, want 0 (no credential was usable)", requests)
	}
	if got := collector.Identity().Credential; got != "" {
		t.Fatalf("credential identity = %q, want empty without a usable credential", got)
	}
}

func TestDirectAnthropicIdentity_MissingFinalRequestRemainsUnknown(t *testing.T) {
	clearAnthropicAuthEnv(t)
	client := &http.Client{Transport: identityTransportFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(credentialRotationSuccessSSE)),
			// Deliberately omit Request: the proof must not fall back to the
			// pre-redirect request when the final request is unobservable.
		}, nil
	})}

	stream, collector, err := openWithIdentityCollector(t, identityConfig(client))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := collectIdentityStream(t, stream); got != "rotated-ok" {
		t.Fatalf("text = %q, want rotated-ok", got)
	}
	if got := collector.Identity().Credential; got != "" {
		t.Fatalf("credential identity = %q, want empty without final-request evidence", got)
	}
}

func TestDirectAnthropicIdentity_BearerAmbiguityRemainsUnknown(t *testing.T) {
	clearAnthropicAuthEnv(t)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "test-bearer")
	sawAuthorization, sawAPIKey := false, false
	client := &http.Client{Transport: identityTransportFunc(func(r *http.Request) (*http.Response, error) {
		sawAuthorization = r.Header.Get("Authorization") != ""
		sawAPIKey = r.Header.Get("X-Api-Key") != ""
		return identitySSE(r), nil
	})}

	stream, collector, err := openWithIdentityCollector(t, identityConfig(client))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := collectIdentityStream(t, stream); got != "rotated-ok" {
		t.Fatalf("text = %q, want rotated-ok", got)
	}
	// Pinned SDK v1.84.0 emits both the environment bearer token and the
	// explicit API key. The effective authentication is ambiguous, so the
	// adapter must not claim the configured key authenticated the request.
	if !sawAuthorization || !sawAPIKey {
		t.Fatal("expected the ambiguous request to carry both authentication headers")
	}
	if got := collector.Identity().Credential; got != "" {
		t.Fatalf("credential identity = %q, want empty for ambiguous authentication", got)
	}
}

func TestDirectAnthropicIdentity_EnvironmentAPIKeyDoesNotShadowPoolKey(t *testing.T) {
	clearAnthropicAuthEnv(t)
	t.Setenv("ANTHROPIC_API_KEY", "env-key")
	keyMatched := false
	client := &http.Client{Transport: identityTransportFunc(func(r *http.Request) (*http.Response, error) {
		keyMatched = r.Header.Get("X-Api-Key") == "pool-key"
		return identitySSE(r), nil
	})}

	stream, collector, err := openWithIdentityCollector(t, identityConfig(client))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := collectIdentityStream(t, stream); got != "rotated-ok" {
		t.Fatalf("text = %q, want rotated-ok", got)
	}
	if !keyMatched {
		t.Fatal("explicit pool key did not override the environment API key")
	}
	if got, want := collector.Identity().Credential, "anthropic:verified-api-key:c0"; got != want {
		t.Fatalf("credential identity = %q, want %q", got, want)
	}
}

func TestDirectAnthropicIdentity_CompatibleModeRemainsUnknown(t *testing.T) {
	clearAnthropicAuthEnv(t)
	client := &http.Client{Transport: identityTransportFunc(func(r *http.Request) (*http.Response, error) {
		return identitySSE(r), nil
	})}
	cfg := identityConfig(client)
	cfg.CompatibleModeAuth = true

	stream, collector, err := openWithIdentityCollector(t, cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := collectIdentityStream(t, stream); got != "rotated-ok" {
		t.Fatalf("text = %q, want rotated-ok", got)
	}
	if got := collector.Identity().Credential; got != "" {
		t.Fatalf("credential identity = %q, want empty for compatible mode", got)
	}
}

func TestDirectAnthropicIdentity_CustomOriginRemainsUnknown(t *testing.T) {
	clearAnthropicAuthEnv(t)
	client := &http.Client{Transport: identityTransportFunc(func(r *http.Request) (*http.Response, error) {
		return identitySSE(r), nil
	})}
	cfg := identityConfig(client)
	cfg.BaseURL = "https://anthropic.example.test"

	stream, collector, err := openWithIdentityCollector(t, cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := collectIdentityStream(t, stream); got != "rotated-ok" {
		t.Fatalf("text = %q, want rotated-ok", got)
	}
	if got := collector.Identity().Credential; got != "" {
		t.Fatalf("credential identity = %q, want empty for a custom origin", got)
	}
}

func TestDirectAnthropicIdentity_WorkspaceSelectorRemainsUnknown(t *testing.T) {
	clearAnthropicAuthEnv(t)
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "anthropic-workspace-id: ws-test")
	sawWorkspace := false
	client := &http.Client{Transport: identityTransportFunc(func(r *http.Request) (*http.Response, error) {
		sawWorkspace = r.Header.Get("anthropic-workspace-id") != ""
		return identitySSE(r), nil
	})}

	stream, collector, err := openWithIdentityCollector(t, identityConfig(client))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := collectIdentityStream(t, stream); got != "rotated-ok" {
		t.Fatalf("text = %q, want rotated-ok", got)
	}
	if !sawWorkspace {
		t.Fatal("expected the request to carry the SDK-managed workspace selector")
	}
	if got := collector.Identity().Credential; got != "" {
		t.Fatalf("credential identity = %q, want empty with a workspace selector", got)
	}
}
