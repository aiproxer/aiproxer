package openairesponses

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type assemblyStore struct {
	*aipcont.MemoryStore
	reserves int
}

func (s *assemblyStore) Reserve(ctx context.Context, sc aipcont.Scope, p aipcont.StoragePolicy) (aipcont.ResponseID, error) {
	s.reserves++
	return s.MemoryStore.Reserve(ctx, sc, p)
}

type assemblyExecutor struct {
	encodeTestExecutor
	calls int
}

func (e *assemblyExecutor) Execute(_ context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	e.calls++
	if err := call.Validate(); err != nil {
		return nil, err
	}
	return aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "answer"},
		{Kind: aipapi.EventResponseFinished},
	}), nil
}

func TestAssemblyOpenAIResponsesPreparation(t *testing.T) {
	for _, scenario := range []string{"restored", "missing parent", "cross principal", "conflict"} {
		t.Run(scenario, func(t *testing.T) {
			store := &assemblyStore{MemoryStore: aipcont.NewMemoryStore()}
			t.Cleanup(func() { _ = store.Close() })
			owner := aipcont.Scope{TenantID: "tenant", PrincipalID: "alice"}
			policy := aipcont.StoragePolicy{Mode: aipcont.PersistencePersistent, TTL: time.Hour}
			id, err := store.Reserve(t.Context(), owner, policy)
			if err != nil {
				t.Fatal(err)
			}
			parent := aipcont.ContinuationRecord{
				ID: id, Scope: owner, Policy: policy, Terminal: true, ProfileID: ProfileID, Lineage: aipcont.Lineage{ProfileID: ProfileID},
				OutputItems: []aipapi.Item{{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "call-1", Name: "lookup"}}},
			}
			if err := store.PutTerminal(t.Context(), parent); err != nil {
				t.Fatal(err)
			}
			store.reserves = 0
			exec := &assemblyExecutor{}
			h := &Handler{Exec: exec, ContinuationStore: store, DefaultRouteSelector: "test:m"}
			principal := "alice"
			if scenario == "cross principal" {
				principal = "bob"
			}
			ctx := scope.WithScope(t.Context(), scope.PrincipalScopeView{
				TenantID: scope.Known("tenant"), PrincipalID: scope.Known(principal), Origin: scope.OriginClient,
			})
			ctx = frontendpipe.WithCanonicalSpillLedger(ctx, spill.NewLedger())
			previous := storedWireResponseID(id)
			if scenario == "missing parent" {
				previous = storedWireResponseID("resp_missing")
			}
			callID := "call-1"
			if scenario == "conflict" {
				callID = "different"
			}
			payload := strings.Repeat("result", spill.Threshold/6+1)
			body := fmt.Sprintf(`{"model":"m","store":true,"previous_response_id":%q,"input":[{"type":"function_call_output","call_id":%q,"output":%q}]}`, previous, callID, payload)
			spec := h.Spec()
			after := spec.AfterDecode
			spec.AfterDecode = func(ctx context.Context, d *frontendpipe.Decoded) error {
				dec, ok := d.Extra.(*DecodedCreate)
				if !ok || dec == nil {
					t.Fatal("missing decoded create state")
				}
				p := dec.Call.Items[0].ToolResult
				if p == nil || p.OutputBlob == nil {
					t.Fatal("preparation did not receive restored result")
				}
				if err := after(ctx, d); err != nil {
					return err
				}
				if err := d.Call.Validate(); err != nil {
					t.Fatal(err)
				}
				materialized, err := aipapi.MaterializeBlobs(*d.Call)
				if err != nil {
					t.Fatal(err)
				}
				if len(materialized.Items) != 2 || materialized.Items[1].ToolResult.Output != payload {
					t.Fatal("assembled result changed")
				}
				return nil
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(body)))
			wantStatus, wantCalls := http.StatusBadRequest, 0
			if scenario == "restored" {
				wantStatus, wantCalls = http.StatusOK, 1
			}
			if rec.Code != wantStatus || exec.calls != wantCalls || store.reserves != wantCalls {
				t.Fatalf("status=%d calls=%d reserves=%d body=%s", rec.Code, exec.calls, store.reserves, rec.Body)
			}
		})
	}
}

// A fresh request carries no parent, so the pipeline validates the complete
// trajectory before the hook runs: neither retention, downgrade to store=false,
// nor a reservation may happen for an invalid request.
func TestAssemblyOpenAIFreshOrphanRefusedBeforeRetention(t *testing.T) {
	stored := true
	store := &assemblyStore{MemoryStore: aipcont.NewMemoryStore()}
	t.Cleanup(func() { _ = store.Close() })
	h := &Handler{Exec: &assemblyExecutor{}, ContinuationStore: store}
	spec := h.spec()
	call := &aipapi.Call{
		Items:      []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "orphan", Output: "value"}}},
		Extensions: map[string]json.RawMessage{},
	}
	spec.Decode = func(frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
		return &frontendpipe.Decoded{Call: call, Extra: &DecodedCreate{Call: call, store: &stored}}, nil
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"m","input":"hi"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s, want 400", rec.Code, rec.Body)
	}
	if store.reserves != 0 {
		t.Fatalf("reserves=%d, want 0", store.reserves)
	}
	if _, degraded := call.Extensions[openaicontrols.ResponsesStore]; degraded {
		t.Fatal("the rejected request was downgraded to store=false instead of refused")
	}
}
