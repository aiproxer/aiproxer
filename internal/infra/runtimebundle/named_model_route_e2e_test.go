package runtimebundle_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
)

func TestNamedModelRoute(t *testing.T) {
	t.Parallel()

	var primaryCalls, alternateCalls atomic.Int32
	var refuseUpstream atomic.Bool
	serve := func(t *testing.T, models string, calls *atomic.Int32) *httptest.Server {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, models)
			case "/v1/chat/completions":
				calls.Add(1)
				var req struct{ Model string }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Errorf("decode upstream request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if refuseUpstream.Load() {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = fmt.Fprint(w, `{"error":{"type":"invalid_request_error","message":"upstream refused the request"}}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-fixture\",\"object\":\"chat.completion.chunk\",\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\ndata: [DONE]\n\n", req.Model)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(server.Close)
		return server
	}

	const literalModel = "versioned?temperature=0.2"
	primary := serve(t, `{"object":"list","data":[{"id":"good-a"},{"id":"shared"}]}`, &primaryCalls)
	alternate := serve(t, `{"object":"list","data":[{"id":"model-x"},{"id":"shared"},{"id":"versioned?temperature=0.2"}]}`, &alternateCalls)
	for _, policy := range []string{"default", "reject"} {
		t.Run(policy, func(t *testing.T) {
			logs := &syncLogBuffer{}
			const config = `server:
  address: "127.0.0.1:0"
  large_payload_fast_path:
    enabled: true
    threshold_bytes: 4096
    memory_spool_bytes: 32768
    max_inflight_spool_bytes: 1048576
    max_semantic_fact_bytes: 65536
    spool_dir: %q
routing:
  max_attempts: 2
  default_route: "wire-backend:good-a | alt-backend:model-x"
  unknown_model: %s
model_aliases:
  - pattern: "^friendly$"
    replacement: "alt-backend:model-x"
  - pattern: "^alt-backend:(alt-backend/)?model-x$"
    replacement: "wire-backend:good-a"
  - pattern: "^shared$"
    replacement: "alt-backend:model-x"
continuity:
  in_memory: true
  store: memory
logging:
  level: warn
  format: json
observability:
  metrics:
    enabled: true
    path: /metrics
plugins:
  frontends: [{id: openai-legacy, enabled: true}]
  backends:
    - kind: custom-openai-legacy-compatible
      id: wire-backend
      enabled: true
      config: {backend_prefix: wire-backend, base_url: %q}
    - kind: custom-openai-legacy-compatible
      id: alt-backend
      enabled: true
      config: {backend_prefix: alt-backend, base_url: %q}
`
			cfgPath := filepath.Join(t.TempDir(), "route.yaml")
			if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf(config, t.TempDir(), policy, primary.URL+"/v1", alternate.URL+"/v1")), 0o600); err != nil {
				t.Fatal(err)
			}
			host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
				ConfigPath: cfgPath, Mandatory: aipsdk.StandardDistributionRequirements(),
				LogWriter: logs, HandlerComposer: stdhttp.ComposeStandardHTTP,
			})
			if err != nil {
				t.Fatal(err)
			}
			hostServeCleanup(t, host)
			list := modelsListFromHandler(t.Context(), t, host.HTTPHandler())
			ids := modelIDs(list)
			for _, id := range []string{
				"alt-backend:alt-backend/model-x", "alt-backend/model-x", "model-x",
				"wire-backend:wire-backend/good-a", "wire-backend/good-a", "good-a",
			} {
				if !containsModelID(ids, id) {
					t.Errorf("GET /v1/models omitted routable model %q from %v", id, ids)
				}
			}
			for _, id := range []string{"shared", literalModel, "alt-backend/" + literalModel} {
				if containsModelID(ids, id) {
					t.Errorf("GET /v1/models listed bare ID %q without an exact route: %v", id, ids)
				}
			}
			const pinnedVersioned = "alt-backend:alt-backend/" + literalModel
			if !containsModelID(ids, pinnedVersioned) {
				t.Errorf("GET /v1/models omitted existing pinned model %q from %v", pinnedVersioned, ids)
			}
			requestBody := func(body, route string) (*httptest.ResponseRecorder, int32, int32) {
				beforePrimary, beforeAlternate := primaryCalls.Load(), alternateCalls.Load()
				req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				if route != "" {
					req.Header.Set(aipsdk.HeaderRoute, route)
				}
				rec := httptest.NewRecorder()
				host.HTTPHandler().ServeHTTP(rec, req)
				return rec, primaryCalls.Load() - beforePrimary, alternateCalls.Load() - beforeAlternate
			}
			requestWithFields := func(model, route, input, fields string) (*httptest.ResponseRecorder, int32, int32) {
				return requestBody(fmt.Sprintf(`{"model":%q,"stream":true,"messages":[{"role":"user","content":%q}]%s}`, model, input, fields), route)
			}
			request := func(model, route, input string) (*httptest.ResponseRecorder, int32, int32) {
				return requestWithFields(model, route, input, "")
			}
			for _, model := range []string{"model-x", "alt-backend/model-x", "friendly"} {
				rec, a, b := request(model, "", "hi")
				if rec.Code != http.StatusOK || a != 0 || b != 1 {
					t.Errorf("%q returned %d with primary=%d alternate=%d: %s", model, rec.Code, a, b, rec.Body)
				}
			}
			if rec, a, b := request("model-x", "", strings.Repeat("a", 8<<10)); rec.Code != http.StatusOK || a != 0 || b != 1 {
				t.Errorf("retained bare model returned %d with primary=%d alternate=%d: %s", rec.Code, a, b, rec.Body)
			}
			for _, size := range []int{8, 8 << 10} {
				rec, a, b := requestWithFields("model-x", "", strings.Repeat("a", size), `,"MODEL":"good-a"`)
				if rec.Code != http.StatusOK || a != 0 || b != 1 {
					t.Errorf("model shadow at %d bytes returned %d with primary=%d alternate=%d: %s", size, rec.Code, a, b, rec.Body)
				}
			}
			rec, a, b := request("missing", "wire-backend:good-a", "hi")
			if rec.Code != http.StatusOK || a != 1 || b != 0 {
				t.Fatalf("route header override returned %d with primary=%d alternate=%d: %s", rec.Code, a, b, rec.Body)
			}
			if policy == "reject" {
				for _, model := range []string{"missing", "shared", literalModel} {
					rec, a, b := request(model, "", "hi")
					if rec.Code != http.StatusNotFound || a != 0 || b != 0 || !strings.Contains(rec.Body.String(), `"code":"model_not_found"`) {
						t.Errorf("strict %q returned %d with primary=%d alternate=%d: %s", model, rec.Code, a, b, rec.Body)
					}
				}
				return
			}
			if rec, a, b := request("shared", "", "hi"); rec.Code != http.StatusOK || a != 1 || b != 0 {
				t.Errorf("ambiguous fallback returned %d with primary=%d alternate=%d: %s", rec.Code, a, b, rec.Body)
			}
			rec, a, b = request("missing", "", "hi")
			if rec.Code != http.StatusOK || a != 1 || b != 0 {
				t.Fatalf("unknown fallback returned %d with primary=%d alternate=%d: %s", rec.Code, a, b, rec.Body)
			}
			rec, a, b = request(literalModel, "", "hi")
			if rec.Code != http.StatusOK || a != 1 || b != 0 {
				t.Errorf("unroutable bare model returned %d with primary=%d alternate=%d: %s", rec.Code, a, b, rec.Body)
			}
			for _, fields := range []string{
				`"requested_model":"missing","effective_model":"good-a","backend":"wire-backend","reason":"unknown"`,
				`"requested_model":"shared","effective_model":"good-a","backend":"wire-backend","reason":"ambiguous"`,
				`"requested_model":"versioned?temperature=0.2","effective_model":"good-a","backend":"wire-backend","reason":"unroutable"`,
			} {
				if strings.Count(logs.String(), fields) != 1 {
					t.Errorf("expected one fallback report with %s in %s", fields, logs.String())
				}
			}
			metrics := httptest.NewRecorder()
			host.HTTPHandler().ServeHTTP(metrics, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			for _, reason := range []string{"unknown", "ambiguous", "unroutable"} {
				want := fmt.Sprintf(`aip_model_route_fallbacks_total{reason=%q} 1`, reason)
				if !strings.Contains(metrics.Body.String(), want) {
					t.Errorf("missing fallback counter: %s", want)
				}
			}
			rec, a, b = requestBody(`{"model":"missing-local","stream":true,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"function_call":{}}]}`, "")
			if rec.Code < 400 || a != 0 || b != 0 {
				t.Fatalf("local refusal returned %d with primary=%d alternate=%d: %s", rec.Code, a, b, rec.Body)
			}
			if strings.Contains(logs.String(), `"requested_model":"missing-local"`) {
				t.Error("locally rejected fallback was reported as a provider dispatch")
			}
			refuseUpstream.Store(true)
			defer refuseUpstream.Store(false)
			rec, a, b = request("missing-on-refusal", "", "hello")
			if rec.Code < 400 || a != 1 || b != 0 {
				t.Fatalf("failed fallback returned %d with primary=%d alternate=%d: %s", rec.Code, a, b, rec.Body)
			}
			const report = `"requested_model":"missing-on-refusal","effective_model":"good-a","backend":"wire-backend","reason":"unknown"`
			if strings.Count(logs.String(), report) != 1 {
				t.Errorf("expected one report for dispatched failed fallback in %s", logs.String())
			}
			metrics = httptest.NewRecorder()
			host.HTTPHandler().ServeHTTP(metrics, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			if !strings.Contains(metrics.Body.String(), `aip_model_route_fallbacks_total{reason="unknown"} 2`) {
				t.Error("failed fallback dispatch did not increment the unknown-model counter")
			}
		})
	}
}
