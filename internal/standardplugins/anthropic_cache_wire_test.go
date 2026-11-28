package standardplugins

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/identity"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/b2bualineage"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	sessionapp "github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/infra/metrics"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	anthropicfrontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"gopkg.in/yaml.v3"
)

const cacheWireModel = "claude-sonnet-4-6"

const (
	cacheWireDefault = `{"type":"ephemeral"}`
	cacheWire5m      = `{"type":"ephemeral","ttl":"5m"}`
	cacheWire1h      = `{"type":"ephemeral","ttl":"1h"}`
)

type cacheWireTransport func(*http.Request) (*http.Response, error)

func (f cacheWireTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type cacheWireSend struct {
	endpoint string
	key      string
	control  json.RawMessage
}

func cacheWireProvider(t *testing.T, status int, sent *[]cacheWireSend) *http.Client {
	t.Helper()
	return &http.Client{Transport: cacheWireTransport(func(r *http.Request) (*http.Response, error) {
		defer func() { _ = r.Body.Close() }()
		var wire struct {
			CacheControl json.RawMessage `json:"cache_control"`
			Messages     []struct {
				Content []struct {
					Text         string
					CacheControl json.RawMessage `json:"cache_control"`
				}
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
			return nil, fmt.Errorf("decode provider request: %w", err)
		}
		if r.URL.Path != "/v1/messages" || len(wire.Messages) != 1 || len(wire.Messages[0].Content) != 1 || wire.Messages[0].Content[0].Text != "stable prefix" {
			t.Error("provider path or message changed")
		} else if len(wire.Messages[0].Content[0].CacheControl) != 0 {
			t.Error("forwarded unsupported block breakpoint")
		}
		*sent = append(*sent, cacheWireSend{r.URL.Host, r.Header.Get("x-api-key"), wire.CacheControl})
		mediaType, body := "text/event-stream", cacheWireStream
		if status != http.StatusOK {
			mediaType, body = "application/json", `{"type":"error","error":{"type":"overloaded_error","message":"try another provider"}}`
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {mediaType}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
}

func cacheWireBackend(t *testing.T, client *http.Client, ttl string) execbackend.Backend {
	t.Helper()
	raw := "sdk_max_retries: 0\n"
	if ttl != "" {
		raw += "cache_enrollment: automatic\ncache_ttl: " + ttl + "\n"
	}
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &node); err != nil {
		t.Fatal(err)
	}
	be, err := backendAnthropic(node, client, UpstreamAPIKeys{Anthropic: []string{"test-auth"}}, identity.Config{})
	if err != nil {
		t.Fatal(err)
	}
	return be
}

func cacheWireRequest(t *testing.T, backends map[string]execbackend.Backend, selector, policy, top, block string) (*httptest.ResponseRecorder, string, *prometheus.Registry) {
	t.Helper()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e := runtime.TestExecutor()
	e.Backends, e.Store, e.Log = backends, store, logger
	e.Bus = hooks.New(hooks.Config{})
	registry := prometheus.NewRegistry()
	e.Metrics = metrics.NewExecutorPromSink(metrics.RegisterExecutorProm(registry))
	key := bytes.Repeat([]byte{1}, 32)
	e.SecureSession, err = sessionapp.NewManager(memory.New(memory.Options{SimulateDurable: true}), sessionapp.NewRandGenerator(key), b2bualineage.New(store), sessionapp.ManagerConfig{
		FingerprintKey: key, StoreDurable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.SyntheticLocalPrincipal = true
	var cfgNode yaml.Node
	if policy != "serve" {
		if err := yaml.Unmarshal([]byte(fmt.Sprintf("cache_control_policy: %q\n", policy)), &cfgNode); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := anthropicfrontend.DecodeConfig(cfgNode)
	if err != nil {
		t.Fatal(err)
	}
	h := &anthropicfrontend.Handler{Exec: e, DefaultRouteSelector: selector, Config: cfg, Log: logger}
	if top != "" {
		top = `,"cache_control":` + top
	}
	if block != "" {
		block = `,"cache_control":` + block
	}
	body := fmt.Sprintf(`{"model":%q,"max_tokens":32,"messages":[{"role":"user","content":[{"type":"text","text":"stable prefix"%s}]}]%s}`,
		cacheWireModel, block, top)
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Anthropic-Version", "2023-06-01")
	h.ServeHTTP(w, req)
	return w, logs.String(), registry
}

func assertCacheWireControl(t *testing.T, got json.RawMessage, want string) {
	t.Helper()
	if want == "" {
		if len(got) != 0 {
			t.Fatalf("expected no cache_control, got %s", got)
		}
		return
	}
	var a, b map[string]string
	if err := json.Unmarshal(got, &a); err != nil {
		t.Fatalf("invalid or missing cache_control: %s: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &b); err != nil {
		t.Fatal(err)
	}
	if len(a) != len(b) || a["type"] != b["type"] || a["ttl"] != b["ttl"] {
		t.Fatalf("cache_control = %s, want %s", got, want)
	}
}

func TestAnthropicCacheEnrollmentWire(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, operatorTTL, client, want string
		noAuth                          bool
	}{
		{name: "disabled"},
		{name: "null without enrollment", client: "null"},
		{name: "null with operator enrollment", operatorTTL: "1h", client: "null", want: cacheWire1h},
		{name: "operator 5m", operatorTTL: "5m", want: cacheWire5m},
		{name: "operator 1h", operatorTTL: "1h", want: cacheWire1h},
		{name: "client default vs operator 1h", operatorTTL: "1h", client: cacheWireDefault, want: cacheWireDefault},
		{name: "client 5m vs operator 1h", operatorTTL: "1h", client: cacheWire5m, want: cacheWire5m},
		{name: "client 1h vs operator 5m", operatorTTL: "5m", client: cacheWire1h, want: cacheWire1h},
		{name: "client 1h without enrollment", client: cacheWire1h, want: cacheWire1h},
		{name: "no-auth operator", operatorTTL: "1h", want: cacheWire1h, noAuth: true},
		{name: "no-auth client default vs operator 1h", operatorTTL: "1h", client: cacheWireDefault, want: cacheWireDefault, noAuth: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []cacheWireSend
			client := cacheWireProvider(t, http.StatusOK, &sent)
			wantKey, wantEndpoint := "test-auth", "api.anthropic.com"
			var be execbackend.Backend
			if tc.noAuth {
				wantKey, wantEndpoint = "", "mock.invalid"
				be = anthropicmessages.NewBackend(anthropicmessages.Config{
					BaseURL: "https://mock.invalid", HTTPClient: client, CompatibleModeAuth: true,
					SupportsClientAutomaticCacheControl: true, CacheEnrollment: "automatic", CacheTTL: tc.operatorTTL, SDKMaxRetries: new(0),
				})
			} else {
				be = cacheWireBackend(t, client, tc.operatorTTL)
			}
			w, logs, _ := cacheWireRequest(t, map[string]execbackend.Backend{"anthropic": be}, "anthropic:"+cacheWireModel, "serve", tc.client, "")
			if w.Code != http.StatusOK || len(sent) != 1 || sent[0].key != wantKey || sent[0].endpoint != wantEndpoint {
				t.Fatalf("status=%d sends=%d body=%s logs=%s", w.Code, len(sent), w.Body, logs)
			}
			assertCacheWireControl(t, sent[0].control, tc.want)
		})
	}
}

func TestAnthropicCachePolicyWire(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, policy, selector string
		status                 int
		want                   []string
		degraded               bool
	}{
		{"incapable serve", "serve", "compatible", http.StatusOK, []string{""}, true},
		{"incapable reject", "reject", "compatible", http.StatusBadRequest, nil, false},
		{"degraded candidate then native", "serve", "compatible|anthropic", http.StatusOK, []string{"", cacheWire1h}, true},
		{"strict skips incapable", "reject", "compatible|anthropic", http.StatusOK, []string{cacheWire1h}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []cacheWireSend
			compatStatus := http.StatusOK
			if strings.Contains(tc.selector, "|") {
				compatStatus = http.StatusInternalServerError
			}
			be := cacheWireBackend(t, cacheWireProvider(t, http.StatusOK, &sent), "5m")
			compat := anthropicmessages.NewBackend(anthropicmessages.Config{
				BackendID: "compatible", BaseURL: "https://compatible.invalid", APIKey: "test-compat",
				HTTPClient: cacheWireProvider(t, compatStatus, &sent), SDKMaxRetries: new(0),
			})
			leaves := strings.Split(tc.selector, "|")
			for i := range leaves {
				leaves[i] += ":" + cacheWireModel
			}
			w, logs, registry := cacheWireRequest(t, map[string]execbackend.Backend{"anthropic": be, "compatible": compat}, strings.Join(leaves, "|"), tc.policy, cacheWire1h, "")
			if w.Code != tc.status || len(sent) != len(tc.want) {
				t.Fatalf("status=%d sends=%d, want %d and %d; body=%s logs=%s", w.Code, len(sent), tc.status, len(tc.want), w.Body, logs)
			}
			for i, want := range tc.want {
				assertCacheWireControl(t, sent[i].control, want)
			}
			class := "automatic_cache_control_unsupported"
			if reported := strings.Count(logs, class); tc.degraded && reported != 1 {
				t.Fatalf("wanted one %s degradation notice, got %d: %s", class, reported, logs)
			} else if !tc.degraded && reported != 0 {
				t.Fatalf("unexpected degradation in strict mode: %s", logs)
			}
			const metric = "aip_protocol_field_degradations_total"
			var expected string
			if tc.degraded {
				expected = `# HELP aip_protocol_field_degradations_total Protocol request fields lost during adaptation (bounded field, protocol, reason, and policy).
# TYPE aip_protocol_field_degradations_total counter
aip_protocol_field_degradations_total{field="cache_control",policy="serve",protocol="anthropic",reason="automatic_cache_control_unsupported"} 1
`
			}
			if err := testutil.GatherAndCompare(registry, strings.NewReader(expected), metric); err != nil {
				t.Error(err)
			}
			const warning = "level=WARN msg=protocol_field_degraded"
			wantWarnings := 0
			if tc.degraded {
				wantWarnings = 1
			}
			if got := strings.Count(logs, warning); got != wantWarnings {
				t.Fatalf("wanted %d protocol degradation warnings, got %d: %s", wantWarnings, got, logs)
			}
			if tc.degraded {
				_, line, _ := strings.Cut(logs, warning)
				line, _, _ = strings.Cut(line, "\n")
				for _, want := range []string{"field=cache_control", "policy=serve", "protocol=anthropic", "reason=" + class, "decision=downgrade", "backend=compatible", "phase=initial_admission", "candidate_key=", "call_id="} {
					if !strings.Contains(line, want) {
						t.Errorf("missing %q on warning %s", want, line)
					}
				}
				for _, value := range []string{"stable prefix", "test-compat", "1h"} {
					if strings.Contains(line, value) {
						t.Errorf("warning includes request data %q: %s", value, line)
					}
				}
			}
		})
	}
}

const cacheWireStream = `event: message_start
data: {"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"usage":{"input_tokens":100,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"ok"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}

event: message_stop
data: {"type":"message_stop"}

`
