package openresponses_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openresponses"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Task 17.3: Full E2E conformance test suite for Lane 3
// (OpenResponses HTTP create frontend -> OpenResponses-compatible backend).
// Requirements covered: 17, 18.

const testDefaultRouteSelector = "test-backend:default-model"

type lane3CreateExecutor struct {
	mu                sync.Mutex
	wallClock         func() time.Time
	canonicalExecFunc func(context.Context, *aipapi.Call) (aipapi.EventStream, error)
}

func newLane3TestHandler(t *testing.T, exec *lane3CreateExecutor) *openresponses.Handler {
	t.Helper()
	return openresponses.NewHandler(openresponses.HandlerConfig{Executor: exec, DefaultRouteSelector: testDefaultRouteSelector, RoutePrefixes: []string{"test-backend", "route-prefix"}, AllowUnauthenticated: true})
}

func (e *lane3CreateExecutor) Execute(ctx context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	e.mu.Lock()
	fn := e.canonicalExecFunc
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, call)
	}
	return aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "canonical fallback response"},
		{Kind: aipapi.EventResponseFinished},
	}), nil
}

func (*lane3CreateExecutor) CancelALeg(context.Context, aipapi.ALegCancelRequest) error { return nil }

func (e *lane3CreateExecutor) WallClock() func() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.wallClock
}

func buildLane3CreateBody(model, input string, stream bool) []byte {
	m := map[string]any{
		"model":  model,
		"input":  input,
		"store":  false,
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
		exec := &lane3CreateExecutor{
			canonicalExecFunc: func(_ context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
				selector = call.Route.Selector
				return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "reply"}, {Kind: aipapi.EventResponseFinished}}), nil
			},
		}
		h := newLane3TestHandler(t, exec)

		payload := buildLane3CreateBody("route-prefix:body-model", "test message", true)
		req := httptest.NewRequest(http.MethodPost, "/openresponses/v1/responses", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(routeselect.HeaderRouteSelector, "test-backend:header-model")
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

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
		exec := &lane3CreateExecutor{
			canonicalExecFunc: func(_ context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
				selector = call.Route.Selector
				return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "reply"}, {Kind: aipapi.EventResponseFinished}}), nil
			},
		}
		h := newLane3TestHandler(t, exec)

		payload := buildLane3CreateBody("route-prefix:body-model", "test message", true)
		req := httptest.NewRequest(http.MethodPost, "/openresponses/v1/responses", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected HTTP 200, got %d: %s", rec.Code, rec.Body.String())
		}
		if selector != "route-prefix:body-model" {
			t.Fatalf("expected RouteSelector %q from body model, got %q", "route-prefix:body-model", selector)
		}
	})

	t.Run("UnprefixedBodyModelFallsBackToDefaultSelector", func(t *testing.T) {
		t.Parallel()
		var selector string
		exec := &lane3CreateExecutor{
			canonicalExecFunc: func(_ context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
				selector = call.Route.Selector
				return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "reply"}, {Kind: aipapi.EventResponseFinished}}), nil
			},
		}
		h := newLane3TestHandler(t, exec)

		payload := buildLane3CreateBody("unprefixed-model", "test message", true)
		req := httptest.NewRequest(http.MethodPost, "/openresponses/v1/responses", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected HTTP 200, got %d: %s", rec.Code, rec.Body.String())
		}
		if selector != testDefaultRouteSelector {
			t.Fatalf("expected fallback to default RouteSelector %q, got %q", testDefaultRouteSelector, selector)
		}
	})

	t.Run("PrefixedBodyModelUsedDirectly", func(t *testing.T) {
		t.Parallel()
		var selector string
		exec := &lane3CreateExecutor{
			canonicalExecFunc: func(_ context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
				selector = call.Route.Selector
				return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "reply"}, {Kind: aipapi.EventResponseFinished}}), nil
			},
		}
		h := newLane3TestHandler(t, exec)

		payload := buildLane3CreateBody("test-backend:my-model", "test message", true)
		req := httptest.NewRequest(http.MethodPost, "/openresponses/v1/responses", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected HTTP 200, got %d: %s", rec.Code, rec.Body.String())
		}
		if selector != "test-backend:my-model" {
			t.Fatalf("expected RouteSelector %q from prefixed body model, got %q", "test-backend:my-model", selector)
		}
	})
}
