package runtimebundle

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"gopkg.in/yaml.v3"
)

// cloudSigner is one synthetic cloud identity: it records the service and
// region it was asked for and stamps a header a simulator can observe.
type cloudSigner struct {
	service, region atomic.Value
	calls           atomic.Int32
}

func (s *cloudSigner) sign(_ context.Context, req *http.Request, service, region string) error {
	s.calls.Add(1)
	s.service.Store(service)
	s.region.Store(region)
	req.Header.Set("X-Synthetic-Signature", service+"|"+region)
	return nil
}

func cloudFacts(origin string) (*execbackend.NativeCloudFacts, *cloudSigner) {
	signer := &cloudSigner{}
	return &execbackend.NativeCloudFacts{
		Region:        "eu-central-1",
		Origin:        origin,
		Service:       "bedrock",
		CredentialRef: "synthetic-credential-ref",
		Sign:          signer.sign,
		Allows:        func(method, path string) bool { return method == http.MethodGet && path == "jobs" },
	}, signer
}

// TestCompileNativeBindings_CloudBackendNeedsNoEnrollment proves a backend that
// owns a cloud control plane compiles a signed binding on its own, without an
// enrollment hook or a borrowed key, and that the binding signs every request.
func TestCompileNativeBindings_CloudBackendNeedsNoEnrollment(t *testing.T) {
	t.Parallel()
	var seen atomic.Value
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Get("X-Synthetic-Signature"))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	cloud, signer := cloudFacts(server.URL)
	backends := map[string]execbackend.Backend{"bedrock": {NativeCloud: cloud, NativePlanProtocol: "bedrock", NativePlanEndpoint: "/jobs", NativePlanOrigin: server.URL}}
	// A nil verifier is the OSS shape: a cloud backend still resolves.
	bindings, err := compileNativeBindings(yaml.Node{}, nil, backends, pluginregSnapshot(), server.Client(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	binding := bindings["bedrock"]
	if !binding.valid(cloud.CredentialRef, time.Now()) {
		t.Fatalf("cloud binding is not valid: %+v", binding)
	}
	resp, err := binding.requester.Do(t.Context(), NativeHTTPRequest{Method: http.MethodGet, Path: "jobs"})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := seen.Load(); got != "bedrock|eu-central-1" {
		t.Fatalf("upstream saw %v, want the backend's own service and region", got)
	}
	if signer.calls.Load() != 1 {
		t.Fatalf("signer calls = %d, want one", signer.calls.Load())
	}
}

// TestCompileNativeBindings_CloudBackendRefusesUnprovenFacts proves a
// half-published contract fails compilation instead of yielding a binding that
// cannot reach or authenticate its own control plane.
func TestCompileNativeBindings_CloudBackendRefusesUnprovenFacts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		cloud *execbackend.NativeCloudFacts
	}{
		{"no region", &execbackend.NativeCloudFacts{Origin: "https://example.invalid", CredentialRef: "ref", Sign: func(context.Context, *http.Request, string, string) error { return nil }, Allows: func(string, string) bool { return true }}},
		{"no origin", &execbackend.NativeCloudFacts{Region: "us-east-1", CredentialRef: "ref", Sign: func(context.Context, *http.Request, string, string) error { return nil }, Allows: func(string, string) bool { return true }}},
		{"no credential ref", &execbackend.NativeCloudFacts{Region: "us-east-1", Origin: "https://example.invalid", Sign: func(context.Context, *http.Request, string, string) error { return nil }, Allows: func(string, string) bool { return true }}},
		{"no signer", &execbackend.NativeCloudFacts{Region: "us-east-1", Origin: "https://example.invalid", CredentialRef: "ref", Allows: func(string, string) bool { return true }}},
		{"no allowlist", &execbackend.NativeCloudFacts{Region: "us-east-1", Origin: "https://example.invalid", CredentialRef: "ref", Sign: func(context.Context, *http.Request, string, string) error { return nil }}},
		{"relative origin", &execbackend.NativeCloudFacts{Region: "us-east-1", Origin: "/v1", CredentialRef: "ref", Sign: func(context.Context, *http.Request, string, string) error { return nil }, Allows: func(string, string) bool { return true }}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backends := map[string]execbackend.Backend{"cloud": {NativeCloud: tc.cloud}}
			_, err := compileNativeBindings(yaml.Node{}, nil, backends, pluginregSnapshot(), nil, time.Now())
			if !errors.Is(err, httpclient.ErrBoundBindingUnproven) {
				t.Fatalf("error = %v, want ErrBoundBindingUnproven", err)
			}
		})
	}
}

// TestCompileNativeBindings_CloudBindingExpiryIsTheGenerations proves a static
// cloud credential is bounded by its generation: an explicit expiry is honoured
// and a zero expiry never becomes a time that has already passed.
func TestCompileNativeBindings_CloudBindingExpiryIsTheGenerations(t *testing.T) {
	t.Parallel()
	now := time.Unix(2000, 0)
	cloud, _ := cloudFacts("https://example.invalid")
	cloud.Allows = func(method, path string) bool { return true }
	backends := map[string]execbackend.Backend{"cloud": {NativeCloud: cloud}}
	bindings, err := compileNativeBindings(yaml.Node{}, nil, backends, pluginregSnapshot(), nil, now)
	if err != nil {
		t.Fatal(err)
	}
	binding := bindings["cloud"]
	if !binding.valid(cloud.CredentialRef, now.Add(100*time.Hour)) {
		t.Fatal("a zero-expiry cloud binding expired inside its generation")
	}
	if binding.valid("another-ref", now) {
		t.Fatal("a different credential reference was accepted")
	}

	cloud.Expires = now.Add(-time.Hour)
	bindings, err = compileNativeBindings(yaml.Node{}, nil, backends, pluginregSnapshot(), nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if bindings["cloud"].valid(cloud.CredentialRef, now) {
		t.Fatal("an expired cloud credential stayed valid")
	}
}

// TestCompileNativeBindings_CloudAndEnrollmentCoexist proves the two binding
// modes do not shadow each other: a model surface keeps its borrowed key while
// a cloud backend keeps its own identity.
func TestCompileNativeBindings_CloudAndEnrollmentCoexist(t *testing.T) {
	t.Parallel()
	var modelCalls, cloudCalls atomic.Int32
	modelServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		modelCalls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(modelServer.Close)
	cloudServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cloudCalls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(cloudServer.Close)

	cloud, _ := cloudFacts(cloudServer.URL)
	cloud.Allows = func(method, path string) bool { return method == http.MethodGet && path == "jobs" }
	backends := map[string]execbackend.Backend{
		"cloud": {NativeCloud: cloud},
		"model": {NativePlanProtocol: "test", NativePlanEndpoint: "/v1/models", NativePlanOrigin: modelServer.URL, NativeCredentialRoot: "TEST_KEY"},
	}
	now := time.Now()
	verify := func(yaml.Node, string, string, []string, time.Time) (NativeEnrollment, error) {
		return NativeEnrollment{
			Reference: "scope", Origin: modelServer.URL, Expires: now.Add(time.Hour),
			Allows: func(method, path string) bool { return method == http.MethodGet && path == "files" },
		}, nil
	}
	bindings, err := compileNativeBindings(yaml.Node{Kind: yaml.MappingNode}, verify, backends, enrolledSnapshot(), modelServer.Client(), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(bindings) != 2 {
		t.Fatalf("bindings = %d, want both a cloud and an enrolled binding", len(bindings))
	}
	if resp, err := bindings["model"].requester.Do(t.Context(), NativeHTTPRequest{Method: http.MethodGet, Path: "files"}); err != nil {
		t.Fatal(err)
	} else {
		_ = resp.Body.Close()
	}
	if resp, err := bindings["cloud"].requester.Do(t.Context(), NativeHTTPRequest{Method: http.MethodGet, Path: "jobs"}); err != nil {
		t.Fatal(err)
	} else {
		_ = resp.Body.Close()
	}
	if modelCalls.Load() != 1 || cloudCalls.Load() != 1 {
		t.Fatalf("model calls = %d, cloud calls = %d, want one each", modelCalls.Load(), cloudCalls.Load())
	}
}

// TestCompileNativeBindings_CloudBindingRefusesTraversal proves the compiled
// binding inherits the pinned-origin grammar: a job label cannot smuggle a
// child path or a parent segment.
func TestCompileNativeBindings_CloudBindingRefusesTraversal(t *testing.T) {
	t.Parallel()
	seen := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen++
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	cloud, _ := cloudFacts(server.URL)
	cloud.Allows = func(method, path string) bool { return method == http.MethodGet }
	backends := map[string]execbackend.Backend{"cloud": {NativeCloud: cloud}}
	bindings, err := compileNativeBindings(yaml.Node{}, nil, backends, pluginregSnapshot(), server.Client(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	requester := bindings["cloud"].requester
	// The compiled cloud binding admits the SDK's opaque-label wire form.
	if resp, err := requester.Do(t.Context(), NativeHTTPRequest{Method: http.MethodGet, Path: "jobs/arn%3Aaws%3Abedrock%3Aj%2Fid"}); err != nil {
		t.Fatalf("opaque label refused: %v", err)
	} else {
		_ = resp.Body.Close()
	}
	for _, path := range []string{"../jobs", "jobs/%2e%2e/admin", "jobs/a%2F%2e%2e", "jobs/a%00b", "jobs/a%zz"} {
		if resp, err := requester.Do(t.Context(), NativeHTTPRequest{Method: http.MethodGet, Path: path}); !errors.Is(err, httpclient.ErrBoundRequestRefused) {
			if resp != nil {
				_ = resp.Body.Close()
			}
			t.Errorf("accepted %q: %v", path, err)
		}
	}
	if seen != 1 {
		t.Fatalf("upstream saw %d requests, want only the admitted one", seen)
	}
}

// TestPlanNativeCandidate_CopiesTheBackendsCloudFacts proves the plan reports
// the backend's own region and control-plane origin, and reports empty values
// for a backend that owns no control plane.
func TestPlanNativeCandidate_CopiesTheBackendsCloudFacts(t *testing.T) {
	t.Parallel()
	bundle, _, _ := nativePlannerFixture(t)
	cloud, _ := cloudFacts("https://bedrock.eu-central-1.example.invalid")
	bundle.execution.executor.Backends["be"] = execbackend.Backend{
		NativePlanProtocol: "openai",
		NativePlanEndpoint: "/v1/chat/completions",
		Caps:               aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
		NativeCloud:        cloud,
	}
	plan, err := bundle.planNativeCandidate(t.Context(), NativePlanRequest{
		Protocol: "openai", Endpoint: "/v1/chat/completions", Selector: "friendly",
		Call: aipapi.Call{ID: "native-cloud-facts"},
	})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if plan.CloudRegion != cloud.Region || plan.ControlPlaneOrigin != cloud.Origin {
		t.Fatalf("plan cloud facts = %q/%q, want %q/%q", plan.CloudRegion, plan.ControlPlaneOrigin, cloud.Region, cloud.Origin)
	}

	bundle.execution.executor.Backends["be"] = execbackend.Backend{
		NativePlanProtocol: "openai", NativePlanEndpoint: "/v1/chat/completions",
		Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
	}
	plan, err = bundle.planNativeCandidate(t.Context(), NativePlanRequest{
		Protocol: "openai", Endpoint: "/v1/chat/completions", Selector: "friendly",
		Call: aipapi.Call{ID: "native-no-cloud-facts"},
	})
	if err != nil {
		t.Fatalf("plan without cloud: %v", err)
	}
	if plan.CloudRegion != "" || plan.ControlPlaneOrigin != "" {
		t.Fatalf("a non-cloud backend reported cloud facts: %q/%q", plan.CloudRegion, plan.ControlPlaneOrigin)
	}
}

// pluginregSnapshot is an empty credential snapshot: a cloud binding must not
// depend on one.
func pluginregSnapshot() pluginreg.HostCredentialSnapshot {
	return pluginreg.HostCredentialSnapshot{}
}

// enrolledSnapshot supplies the borrowed key the enrollment path selects by
// index, which is how a model-surface backend is bound.
func enrolledSnapshot() pluginreg.HostCredentialSnapshot {
	return pluginreg.HostCredentialSnapshot{ByRoot: map[string][]string{"TEST_KEY": {"synthetic"}}}
}
