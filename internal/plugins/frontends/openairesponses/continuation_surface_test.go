package openairesponses_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type responsesSurfaceProbe struct {
	mu     sync.Mutex
	opens  map[string]int
	events map[string][]aipapi.Event
}

func newResponsesSurfaceProbe(providerBound bool) *responsesSurfaceProbe {
	plain := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "answer"},
		{Kind: aipapi.EventResponseFinished},
	}
	bound := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventReasoningDelta, Delta: "think"},
		{Kind: aipapi.EventTextDelta, Delta: "answer"},
		{Kind: aipapi.EventResponseFinished},
	}
	events := plain
	if providerBound {
		events = bound
	}
	return &responsesSurfaceProbe{
		opens: map[string]int{},
		events: map[string][]aipapi.Event{
			"provider-a": events,
			"provider-b": plain,
		},
	}
}

func (p *responsesSurfaceProbe) executor(t *testing.T) *runtime.Executor {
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
				Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIResponsesItemV1},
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

func (p *responsesSurfaceProbe) openCount(id string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opens[id]
}

func newResponsesSurfaceHandler(ex *runtime.Executor, store aipcont.Store) *openairesponses.Handler {
	return &openairesponses.Handler{
		Exec:                 ex,
		ContinuationStore:    store,
		DefaultRouteSelector: "provider-a:m",
		RoutePrefixes:        routeselect.NewPrefixSet([]string{"provider-a", "provider-b"}),
	}
}

func postResponsesSurfaceTurn(t *testing.T, h *openairesponses.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	ctx := scope.WithScope(context.Background(), scope.PrincipalScopeView{
		TenantID:    scope.Known("tenant-1"),
		PrincipalID: scope.Known("principal-1"),
		Origin:      scope.OriginClient,
	})
	ctx = frontendpipe.WithCanonicalSpillLedger(ctx, spill.NewLedger())
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func seedResponsesSurfaceParent(t *testing.T, store aipcont.Store, owner aipcont.Scope, rec aipcont.ContinuationRecord) aipcont.ResponseID {
	t.Helper()
	policy := aipcont.StoragePolicy{Mode: aipcont.PersistencePersistent, TTL: time.Hour}
	id, err := store.Reserve(context.Background(), owner, policy)
	if err != nil {
		t.Fatal(err)
	}
	rec.ID = id
	rec.Scope = owner
	rec.ProfileID = openairesponses.ProfileID
	rec.Policy = policy
	rec.Terminal = true
	if len(rec.InputItems) == 0 {
		rec.InputItems = []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "parent-input"}}}}
	}
	if len(rec.OutputItems) == 0 {
		rec.OutputItems = []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "parent-output"}}}}
	}
	if err := store.PutTerminal(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	return id
}

func storedRecordIDFromWire(t *testing.T, wireID string) aipcont.ResponseID {
	t.Helper()
	payload, ok := strings.CutPrefix(wireID, "resp_aip_s_")
	if !ok || payload == "" {
		t.Fatalf("stored wire response ID = %q, want resp_aip_s_ prefix", wireID)
	}
	return aipcont.ResponseID("resp_" + payload)
}

func decodeResponsesSurfaceError(t *testing.T, body []byte) (typ, code, param, message string) {
	t.Helper()
	var envelope struct {
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Param   string `json:"param"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode responses error envelope: %v body=%s", err, body)
	}
	return envelope.Error.Type, envelope.Error.Code, envelope.Error.Param, envelope.Error.Message
}

func TestResponsesContinuationSurface_FirstTurnStampsProviderBoundLineage(t *testing.T) {
	probe := newResponsesSurfaceProbe(true)
	store := aipcont.NewMemoryStore()
	handler := newResponsesSurfaceHandler(probe.executor(t), store)

	rec := postResponsesSurfaceTurn(t, handler, `{"model":"provider-a:m","input":"first","store":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("first turn status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resource struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resource); err != nil || resource.ID == "" {
		t.Fatalf("first turn response id missing: err=%v body=%s", err, rec.Body.String())
	}
	record, err := store.Get(context.Background(), aipcont.Scope{TenantID: "tenant-1", PrincipalID: "principal-1"}, storedRecordIDFromWire(t, resource.ID))
	if err != nil {
		t.Fatalf("stored first turn: %v", err)
	}
	if !record.Lineage.ProviderBound {
		t.Fatalf("first turn lineage = %+v, want ProviderBound=true", record.Lineage)
	}
	if record.Lineage.ProviderID != "provider-a" || record.Lineage.CandidateKey != "provider-a:m" || record.Lineage.Model != "m" {
		t.Fatalf("first turn lineage = %+v, want provider-a/provider-a:m/m", record.Lineage)
	}
	if len(record.NativeRequirements) == 0 || record.NativeRequirements[0].BackendID != "provider-a" || record.NativeRequirements[0].Model != "m" || record.NativeRequirements[0].Kind != "reasoning" {
		t.Fatalf("first turn native requirements = %+v, want provider-a/m reasoning", record.NativeRequirements)
	}
}

func TestResponsesContinuationSurface_PinnedParentRejectedBeforeOpenWithNotFoundWireShape(t *testing.T) {
	probe := newResponsesSurfaceProbe(true)
	store := aipcont.NewMemoryStore()
	handler := newResponsesSurfaceHandler(probe.executor(t), store)

	owner := aipcont.Scope{TenantID: "tenant-1", PrincipalID: "principal-1"}
	parentID := seedResponsesSurfaceParent(t, store, owner, aipcont.ContinuationRecord{
		Lineage: aipcont.Lineage{
			ProfileID: openairesponses.ProfileID, Model: "m", RouteSelector: "provider-a:m",
			ProviderBound: true, ProviderID: "provider-a", CandidateKey: "provider-a:m",
		},
		NativeRequirements: []aipcont.NativeRequirement{{BackendID: "provider-a", Model: "m", Kind: "reasoning"}},
	})

	pinned := postResponsesSurfaceTurn(t, handler, `{"model":"provider-b:m","store":true,"previous_response_id":"`+parentID.String()+`","input":"next"}`)
	if pinned.Code != http.StatusBadRequest {
		t.Fatalf("pinned rejection status=%d body=%s", pinned.Code, pinned.Body.String())
	}
	typ, code, param, msg := decodeResponsesSurfaceError(t, pinned.Body.Bytes())
	if typ != "invalid_request_error" || code != "previous_response_not_found" || param != "previous_response_id" || msg != "Previous response was not found" {
		t.Fatalf("pinned rejection wire error = (%q,%q,%q,%q), want indistinguishable previous_response_not_found", typ, code, param, msg)
	}
	if probe.openCount("provider-a") != 0 || probe.openCount("provider-b") != 0 {
		t.Fatalf("pinned rejection opened backends: a=%d b=%d", probe.openCount("provider-a"), probe.openCount("provider-b"))
	}

	missing := postResponsesSurfaceTurn(t, handler, `{"model":"provider-b:m","store":true,"previous_response_id":"resp_missing_999","input":"next"}`)
	if missing.Code != pinned.Code || missing.Body.String() != pinned.Body.String() {
		t.Fatalf("pinned rejection body %d %s differs from missing-parent body %d %s", pinned.Code, pinned.Body.String(), missing.Code, missing.Body.String())
	}
}

func TestResponsesContinuationSurface_FirstTurnBoundChainPinsFollowupAndPortableChainReroutes(t *testing.T) {
	t.Run("provider-bound first turn pins followup before open", func(t *testing.T) {
		probe := newResponsesSurfaceProbe(true)
		store := aipcont.NewMemoryStore()
		handler := newResponsesSurfaceHandler(probe.executor(t), store)

		first := postResponsesSurfaceTurn(t, handler, `{"model":"provider-a:m","input":"first","store":true}`)
		if first.Code != http.StatusOK {
			t.Fatalf("first turn status=%d body=%s", first.Code, first.Body.String())
		}
		var resource struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(first.Body.Bytes(), &resource); err != nil || resource.ID == "" {
			t.Fatalf("first response id missing: err=%v body=%s", err, first.Body.String())
		}
		second := postResponsesSurfaceTurn(t, handler, `{"model":"provider-b:m","store":true,"previous_response_id":"`+resource.ID+`","input":"second"}`)
		if second.Code != http.StatusBadRequest {
			t.Fatalf("followup status=%d body=%s want pinned rejection", second.Code, second.Body.String())
		}
		if _, code, _, _ := decodeResponsesSurfaceError(t, second.Body.Bytes()); code != "previous_response_not_found" {
			t.Fatalf("followup error code=%q want previous_response_not_found", code)
		}
		if probe.openCount("provider-a") != 1 || probe.openCount("provider-b") != 0 {
			t.Fatalf("followup opens: a=%d b=%d want a=1 b=0", probe.openCount("provider-a"), probe.openCount("provider-b"))
		}
	})

	t.Run("portable first turn reroutes", func(t *testing.T) {
		probe := newResponsesSurfaceProbe(false)
		store := aipcont.NewMemoryStore()
		handler := newResponsesSurfaceHandler(probe.executor(t), store)

		first := postResponsesSurfaceTurn(t, handler, `{"model":"provider-a:m","input":"first","store":true}`)
		if first.Code != http.StatusOK {
			t.Fatalf("first turn status=%d body=%s", first.Code, first.Body.String())
		}
		var resource struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(first.Body.Bytes(), &resource); err != nil || resource.ID == "" {
			t.Fatalf("first response id missing: err=%v body=%s", err, first.Body.String())
		}
		record, err := store.Get(context.Background(), aipcont.Scope{TenantID: "tenant-1", PrincipalID: "principal-1"}, storedRecordIDFromWire(t, resource.ID))
		if err != nil {
			t.Fatal(err)
		}
		if record.Lineage.ProviderBound {
			t.Fatalf("portable first turn lineage = %+v, want ProviderBound=false", record.Lineage)
		}
		second := postResponsesSurfaceTurn(t, handler, `{"model":"provider-b:m","store":true,"previous_response_id":"`+resource.ID+`","input":"second"}`)
		if second.Code != http.StatusOK {
			t.Fatalf("portable followup status=%d body=%s", second.Code, second.Body.String())
		}
		if probe.openCount("provider-b") != 1 {
			t.Fatalf("portable followup opens: a=%d b=%d want b=1", probe.openCount("provider-a"), probe.openCount("provider-b"))
		}
	})
}

type responsesContinuationCaptureExecutor struct {
	constraints []routing.ContinuationConstraint
	ok          []bool
}

func (e *responsesContinuationCaptureExecutor) Execute(ctx context.Context, _ *aipapi.Call) (aipapi.EventStream, error) {
	c, ok := routing.ContinuationConstraintFromContext(ctx)
	e.constraints = append(e.constraints, c)
	e.ok = append(e.ok, ok)
	return aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "answer"},
		{Kind: aipapi.EventResponseFinished},
	}), nil
}

func (e *responsesContinuationCaptureExecutor) CancelALeg(context.Context, aipapi.ALegCancelRequest) error {
	return nil
}
func (e *responsesContinuationCaptureExecutor) WallClock() func() time.Time { return nil }

func TestResponsesContinuationSurface_ProviderBoundParentReachesExecutorContext(t *testing.T) {
	store := aipcont.NewMemoryStore()
	owner := aipcont.Scope{TenantID: "tenant-1", PrincipalID: "principal-1"}
	parentID := seedResponsesSurfaceParent(t, store, owner, aipcont.ContinuationRecord{
		Lineage: aipcont.Lineage{
			ProfileID: openairesponses.ProfileID, Model: "m", RouteSelector: "provider-a:m",
			ProviderBound: true, ProviderID: "provider-a", CandidateKey: "provider-a:m",
		},
		NativeRequirements: []aipcont.NativeRequirement{{BackendID: "provider-a", Model: "m", Kind: "reasoning"}},
	})
	exec := &responsesContinuationCaptureExecutor{}
	handler := &openairesponses.Handler{
		Exec:                 exec,
		ContinuationStore:    store,
		DefaultRouteSelector: "provider-a:m",
		RoutePrefixes:        routeselect.NewPrefixSet([]string{"provider-a"}),
	}
	rec := postResponsesSurfaceTurn(t, handler, `{"model":"provider-a:m","store":true,"previous_response_id":"`+parentID.String()+`","input":"next"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(exec.constraints) != 1 || !exec.ok[0] {
		t.Fatalf("executor constraints = %+v present=%v, want provider-bound constraint", exec.constraints, exec.ok)
	}
	got := exec.constraints[0]
	if !got.Lineage.ProviderBound || got.Lineage.ProviderID != "provider-a" || got.Lineage.CandidateKey != "provider-a:m" || got.Lineage.Model != "m" {
		t.Fatalf("constraint lineage = %+v, want provider-a:m", got.Lineage)
	}
	if len(got.NativeRequirements) != 1 || got.NativeRequirements[0].BackendID != "provider-a" {
		t.Fatalf("constraint native requirements = %+v, want provider-a reasoning carried forward", got.NativeRequirements)
	}
}
