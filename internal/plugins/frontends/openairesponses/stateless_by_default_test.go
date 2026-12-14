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
	refbackend "github.com/aiproxer/aiproxer/internal/refbackend/openairesponses"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type statelessEnvelope struct {
	Object string
	Status string
	ID     string
	Store  *bool
	Error  struct {
		Type  string
		Code  string
		Param string
	}
}

func mountStatelessByDefault(t *testing.T, cfgYAML string, noOptOut bool) (*http.ServeMux, func() []string, *bytes.Buffer) {
	t.Helper()

	var mu sync.Mutex
	var bodies []string
	upstream := httptest.NewServer(refbackend.NewHandler(refbackend.Config{
		OnRequestBody: func(body []byte) {
			mu.Lock()
			bodies = append(bodies, string(body))
			mu.Unlock()
		},
	}))
	t.Cleanup(upstream.Close)

	var node yaml.Node
	if cfgYAML != "" {
		require.NoError(t, yaml.Unmarshal([]byte(cfgYAML), &node))
	}
	var logs bytes.Buffer
	var outgoing sync.Map
	ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOpaqueExtensions), "unused", &outgoing)
	ex.Log = slog.New(slog.NewTextHandler(&logs, nil))
	if !noOptOut {
		ex.Backends["stub"] = backend.New(backend.Config{BaseURL: upstream.URL + "/v1", APIKey: "sk-test"})
	}
	store := aipcont.NewMemoryStore()
	t.Cleanup(func() { _ = store.Close() })
	mux := http.NewServeMux()
	require.NoError(t, front.Mount(mux, aipsdk.FrontendMountOptions{
		Exec: &lane1CreateExecutor{canonicalExecFunc: ex.Execute}, DefaultRoute: "stub:gpt-4o-mini",
		ContinuationStore: store, PluginCfg: node,
		Log: slog.New(slog.NewTextHandler(&logs, nil)),
	}))
	sentBodies := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), bodies...)
	}
	return mux, sentBodies, &logs
}

func postStatelessResponses(t *testing.T, mux *http.ServeMux, body string, owned bool) (*httptest.ResponseRecorder, statelessEnvelope) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if owned {
		req = req.WithContext(scope.WithScope(req.Context(), scope.PrincipalScopeView{
			TenantID: scope.Known("tenant"), PrincipalID: scope.Known("alice"), Origin: scope.OriginClient,
		}))
	}
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	var envelope statelessEnvelope
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &envelope), "%s", rr.Body)
	return rr, envelope
}

func sentStore(t *testing.T, bodies []string, i int) *bool {
	t.Helper()
	require.Greater(t, len(bodies), i, "no upstream body %d", i)
	var sent struct{ Store *bool }
	require.NoError(t, json.Unmarshal([]byte(bodies[i]), &sent), "%s", bodies[i])
	return sent.Store
}

func TestMountedResponses_StatelessByDefault(t *testing.T) {
	t.Parallel()
	const prompt = "stateless-default-private-prompt"

	t.Run("omitted store is not retained", func(t *testing.T) {
		t.Parallel()
		mux, bodies, logs := mountStatelessByDefault(t, "stateless_by_default: true", false)
		rr, envelope := postStatelessResponses(t, mux, `{"model":"gpt-4o-mini","input":"`+prompt+`"}`, true)

		require.Equal(t, http.StatusOK, rr.Code, "%s", rr.Body)
		require.NotNil(t, envelope.Store)
		assert.False(t, *envelope.Store)
		assert.False(t, strings.HasPrefix(envelope.ID, "resp_aip_s_"), "response must not carry a proxy-stored ID: %s", envelope.ID)
		sent := sentStore(t, bodies(), 0)
		require.NotNil(t, sent, "backend must be asked store=false")
		assert.False(t, *sent)
		assert.Contains(t, logs.String(), "reason=stateless_by_default")
		assert.NotContains(t, logs.String(), prompt)
	})

	t.Run("explicit store true still stored", func(t *testing.T) {
		t.Parallel()
		mux, bodies, logs := mountStatelessByDefault(t, "stateless_by_default: true", false)
		rr, envelope := postStatelessResponses(t, mux, `{"model":"gpt-4o-mini","input":"`+prompt+`","store":true}`, true)

		require.Equal(t, http.StatusOK, rr.Code, "%s", rr.Body)
		require.NotNil(t, envelope.Store)
		assert.True(t, *envelope.Store)
		assert.True(t, strings.HasPrefix(envelope.ID, "resp_aip_s_"), "response ID = %s, want stored prefix", envelope.ID)
		assert.Nil(t, sentStore(t, bodies(), 0))
		assert.NotContains(t, logs.String(), "reason=stateless_by_default")
	})

	t.Run("explicit store false unchanged", func(t *testing.T) {
		t.Parallel()
		mux, bodies, logs := mountStatelessByDefault(t, "stateless_by_default: true", false)
		rr, envelope := postStatelessResponses(t, mux, `{"model":"gpt-4o-mini","input":"`+prompt+`","store":false}`, true)

		require.Equal(t, http.StatusOK, rr.Code, "%s", rr.Body)
		require.NotNil(t, envelope.Store)
		assert.False(t, *envelope.Store)
		assert.False(t, strings.HasPrefix(envelope.ID, "resp_aip_s_"))
		sent := sentStore(t, bodies(), 0)
		require.NotNil(t, sent)
		assert.False(t, *sent)
		assert.NotContains(t, logs.String(), "reason=stateless_by_default")
	})

	t.Run("previous response still continues", func(t *testing.T) {
		t.Parallel()
		mux, bodies, _ := mountStatelessByDefault(t, "stateless_by_default: true", false)
		rr, first := postStatelessResponses(t, mux, `{"model":"gpt-4o-mini","input":"`+prompt+`","store":true}`, true)
		require.Equal(t, http.StatusOK, rr.Code, "%s", rr.Body)
		require.True(t, strings.HasPrefix(first.ID, "resp_aip_s_"), "first ID = %s", first.ID)

		rr, second := postStatelessResponses(t, mux, `{"model":"gpt-4o-mini","input":"second turn","previous_response_id":"`+first.ID+`"}`, true)
		require.Equal(t, http.StatusOK, rr.Code, "%s", rr.Body)
		assert.True(t, strings.HasPrefix(second.ID, "resp_aip_s_"), "second ID = %s", second.ID)
		assert.NotEqual(t, first.ID, second.ID)
		assert.Contains(t, bodies()[1], prompt, "trajectory must be materialized into the second request")
	})

	t.Run("policy off keeps omitted stored", func(t *testing.T) {
		t.Parallel()
		mux, bodies, logs := mountStatelessByDefault(t, "", false)
		rr, envelope := postStatelessResponses(t, mux, `{"model":"gpt-4o-mini","input":"`+prompt+`"}`, true)

		require.Equal(t, http.StatusOK, rr.Code, "%s", rr.Body)
		assert.True(t, strings.HasPrefix(envelope.ID, "resp_aip_s_"), "response ID = %s, want stored prefix", envelope.ID)
		assert.Nil(t, sentStore(t, bodies(), 0))
		assert.NotContains(t, logs.String(), "reason=stateless_by_default")
	})

	t.Run("unauthenticated omitted unchanged", func(t *testing.T) {
		t.Parallel()
		mux, bodies, logs := mountStatelessByDefault(t, "stateless_by_default: true", false)
		rr, _ := postStatelessResponses(t, mux, `{"model":"gpt-4o-mini","input":"`+prompt+`"}`, false)

		require.Equal(t, http.StatusOK, rr.Code, "%s", rr.Body)
		assert.Nil(t, sentStore(t, bodies(), 0), "backend default applies without a principal")
		assert.NotContains(t, logs.String(), "reason=stateless_by_default")
	})

	t.Run("route without opt-out serves omitted with logged degradation", func(t *testing.T) {
		t.Parallel()
		mux, _, logs := mountStatelessByDefault(t, "stateless_by_default: true", true)
		rr, envelope := postStatelessResponses(t, mux, `{"model":"gpt-4o-mini","input":"`+prompt+`"}`, true)

		require.Equal(t, http.StatusOK, rr.Code, "%s", rr.Body)
		require.NotNil(t, envelope.Store)
		assert.False(t, *envelope.Store)
		assert.False(t, strings.HasPrefix(envelope.ID, "resp_aip_s_"))
		assert.Contains(t, logs.String(), "reason=stateless_by_default")
		assert.Contains(t, logs.String(), "reason=store_not_forwarded")
		assert.NotContains(t, logs.String(), prompt)
	})

	t.Run("null store is not retained", func(t *testing.T) {
		t.Parallel()
		mux, bodies, logs := mountStatelessByDefault(t, "stateless_by_default: true", false)
		rr, envelope := postStatelessResponses(t, mux, `{"model":"gpt-4o-mini","input":"`+prompt+`","store":null}`, true)

		require.Equal(t, http.StatusOK, rr.Code, "%s", rr.Body)
		require.NotNil(t, envelope.Store)
		assert.False(t, *envelope.Store)
		assert.False(t, strings.HasPrefix(envelope.ID, "resp_aip_s_"))
		sent := sentStore(t, bodies(), 0)
		require.NotNil(t, sent)
		assert.False(t, *sent)
		assert.Contains(t, logs.String(), "reason=stateless_by_default")
	})

	t.Run("stateless codex projects synthesized false", func(t *testing.T) {
		t.Parallel()
		mux, bodies, _ := mountStatelessByDefault(t, "stateless_by_default: true\nstateless_codex: true", false)
		rr, envelope := postStatelessResponses(t, mux, `{"model":"gpt-4o-mini","input":"`+prompt+`","prompt_cache_key":"pc-probe-123"}`, true)

		require.Equal(t, http.StatusOK, rr.Code, "%s", rr.Body)
		require.NotNil(t, envelope.Store)
		assert.False(t, *envelope.Store)
		assert.NotContains(t, bodies()[0], "pc-probe-123")
	})

	t.Run("stateless codex projects degraded unauthenticated store", func(t *testing.T) {
		t.Parallel()
		mux, bodies, _ := mountStatelessByDefault(t, "stateless_codex: true", false)
		rr, envelope := postStatelessResponses(t, mux, `{"model":"gpt-4o-mini","input":"`+prompt+`","store":true,"prompt_cache_key":"pc-probe-456"}`, false)

		require.Equal(t, http.StatusOK, rr.Code, "%s", rr.Body)
		require.NotNil(t, envelope.Store)
		assert.False(t, *envelope.Store)
		assert.NotContains(t, bodies()[0], "pc-probe-456")
	})

	t.Run("streaming reports store false from first event", func(t *testing.T) {
		t.Parallel()
		mux, _, _ := mountStatelessByDefault(t, "stateless_by_default: true", false)
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-4o-mini","input":"`+prompt+`","stream":true}`))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(scope.WithScope(req.Context(), scope.PrincipalScopeView{
			TenantID: scope.Known("tenant"), PrincipalID: scope.Known("alice"), Origin: scope.OriginClient,
		}))
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)

		require.Equal(t, http.StatusOK, rr.Code, "%s", rr.Body)
		var created string
		for _, line := range strings.Split(rr.Body.String(), "\n") {
			if strings.Contains(line, `"type":"response.created"`) {
				created = line
				break
			}
		}
		require.NotEmpty(t, created, "no response.created event in %q", rr.Body.String())
		assert.Contains(t, created, `"store":false`)
	})
}
