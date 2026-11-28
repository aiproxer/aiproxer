package anthropic

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

type cacheControlHybridExecutor struct {
	called bool
	call   *aipapi.Call
}

func (e *cacheControlHybridExecutor) Execute(_ context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	e.called = true
	e.call = call
	return aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "ok"},
		{Kind: aipapi.EventResponseFinished},
	}), nil
}

func (e *cacheControlHybridExecutor) CancelALeg(context.Context, aipapi.ALegCancelRequest) error {
	return nil
}
func (e *cacheControlHybridExecutor) WallClock() func() time.Time { return nil }

func cacheControlHybridRequest(body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1234"
	r.Host = "127.0.0.1:8080"
	r.Header.Set("User-Agent", "claude-cli/2.1.310")
	r.Header.Set("x-app", "cli")
	r.Header.Set("x-claude-code-agent-id", "worker")
	r.Header.Set("Authorization", "Bearer synthetic")
	return r
}

func TestHybridExternal_AppliesConfiguredCacheControlPolicy(t *testing.T) {
	const body = `{"model":"aiproxer-reviewer","max_tokens":64,"cache_control":{"type":"ephemeral","ttl":"1h"},"messages":[{"role":"user","content":[{"type":"text","text":"ping","cache_control":{"type":"ephemeral","ttl":"1h"}},{"type":"tool_result","tool_use_id":"call-1","content":[{"type":"text","text":"result","cache_control":{"type":"ephemeral"}}]}]}]}`
	for _, tc := range []struct {
		policy    string
		wantCode  int
		wantCalls bool
	}{
		{policy: "serve", wantCode: http.StatusOK, wantCalls: true},
		{policy: "reject", wantCode: http.StatusBadRequest, wantCalls: false},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			exec := &cacheControlHybridExecutor{}
			external := &Handler{
				Exec:                 exec,
				DefaultRouteSelector: "external:model",
				Config:               Config{CacheControlPolicy: tc.policy},
				hybridExternal:       true,
			}
			h := newHybridHandler(nil, hybridConfig{Enabled: true, ExternalModels: []hybridModel{{Model: "aiproxer-reviewer", Route: "external:model"}}}, aipsdk.FrontendMountOptions{})
			h.external = external
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, cacheControlHybridRequest(body))
			if rr.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d: %s", rr.Code, tc.wantCode, rr.Body.String())
			}
			if exec.called != tc.wantCalls {
				t.Fatalf("executor called = %v, want %v", exec.called, tc.wantCalls)
			}
			if tc.wantCalls {
				ttl, ok, err := exec.call.AutomaticCacheControl()
				if err != nil || !ok || ttl != aipapi.AutomaticCacheTTL1h {
					t.Fatalf("hybrid external directive = (%q,%v,%v), want one hour", ttl, ok, err)
				}
				if _, present, err := exec.call.OrderedCacheBreakpoints(); err != nil || !present {
					t.Fatalf("hybrid external block breakpoint = (%v,%v)", present, err)
				}
			}
		})
	}
}

func TestHybridNative_ForwardsCacheControlBytesUnchanged(t *testing.T) {
	const body = ` {"model":"claude-sonnet-4-6","max_tokens":64,"cache_control":{"type":"ephemeral","ttl":"1h"},"messages":[{"role":"user","content":[{"type":"text","text":"ping","cache_control":{"type":"ephemeral"}}]}]} `
	h := newHybridHandler(nil, hybridConfig{Enabled: true}, aipsdk.FrontendMountOptions{})
	h.native.Transport = hybridRoundTrip(func(r *http.Request) (*http.Response, error) {
		got, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != body {
			t.Errorf("native bytes changed: got %q want %q", got, body)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"type":"message"}`)),
		}, nil
	})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, cacheControlHybridRequest(body))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rr.Code, rr.Body.String())
	}
}
