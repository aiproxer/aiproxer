package httpclient

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/endpoint"
)

func TestNativeBoundClient_PinnedLoopbackOriginSingleAttempt(t *testing.T) {
	t.Parallel()

	var requests, authCalls atomic.Int64
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if got := r.Header.Get("Authorization"); got != "Bearer synthetic" {
			t.Errorf("upstream Authorization = %q, want synthetic value", got)
		}
		if got := r.Host; got != strings.TrimPrefix(server.URL, "http://") {
			t.Errorf("upstream Host = %q, want %q", got, strings.TrimPrefix(server.URL, "http://"))
		}
		if got := r.URL.Path; got != "/v1/files" {
			t.Errorf("upstream path = %q, want /v1/files", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	origin, err := endpoint.ParseBaseURL(server.URL + "/v1")
	if err != nil {
		t.Fatalf("ParseBaseURL: %v", err)
	}
	client, baseURL, err := NewBoundClient(server.Client(), origin, func(r *http.Request) error {
		authCalls.Add(1)
		r.Header.Set("Authorization", "Bearer synthetic")
		return nil
	})
	if err != nil {
		t.Fatalf("NewBoundClient: %v", err)
	}
	if want := server.URL + "/v1"; baseURL.String() != want {
		t.Fatalf("returned URL = %q, want %q", baseURL.String(), want)
	}

	req, err := http.NewRequest(http.MethodPost, baseURL.String()+"/files", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("loopback fixture requests = %d, want 1", got)
	}
	if got := authCalls.Load(); got != 1 {
		t.Fatalf("auth injections = %d, want 1", got)
	}
}

func TestNativeBoundClient_JoinsRelativePathToPinnedOrigin(t *testing.T) {
	t.Parallel()

	var requests atomic.Int64
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if got := r.Host; got != strings.TrimPrefix(server.URL, "http://") {
			t.Errorf("upstream Host = %q, want pinned loopback host", got)
		}
		if got := r.URL.Path; got != "/v1/files" {
			t.Errorf("upstream path = %q, want /v1/files", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	origin, err := endpoint.ParseBaseURL(server.URL + "/v1")
	if err != nil {
		t.Fatalf("ParseBaseURL: %v", err)
	}
	client, _, err := NewBoundClient(server.Client(), origin, func(*http.Request) error {
		return nil
	})
	if err != nil {
		t.Fatalf("NewBoundClient: %v", err)
	}
	req := &http.Request{
		Method: http.MethodGet,
		URL:    &url.URL{Path: "/v1/files"},
		Header: make(http.Header),
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if got := requests.Load(); got != 1 {
		t.Fatalf("loopback fixture requests = %d, want 1", got)
	}
	if req.URL.Scheme != "" || req.URL.Host != "" {
		t.Fatalf("caller URL was mutated: %+v", req.URL)
	}
}

func TestNativeBoundClient_RefusesDestinationAndHostChangesBeforeAuth(t *testing.T) {
	t.Parallel()

	var requests, authCalls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	origin, err := endpoint.ParseBaseURL(server.URL + "/v1")
	if err != nil {
		t.Fatalf("ParseBaseURL: %v", err)
	}
	client, _, err := NewBoundClient(server.Client(), origin, func(*http.Request) error {
		authCalls.Add(1)
		return nil
	}, "OpenAI-Project", "OpenAI-Organization")
	if err != nil {
		t.Fatalf("NewBoundClient: %v", err)
	}

	host := strings.TrimPrefix(server.URL, "http://")
	port := strings.TrimPrefix(host, "127.0.0.1:")
	alternatePort, err := strconv.Atoi(port)
	if err != nil {
		t.Fatalf("parse loopback port %q: %v", port, err)
	}
	alternatePort++

	cases := []struct {
		name string
		req  func(*testing.T) *http.Request
	}{
		{"alternate_scheme", func(t *testing.T) *http.Request {
			return rawNativeRequest(t, &url.URL{Scheme: "https", Host: host, Path: "/v1/files"})
		}},
		{"alternate_host", func(t *testing.T) *http.Request {
			return getNativeRequest(t, "http://127.0.0.2:"+port+"/v1/files")
		}},
		{"alternate_port", func(t *testing.T) *http.Request {
			return getNativeRequest(t, "http://127.0.0.1:"+strconv.Itoa(alternatePort)+"/v1/files")
		}},
		{"userinfo", func(t *testing.T) *http.Request {
			return getNativeRequest(t, "http://user:pass@"+host+"/v1/files")
		}},
		{"userinfo_in_host", func(t *testing.T) *http.Request {
			return rawNativeRequest(t, &url.URL{Scheme: "http", Host: "user@" + host, Path: "/v1/files"})
		}},
		{"fragment", func(t *testing.T) *http.Request {
			return getNativeRequest(t, server.URL+"/v1/files#other")
		}},
		{"scheme_without_host", func(t *testing.T) *http.Request {
			return rawNativeRequest(t, &url.URL{Scheme: "http", Path: "/v1/files"})
		}},
		{"host_without_scheme", func(t *testing.T) *http.Request {
			return rawNativeRequest(t, &url.URL{Host: host, Path: "/v1/files"})
		}},
		{"scheme_relative", func(t *testing.T) *http.Request {
			return getNativeRequest(t, "//"+host+"/v1/files")
		}},
		{"opaque", func(t *testing.T) *http.Request {
			return rawNativeRequest(t, &url.URL{Scheme: "http", Opaque: host + "/v1/files"})
		}},
		{"traversal", func(t *testing.T) *http.Request {
			return getNativeRequest(t, server.URL+"/v1/../admin")
		}},
		{"encoded_traversal", func(t *testing.T) *http.Request {
			return getNativeRequest(t, server.URL+"/v1/%2e%2e/admin")
		}},
		{"escaped_separator", func(t *testing.T) *http.Request {
			return getNativeRequest(t, server.URL+"/v1/files%2Fadmin")
		}},
		{"outside_prefix", func(t *testing.T) *http.Request {
			return getNativeRequest(t, server.URL+"/admin")
		}},
		{"caller_authorization", func(t *testing.T) *http.Request {
			r := getNativeRequest(t, server.URL+"/v1/files")
			r.Header.Set("Authorization", "Bearer caller")
			return r
		}},
		{"caller_proxy_authorization", func(t *testing.T) *http.Request {
			r := getNativeRequest(t, server.URL+"/v1/files")
			r.Header.Set("Proxy-Authorization", "Basic caller")
			return r
		}},
		{"caller_cookie", func(t *testing.T) *http.Request {
			r := getNativeRequest(t, server.URL+"/v1/files")
			r.Header.Set("Cookie", "session=caller")
			return r
		}},
		{"caller_project", func(t *testing.T) *http.Request {
			r := getNativeRequest(t, server.URL+"/v1/files")
			r.Header["openai-project"] = []string{"other"}
			return r
		}},
		{"caller_organization", func(t *testing.T) *http.Request {
			r := getNativeRequest(t, server.URL+"/v1/files")
			r.Header.Set("OpenAI-Organization", "other")
			return r
		}},
		{"caller_replay_marker", func(t *testing.T) *http.Request {
			r := getNativeRequest(t, server.URL+"/v1/batches")
			r.Method = http.MethodPost
			r.Header["Idempotency-Key"] = nil
			return r
		}},
		{"changed_host_field", func(t *testing.T) *http.Request {
			r := getNativeRequest(t, server.URL+"/v1/files")
			r.Host = "evil.example"
			return r
		}},
		{"changed_host_header", func(t *testing.T) *http.Request {
			r := getNativeRequest(t, server.URL+"/v1/files")
			r.Header.Set("Host", "evil.example")
			return r
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.Transport.RoundTrip(tc.req(t))
			if !errors.Is(err, ErrBoundRequestRefused) {
				t.Fatalf("error = %v, want ErrBoundRequestRefused", err)
			}
		})
	}
	if got := authCalls.Load(); got != 0 {
		t.Fatalf("auth injections = %d, want zero before destination validation", got)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("loopback fixture requests = %d, want zero", got)
	}
}

func TestNativeBoundClient_RefusesAllRedirectsEvenWhenCallerReenablesFollowing(t *testing.T) {
	t.Parallel()

	originFor := func(server *httptest.Server) endpoint.Descriptor {
		t.Helper()
		origin, err := endpoint.ParseBaseURL(server.URL + "/v1")
		if err != nil {
			t.Fatalf("ParseBaseURL: %v", err)
		}
		return origin
	}

	for _, tc := range []struct {
		name            string
		reenableFollows bool
	}{
		{name: "constructor_policy"},
		{name: "caller_reenabled_check_redirect", reenableFollows: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests, authCalls atomic.Int64
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Path == "/v1/files" {
					w.Header().Set("Location", server.URL+"/v1/files/again")
					w.WriteHeader(http.StatusFound)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(server.Close)

			client, _, err := NewBoundClient(server.Client(), originFor(server), func(*http.Request) error {
				authCalls.Add(1)
				return nil
			})
			if err != nil {
				t.Fatalf("NewBoundClient: %v", err)
			}
			if tc.reenableFollows {
				client.CheckRedirect = func(*http.Request, []*http.Request) error { return nil }
			}
			req, err := http.NewRequest(http.MethodPost, server.URL+"/v1/files", strings.NewReader("{}"))
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			_, err = client.Do(req)
			if !errors.Is(err, ErrBoundRedirectRefused) {
				t.Fatalf("error = %v, want ErrBoundRedirectRefused", err)
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("loopback fixture requests = %d, want 1: redirect was replayed", got)
			}
			if got := authCalls.Load(); got != 1 {
				t.Fatalf("auth injections = %d, want 1", got)
			}
		})
	}
}

func TestNativeBoundClient_NonIdempotentWorkHasNoHiddenReplayBody(t *testing.T) {
	t.Parallel()

	origin, err := endpoint.ParseBaseURL("http://example.invalid/v1")
	if err != nil {
		t.Fatalf("ParseBaseURL: %v", err)
	}
	var innerCalls atomic.Int64
	var replayable atomic.Bool
	var seen *http.Request
	inner := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		innerCalls.Add(1)
		replayable.Store(r.GetBody != nil)
		seen = r
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("ok")),
			Request:    r,
		}, nil
	})
	client, _, err := NewBoundClient(&http.Client{Transport: inner}, origin, func(*http.Request) error {
		return nil
	})
	if err != nil {
		t.Fatalf("NewBoundClient: %v", err)
	}

	body := "payload"
	req, err := http.NewRequest(http.MethodPost, "http://example.invalid/v1/files", strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil }
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })

	if got := innerCalls.Load(); got != 1 {
		t.Fatalf("inner RoundTrip calls = %d, want 1", got)
	}
	if replayable.Load() {
		t.Fatal("inner transport received a replayable non-idempotent request")
	}
	if seen == nil || seen == req {
		t.Fatal("inner transport did not receive a validated clone")
	}
	if req.GetBody == nil {
		t.Fatal("caller request GetBody was mutated")
	}
	if got := req.Header.Get("Authorization"); got != "" {
		t.Fatalf("caller Authorization = %q, want empty", got)
	}
}

func TestNativeBoundClient_FailedNonIdempotentSendMakesOneAttempt(t *testing.T) {
	t.Parallel()

	var requests, authCalls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	origin, err := endpoint.ParseBaseURL(server.URL + "/v1")
	if err != nil {
		t.Fatalf("ParseBaseURL: %v", err)
	}
	client, _, err := NewBoundClient(server.Client(), origin, func(*http.Request) error {
		authCalls.Add(1)
		return nil
	})
	if err != nil {
		t.Fatalf("NewBoundClient: %v", err)
	}

	body := "payload"
	req, err := http.NewRequest(http.MethodPost, server.URL+"/v1/files", strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil }
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("loopback fixture requests = %d, want 1", got)
	}
	if got := authCalls.Load(); got != 1 {
		t.Fatalf("auth injections = %d, want 1", got)
	}
}

func TestNativeBoundClient_RequiresInjectedBinding(t *testing.T) {
	t.Parallel()

	origin, err := endpoint.ParseBaseURL("http://example.invalid/v1")
	if err != nil {
		t.Fatalf("ParseBaseURL: %v", err)
	}
	client, baseURL, err := NewBoundClient(&http.Client{}, origin, nil)
	if !errors.Is(err, ErrBoundBindingUnproven) {
		t.Fatalf("error = %v, want ErrBoundBindingUnproven", err)
	}
	if client != nil || baseURL != nil {
		t.Fatalf("client = %v, baseURL = %v, want nil on unproven binding", client, baseURL)
	}
}

func getNativeRequest(t *testing.T, rawURL string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatalf("NewRequest(%q): %v", rawURL, err)
	}
	return req
}

func rawNativeRequest(t *testing.T, u *url.URL) *http.Request {
	t.Helper()
	return &http.Request{Method: http.MethodGet, URL: u, Header: make(http.Header)}
}

type trackedBoundBody struct {
	io.Reader
	closes int
}

func (b *trackedBoundBody) Close() error {
	b.closes++
	return nil
}

func TestNativeBoundTransport_RequestBodyOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, destination                  string
		addHeader, failInjection, delegate bool
	}{
		{name: "destination refused", destination: "https://other.test/v1/files"},
		{name: "header refused", addHeader: true},
		{name: "injection refused", failInjection: true},
		{name: "delegated", delegate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const base = "https://provider.test/v1/files"
			dest := tc.destination
			if dest == "" {
				dest = base
			}
			body := &trackedBoundBody{Reader: strings.NewReader("upload")}
			req := httptest.NewRequest(http.MethodPost, dest, body)
			if tc.addHeader {
				req.Header.Set("Authorization", "caller credential")
			}
			delegated := false
			tr := &nativeBoundTransport{
				origin: nativeBoundOrigin{scheme: "https", authority: "provider.test", prefix: "/v1"},
				inject: func(*http.Request) error {
					if tc.failInjection {
						return ErrBoundBindingUnproven
					}
					return nil
				},
				inner: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					delegated = true
					if body.closes != 0 || req.Body != body {
						t.Fatal("delegation did not transfer the open request body")
					}
					_ = req.Body.Close()
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				}),
			}
			resp, err := tr.RoundTrip(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if delegated != tc.delegate || (err == nil) != tc.delegate || body.closes != 1 {
				t.Fatalf("delegated=%t err=%v body closures=%d; want delegated=%t and one closure", delegated, err, body.closes, tc.delegate)
			}
		})
	}
}

// TestBoundRequester_OpaqueLabelCarriesTheSDKJobArnWireForm proves the guard
// admits the exact request line the official AWS SDK produces for a job ARN
// (slashes percent-encoded inside one label) while a default binding still
// refuses every escape, and neither form can traverse out of the origin.
func TestBoundRequester_OpaqueLabelCarriesTheSDKJobArnWireForm(t *testing.T) {
	t.Parallel()

	const arn = "arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/AbCdEfGhIjKl"
	// These bytes are what the official AWS SDK sends, captured from a real
	// client call: the ARN travels as one label with both its colons and its
	// slashes percent-encoded, so it never splits into path segments.
	escapedARN := "arn%3Aaws%3Abedrock%3Aus-east-1%3A123456789012%3Amodel-invocation-job%2FAbCdEfGhIjKl"
	var gotPath, gotRawQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotRawQuery = r.URL.EscapedPath(), r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	origin, err := endpoint.ParseBaseURL(server.URL + "/model-invocation-jobs")
	if err != nil {
		t.Fatalf("ParseBaseURL: %v", err)
	}
	newRequester := func(opaque bool) *BoundRequester {
		t.Helper()
		constructor := NewBoundRequester
		if opaque {
			constructor = NewOpaqueBoundRequester
		}
		r, err := constructor(server.Client(), origin, func(*http.Request) error { return nil },
			func(method, path string) bool { return method == http.MethodGet }, "X-Amzn-Trace-Id")
		if err != nil {
			t.Fatalf("NewBoundRequester: %v", err)
		}
		return r
	}

	path := "job/" + escapedARN
	resp, err := newRequester(true).Do(t.Context(), BoundRequest{Method: http.MethodGet, Path: path})
	if err != nil {
		t.Fatalf("opaque label refused: %v", err)
	}
	_ = resp.Body.Close()
	if want := "/model-invocation-jobs/" + path; gotPath != want {
		t.Fatalf("upstream path = %q, want %q", gotPath, want)
	}

	if _, err := newRequester(false).Do(t.Context(), BoundRequest{Method: http.MethodGet, Path: path}); !errors.Is(err, ErrBoundRequestRefused) {
		t.Fatalf("default binding accepted an escaped label: %v", err)
	}

	for _, bad := range []string{
		"job/%2e%2e/admin",
		"job/" + escapedARN + "%2f%2e%2e",
		"job/a%00b",
		"job/a%zz",
		"job/a%2",
		"job/" + escapedARN + "/..%2fadmin",
	} {
		if _, err := newRequester(true).Do(t.Context(), BoundRequest{Method: http.MethodGet, Path: bad}); !errors.Is(err, ErrBoundRequestRefused) {
			t.Errorf("accepted %q", bad)
		}
	}
	if gotRawQuery != "" {
		t.Fatalf("query leaked into a bodiless read: %q", gotRawQuery)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
