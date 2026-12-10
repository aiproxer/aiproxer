package runtime_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	filestore "github.com/aiproxer/aiproxer/internal/infra/continuation"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openresponsescompat"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openresponses"
	"github.com/aiproxer/aiproxer/internal/testkit/tempdir"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/stretchr/testify/require"
)

func argumentTextExecutor(t *testing.T, provider *httptest.Server) *runtime.Executor {
	t.Helper()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	require.NoError(t, err)
	ex := runtime.TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(1)
	ex.Backends = map[string]execbackend.Backend{"or": openresponsescompat.NewBackend(openresponsescompat.BackendSpec{
		ID: "or", BaseURL: provider.URL + "/v1", HTTPClient: provider.Client(),
		Caps: aipapi.NewBackendCaps(aipapi.CapabilityTools, aipapi.CapabilityStreaming, aipapi.CapabilityOrderedItems),
	})}
	return ex
}

type argumentTextRequest struct {
	Instructions string `json:"instructions"`
	Input        []struct {
		Type      string `json:"type"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
		Output    string `json:"output"`
		Role      string `json:"role"`
		Content   []struct {
			Text string `json:"text"`
		} `json:"content"`
	} `json:"input"`
}

// The string-valued function_call arguments wire is pinned by the existing
// testdata/openairesponses_frontend corpus; task 3 requires preserving its text,
// including malformed INNER JSON, rather than repairing the document.
func TestToolArgumentText_DecodeCandidateAndNativeProviderParity(t *testing.T) {
	for i, text := range []string{` {"x": 1} `, `"{\"path\":\"secret\"}"`, " null ", "", " \t\r\n", "not JSON {", `{"x":"` + strings.Repeat("x", 262136) + `"}`} {
		t.Run([]string{"object", "quoted", "null", "empty", "whitespace", "opaque", "256KiB"}[i], func(t *testing.T) {
			requests := make(chan argumentTextRequest, 4)
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var got argumentTextRequest
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					http.Error(w, err.Error(), 400)
					return
				}
				requests <- got
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"resp_provider","object":"response","status":"completed","model":"m","output":[{"type":"message","id":"msg_out","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}]}`)
			}))
			defer provider.Close()
			body, err := json.Marshal(map[string]any{"model": "m", "instructions": "active", "input": []any{map[string]any{"type": "function_call", "call_id": "c", "name": "work", "arguments": text}}})
			require.NoError(t, err)
			decoded, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "or:m"})
			require.NoError(t, err)
			require.Equal(t, text, decoded.Call.Items[0].ToolCall.Arguments)
			_, native, err := openresponses.DecodeHTTPCreateRequest(body, openresponses.DefaultLimits())
			require.NoError(t, err)
			native.Route.Selector = "or:m"
			direct := aipapi.CloneCall(*decoded.Call)
			for path, call := range []aipapi.Call{*decoded.Call, native, direct} {
				ex := argumentTextExecutor(t, provider)
				var stream aipapi.EventStream
				if path == 2 {
					stream, err = ex.Backends["or"].Open(t.Context(), call, routing.AttemptCandidate{Primary: routing.Primary{Backend: "or", Model: "m"}})
				} else {
					stream, err = ex.Execute(t.Context(), &call)
				}
				require.NoError(t, err)
				terminal := false
				for {
					event, err := stream.Recv(t.Context())
					if err == io.EOF {
						break
					}
					require.NoError(t, err)
					if event.Kind == aipapi.EventResponseFinished {
						terminal = true
						require.Equal(t, "completed", event.ResponseStatus)
					}
				}
				require.NoError(t, stream.Close())
				require.True(t, terminal, "must observe a provider terminal")
				got := <-requests
				toolIndex := 0
				if path == 1 {
					require.Empty(t, got.Instructions)
					require.Len(t, got.Input, 2)
					require.Equal(t, "system", got.Input[0].Role)
					require.Len(t, got.Input[0].Content, 1)
					require.Equal(t, "active", got.Input[0].Content[0].Text)
					toolIndex = 1
				} else {
					require.Equal(t, "active", got.Instructions)
					require.Len(t, got.Input, 1)
				}
				require.Equal(t, text, got.Input[toolIndex].Arguments)
				require.Equal(t, "c", got.Input[toolIndex].CallID)
			}
			if json.Valid([]byte(text)) {
				legacy := aipapi.Call{Route: aipapi.RouteIntent{Selector: "or:m"}, Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("active")}}}, Messages: []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, ToolCallID: "c", ToolName: "work", Content: []byte(text)}}}}}
				stream, err := argumentTextExecutor(t, provider).Execute(t.Context(), &legacy)
				require.NoError(t, err)
				finished := false
				for {
					event, err := stream.Recv(t.Context())
					if err == io.EOF {
						break
					}
					require.NoError(t, err)
					finished = finished || event.Kind == aipapi.EventResponseFinished
				}
				require.NoError(t, stream.Close())
				require.True(t, finished)
				got := <-requests
				require.Len(t, got.Input, 2)
				require.Equal(t, "system", got.Input[0].Role)
				require.Equal(t, "active", got.Input[0].Content[0].Text)
				require.Equal(t, text, got.Input[1].Arguments)
			}
		})
	}
}

func TestToolArgumentText_InvalidUTF8NeverReachesProvider(t *testing.T) {
	var opens atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		opens.Add(1)
		http.Error(w, "unexpected provider call", 500)
	}))
	defer provider.Close()
	ex := argumentTextExecutor(t, provider)
	call := aipapi.Call{Route: aipapi.RouteIntent{Selector: "or:m"}, Items: []aipapi.Item{{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "work", Arguments: string([]byte{0xff})}}}}
	stream, err := ex.Execute(t.Context(), &call)
	require.Error(t, err)
	require.Nil(t, stream)
	var invalid *aipapi.ValidationError
	require.ErrorAs(t, err, &invalid)
	direct, err := ex.Backends["or"].Open(t.Context(), call, routing.AttemptCandidate{Primary: routing.Primary{Backend: "or", Model: "m"}})
	require.ErrorAs(t, err, &invalid)
	require.Nil(t, direct)
	body := []byte(`{"model":"m","input":[{"type":"function_call","call_id":"c","name":"work","arguments":"`)
	body = append(body, 0xff)
	body = append(body, []byte(`"}]}`)...)
	_, err = openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "or:m"})
	require.Error(t, err)
	require.Zero(t, opens.Load())
}

func TestToolArgumentText_FileReopenMountedResultOnlyReplay(t *testing.T) {
	for i, text := range []string{"opaque {", "", " \t\r\n", `"{\"path\":\"secret\"}"`, " null "} {
		t.Run([]string{"opaque", "empty", "whitespace", "quoted", "null"}[i], func(t *testing.T) {
			var opens atomic.Int32
			requests := make(chan argumentTextRequest, 2)
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var got argumentTextRequest
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					http.Error(w, err.Error(), 400)
					return
				}
				requests <- got
				n := opens.Add(1)
				output := []any{map[string]any{"type": "message", "id": "msg_out", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "done", "annotations": []any{}}}}}
				if n == 1 {
					output = append(output, map[string]any{"type": "function_call", "id": "fc_out", "call_id": "out", "name": "work", "arguments": text, "status": "completed"})
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "resp_provider", "object": "response", "status": "completed", "model": "m", "output": output})
			}))
			defer provider.Close()
			path := filepath.Join(tempdir.Canonical(t), "continuation.json")
			store, err := filestore.NewFileStore(path, aipcont.DefaultStorageLimits())
			require.NoError(t, err)
			defer func() { _ = store.Close() }()
			owner := aipcont.Scope{TenantID: "tenant", PrincipalID: "alice"}
			h := &openairesponses.Handler{Exec: argumentTextExecutor(t, provider), DefaultRouteSelector: "or:m", ContinuationStore: store}
			serve := func(body string, principal string) *httptest.ResponseRecorder {
				t.Helper()
				ctx := scope.WithScope(t.Context(), scope.PrincipalScopeView{TenantID: scope.Known(owner.TenantID), PrincipalID: scope.Known(principal), Origin: scope.OriginClient})
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				out := httptest.NewRecorder()
				h.ServeHTTP(out, req)
				return out
			}
			arg, err := json.Marshal(text)
			require.NoError(t, err)
			first := serve(`{"model":"m","store":true,"instructions":"old","input":[{"type":"function_call","call_id":"c","name":"work","arguments":`+string(arg)+`},{"type":"function_call_output","call_id":"c","output":""}]}`, "alice")
			require.Equal(t, http.StatusOK, first.Code, first.Body.String())
			var response struct {
				ID, Status string
				Store      bool
			}
			require.NoError(t, json.Unmarshal(first.Body.Bytes(), &response))
			require.True(t, response.Store)
			require.Equal(t, "completed", response.Status)
			require.Equal(t, text, (<-requests).Input[0].Arguments)
			id := aipcont.ResponseID("resp_" + strings.TrimPrefix(response.ID, "resp_aip_s_"))
			require.NoError(t, store.Close())
			store, err = filestore.NewFileStore(path, aipcont.DefaultStorageLimits())
			require.NoError(t, err)
			saved, err := store.Get(t.Context(), owner, id)
			require.NoError(t, err)
			require.Len(t, saved.InputItems, 2)
			require.Len(t, saved.OutputItems, 2)
			require.Equal(t, text, saved.InputItems[0].ToolCall.Arguments)
			require.Equal(t, "done", saved.OutputItems[0].Content[0].Text)
			require.Equal(t, text, saved.OutputItems[1].ToolCall.Arguments)
			trajectory, err := aipcont.Materialize(t.Context(), aipcont.MaterializeInput{Store: store, Scope: owner, StartID: id})
			require.NoError(t, err)
			require.Len(t, trajectory.Items, 4, "instructions must stay out of stored history")
			require.Equal(t, text, trajectory.Items[3].ToolCall.Arguments)
			h = &openairesponses.Handler{Exec: argumentTextExecutor(t, provider), DefaultRouteSelector: "or:m", ContinuationStore: store}
			next := `{"model":"m","store":true,"instructions":"new","previous_response_id":"` + response.ID + `","input":[{"type":"function_call_output","call_id":"out","output":""}]}`
			denied := serve(next, "bob")
			require.Equal(t, http.StatusBadRequest, denied.Code, denied.Body.String())
			require.Contains(t, denied.Body.String(), `"code":"previous_response_not_found"`)
			orphan := serve(`{"model":"m","input":[{"type":"function_call_output","call_id":"out","output":""}]}`, "alice")
			require.Equal(t, http.StatusBadRequest, orphan.Code, orphan.Body.String())
			require.EqualValues(t, 1, opens.Load(), "invalid parents/orphans must do no provider I/O")
			second := serve(next, "alice")
			require.Equal(t, http.StatusOK, second.Code, second.Body.String())
			var terminal struct{ Status string }
			require.NoError(t, json.Unmarshal(second.Body.Bytes(), &terminal))
			require.Equal(t, "completed", terminal.Status)
			replay := <-requests
			require.Equal(t, "new", replay.Instructions)
			require.Len(t, replay.Input, 5)
			require.Equal(t, text, replay.Input[0].Arguments)
			require.Equal(t, "done", replay.Input[2].Content[0].Text)
			require.Equal(t, text, replay.Input[3].Arguments)
			require.Equal(t, "out", replay.Input[4].CallID)
			require.Equal(t, "function_call_output", replay.Input[4].Type)
			require.Empty(t, replay.Input[4].Output)
			require.EqualValues(t, 2, opens.Load())
		})
	}
}
