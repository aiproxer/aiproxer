package openairesponses_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	front "github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/traffic"
)

type captureTrafficObs struct {
	mu   sync.Mutex
	last traffic.Observation
}

func (c *captureTrafficObs) OnObservation(_ context.Context, ev traffic.Observation) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last = ev
	return nil
}

func TestHandler_LegCTP_traceMatchesAssignedCallID(t *testing.T) {
	t.Parallel()
	body := readGolden(t, "create_text_nonstream.json")
	capture := &captureTrafficObs{}
	var opened sync.Map
	ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), "ok", &opened)
	h := &front.Handler{
		Exec:                 ex,
		DefaultRouteSelector: "stub:gpt-4o-mini",
		TrafficPorts:         traffic.PortBundle{Obs: capture},
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rr.Code, rr.Body.String())
	}

	capture.mu.Lock()
	got := capture.last
	capture.mu.Unlock()
	last, ok := opened.Load("last")
	if !ok {
		t.Fatal("backend did not open")
	}
	call, ok := last.(aipapi.Call)
	if !ok {
		t.Fatalf("unexpected backend call type %T", last)
	}
	wantTrace := call.ID
	if wantTrace == "" || got.TraceID != wantTrace {
		t.Fatalf("CTP TraceID: got %q want %q", got.TraceID, wantTrace)
	}
	if got.Leg != traffic.LegCTP {
		t.Fatalf("leg: got %q want client_to_proxy", got.Leg)
	}
}
