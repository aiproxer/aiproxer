package openairesponses_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	front "github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type preEncodeFaultExecutor struct {
	aipsdk.ExecutorView
	stream aipapi.EventStream
}

func (e preEncodeFaultExecutor) Execute(context.Context, *aipapi.Call) (aipapi.EventStream, error) {
	return e.stream, nil
}

func (preEncodeFaultExecutor) WallClock() func() time.Time {
	return func() time.Time { panic("synthetic timestamp callback fault") }
}

type preEncodeOwnedStream struct{ closes int }

func (*preEncodeOwnedStream) Recv(context.Context) (aipapi.Event, error) {
	return aipapi.Event{}, io.EOF
}
func (s *preEncodeOwnedStream) Close() error { s.closes++; return nil }

func TestHandler_PreEncodePanicReleasesStreamAndReservation(t *testing.T) {
	t.Parallel()
	store := aipcont.NewMemoryStoreWithLimits(aipcont.StorageLimits{MaxRecords: 1})
	t.Cleanup(func() { _ = store.Close() })
	stream := new(preEncodeOwnedStream)
	base := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), "unused", nil)
	ex := preEncodeFaultExecutor{ExecutorView: base, stream: stream}
	mux := http.NewServeMux()
	if err := front.Mount(mux, aipsdk.FrontendMountOptions{Exec: ex, DefaultRoute: "stub:test-model", ContinuationStore: store}); err != nil {
		t.Fatal(err)
	}
	ctx := scope.WithScope(t.Context(), scope.PrincipalScopeView{TenantID: scope.Known("fault-tenant"), PrincipalID: scope.Known("fault-principal"), Origin: scope.OriginClient})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"test-model","input":"test input","store":true}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	stdhttp.RecoveryMiddleware(nil, mux).ServeHTTP(w, req)
	if w.Code != http.StatusInternalServerError || stream.closes != 1 {
		t.Fatalf("want safe 500 and one close, got status=%d stream closes=%d body=%s", w.Code, stream.closes, w.Body.String())
	}
	_, err := store.Reserve(t.Context(), aipcont.Scope{TenantID: "other-tenant", PrincipalID: "healthy-principal"}, aipcont.StoragePolicy{Mode: aipcont.PersistencePersistent, TTL: time.Hour})
	if err != nil {
		t.Fatalf("reservation for another tenant: %v", err)
	}
}
