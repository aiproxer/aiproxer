package bedrock

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	bedrockapi "github.com/aws/aws-sdk-go-v2/service/bedrock"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
)

// The streaming clone must clear Timeout without mutating the shared client
// or swapping its Transport, and a nil client must retain the SDK default.
func TestConverseStreamHTTPOptions_streamingCloneOnly(t *testing.T) {
	t.Parallel()
	transport := &http.Transport{}
	timed := &http.Client{Transport: transport, Timeout: 80 * time.Millisecond}

	opts := converseStreamHTTPOptions(timed)
	if len(opts) != 1 {
		t.Fatalf("options len = %d, want 1", len(opts))
	}
	o := bedrockruntime.Options{HTTPClient: timed}
	for _, fn := range opts {
		fn(&o)
	}
	got, ok := o.HTTPClient.(*http.Client)
	if !ok {
		t.Fatalf("HTTPClient type = %T, want *http.Client", o.HTTPClient)
	}
	if got == timed {
		t.Fatal("streaming client aliases the shared client")
	}
	if got.Timeout != 0 {
		t.Fatalf("streaming Timeout = %v, want 0", got.Timeout)
	}
	if got.Transport != http.RoundTripper(transport) {
		t.Fatal("streaming client Transport does not share the shared client's Transport")
	}
	if timed.Timeout != 80*time.Millisecond {
		t.Fatalf("shared client mutated: Timeout = %v, want 80ms", timed.Timeout)
	}
}

func TestConverseStreamHTTPOptions_nilClientRetainsSDKDefault(t *testing.T) {
	t.Parallel()
	if opts := converseStreamHTTPOptions(nil); opts != nil {
		t.Fatalf("options = %v, want nil so the SDK default HTTP client is retained", opts)
	}
}

// The runtime client itself must keep the exact timed client: the timeout
// is cleared only by the per-operation ConverseStream override.
func TestNewRuntimeClient_keepsTimedHTTPClient(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	timed := &http.Client{Transport: srv.Client().Transport, Timeout: 80 * time.Millisecond}
	cli, err := newRuntimeClient(context.Background(), Config{
		Region:          "us-east-1",
		AccessKeyID:     "AKID",
		SecretAccessKey: "SECRET",
		BaseEndpoint:    srv.URL,
		DisableHTTPS:    true,
		HTTPClient:      timed,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cli.Options().HTTPClient != bedrockruntime.HTTPClient(timed) {
		t.Fatalf("runtime HTTPClient = %T, want the shared timed client unchanged", cli.Options().HTTPClient)
	}
}

// Inventory builds its own bedrock control-plane client from cfg; it must
// keep the exact timed client, not the streaming clone.
func TestNewFoundationModelsProvider_keepsTimedHTTPClient(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	timed := &http.Client{Transport: srv.Client().Transport, Timeout: 80 * time.Millisecond}
	p := newFoundationModelsProvider(context.Background(), Config{
		Region:          "us-east-1",
		AccessKeyID:     "AKID",
		SecretAccessKey: "SECRET",
		BaseEndpoint:    srv.URL,
		DisableHTTPS:    true,
		HTTPClient:      timed,
	})
	provider, ok := p.(foundationModelsProvider)
	if !ok {
		t.Fatalf("provider type = %T, want foundationModelsProvider", p)
	}
	client, ok := provider.client.(*bedrockapi.Client)
	if !ok {
		t.Fatalf("inventory client type = %T, want *bedrock.Client", provider.client)
	}
	if client.Options().HTTPClient != bedrockapi.HTTPClient(timed) {
		t.Fatalf("inventory HTTPClient = %T, want the shared timed client unchanged", client.Options().HTTPClient)
	}
}
