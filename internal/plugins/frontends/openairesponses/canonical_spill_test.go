package openairesponses_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	filestore "github.com/aiproxer/aiproxer/internal/infra/continuation"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/testkit/tempdir"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/stretchr/testify/require"
)

func TestResponsesCreate_SpillPreservesNativeProbeReplay(t *testing.T) {
	for _, tc := range []struct {
		name                string
		size                int
		background, chunked bool
	}{
		{name: "ordinary", size: 63 << 10},
		{name: "background", size: 63 << 10, background: true},
		{name: "known near-full remainder", size: 2*spill.Threshold + (63 << 10)},
		{name: "chunked near-full remainder", size: 2*spill.Threshold + (63 << 10), chunked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const end = `"}`
			start := fmt.Sprintf(`{"model":"m","background":%t,"input":"`, tc.background)
			body := start + strings.Repeat("q", tc.size-len(start)-len(end)) + end
			limiter := decodeqos.New(1, spill.Threshold)
			exec := &recordingExecutor{}
			h := &openairesponses.Handler{Exec: exec, DefaultRouteSelector: "stub:default", NativeResponsesSeam: spillNativeSeam(body), DecodeAdmission: limiter}
			served := make(chan bool, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := frontendpipe.WithCanonicalSpillLedger(r.Context(), spill.NewLedger())
				h.ServeHTTP(w, r.WithContext(ctx))
				served <- exec.called
			}))
			defer srv.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/v1/responses", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			if tc.chunked {
				req.ContentLength = -1
			}
			req.Header.Set("Content-Type", "application/json")
			res, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			response, err := io.ReadAll(res.Body)
			_ = res.Body.Close()
			want := http.StatusOK
			if tc.background {
				want = http.StatusAccepted
			}
			if err != nil || res.StatusCode != want || res.Header.Get("Retry-After") != "" {
				t.Fatalf("HTTP=%d want=%d retry=%q body=%s err=%v", res.StatusCode, want, res.Header.Get("Retry-After"), response, err)
			}
			if called := <-served; called == tc.background {
				t.Fatalf("executor called=%t for background=%t", called, tc.background)
			}
			release, ok, err := limiter.TryRetain(t.Context(), spill.Threshold)
			if !ok || err != nil {
				t.Fatalf("retained bytes not released: ok=%v err=%v", ok, err)
			}
			release()
		})
	}
}

type spillNativeSeam string

func (want spillNativeSeam) ServeNativeResponses(_ context.Context, w http.ResponseWriter, r *http.Request, _ aipsdk.NativeResponsesSeamRequest) bool {
	body, err := io.ReadAll(r.Body)
	if err != nil || string(body) != string(want) {
		http.Error(w, "native delegate did not receive the original body", http.StatusInternalServerError)
		return true
	}
	w.WriteHeader(http.StatusAccepted)
	return true
}

func TestResponsesCreate_StoredHistoryOwnsSpilledInput(t *testing.T) {
	store := aipcont.NewMemoryStore()
	t.Cleanup(func() { _ = store.Close() })
	exec := &spillRecordingExecutor{}
	h := &openairesponses.Handler{Exec: exec, DefaultRouteSelector: "stub:default", ContinuationStore: store}
	owner := aipcont.Scope{TenantID: "tenant", PrincipalID: "alice"}
	ctx := scope.WithScope(t.Context(), scope.PrincipalScopeView{
		TenantID: scope.Known(owner.TenantID), PrincipalID: scope.Known(owner.PrincipalID), Origin: scope.OriginClient,
	})
	ctx = frontendpipe.WithCanonicalSpillLedger(ctx, spill.NewLedger())
	prompt := strings.Repeat("original prompt ", 5000) + "end"
	serve := func(body string) string {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("HTTP %d: %s", rec.Code, rec.Body)
		}
		var result struct {
			ID    string
			Store bool
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if !result.Store {
			t.Fatal("response did not confirm storage")
		}
		return result.ID
	}
	id := serve(fmt.Sprintf(`{"model":"m","store":true,"input":%q}`, prompt))
	require.True(t, exec.call.HasItemAuthority())
	require.Len(t, exec.call.Items, 1)
	require.Equal(t, aipapi.ItemKindMessage, exec.call.Items[0].Kind)
	require.Len(t, exec.call.Items[0].Content, 1)
	if part := exec.call.Items[0].Content[0]; part.TextBlob == nil || part.Text != "" {
		t.Fatal("execution input lost its spill handle")
	}
	stored, err := store.Get(ctx, owner, aipcont.ResponseID("resp_"+strings.TrimPrefix(id, "resp_aip_s_")))
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.InputItems) != 1 || len(stored.InputItems[0].Content) != 1 || stored.InputItems[0].Content[0].Text != prompt {
		t.Fatalf("stored record lost the original prompt (items=%d)", len(stored.InputItems))
	}
	serve(fmt.Sprintf(`{"model":"m","store":true,"previous_response_id":%q,"input":%q}`, id, prompt))
	items := exec.call.Items
	if len(items) != 3 || items[0].Content[0].Text != prompt || items[2].Content[0].TextBlob == nil {
		t.Fatalf("continuation lost stored or spill-backed input (items=%d)", len(items))
	}
}

// This pins existing acceptance of raw object output; it is not a claim that
// the Responses wire protocol requires object-valued function_call_output.
func TestResponsesCreate_StoredRawResultSurvivesSpillReleaseAndReopen(t *testing.T) {
	path := filepath.Join(tempdir.Canonical(t), "continuation.json")
	store, err := filestore.NewFileStore(path, aipcont.DefaultStorageLimits())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	exec := &spillRecordingExecutor{}
	h := &openairesponses.Handler{Exec: exec, DefaultRouteSelector: "stub:default", ContinuationStore: store}
	owner := aipcont.Scope{TenantID: "tenant", PrincipalID: "alice"}
	ctx := scope.WithScope(t.Context(), scope.PrincipalScopeView{
		TenantID: scope.Known(owner.TenantID), PrincipalID: scope.Known(owner.PrincipalID), Origin: scope.OriginClient,
	})
	ctx = frontendpipe.WithCanonicalSpillLedger(ctx, spill.NewLedger())
	raw := `{"data":"` + strings.Repeat("雪", 24000) + `\u003c<>&"}`
	body := `{"model":"m","store":true,"input":[{"type":"function_call","call_id":"c","name":"work","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":` + raw + `}]}`
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var response struct {
		ID, Status string
		Store      bool
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	require.True(t, response.Store)
	require.Equal(t, "completed", response.Status)
	require.True(t, exec.call.HasItemAuthority())
	require.Len(t, exec.call.Items, 2)
	require.Equal(t, aipapi.ItemKindToolResult, exec.call.Items[1].Kind)
	original := exec.call.Items[1].ToolResult
	require.NotNil(t, original)
	require.NotNil(t, original.OutputBlob)
	require.Empty(t, original.Output)
	r, err := original.OpenOutput()
	if r != nil {
		_ = r.Close()
	}
	require.True(t, errors.Is(err, aipapi.ErrContentBlobRead), "request owner must release the original source")
	id := aipcont.ResponseID("resp_" + strings.TrimPrefix(response.ID, "resp_aip_s_"))
	require.NoError(t, store.Close())
	reopened, err := filestore.NewFileStore(path, aipcont.DefaultStorageLimits())
	require.NoError(t, err)
	defer func() { _ = reopened.Close() }()
	saved, err := reopened.Get(ctx, owner, id)
	require.NoError(t, err)
	require.True(t, saved.Terminal)
	require.Equal(t, aipcont.RecordStatusCompleted, saved.Status)
	require.Len(t, saved.InputItems, 2)
	result := saved.InputItems[1].ToolResult
	require.NotNil(t, result)
	require.Nil(t, result.OutputBlob, "actual terminal finish must materialize before JSON storage")
	require.Equal(t, raw, result.Output)
	require.Equal(t, "c", result.CallID)
	trajectory, err := aipcont.Materialize(ctx, aipcont.MaterializeInput{Store: reopened, Scope: owner, StartID: id})
	require.NoError(t, err)
	require.Equal(t, raw, trajectory.Items[1].ToolResult.Output)
	require.NotEmpty(t, saved.OutputItems, "terminal output must also be retained")
}

type spillRecordingExecutor struct {
	recordingExecutor
	call *aipapi.Call
}

func (e *spillRecordingExecutor) Execute(ctx context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	e.call = call
	return e.recordingExecutor.Execute(ctx, call)
}
