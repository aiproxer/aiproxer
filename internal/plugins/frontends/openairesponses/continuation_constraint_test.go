package openairesponses_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type responsesConstraintCapture struct {
	constraint routing.ContinuationConstraint
	ok         bool
}

type responsesRecordingExecutor struct {
	seen []responsesConstraintCapture
}

func (e *responsesRecordingExecutor) Execute(ctx context.Context, _ *aipapi.Call) (aipapi.EventStream, error) {
	c, ok := routing.ContinuationConstraintFromContext(ctx)
	e.seen = append(e.seen, responsesConstraintCapture{constraint: c, ok: ok})
	return aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "answer"},
		{Kind: aipapi.EventResponseFinished},
	}), nil
}

func (e *responsesRecordingExecutor) CancelALeg(context.Context, aipapi.ALegCancelRequest) error {
	return nil
}

func (e *responsesRecordingExecutor) WallClock() func() time.Time { return nil }

func responsesScopeContext() context.Context {
	ctx := scope.WithScope(context.Background(), scope.PrincipalScopeView{
		TenantID:    scope.Known("tenant"),
		PrincipalID: scope.Known("alice"),
		Origin:      scope.OriginClient,
	})
	return frontendpipe.WithCanonicalSpillLedger(ctx, spill.NewLedger())
}

func seedResponsesParent(t *testing.T, store aipcont.Store, owner aipcont.Scope, rec aipcont.ContinuationRecord) aipcont.ResponseID {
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
	rec.InputItems = []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "parent-input"}}}}
	rec.OutputItems = []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "parent-output"}}}}
	if err := store.PutTerminal(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	return id
}

func newResponsesContinuationHandler(exec *responsesRecordingExecutor, store aipcont.Store) *openairesponses.Handler {
	return &openairesponses.Handler{
		Exec:                 exec,
		ContinuationStore:    store,
		DefaultRouteSelector: "provider-a:m",
		RoutePrefixes:        routeselect.NewPrefixSet([]string{"provider-a"}),
	}
}

func postResponsesTurn(t *testing.T, h *openairesponses.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(responsesScopeContext(), http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

type recordingResponsesStore struct {
	aipcont.Store
	mu      sync.Mutex
	records []aipcont.ContinuationRecord
}

func (s *recordingResponsesStore) PutTerminal(ctx context.Context, record aipcont.ContinuationRecord) error {
	s.mu.Lock()
	s.records = append(s.records, aipcont.CloneRecord(record))
	s.mu.Unlock()
	return s.Store.PutTerminal(ctx, record)
}

// TestPreviousResponseStoredCallRequirementsDoNotPropagateToChild pins that
// call-level requirements stored on a parent turn (tools, options, extensions)
// are not accumulated into child records or re-frozen as executor constraints
// on later turns. Item-derived requirements remain in the materialized items.
func TestPreviousResponseStoredCallRequirementsDoNotPropagateToChild(t *testing.T) {
	mem := aipcont.NewMemoryStore()
	store := &recordingResponsesStore{Store: mem}
	owner := aipcont.Scope{TenantID: "tenant", PrincipalID: "alice"}
	parentID := seedResponsesParent(t, store, owner, aipcont.ContinuationRecord{
		Lineage:      aipcont.Lineage{ProfileID: openairesponses.ProfileID},
		Requirements: aipapi.ProtocolRequirements{Capabilities: []aipapi.Capability{aipapi.CapabilityTools}},
	})
	exec := &responsesRecordingExecutor{}
	h := newResponsesContinuationHandler(exec, store)
	body := fmt.Sprintf(`{"model":"provider-a:m","store":true,"previous_response_id":%q,"input":"new-input"}`, parentID.String())
	rec := postResponsesTurn(t, h, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resource struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resource); err != nil || resource.ID == "" {
		t.Fatalf("turn 2 response id missing: err=%v body=%s", err, rec.Body.String())
	}
	third := postResponsesTurn(t, h, fmt.Sprintf(`{"model":"provider-a:m","store":true,"previous_response_id":%q,"input":"turn-3"}`, resource.ID))
	if third.Code != http.StatusOK {
		t.Fatalf("turn 3 status=%d body=%s", third.Code, third.Body.String())
	}
	if len(exec.seen) != 2 {
		t.Fatalf("executor captures = %+v, want 2 turns", exec.seen)
	}
	for i, capture := range exec.seen {
		if capture.ok && slices.Contains(capture.constraint.Requirements.Capabilities, aipapi.CapabilityTools) {
			t.Fatalf("turn %d executor constraint re-froze parent call-level requirement: %+v", i+2, capture.constraint.Requirements)
		}
	}
	store.mu.Lock()
	records := append([]aipcont.ContinuationRecord(nil), store.records...)
	store.mu.Unlock()
	if len(records) < 3 {
		t.Fatalf("stored records = %d, want parent plus two child turns", len(records))
	}
	for i, stored := range records[1:] {
		if slices.Contains(stored.Requirements.Capabilities, aipapi.CapabilityTools) {
			t.Fatalf("child record %d accumulated parent call-level requirement: %+v", i+1, stored.Requirements)
		}
	}
}

func TestPreviousResponseBoundChainPreservesPinnedLineageAcrossThirdTurn(t *testing.T) {
	store := aipcont.NewMemoryStore()
	owner := aipcont.Scope{TenantID: "tenant", PrincipalID: "alice"}
	parentID := seedResponsesParent(t, store, owner, aipcont.ContinuationRecord{
		Lineage: aipcont.Lineage{
			ProfileID: openairesponses.ProfileID, Model: "m", RouteSelector: "provider-a:m",
			ProviderBound: true, ProviderID: "provider-a", CandidateKey: "provider-a:m",
		},
		NativeRequirements: []aipcont.NativeRequirement{{BackendID: "provider-a", Model: "m", Kind: "reasoning"}},
	})
	exec := &responsesRecordingExecutor{}
	h := newResponsesContinuationHandler(exec, store)
	second := postResponsesTurn(t, h, fmt.Sprintf(`{"model":"provider-a:m","store":true,"previous_response_id":%q,"input":"turn-2"}`, parentID.String()))
	if second.Code != http.StatusOK {
		t.Fatalf("turn 2 status=%d body=%s", second.Code, second.Body.String())
	}
	var resource struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(second.Body.Bytes(), &resource); err != nil || resource.ID == "" {
		t.Fatalf("turn 2 response id missing: err=%v body=%s", err, second.Body.String())
	}
	third := postResponsesTurn(t, h, fmt.Sprintf(`{"model":"provider-a:m","store":true,"previous_response_id":%q,"input":"turn-3"}`, resource.ID))
	if third.Code != http.StatusOK {
		t.Fatalf("turn 3 status=%d body=%s", third.Code, third.Body.String())
	}
	if len(exec.seen) != 2 || !exec.seen[0].ok || !exec.seen[1].ok {
		t.Fatalf("executor constraints = %+v, want constraints on turns 2 and 3", exec.seen)
	}
	for i, capture := range exec.seen {
		got := capture.constraint
		if !got.Lineage.ProviderBound || got.Lineage.ProviderID != "provider-a" || got.Lineage.CandidateKey != "provider-a:m" || got.Lineage.Model != "m" {
			t.Fatalf("turn %d constraint lineage = %+v, want pinned provider-a:m", i+2, got.Lineage)
		}
		if len(got.NativeRequirements) != 1 || got.NativeRequirements[0].BackendID != "provider-a" {
			t.Fatalf("turn %d native requirements = %+v, want provider-a reasoning carried forward", i+2, got.NativeRequirements)
		}
	}
}
