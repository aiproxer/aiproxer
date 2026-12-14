package openairesponses_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	front "github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	refbackend "github.com/aiproxer/aiproxer/internal/refbackend/openairesponses"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestMountedResponses_StoreTrueStoragePolicy(t *testing.T) {
	t.Parallel()

	var outgoing sync.Map
	upstream := httptest.NewServer(refbackend.NewHandler(refbackend.Config{
		OnRequestBody: func(body []byte) { outgoing.Store("body", string(body)) },
	}))
	t.Cleanup(upstream.Close)

	for _, tc := range []struct {
		name                              string
		strict, owned, noOptOut           bool
		previousID, errorCode, errorParam string
	}{
		{name: "default"},
		{name: "strict", strict: true, errorCode: "unsupported_parameter", errorParam: "store"},
		{name: "strict authenticated", strict: true, owned: true},
		{name: "continuation requires scope", previousID: "resp_parent", errorCode: "previous_response_not_found", errorParam: "previous_response_id"},
		{name: "backend cannot opt out", noOptOut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var node yaml.Node
			if tc.strict {
				require.NoError(t, yaml.Unmarshal([]byte("strict_store: true"), &node))
			}
			var logs bytes.Buffer
			ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOpaqueExtensions), "unused", &outgoing)
			ex.Log = slog.New(slog.NewTextHandler(&logs, nil))
			if !tc.noOptOut {
				ex.Backends["stub"] = backend.New(backend.Config{BaseURL: upstream.URL + "/v1", APIKey: "sk-test"})
			}
			store := aipcont.NewMemoryStore()
			t.Cleanup(func() { _ = store.Close() })
			wire := &lane1CreateExecutor{canonicalExecFunc: ex.Execute}
			mux := http.NewServeMux()
			require.NoError(t, front.Mount(mux, aipsdk.FrontendMountOptions{
				Exec: wire, DefaultRoute: "stub:gpt-4o-mini", ContinuationStore: store, PluginCfg: node,
				Log: slog.New(slog.NewTextHandler(&logs, nil)),
			}))

			const path = "/v1/responses"
			const prompt = "storage-control-private-prompt"
			body := `{"model":"gpt-4o-mini","input":"` + prompt + `","store":true}`
			if tc.previousID != "" {
				body = `{"model":"gpt-4o-mini","input":"` + prompt + `","store":true,"previous_response_id":"` + tc.previousID + `"}`
			}
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			if tc.owned {
				req = req.WithContext(scope.WithScope(req.Context(), scope.PrincipalScopeView{
					TenantID: scope.Known("tenant"), PrincipalID: scope.Known("alice"), Origin: scope.OriginClient,
				}))
			}
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, req)
			captured, opened := outgoing.LoadAndDelete("body")
			lastRaw, unsupportedOpened := outgoing.LoadAndDelete("last")
			if tc.noOptOut {
				assert.True(t, unsupportedOpened, "stub backend was not opened")
			} else {
				assert.False(t, unsupportedOpened)
			}
			warnings := strings.Count(logs.String(), "reason=store_not_retained")
			var envelope struct {
				Object, Status string
				Store          *bool
				Error          struct{ Type, Code, Param, Message string }
			}
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &envelope), "%s", rr.Body)
			if tc.errorCode != "" {
				assert.Equal(t, http.StatusBadRequest, rr.Code, "%s", rr.Body)
				assert.Equal(t, "invalid_request_error", envelope.Error.Type)
				assert.Equal(t, tc.errorCode, envelope.Error.Code)
				assert.Equal(t, tc.errorParam, envelope.Error.Param)
				assert.False(t, opened)
				assert.Zero(t, warnings)
				return
			}

			require.Equal(t, http.StatusOK, rr.Code, "%s", rr.Body)
			assert.Equal(t, "response", envelope.Object)
			assert.Equal(t, "completed", envelope.Status)
			require.NotNil(t, envelope.Store)
			assert.Equal(t, tc.owned, *envelope.Store)
			if tc.noOptOut {
				call, ok := lastRaw.(aipapi.Call)
				require.True(t, ok, "expected stub-opened canonical call, got %+v", lastRaw)
				_, exactPresent := call.Extensions[openaicontrols.ResponsesStore]
				assert.False(t, exactPresent)
				_, bestPresent := call.Extensions[openaicontrols.BestEffortResponsesStore]
				assert.False(t, bestPresent)
				assert.Equal(t, 1, warnings)
				assert.Contains(t, logs.String(), "reason=store_not_forwarded")
				assert.NotContains(t, logs.String(), prompt)
				return
			}
			raw, ok := captured.(string)
			require.True(t, ok, "no upstream body")
			var sent struct{ Store *bool }
			require.NoError(t, json.Unmarshal([]byte(raw), &sent))
			if tc.owned {
				assert.Nil(t, sent.Store)
				assert.Zero(t, warnings)
				return
			}
			require.NotNil(t, sent.Store)
			assert.False(t, *sent.Store)
			assert.Equal(t, 1, warnings)
			assert.NotContains(t, logs.String(), prompt)
		})
	}
}
