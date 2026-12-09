package openresponses_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openresponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

type assemblyStore struct {
	*aipcont.MemoryStore
	reserves int
}

func (s *assemblyStore) Reserve(ctx context.Context, sc aipcont.Scope, p aipcont.StoragePolicy) (aipcont.ResponseID, error) {
	s.reserves++
	return s.MemoryStore.Reserve(ctx, sc, p)
}

func TestAssemblyResultOnlyParentWebSocket(t *testing.T) {
	exec := &wsTurnExecutor{streams: []aipapi.EventStream{
		fixedStream(
			aipapi.Event{Kind: aipapi.EventResponseStarted},
			aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "call-1", ToolName: "lookup"},
			aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-1", Delta: "{}"},
			aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: "call-1"},
			aipapi.Event{Kind: aipapi.EventResponseFinished},
		),
		successStream("answer"),
	}}
	srv, _ := newWSContinuationServer(t, exec, &seqIDs{now: time.Unix(1_700_003_000, 0)}, defaultLocalContinuation())
	conn := wsDial(t, srv, nil)
	defer func() { _ = conn.Close() }()
	wsText(t, conn, `{"type":"response.create","model":"m","input":"first"}`)
	parent := wsResponseID(t, wsReadUntilTerminal(t, conn, 3*time.Second))
	wsText(t, conn, fmt.Sprintf(`{"type":"response.create","previous_response_id":%q,"input":[{"type":"function_call_output","call_id":"call-1","output":"result"}]}`, parent))
	frames := wsReadUntilTerminal(t, conn, 3*time.Second)
	if exec.count() != 2 {
		t.Fatalf("calls=%d frames=%v", exec.count(), frameTypes(frames))
	}
	call := exec.callAt(1)
	if err := call.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(call.Items) != 3 || call.Items[1].ToolCall == nil || call.Items[2].ToolResult == nil || call.Items[2].ToolResult.Output != "result" {
		t.Fatalf("trajectory=%+v", call.Items)
	}
	if wsResponsePreviousID(t, frames) != parent {
		t.Fatal("wrong parent")
	}
}

// A resumed result whose call ID does not match the parent's tool call is an
// orphan. The shared preparation must reject the assembled trajectory before
// execution, and the referenced parent must be evicted like any other
// classified continuation failure.
func TestAssemblyResultOnlyParentWebSocketRejectsConflictingCallID(t *testing.T) {
	exec := &wsTurnExecutor{streams: []aipapi.EventStream{
		fixedStream(
			aipapi.Event{Kind: aipapi.EventResponseStarted},
			aipapi.Event{Kind: aipapi.EventToolCallStarted, ToolCallID: "call-1", ToolName: "lookup"},
			aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call-1", Delta: "{}"},
			aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: "call-1"},
			aipapi.Event{Kind: aipapi.EventResponseFinished},
		),
	}}
	var captured *trackingLocalStore
	lc := defaultLocalContinuation()
	lc.StoreFactory = func(scope aipcont.Scope) aipcont.Store {
		inner := openresponses.NewWSLocalStore(scope, lc.Limits)
		captured = &trackingLocalStore{Store: inner}
		return captured
	}
	srv, _ := newWSContinuationServer(t, exec, &seqIDs{now: time.Unix(1_700_003_100, 0)}, lc)
	conn := wsDial(t, srv, nil)
	defer func() { _ = conn.Close() }()

	wsText(t, conn, `{"type":"response.create","model":"m","input":"first"}`)
	parent := wsResponseID(t, wsReadUntilTerminal(t, conn, 3*time.Second))

	wsText(t, conn, fmt.Sprintf(`{"type":"response.create","previous_response_id":%q,"input":[{"type":"function_call_output","call_id":"other","output":"result"}]}`, parent))
	frame := wsReadTextFrame(t, conn, 3*time.Second)
	code, _ := wsErrorEnvelope(t, frame)
	if code != "bad_request" {
		t.Fatalf("error code=%q, want bad_request (frame: %s)", code, frame.raw)
	}
	if status, _ := frame.data["status"].(float64); int(status) != http.StatusBadRequest {
		t.Fatalf("error status=%v, want 400 (frame: %s)", frame.data["status"], frame.raw)
	}
	if exec.count() != 1 {
		t.Fatalf("executor calls=%d, want 1 (the rejected turn never reaches the executor)", exec.count())
	}
	if captured == nil || !captured.deleted(parent) {
		t.Fatalf("parent %q was not evicted after the classified assembly failure", parent)
	}

	// The evicted parent is indistinguishable from a missing response.
	wsText(t, conn, fmt.Sprintf(`{"type":"response.create","previous_response_id":%q,"input":[{"type":"function_call_output","call_id":"call-1","output":"result"}]}`, parent))
	frame = wsReadTextFrame(t, conn, 3*time.Second)
	if code, _ := wsErrorEnvelope(t, frame); code != "previous_response_not_found" {
		t.Fatalf("post-eviction code=%q, want previous_response_not_found (frame: %s)", code, frame.raw)
	}
	if exec.count() != 1 {
		t.Fatalf("executor calls=%d, want 1", exec.count())
	}
}

func TestAssemblyResultOnlyParentHTTP(t *testing.T) {
	for _, scenario := range []string{"restored", "fresh orphan", "missing parent", "cross principal", "conflict", "compact"} {
		t.Run(scenario, func(t *testing.T) {
			store := &assemblyStore{MemoryStore: aipcont.NewMemoryStore()}
			t.Cleanup(func() { _ = store.Close() })
			sc := aipcont.Scope{TenantID: "tenant-1", PrincipalID: "principal-1"}
			policy := aipcont.StoragePolicy{Mode: aipcont.PersistencePersistent, TTL: time.Hour}
			id, err := store.Reserve(t.Context(), sc, policy)
			if err != nil {
				t.Fatal(err)
			}
			parent := aipcont.ContinuationRecord{
				ID: id, Scope: sc, Terminal: true, Policy: policy,
				Lineage:     aipcont.Lineage{ProfileID: "openresponses", Model: "m", RouteSelector: "m"},
				OutputItems: []aipapi.Item{{ID: "parent-call", Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "call-1", Name: "lookup"}}},
			}
			if err := store.PutTerminal(t.Context(), parent); err != nil {
				t.Fatal(err)
			}
			store.reserves = 0
			exec := &scriptedContinuationExecutor{stream: func() aipapi.EventStream { return &responseStream{} }}
			principal := "principal-1"
			if scenario == "cross principal" {
				principal = "other"
			}
			h := openresponses.NewHandler(openresponses.HandlerConfig{
				AllowUnauthenticated: true, Authorizer: staticAuth{tenant: "tenant-1", principal: principal, allow: true},
				Executor: exec, ContinuationStore: store,
			})
			// The spilled result must be restored from the spill session, not
			// replayed from the verbatim wire body. A second decode call means
			// the pipeline fell back to the original body.
			spec := h.Spec()
			decode := spec.Decode
			var decodeBodies [][]byte
			spec.Decode = func(dctx frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
				decodeBodies = append(decodeBodies, append([]byte(nil), dctx.Body...))
				return decode(dctx)
			}
			previous := fmt.Sprintf(`,"previous_response_id":%q`, id)
			if scenario == "fresh orphan" || scenario == "compact" {
				previous = ""
			}
			if scenario == "missing parent" {
				previous = `,"previous_response_id":"resp_missing"`
			}
			itemID := "result"
			if scenario == "conflict" {
				itemID = "parent-call"
			}
			payload := strings.Repeat("result", spill.Threshold/6+1)
			body := fmt.Sprintf(`{"model":"m","store":true%s,"input":[{"id":%q,"type":"function_call_output","call_id":"call-1","output":%q}]}`, previous, itemID, payload)
			path := "/openresponses/v1/responses"
			if scenario == "compact" {
				path += "/compact"
				body = strings.Replace(body, `"store":true,`, "", 1)
			}
			req := httptest.NewRequestWithContext(frontendpipe.WithCanonicalSpillLedger(t.Context(), spill.NewLedger()), http.MethodPost, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if scenario != "restored" {
				if rec.Code != http.StatusBadRequest || len(exec.calls) != 0 || store.reserves != 0 {
					t.Fatalf("invalid suffix status=%d calls=%d reserves=%d body=%s", rec.Code, len(exec.calls), store.reserves, rec.Body)
				}
				return
			}
			if rec.Code != http.StatusOK || len(exec.calls) != 1 || store.reserves != 1 {
				t.Fatalf("resumed status=%d calls=%d reserves=%d body=%s", rec.Code, len(exec.calls), store.reserves, rec.Body)
			}
			if len(decodeBodies) != 1 {
				t.Fatalf("decode calls=%d, want 1 (a second call means restoration fell back to the verbatim body)", len(decodeBodies))
			}
			if bytes.Contains(decodeBodies[0], []byte(payload)) || len(decodeBodies[0]) >= len(body) {
				t.Fatalf("decoded body=%d bytes, want the compacted body without the spilled result", len(decodeBodies[0]))
			}
			call := exec.calls[0]
			if err := call.Validate(); err != nil {
				t.Fatal(err)
			}
			if len(call.Items) != 2 || call.Items[0].ToolCall == nil || call.Items[1].ToolResult == nil {
				t.Fatalf("trajectory=%+v", call.Items)
			}
			if call.Items[1].ToolResult.Output != payload {
				t.Fatal("result changed during restoration or parent assembly")
			}
		})
	}
}
