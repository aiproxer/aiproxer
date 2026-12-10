package openailegacy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Task 16.3: Full E2E conformance test suite for Lane 2
// (OpenAI Chat Completions frontend -> OpenAI-compatible Chat backend).
// Requirements covered: 17, 18, 21.

const testDefaultRouteSelector = "test-backend:gpt-4o"

type lane2CreateExecutor struct {
	mu                sync.Mutex
	wallClock         func() time.Time
	canonicalExecFunc func(context.Context, *aipapi.Call) (aipapi.EventStream, error)
}

func newLane2TestSpec(t *testing.T, exec *lane2CreateExecutor) *frontendpipe.Spec[openailegacy.EncodeOptions] {
	t.Helper()
	h := &openailegacy.Handler{Exec: exec, DefaultRouteSelector: testDefaultRouteSelector, RoutePrefixes: routeselect.NewPrefixSet([]string{"test-backend", "route-prefix"})}
	return h.Spec()
}

func (e *lane2CreateExecutor) Execute(ctx context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	e.mu.Lock()
	fn := e.canonicalExecFunc
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, call)
	}
	return aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "canonical fallback response"},
		{Kind: aipapi.EventResponseFinished},
	}), nil
}

func (*lane2CreateExecutor) CancelALeg(context.Context, aipapi.ALegCancelRequest) error { return nil }

func (e *lane2CreateExecutor) WallClock() func() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.wallClock
}

func buildLane2CreateBody(model, content string, stream bool) []byte {
	m := map[string]any{
		"model": model,
		"messages": []any{
			map[string]any{
				"role":    "user",
				"content": content,
			},
		},
		"stream": stream,
	}
	b, _ := json.Marshal(m)
	return b
}

func TestCreateE2E_SelectorPrecedence(t *testing.T) {
	t.Parallel()

	t.Run("HeaderSelectorOverridesBodyModel", func(t *testing.T) {
		t.Parallel()
		var selector string
		exec := &lane2CreateExecutor{
			canonicalExecFunc: func(_ context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
				selector = call.Route.Selector
				return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventTextDelta, Delta: "reply"}, {Kind: aipapi.EventResponseFinished}}), nil
			},
		}
		spec := newLane2TestSpec(t, exec)

		payload := buildLane2CreateBody("route-prefix:body-model", "test message", true)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(routeselect.HeaderRouteSelector, "test-backend:header-model")
		rec := httptest.NewRecorder()

		frontendpipe.ServeHTTP(spec, rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected HTTP 200, got %d: %s", rec.Code, rec.Body.String())
		}
		if selector != "test-backend:header-model" {
			t.Fatalf("expected RouteSelector %q from header, got %q", "test-backend:header-model", selector)
		}
	})

	t.Run("BodyModelOverridesDefaultSelector", func(t *testing.T) {
		t.Parallel()
		var selector string
		exec := &lane2CreateExecutor{
			canonicalExecFunc: func(_ context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
				selector = call.Route.Selector
				return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventTextDelta, Delta: "reply"}, {Kind: aipapi.EventResponseFinished}}), nil
			},
		}
		spec := newLane2TestSpec(t, exec)

		payload := buildLane2CreateBody("route-prefix:body-model", "test message", true)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		frontendpipe.ServeHTTP(spec, rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected HTTP 200, got %d: %s", rec.Code, rec.Body.String())
		}
		if selector != "route-prefix:body-model" {
			t.Fatalf("expected RouteSelector %q from body model, got %q", "route-prefix:body-model", selector)
		}
	})

	t.Run("DefaultSelectorUsedWhenNoHeaderOrBodyMatch", func(t *testing.T) {
		t.Parallel()
		var selector string
		exec := &lane2CreateExecutor{
			canonicalExecFunc: func(_ context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
				selector = call.Route.Selector
				return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventTextDelta, Delta: "reply"}, {Kind: aipapi.EventResponseFinished}}), nil
			},
		}
		spec := newLane2TestSpec(t, exec)

		payload := buildLane2CreateBody("unknown-model", "test message", true)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		frontendpipe.ServeHTTP(spec, rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected HTTP 200, got %d: %s", rec.Code, rec.Body.String())
		}
		if selector != testDefaultRouteSelector {
			t.Fatalf("expected default RouteSelector %q, got %q", testDefaultRouteSelector, selector)
		}
	})
}
