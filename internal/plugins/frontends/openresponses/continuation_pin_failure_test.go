package openresponses_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

// TestContinuationSurface_PinnedProviderFailureIsNotMissingParentWireShape
// proves a transient failure of the pinned backend on a provider-bound
// continuation is not reported as previous_response_not_found: the backend was
// attempted, and the pin-rejected fallback must not mask that failure.
func TestContinuationSurface_PinnedProviderFailureIsNotMissingParentWireShape(t *testing.T) {
	probe := newContinuationSurfaceProbe(false)
	ex := probe.executor(t)
	var opensB atomic.Int32
	ex.Backends["provider-a"] = execbackend.Backend{
		Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOrderedItems, aipapi.CapabilityReasoningReplay),
		Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			return nil, aipapi.RecoverablePreOutputError(errors.New("provider-a temporarily unavailable"))
		},
	}
	ex.Backends["provider-b"] = execbackend.Backend{
		Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOrderedItems, aipapi.CapabilityReasoningReplay),
		Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			opensB.Add(1)
			return aipapi.NewFixedEventStream([]aipapi.Event{
				{Kind: aipapi.EventResponseStarted},
				{Kind: aipapi.EventMessageStarted},
				{Kind: aipapi.EventTextDelta, Delta: "answer"},
				{Kind: aipapi.EventResponseFinished},
			}), nil
		},
	}
	store := aipcont.NewMemoryStore()
	handler := newSurfaceHandler(ex, store)
	owner := aipcont.Scope{TenantID: "tenant-1", PrincipalID: "principal-1"}
	parentID := seedSurfaceParent(t, store, owner, aipcont.Lineage{
		ProfileID: "openresponses", Model: "provider-a:m", RouteSelector: "provider-a:m",
		ProviderBound: true, ProviderID: "provider-a", CandidateKey: "provider-a:m",
	}, []aipcont.NativeRequirement{{BackendID: "provider-a", Model: "m", Kind: "reasoning"}})

	rec := serveContinuationRequest(t, handler, `{"model":"provider-a:m|provider-b:m","previous_response_id":"`+parentID.String()+`","input":"next"}`)
	if rec.Code == http.StatusBadRequest || strings.Contains(rec.Body.String(), "previous_response_not_found") {
		t.Fatalf("pinned provider failure was reported as missing parent: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Code < http.StatusInternalServerError {
		t.Fatalf("pinned provider failure status=%d body=%s, want 5xx", rec.Code, rec.Body.String())
	}
	if opensB.Load() != 0 {
		t.Fatalf("provider-b opens = %d, want 0 (pin-rejected fallback)", opensB.Load())
	}
}
