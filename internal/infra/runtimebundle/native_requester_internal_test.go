package runtimebundle

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/infra/endpoint"
	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
)

func TestHostNativeOperation_ResolvesBindingPerOperation(t *testing.T) {
	t.Parallel()
	var sends atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sends.Add(1)
		_, _ = io.WriteString(w, r.Header.Get("Authorization"))
	}))
	t.Cleanup(upstream.Close)
	origin, err := endpoint.ParseBaseURL(upstream.URL + "/v1")
	if err != nil {
		t.Fatal(err)
	}
	m := runtimehost.NewManager(4, nil)
	host := &Host{manager: m}
	publish := func(manager *runtimehost.Manager, ref, token string, expires time.Time) *runtimehost.Generation {
		t.Helper()
		r, err := httpclient.NewBoundRequester(upstream.Client(), origin, func(req *http.Request) error {
			req.Header.Set("Authorization", token)
			return nil
		}, func(method, path string) bool { return method == http.MethodGet && path == "files" })
		if err != nil {
			t.Fatal(err)
		}
		b := newGenerationBundle(generationBundleInput{nativeBindings: map[string]nativeBinding{
			"backend": {ref: ref, expires: expires, requester: r},
		}})
		g := manager.PrepareRequestPlane("test", b)
		if err := manager.Publish(g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	expiry := time.Now().Add(time.Hour)
	old := publish(m, "scope-a", "synthetic-original", expiry)
	send := func(host *Host) (*http.Response, error) {
		return host.DoNativeOperation(t.Context(), "backend", "scope-a", NativeHTTPRequest{Method: http.MethodGet, Path: "files"})
	}
	original, err := send(host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = original.Body.Close() })
	publish(m, "scope-a", "synthetic-rotated", expiry)
	if old.Status().Refs == 0 {
		t.Fatal("replacement retired the generation before the response was closed")
	}
	check := func(resp *http.Response, want string) {
		t.Helper()
		got, err := io.ReadAll(resp.Body)
		closeErr := resp.Body.Close()
		if err != nil || closeErr != nil || string(got) != want {
			t.Fatalf("response = %q, read error = %v, close error = %v", got, err, closeErr)
		}
	}
	check(original, "synthetic-original")
	if old.Status().Refs != 0 {
		t.Fatal("closed response retained the generation")
	}
	rotated, err := send(host)
	if err != nil {
		t.Fatal(err)
	}
	check(rotated, "synthetic-rotated")
	restarted := runtimehost.NewManager(4, nil)
	restartedHost := &Host{manager: restarted}
	publish(restarted, "scope-a", "synthetic-rotated", expiry)
	afterRestart, err := send(restartedHost)
	if err != nil {
		t.Fatal(err)
	}
	check(afterRestart, "synthetic-rotated")

	for _, tc := range []struct {
		name    string
		ref     string
		expires time.Time
	}{
		{"expired", "scope-a", time.Now().Add(-time.Hour)},
		{"changed scope", "scope-b", expiry},
	} {
		publish(restarted, tc.ref, "synthetic-refused", tc.expires)
		if resp, err := send(restartedHost); resp != nil || !errors.Is(err, ErrNativeBindingGone) || sends.Load() != 3 {
			t.Fatalf("%s: error = %v, sends = %d", tc.name, err, sends.Load())
		}
	}
}

func TestNativeAdmission_PublishesOnlyAfterDurableIntent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const backend, ref = "backend", "scope-a"
		var written bool
		manager := runtimehost.NewGuardedManager(4, nativeBindingPublicationCheck(func(_ context.Context, available func(string, string) bool) error {
			if written && !available(backend, ref) {
				return ErrNativeBindingGone
			}
			return nil
		}, nil), nil)
		ctx := t.Context()
		host := &Host{manager: manager}
		bundle := newGenerationBundle(generationBundleInput{nativeBindings: map[string]nativeBinding{
			backend: {ref: ref, expires: time.Now().Add(time.Hour), requester: &httpclient.BoundRequester{}},
		}})
		original := manager.PrepareRequestPlane("original", bundle)
		if err := manager.PublishContext(ctx, original); err != nil {
			t.Fatal(err)
		}

		started, persist := make(chan struct{}), make(chan struct{})
		admitted := make(chan error, 1)
		go func() {
			admitted <- host.WithNativeAdmission(ctx, backend, ref, func() error {
				close(started)
				<-persist
				written = true
				return nil
			})
		}()
		<-started

		candidate := manager.PrepareRequestPlane("orphaning", newGenerationBundle(generationBundleInput{}))
		publication := make(chan error, 1)
		go func() { publication <- manager.PublishContext(ctx, candidate) }()
		synctest.Wait()
		select {
		case err := <-publication:
			close(persist)
			t.Fatalf("reload decided before the intent write: %v", err)
		default:
		}
		close(persist)

		if err := <-admitted; err != nil {
			t.Fatal(err)
		}
		if err := <-publication; !errors.Is(err, ErrNativeBindingGone) || manager.Active() != original {
			t.Fatalf("candidate orphaned the just-written native intent: %v", err)
		}
	})
}

func TestNativeOperationBody_RetainsUntilClose(t *testing.T) {
	t.Parallel()
	releases := 0
	body := bindNativeOperationBody(io.NopCloser(strings.NewReader("result")), func() { releases++ })
	got, err := io.ReadAll(body)
	if err != nil || string(got) != "result" || releases != 0 {
		t.Fatalf("read = %q, err = %v, releases = %d", got, err, releases)
	}
	for range 2 {
		if err := body.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if releases != 1 {
		t.Fatalf("release count = %d, want 1", releases)
	}
}

func TestNativeRequester_DoesNotExposeInjectedCredentials(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer synthetic" || r.URL.RequestURI() != "/v1/files?limit=1" {
			t.Error("upstream did not receive the bound request")
		}
		_, _ = io.WriteString(w, "response")
	}))
	t.Cleanup(upstream.Close)
	origin, err := endpoint.ParseBaseURL(upstream.URL + "/v1")
	if err != nil {
		t.Fatal(err)
	}
	req, err := httpclient.NewBoundRequester(upstream.Client(), origin, func(r *http.Request) error {
		r.Header.Set("Authorization", "Bearer synthetic")
		return nil
	}, func(method, path string) bool { return method == http.MethodGet && path == "files" }, "OpenAI-Project")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/files", "https://example.invalid/files", "../files", "files?limit=1", "files%2fother"} {
		if _, err := req.Do(t.Context(), NativeHTTPRequest{Method: http.MethodGet, Path: path}); err == nil {
			t.Errorf("accepted %q", path)
		}
	}
	if _, err := req.Do(t.Context(), NativeHTTPRequest{Method: http.MethodGet, Path: "files", Header: http.Header{"openai-project": {"other"}}}); err == nil {
		t.Error("accepted caller project")
	}
	for _, in := range []NativeHTTPRequest{
		{Method: http.MethodGet, Path: "models"},
		{Method: http.MethodPost, Path: "responses"},
		{Method: http.MethodPost, Path: "batches/batch_1"},
		{Method: http.MethodDelete, Path: "files/file-1/content"},
	} {
		if _, err := req.Do(t.Context(), in); err == nil {
			t.Errorf("accepted unsupported operation %s %s", in.Method, in.Path)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("invalid requests reached upstream")
	}
	resp, err := req.Do(t.Context(), NativeHTTPRequest{Method: http.MethodGet, Path: "files", Query: map[string][]string{"limit": {"1"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.Request != nil || calls.Load() != 1 {
		t.Fatal("requester exposed upstream request or sent more than once")
	}
}
