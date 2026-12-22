package openresponses_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openresponses"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

type continuationSurfaceProbe struct {
	mu     sync.Mutex
	opens  map[string]int
	events map[string][]aipapi.Event
}

func newContinuationSurfaceProbe(providerBound bool) *continuationSurfaceProbe {
	plain := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "answer"},
		{Kind: aipapi.EventResponseFinished},
	}
	bound := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "think"},
		{Kind: aipapi.EventTextDelta, Delta: "answer"},
		{Kind: aipapi.EventResponseFinished},
	}
	events := plain
	if providerBound {
		events = bound
	}
	return &continuationSurfaceProbe{
		opens: map[string]int{},
		events: map[string][]aipapi.Event{
			"provider-a": events,
			"provider-b": plain,
		},
	}
}

func (p *continuationSurfaceProbe) executor(t *testing.T) *runtime.Executor {
	t.Helper()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ex := runtime.TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(1)
	ex.Backends = map[string]execbackend.Backend{}
	for _, id := range []string{"provider-a", "provider-b"} {
		id := id
		ex.Backends[id] = execbackend.Backend{
			Caps: aipapi.NewBackendCaps(
				aipapi.CapabilityStreaming,
				aipapi.CapabilityOrderedItems,
				aipapi.CapabilityReasoningReplay,
			),
			ReplaySupport: aipapi.ReasoningReplaySupport{
				Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenResponsesItemV1},
			},
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				p.mu.Lock()
				p.opens[id]++
				events := append([]aipapi.Event(nil), p.events[id]...)
				p.mu.Unlock()
				return aipapi.NewFixedEventStream(events), nil
			},
		}
	}
	testkit.WireConformanceExecutorSecureSession(t, ex)
	return ex
}

func (p *continuationSurfaceProbe) openCount(id string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opens[id]
}

func newSurfaceHandler(ex *runtime.Executor, store aipcont.Store) *openresponses.Handler {
	return openresponses.NewHandler(openresponses.HandlerConfig{
		AllowUnauthenticated: true,
		Authorizer:           staticAuth{tenant: "tenant-1", principal: "principal-1", allow: true},
		Executor:             ex,
		ContinuationStore:    store,
		DefaultRouteSelector: "provider-a:m",
		RoutePrefixes:        []string{"provider-a", "provider-b"},
	})
}

func decodeWireError(t *testing.T, body []byte) (typ, code, message string) {
	t.Helper()
	var envelope struct {
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode error envelope: %v body=%s", err, body)
	}
	return envelope.Error.Type, envelope.Error.Code, envelope.Error.Message
}

func TestContinuationSurface_FirstTurnStampsProviderBoundLineage(t *testing.T) {
	probe := newContinuationSurfaceProbe(true)
	store := aipcont.NewMemoryStore()
	handler := newSurfaceHandler(probe.executor(t), store)

	rec := serveContinuationRequest(t, handler, `{"model":"provider-a:m","input":"first","store":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("first turn status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resource struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resource); err != nil || resource.ID == "" {
		t.Fatalf("first turn response id missing: err=%v body=%s", err, rec.Body.String())
	}
	record, err := store.Get(context.Background(), aipcont.Scope{TenantID: "tenant-1", PrincipalID: "principal-1"}, aipcont.ResponseID(resource.ID))
	if err != nil {
		t.Fatalf("stored first turn: %v", err)
	}
	if !record.Lineage.ProviderBound {
		t.Fatalf("first turn lineage = %+v, want ProviderBound=true", record.Lineage)
	}
	if record.Lineage.ProviderID != "provider-a" || record.Lineage.CandidateKey != "provider-a:m" || record.Lineage.Model != "provider-a:m" {
		t.Fatalf("first turn lineage = %+v, want provider-a/provider-a:m with client model provider-a:m", record.Lineage)
	}
	if len(record.NativeRequirements) == 0 || record.NativeRequirements[0].BackendID != "provider-a" || record.NativeRequirements[0].Model != "m" || record.NativeRequirements[0].Kind != "reasoning" {
		t.Fatalf("first turn native requirements = %+v, want provider-a/m reasoning", record.NativeRequirements)
	}
}

func TestContinuationSurface_PinnedParentRejectedBeforeOpenWithNotFoundWireShape(t *testing.T) {
	probe := newContinuationSurfaceProbe(true)
	store := aipcont.NewMemoryStore()
	handler := newSurfaceHandler(probe.executor(t), store)

	sc := aipcont.Scope{TenantID: "tenant-1", PrincipalID: "principal-1"}
	parentID := seedSurfaceParent(t, store, sc, aipcont.Lineage{
		ProfileID: "openresponses", Model: "m", RouteSelector: "provider-a:m",
		ProviderBound: true, ProviderID: "provider-a", CandidateKey: "provider-a:m",
	}, []aipcont.NativeRequirement{{BackendID: "provider-a", Model: "m", Kind: "reasoning"}})

	pinned := serveContinuationRequest(t, handler, `{"model":"provider-b:m","previous_response_id":"`+parentID.String()+`","input":"next"}`)
	if pinned.Code != http.StatusBadRequest {
		t.Fatalf("pinned rejection status=%d body=%s", pinned.Code, pinned.Body.String())
	}
	typ, code, msg := decodeWireError(t, pinned.Body.Bytes())
	if typ != "invalid_request_error" || code != "previous_response_not_found" || msg != "Previous response was not found" {
		t.Fatalf("pinned rejection wire error = (%q,%q,%q), want indistinguishable previous_response_not_found", typ, code, msg)
	}
	if probe.openCount("provider-a") != 0 || probe.openCount("provider-b") != 0 {
		t.Fatalf("pinned rejection opened backends: a=%d b=%d", probe.openCount("provider-a"), probe.openCount("provider-b"))
	}

	missing := serveContinuationRequest(t, handler, `{"model":"provider-b:m","previous_response_id":"resp_missing_999","input":"next"}`)
	if missing.Code != pinned.Code || missing.Body.String() != pinned.Body.String() {
		t.Fatalf("pinned rejection body %d %s differs from missing-parent body %d %s", pinned.Code, pinned.Body.String(), missing.Code, missing.Body.String())
	}
}

func seedSurfaceParent(t *testing.T, store aipcont.Store, sc aipcont.Scope, lineage aipcont.Lineage, native []aipcont.NativeRequirement) aipcont.ResponseID {
	t.Helper()
	policy := aipcont.StoragePolicy{Mode: aipcont.PersistencePersistent, TTL: time.Hour}
	id, err := store.Reserve(context.Background(), sc, policy)
	if err != nil {
		t.Fatal(err)
	}
	record := aipcont.ContinuationRecord{
		ID:                 id,
		Scope:              sc,
		ProfileID:          "openresponses",
		Lineage:            lineage,
		NativeRequirements: append([]aipcont.NativeRequirement(nil), native...),
		InputItems: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "parent-input"}}},
		},
		OutputItems: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "parent-output"}}},
		},
		Terminal: true,
		Policy:   policy,
	}
	if err := store.PutTerminal(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestContinuationSurface_FirstTurnBoundChainPinsFollowupAndPortableChainReroutes(t *testing.T) {
	t.Run("provider-bound first turn pins followup before open", func(t *testing.T) {
		probe := newContinuationSurfaceProbe(true)
		store := aipcont.NewMemoryStore()
		handler := newSurfaceHandler(probe.executor(t), store)

		first := serveContinuationRequest(t, handler, `{"model":"provider-a:m","input":"first","store":true}`)
		if first.Code != http.StatusOK {
			t.Fatalf("first turn status=%d body=%s", first.Code, first.Body.String())
		}
		var resource struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(first.Body.Bytes(), &resource); err != nil || resource.ID == "" {
			t.Fatalf("first response id missing: err=%v body=%s", err, first.Body.String())
		}
		second := serveContinuationRequest(t, handler, `{"model":"provider-b:m","previous_response_id":"`+resource.ID+`","input":"second"}`)
		if second.Code != http.StatusBadRequest {
			t.Fatalf("followup status=%d body=%s want pinned rejection", second.Code, second.Body.String())
		}
		if _, code, _ := decodeWireError(t, second.Body.Bytes()); code != "previous_response_not_found" {
			t.Fatalf("followup error code=%q want previous_response_not_found", code)
		}
		if probe.openCount("provider-a") != 1 || probe.openCount("provider-b") != 0 {
			t.Fatalf("followup opens: a=%d b=%d want a=1 b=0", probe.openCount("provider-a"), probe.openCount("provider-b"))
		}
	})

	t.Run("portable first turn reroutes", func(t *testing.T) {
		probe := newContinuationSurfaceProbe(false)
		store := aipcont.NewMemoryStore()
		handler := newSurfaceHandler(probe.executor(t), store)

		first := serveContinuationRequest(t, handler, `{"model":"provider-a:m","input":"first","store":true}`)
		if first.Code != http.StatusOK {
			t.Fatalf("first turn status=%d body=%s", first.Code, first.Body.String())
		}
		var resource struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(first.Body.Bytes(), &resource); err != nil || resource.ID == "" {
			t.Fatalf("first response id missing: err=%v body=%s", err, first.Body.String())
		}
		record, err := store.Get(context.Background(), aipcont.Scope{TenantID: "tenant-1", PrincipalID: "principal-1"}, aipcont.ResponseID(resource.ID))
		if err != nil {
			t.Fatal(err)
		}
		if record.Lineage.ProviderBound {
			t.Fatalf("portable first turn lineage = %+v, want ProviderBound=false", record.Lineage)
		}
		second := serveContinuationRequest(t, handler, `{"model":"provider-b:m","previous_response_id":"`+resource.ID+`","input":"second"}`)
		if second.Code != http.StatusOK {
			t.Fatalf("portable followup status=%d body=%s", second.Code, second.Body.String())
		}
		if probe.openCount("provider-b") != 1 {
			t.Fatalf("portable followup opens: a=%d b=%d want b=1", probe.openCount("provider-a"), probe.openCount("provider-b"))
		}
	})
}

func TestWebSocketContinuationSurface_PinnedParentRejectsFollowupBeforeOpen(t *testing.T) {
	probe := newContinuationSurfaceProbe(true)
	lc := defaultLocalContinuation()
	ids := &seqIDs{now: time.Unix(1_700_000_500, 0)}
	runner := openresponses.NewSessionRunner(openresponses.SessionRunnerConfig{
		Executor:             probe.executor(t),
		DefaultRouteSelector: "provider-a:m",
		RoutePrefixes:        []string{"provider-a", "provider-b"},
		ResponseIDSource:     ids,
		ResponseClock:        ids,
		MaterializeBounds:    lc.MaterializeBounds,
	})
	handler := openresponses.NewWebSocketHandler(openresponses.WebSocketHandlerConfig{
		AllowUnauthenticated: true,
		Config:               wsTestConfig(nil),
		Runner:               runner,
		LocalContinuation:    &lc,
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	conn := wsDial(t, srv, nil)
	defer func() { _ = conn.Close() }()

	wsText(t, conn, `{"type":"response.create","model":"provider-a:m","input":"first"}`)
	first := wsReadUntilTerminal(t, conn, 3*time.Second)
	parentID := wsResponseID(t, first)
	wsText(t, conn, `{"type":"response.create","model":"provider-b:m","previous_response_id":"`+parentID+`","input":"second"}`)
	second := wsReadUntilTerminal(t, conn, 3*time.Second)
	last := second[len(second)-1]
	code, param := wsErrorEnvelope(t, last)
	if code != "previous_response_not_found" || param != "previous_response_id" {
		t.Fatalf("pinned WS followup error = code %q param %q, want previous_response_not_found/previous_response_id", code, param)
	}
	if probe.openCount("provider-a") != 1 || probe.openCount("provider-b") != 0 {
		t.Fatalf("pinned WS followup opens: a=%d b=%d want a=1 b=0", probe.openCount("provider-a"), probe.openCount("provider-b"))
	}
}

func TestContinuationSurface_BackendReasoningDialectPersistsAndReplays(t *testing.T) {
	store := aipcont.NewMemoryStore()
	opens := 0
	ex := runtime.TestExecutor()
	b2buaStore, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ex.Store = b2buaStore
	ex.Bus = hooks.New(hooks.Config{})
	ex.Backends = map[string]execbackend.Backend{
		"provider-a": {
			Caps: aipapi.NewBackendCaps(
				aipapi.CapabilityStreaming,
				aipapi.CapabilityOrderedItems,
				aipapi.CapabilityReasoningReplay,
			),
			ReplaySupport: aipapi.ReasoningReplaySupport{
				Dialects: []aipapi.ReasoningDialect{
					aipapi.ReasoningDialectAnthropicThinkingV1,
					aipapi.ReasoningDialectAnthropicRedactedThinkingV1,
				},
			},
			DialectSupport: aipapi.DialectSupport{
				ItemDialects: []aipapi.DialectRequirement{{
					Kind: "item", Dialect: string(aipapi.ReasoningDialectAnthropicThinkingV1),
				}},
			},
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				opens++
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventMessageStarted},
					{Kind: aipapi.EventReasoningDelta, Delta: "think"},
					{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig"},
					{Kind: aipapi.EventTextDelta, Delta: "answer"},
					{Kind: aipapi.EventResponseFinished},
				}), nil
			},
		},
	}
	testkit.WireConformanceExecutorSecureSession(t, ex)
	handler := newSurfaceHandler(ex, store)

	first := serveContinuationRequest(t, handler, `{"model":"provider-a:m","input":"first","store":true}`)
	if first.Code != http.StatusOK {
		t.Fatalf("first turn status=%d body=%s", first.Code, first.Body.String())
	}
	var resource struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &resource); err != nil || resource.ID == "" {
		t.Fatalf("first turn response id missing: err=%v body=%s", err, first.Body.String())
	}
	record, err := store.Get(context.Background(), aipcont.Scope{TenantID: "tenant-1", PrincipalID: "principal-1"}, aipcont.ResponseID(resource.ID))
	if err != nil {
		t.Fatalf("stored first turn: %v", err)
	}
	var reasoning *aipapi.ReasoningPart
	for _, item := range record.OutputItems {
		if item.Kind == aipapi.ItemKindReasoning && item.Reasoning != nil {
			reasoning = item.Reasoning.Reasoning
			break
		}
	}
	if reasoning == nil {
		t.Fatalf("stored output items = %+v, want recorded reasoning", record.OutputItems)
	}
	if reasoning.Dialect != aipapi.ReasoningDialectAnthropicThinkingV1 || reasoning.Signature != "sig" {
		t.Fatalf("recorded reasoning = %+v, want %q with signature", reasoning, aipapi.ReasoningDialectAnthropicThinkingV1)
	}

	second := serveContinuationRequest(t, handler, `{"model":"provider-a:m","previous_response_id":"`+resource.ID+`","input":"second"}`)
	if second.Code != http.StatusOK {
		t.Fatalf("pinned followup status=%d body=%s", second.Code, second.Body.String())
	}
	if opens != 2 {
		t.Fatalf("pinned followup opens=%d, want 2", opens)
	}
}

func TestContinuationSurface_BoundFirstTurnPreservesClientModelOnOmittedModelFollowup(t *testing.T) {
	probe := newContinuationSurfaceProbe(true)
	store := aipcont.NewMemoryStore()
	handler := newSurfaceHandler(probe.executor(t), store)

	first := serveContinuationRequest(t, handler, `{"model":"provider-a:m","input":"first","store":true}`)
	if first.Code != http.StatusOK {
		t.Fatalf("first turn status=%d body=%s", first.Code, first.Body.String())
	}
	var firstResource struct {
		ID    string `json:"id"`
		Model string `json:"model"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &firstResource); err != nil || firstResource.ID == "" {
		t.Fatalf("first response missing: err=%v body=%s", err, first.Body.String())
	}
	second := serveContinuationRequest(t, handler, `{"previous_response_id":"`+firstResource.ID+`","input":"second"}`)
	if second.Code != http.StatusOK {
		t.Fatalf("followup status=%d body=%s", second.Code, second.Body.String())
	}
	var secondResource struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(second.Body.Bytes(), &secondResource); err != nil {
		t.Fatalf("decode followup: %v body=%s", err, second.Body.String())
	}
	if secondResource.Model != firstResource.Model {
		t.Fatalf("followup model = %q, want first turn client model %q", secondResource.Model, firstResource.Model)
	}
}
