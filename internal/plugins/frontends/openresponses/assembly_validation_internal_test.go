package openresponses

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

type assemblyCleanupStore struct {
	*aipcont.MemoryStore
	reserves, deletes int
}

func (s *assemblyCleanupStore) Reserve(ctx context.Context, sc aipcont.Scope, p aipcont.StoragePolicy) (aipcont.ResponseID, error) {
	s.reserves++
	return s.MemoryStore.Reserve(ctx, sc, p)
}

func (s *assemblyCleanupStore) Delete(ctx context.Context, sc aipcont.Scope, id aipcont.ResponseID) error {
	s.deletes++
	return s.MemoryStore.Delete(ctx, sc, id)
}

type assemblyObserver struct{ closes int }

func (*assemblyObserver) Observe(context.Context, aipapi.Event) {}
func (o *assemblyObserver) Close() error                        { o.closes++; return nil }
func (o *assemblyObserver) NewRecorder(aipcont.Store, aipcont.ContinuationRecord) aipcont.StreamObserver {
	return o
}

type assemblyExec struct {
	calls     int
	fail      bool
	nilStream bool
}

func (e *assemblyExec) Execute(context.Context, *aipapi.Call) (aipapi.EventStream, error) {
	e.calls++
	if e.nilStream {
		return nil, nil
	}
	if e.fail {
		return nil, errors.New("execute failed")
	}
	return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventResponseFinished}}), nil
}

func TestAssemblyPreparedStateCleanup(t *testing.T) {
	for _, outcome := range []string{"post-hook invalid", "execute error", "nil stream", "success"} {
		t.Run(outcome, func(t *testing.T) {
			store := &assemblyCleanupStore{MemoryStore: aipcont.NewMemoryStore()}
			t.Cleanup(func() { _ = store.Close() })
			observer := &assemblyObserver{}
			exec := &assemblyExec{fail: outcome == "execute error", nilStream: outcome == "nil stream"}
			h := NewHandler(HandlerConfig{AllowUnauthenticated: true, Executor: exec, ContinuationStore: store, RecorderFactory: observer})
			spec := h.spec()
			after := spec.AfterDecode
			spec.AfterDecode = func(ctx context.Context, d *frontendpipe.Decoded) error {
				if err := after(ctx, d); err != nil {
					return err
				}
				if outcome == "post-hook invalid" {
					d.Call.Items = nil
				}
				return nil
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"m","input":"hi","store":true}`))
			req.Header.Set("X-AIP-Session-ID", "session")
			rec := httptest.NewRecorder()
			frontendpipe.ServeHTTP(spec, rec, req)
			wantCalls, wantDeletes := 1, 1
			if outcome == "post-hook invalid" {
				wantCalls = 0
			}
			if outcome == "success" {
				wantDeletes = 0
			}
			if store.reserves != 1 || store.deletes != wantDeletes || observer.closes != 1 || exec.calls != wantCalls {
				t.Fatalf("status=%d reserves/deletes/closes/calls=%d/%d/%d/%d want=1/%d/1/%d", rec.Code, store.reserves, store.deletes, observer.closes, exec.calls, wantDeletes, wantCalls)
			}
		})
	}
}

func TestAssemblyReservationOwnerCleanup(t *testing.T) {
	for _, outcome := range []string{"execute error", "nil stream", "success"} {
		t.Run(outcome, func(t *testing.T) {
			store := &assemblyCleanupStore{MemoryStore: aipcont.NewMemoryStore()}
			t.Cleanup(func() { _ = store.Close() })
			exec := &assemblyExec{fail: outcome == "execute error", nilStream: outcome == "nil stream"}
			h := NewHandler(HandlerConfig{AllowUnauthenticated: true, Executor: exec, ContinuationStore: store})
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"m","input":"hi","store":true}`))
			req.Header.Set("X-AIP-Session-ID", "session")
			rec := httptest.NewRecorder()
			frontendpipe.ServeHTTP(h.spec(), rec, req)
			wantDeletes := 1
			if outcome == "success" {
				wantDeletes = 0
			}
			if store.reserves != 1 || store.deletes != wantDeletes || exec.calls != 1 {
				t.Fatalf("reserves/deletes/calls=%d/%d/%d want=1/%d/1", store.reserves, store.deletes, exec.calls, wantDeletes)
			}
		})
	}
}

// A panic raised after the encode owner receives custody but before it installs
// its own cleanup must still release the reservation: the pipeline's deferred
// per-value release is the only owner in that window.
func TestAssemblyPanicBeforeEncodeOwnerReleasesReservation(t *testing.T) {
	store := &assemblyCleanupStore{MemoryStore: aipcont.NewMemoryStore()}
	t.Cleanup(func() { _ = store.Close() })
	h := NewHandler(HandlerConfig{AllowUnauthenticated: true, Executor: &assemblyExec{}, ContinuationStore: store})
	spec := h.spec()
	spec.WriteStream = func(context.Context, http.ResponseWriter, *aipapi.Call, aipapi.EventStream, createEncodeState) error {
		panic("encode owner panicked before installing cleanup")
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"m","input":"hi","store":true,"stream":true}`))
	req.Header.Set("X-AIP-Session-ID", "session")
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected the encode panic to propagate")
			}
		}()
		frontendpipe.ServeHTTP(spec, httptest.NewRecorder(), req)
	}()
	if store.reserves != 1 || store.deletes != 1 {
		t.Fatalf("reserves/deletes=%d/%d want=1/1", store.reserves, store.deletes)
	}
}

type assemblyInvalidResolver struct{}

func (assemblyInvalidResolver) ResolveParent(_ context.Context, _ aipcont.Scope, _ string, call aipapi.Call) (aipapi.Call, aipcont.ContinuationRecord, error) {
	return call, aipcont.ContinuationRecord{}, nil
}

func TestAssemblySharedPreparationValidatesResolvedCallBeforeReserve(t *testing.T) {
	store := &assemblyCleanupStore{MemoryStore: aipcont.NewMemoryStore()}
	t.Cleanup(func() { _ = store.Close() })
	decoded, err := AuthenticateAndDecodeCreate(t.Context(), []byte(`{"previous_response_id":"parent","input":[{"type":"function_call_output","call_id":"c","output":"result"}]}`), DecodeCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	state, err := prepareCreateTurnState(t.Context(), decoded, createStateConfig{
		store: store, scope: aipcont.Scope{ConnectionID: "session"}, policy: aipcont.StoragePolicy{Mode: aipcont.PersistencePersistent}, resolver: assemblyInvalidResolver{},
	})
	if err == nil || state != nil || store.reserves != 0 {
		t.Fatalf("state=%v err=%v reserves=%d", state, err, store.reserves)
	}
}
