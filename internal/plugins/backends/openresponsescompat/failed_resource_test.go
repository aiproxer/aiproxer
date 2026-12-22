package openresponsescompat

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Claim: a non-streaming failed response resource with no output items is a
// recoverable pre-output failure (so core can fail over) whose provider
// usage evidence stays drainable for failover accounting, and no canonical
// event is emitted for the failed attempt.
func TestOpenCreate_FailedResourceWithoutOutputIsRecoverableAndRetainsUsage(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp-fail","object":"response","created_at":1700000000,`+
			`"status":"failed","model":"model-x","output":[],`+
			`"error":{"code":"server_error","message":"primary failed after dispatch"},`+
			`"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`)
	}))
	t.Cleanup(srv.Close)

	be := NewBackend(rotationBackend(t, srv, "test-key"))
	stream, err := be.Open(context.Background(), itemAuthorityCreateCall(), rotationCandidate())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = stream.Close() }()

	ev, err := stream.Recv(context.Background())
	if !errors.Is(err, aipapi.ErrRecoverablePreOutput) {
		t.Fatalf("Recv event=%+v err=%v, want recoverable pre-output error with no emitted event", ev, err)
	}

	providerStream, ok := stream.(*providerEventStream)
	if !ok {
		t.Fatalf("stream is %T, want *providerEventStream", stream)
	}
	providerStream.BindEconomicEvidence(coremetering.ObservationIdentity{
		StoreID: "store", RequestID: "request", CallID: "call", BillingCallID: "billing",
		ALegID: "a-leg", BLegID: "b-leg", AttemptID: "attempt",
	})
	observations := providerStream.DrainEconomicObservations()
	if len(observations) == 0 {
		t.Fatal("failed leg provider usage evidence must be retained for failover accounting")
	}
}

// Claim: a non-streaming failed response resource that carries output items
// is NOT converted into a pre-output failure: the output events and the
// terminal error event are preserved on the canonical stream, so core never
// transparently retries after committed output.
func TestOpenCreate_FailedResourceWithOutputPreservesEvents(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp-fail-output","object":"response","created_at":1700000000,`+
			`"status":"failed","model":"model-x",`+
			`"output":[{"type":"message","id":"msg_1","status":"completed","role":"assistant",`+
			`"content":[{"type":"output_text","text":"partial answer"}]}],`+
			`"error":{"code":"server_error","message":"failed after output"},`+
			`"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`)
	}))
	t.Cleanup(srv.Close)

	be := NewBackend(rotationBackend(t, srv, "test-key"))
	stream, err := be.Open(context.Background(), itemAuthorityCreateCall(), rotationCandidate())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	events := drainManagedEvents(t, stream)
	if !hasTextDelta(events, "partial answer") {
		t.Fatalf("committed output must be preserved after a failed resource, got %+v", events)
	}
	last := events[len(events)-1]
	if last.Kind != aipapi.EventError {
		t.Fatalf("last event = %s, want terminal error event after output", last.Kind)
	}
}
