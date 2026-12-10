package standardplugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/b2bualineage"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	sessionapp "github.com/aiproxer/aiproxer/internal/core/securesession/app"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/internal/infra/metrics"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	anthropicfrontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"gopkg.in/yaml.v3"
)

// The runtime fixture is pinned to the actual ingress producer at this revision.
func TestAccountingTransition_ProducerFixtures(t *testing.T) {
	for _, frontend := range []string{"anthropic", "chat"} {
		data, err := os.ReadFile("../core/runtime/testdata/cache-accounting-" + frontend + ".json")
		if err != nil {
			t.Fatal(err)
		}
		var fixture struct {
			Wire       string
			Call       aipapi.Call
			Invocation aipapi.Invocation
		}
		if err := json.Unmarshal(data, &fixture); err != nil {
			t.Fatal(err)
		}
		var call *aipapi.Call
		if frontend == "anthropic" {
			d, err := anthropicfrontend.DecodeMessageRequest([]byte(fixture.Wire), anthropicfrontend.DecodeOptions{RouteSelector: "anthropic:claude-sonnet-4-6"})
			if err != nil {
				t.Fatal(err)
			}
			call = d.Call
		} else {
			d, err := openailegacy.DecodeChatRequest([]byte(fixture.Wire), openailegacy.DecodeOptions{RouteSelector: "anthropic:claude-sonnet-4-6"})
			if err != nil {
				t.Fatal(err)
			}
			call = d.Call
		}
		call.ID = "accounting-transition"
		if err := call.Validate(); err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(call)
		if err != nil {
			t.Fatal(err)
		}
		want, err := json.Marshal(fixture.Call)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) || call.Invocation.Operation != fixture.Invocation.Operation || call.Invocation.DeliveryMode != fixture.Invocation.DeliveryMode {
			t.Fatalf("%s producer no longer matches pinned runtime input", frontend)
		}
	}
}

type orderedWireCountFunc func(context.Context, accountingapp.CountCallInput) (accountingapp.CountResult, error)

func (f orderedWireCountFunc) CountCall(ctx context.Context, in accountingapp.CountCallInput) (accountingapp.CountResult, error) {
	return f(ctx, in)
}

type orderedWireCapture struct {
	mu     sync.Mutex
	bodies [][]byte
	hosts  []string
}

func (c *orderedWireCapture) roundTrip(r *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.bodies = append(c.bodies, body)
	c.hosts = append(c.hosts, r.URL.Host)
	c.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(cacheWireStream)),
		Request:    r,
	}, nil
}

func (c *orderedWireCapture) client() *http.Client {
	return &http.Client{Transport: cacheWireTransport(c.roundTrip)}
}

func (c *orderedWireCapture) snapshot() ([][]byte, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][]byte(nil), c.bodies...), append([]string(nil), c.hosts...)
}

type orderedWireBody struct {
	CacheControl json.RawMessage `json:"cache_control"`
	Tools        []struct {
		Name         string          `json:"name"`
		CacheControl json.RawMessage `json:"cache_control"`
	} `json:"tools"`
	System []struct {
		Text         string          `json:"text"`
		CacheControl json.RawMessage `json:"cache_control"`
	} `json:"system"`
	Messages []struct {
		Role    string `json:"role"`
		Content []struct {
			Text         string          `json:"text"`
			CacheControl json.RawMessage `json:"cache_control"`
		} `json:"content"`
	} `json:"messages"`
}

func decodeOrderedWireBody(t *testing.T, body []byte) orderedWireBody {
	t.Helper()
	var wire orderedWireBody
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatalf("provider body is not JSON: %s: %v", body, err)
	}
	return wire
}

func assertOrderedControl(t *testing.T, got json.RawMessage, want string) {
	t.Helper()
	assertCacheWireControl(t, got, want)
}

func orderedWireNativeBackend(t *testing.T, client *http.Client) execbackend.Backend {
	t.Helper()
	return cacheWireBackend(t, client, "")
}

func orderedWireCompatibleBackend(t *testing.T, client *http.Client) execbackend.Backend {
	t.Helper()
	return anthropicmessages.NewBackend(anthropicmessages.Config{
		BackendID: "compatible", BaseURL: "https://compatible.invalid", APIKey: "test-compat",
		HTTPClient: client, SDKMaxRetries: new(0), CompatibleModeAuth: true,
	})
}

func newTestOrderedWireExecutor(t *testing.T) *runtime.Executor {
	t.Helper()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e := runtime.TestExecutor()
	e.Store = store
	e.Bus = hooks.New(hooks.Config{})
	key := bytes.Repeat([]byte{1}, 32)
	e.SecureSession, err = sessionapp.NewManager(memory.New(memory.Options{SimulateDurable: true}), sessionapp.NewRandGenerator(key), b2bualineage.New(store), sessionapp.ManagerConfig{
		FingerprintKey: key, StoreDurable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.SyntheticLocalPrincipal = true
	return e
}

func orderedWireRequest(t *testing.T, backends map[string]execbackend.Backend, selector, policy, body string) (*httptest.ResponseRecorder, string, *runtime.Executor) {
	t.Helper()
	return orderedWireRequestWithExecutor(t, newTestOrderedWireExecutor(t), backends, selector, policy, body)
}

func orderedWireRequestWithExecutor(t *testing.T, e *runtime.Executor, backends map[string]execbackend.Backend, selector, policy, body string) (*httptest.ResponseRecorder, string, *runtime.Executor) {
	t.Helper()
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.Backends, e.Log = backends, logger
	var cfgNode yaml.Node
	if policy != "" {
		if err := yaml.Unmarshal(fmt.Appendf(nil, "cache_control_policy: %q\n", policy), &cfgNode); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := anthropicfrontend.DecodeConfig(cfgNode)
	if err != nil {
		t.Fatal(err)
	}
	h := &anthropicfrontend.Handler{Exec: e, DefaultRouteSelector: selector, Config: cfg, Log: logger}
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("anthropic-version", "2023-06-01")
	h.ServeHTTP(w, req)
	return w, logs.String(), e
}

const orderedWirePreservedBody = `{
  "model":"claude-sonnet-4-6",
  "max_tokens":32,
  "tools":[{"name":"lookup","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}],
  "system":[{"type":"text","text":"instruction","cache_control":{"type":"ephemeral","ttl":"5m"}}],
  "messages":[
    {"role":"user","content":[{"type":"text","text":"prefix","cache_control":{"type":"ephemeral"}}]},
    {"role":"user","content":[{"type":"text","text":"suffix"}]}
  ]
}`

func TestOrderedCacheWire_PreservesEverySupportedPosition(t *testing.T) {
	t.Parallel()
	capture := &orderedWireCapture{}
	w, logs, _ := orderedWireRequest(t,
		map[string]execbackend.Backend{"anthropic": orderedWireNativeBackend(t, capture.client())},
		"anthropic:"+cacheWireModel, "serve", orderedWirePreservedBody)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s logs=%s", w.Code, w.Body, logs)
	}
	bodies, hosts := capture.snapshot()
	if len(bodies) != 1 || hosts[0] != "api.anthropic.com" {
		t.Fatalf("sends=%d hosts=%v", len(bodies), hosts)
	}
	wire := decodeOrderedWireBody(t, bodies[0])
	if len(wire.Tools) != 1 || len(wire.System) != 1 || len(wire.Messages) != 1 {
		t.Fatalf("provider shape changed: %+v", wire)
	}
	assertOrderedControl(t, wire.Tools[0].CacheControl, cacheWireDefault)
	assertOrderedControl(t, wire.System[0].CacheControl, cacheWire5m)
	if len(wire.Messages[0].Content) != 2 || wire.Messages[0].Content[0].Text != "prefix" || wire.Messages[0].Content[1].Text != "suffix" {
		t.Fatalf("consecutive messages were not merged in order: %+v", wire.Messages[0].Content)
	}
	assertOrderedControl(t, wire.Messages[0].Content[0].CacheControl, cacheWireDefault)
	assertOrderedControl(t, wire.Messages[0].Content[1].CacheControl, "")
}

type orderedWireAuthorityHook struct{}

func (orderedWireAuthorityHook) ID() string                        { return "ordered-wire-authority" }
func (orderedWireAuthorityHook) Order() int                        { return 0 }
func (orderedWireAuthorityHook) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }
func (orderedWireAuthorityHook) HandleRequestParts(_ context.Context, call *aipapi.Call, _ sdkhooks.PartMeta) error {
	target := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{})
	target.SupportedExtensions = []aipapi.ExtensionRequirement{aipapi.OrderedCacheBreakpointRequirement(), aipapi.AutomaticCacheControlRequirement()}
	next, err := aipapi.AdaptCallForCandidate(*call, target)
	if err == nil {
		*call = next
	}
	return err
}

// https://platform.claude.com/docs/en/build-with-claude/prompt-caching#how-to-implement-prompt-caching
func TestOrderedCacheWire_EnvelopeKeepsDuplicateOccurrences(t *testing.T) {
	capture := &orderedWireCapture{}
	e := newTestOrderedWireExecutor(t)
	e.Bus = hooks.New(hooks.Config{RequestPartHooks: []sdkhooks.RequestPartHook{orderedWireAuthorityHook{}}})
	body := `{"model":"claude-sonnet-4-6","max_tokens":32,
	"tools":[{"name":"lookup","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral","ttl":"1h"}}],
	"system":[{"type":"text","text":"same"},{"type":"text","text":"same","cache_control":{"type":"ephemeral","ttl":"1h"}}],
	"messages":[{"role":"user","content":[{"type":"text","text":"same"},{"type":"text","text":"same","cache_control":{"type":"ephemeral","ttl":"5m"}},{"type":"text","text":"tail"}]}],
	"cache_control":{"type":"ephemeral"}}`
	w, logs, _ := orderedWireRequestWithExecutor(t, e,
		map[string]execbackend.Backend{"anthropic": orderedWireNativeBackend(t, capture.client())},
		"anthropic:"+cacheWireModel, "reject", body)
	bodies, _ := capture.snapshot()
	if w.Code != http.StatusOK || len(bodies) != 1 {
		t.Fatalf("status=%d sends=%d body=%s logs=%s", w.Code, len(bodies), w.Body, logs)
	}
	wire := decodeOrderedWireBody(t, bodies[0])
	if len(wire.Tools) != 1 || len(wire.System) != 2 || len(wire.Messages) != 1 || len(wire.Messages[0].Content) != 3 {
		t.Fatalf("shape: %+v", wire)
	}
	assertOrderedControl(t, wire.Tools[0].CacheControl, cacheWire1h)
	assertOrderedControl(t, wire.System[0].CacheControl, "")
	assertOrderedControl(t, wire.System[1].CacheControl, cacheWire1h)
	assertOrderedControl(t, wire.Messages[0].Content[0].CacheControl, "")
	assertOrderedControl(t, wire.Messages[0].Content[1].CacheControl, cacheWire5m)
	assertOrderedControl(t, wire.Messages[0].Content[2].CacheControl, "")
	assertOrderedControl(t, wire.CacheControl, cacheWireDefault)
	if strings.Contains(logs, "ordered_cache_breakpoints_unsupported") {
		t.Fatalf("unexpected downgrade: %s", logs)
	}
}

func TestOrderedCacheWire_FinalBlockAutomaticInteractions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, top, block string
		status           int
		wantTop          string
	}{
		{name: "same effective ttl", top: cacheWire1h, block: cacheWire1h, status: http.StatusOK, wantTop: cacheWire1h},
		{name: "different ttl", top: cacheWire1h, block: cacheWire5m, status: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := &orderedWireCapture{}
			body := fmt.Sprintf(`{"model":%q,"max_tokens":32,"cache_control":%s,"messages":[{"role":"user","content":[{"type":"text","text":"prefix","cache_control":%s}]}]}`, cacheWireModel, tc.top, tc.block)
			w, logs, _ := orderedWireRequest(t,
				map[string]execbackend.Backend{"anthropic": orderedWireNativeBackend(t, capture.client())},
				"anthropic:"+cacheWireModel, "serve", body)
			if w.Code != tc.status {
				t.Fatalf("status=%d want %d body=%s logs=%s", w.Code, tc.status, w.Body, logs)
			}
			bodies, _ := capture.snapshot()
			if tc.status != http.StatusOK {
				if len(bodies) != 0 {
					t.Fatalf("refused layout reached provider %d times", len(bodies))
				}
				return
			}
			if len(bodies) != 1 {
				t.Fatalf("sends=%d", len(bodies))
			}
			wire := decodeOrderedWireBody(t, bodies[0])
			assertOrderedControl(t, wire.CacheControl, tc.wantTop)
			assertOrderedControl(t, wire.Messages[0].Content[0].CacheControl, tc.block)
		})
	}
}

func TestOrderedCacheWire_RefusesInvalidLayoutsBeforeRouting(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, messages string
	}{
		{name: "slot cap", messages: `{"role":"user","content":[
			{"type":"text","text":"a","cache_control":{"type":"ephemeral"}},
			{"type":"text","text":"b","cache_control":{"type":"ephemeral"}},
			{"type":"text","text":"c","cache_control":{"type":"ephemeral"}},
			{"type":"text","text":"d","cache_control":{"type":"ephemeral"}},
			{"type":"text","text":"e","cache_control":{"type":"ephemeral"}}
		]}`},
		{name: "ttl order", messages: `{"role":"user","content":[
			{"type":"text","text":"a","cache_control":{"type":"ephemeral","ttl":"5m"}},
			{"type":"text","text":"b","cache_control":{"type":"ephemeral","ttl":"1h"}}
		]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := &orderedWireCapture{}
			body := fmt.Sprintf(`{"model":%q,"max_tokens":32,"messages":[%s]}`, cacheWireModel, tc.messages)
			w, _, _ := orderedWireRequest(t,
				map[string]execbackend.Backend{"anthropic": orderedWireNativeBackend(t, capture.client())},
				"anthropic:"+cacheWireModel, "serve", body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status=%d body=%s", w.Code, w.Body)
			}
			if bodies, _ := capture.snapshot(); len(bodies) != 0 {
				t.Fatalf("invalid layout reached provider %d times", len(bodies))
			}
		})
	}
}

func TestOrderedCacheWire_BreakpointAfterDroppedEmptySystem(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, tail string
		wantBlocks int
	}{
		{name: "two canonical messages", wantBlocks: 1},
		{name: "tail message is not marked", tail: `,{"role":"user","content":[{"type":"text","text":"tail"}]}`, wantBlocks: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			capture := &orderedWireCapture{}
			body := fmt.Sprintf(`{"model":%q,"max_tokens":32,"messages":[
				{"role":"system","content":[]},
				{"role":"user","content":[{"type":"text","text":"marked","cache_control":{"type":"ephemeral"}}]}%s
			]}`, cacheWireModel, tc.tail)
			w, logs, _ := orderedWireRequest(t,
				map[string]execbackend.Backend{"anthropic": orderedWireNativeBackend(t, capture.client())},
				"anthropic:"+cacheWireModel, "serve", body)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s logs=%s", w.Code, w.Body, logs)
			}
			bodies, _ := capture.snapshot()
			if len(bodies) != 1 {
				t.Fatalf("sends=%d", len(bodies))
			}
			if strings.Contains(logs, "ordered_cache_breakpoints_unsupported") {
				t.Fatalf("supported marker reported as a downgrade: %s", logs)
			}
			wire := decodeOrderedWireBody(t, bodies[0])
			if len(wire.Messages) != 1 || len(wire.Messages[0].Content) != tc.wantBlocks {
				t.Fatalf("provider shape changed: %+v", wire.Messages)
			}
			if wire.Messages[0].Content[0].Text != "marked" {
				t.Fatalf("first block = %q", wire.Messages[0].Content[0].Text)
			}
			assertOrderedControl(t, wire.Messages[0].Content[0].CacheControl, cacheWireDefault)
			if tc.wantBlocks > 1 {
				if wire.Messages[0].Content[1].Text != "tail" {
					t.Fatalf("second block = %q", wire.Messages[0].Content[1].Text)
				}
				assertOrderedControl(t, wire.Messages[0].Content[1].CacheControl, "")
			}
		})
	}
}

type orderedWireMessageHook struct {
	drop string
	done *atomic.Int32
}

func (orderedWireMessageHook) ID() string                        { return "ordered-wire-message-hook" }
func (orderedWireMessageHook) Order() int                        { return 0 }
func (orderedWireMessageHook) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }

func (h orderedWireMessageHook) HandleRequestParts(_ context.Context, call *aipapi.Call, _ sdkhooks.PartMeta) error {
	if h.done != nil {
		h.done.Add(1)
	}
	if call == nil {
		return nil
	}
	if call.HasItemAuthority() {
		for i, item := range call.Items {
			for _, part := range item.Content {
				if part.Kind == aipapi.ContentPartText && part.Text == h.drop {
					start := i - item.MessageEnvelope.Index
					end := start + item.MessageEnvelope.Count
					call.Items = append(call.Items[:start], call.Items[end:]...)
					return nil
				}
			}
		}
		return nil
	}
	for i, msg := range call.Messages {
		for _, part := range msg.Parts {
			if part.Kind == aipapi.PartText && part.Text == h.drop {
				call.Messages = append(call.Messages[:i], call.Messages[i+1:]...)
				return nil
			}
		}
	}
	return nil
}

func TestOrderedCacheWire_HookRemovedOrReindexedAnchorFollowsPolicy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, drop string
		policy           string
		status           int
		wantSends        int
		wantNotice       bool
	}{
		{
			name: "equal successor cannot inherit removed marker",
			body: `{"model":%q,"max_tokens":32,"messages":[{"role":"user","content":[{"type":"text","text":"same","cache_control":{"type":"ephemeral"}}]},{"role":"user","content":[{"type":"text","text":"same"}]}]}`,
			drop: "same", policy: "serve", status: http.StatusOK, wantSends: 1, wantNotice: true,
		},
		{
			name: "equal successor strict exclusion",
			body: `{"model":%q,"max_tokens":32,"messages":[{"role":"user","content":[{"type":"text","text":"same","cache_control":{"type":"ephemeral"}}]},{"role":"user","content":[{"type":"text","text":"same"}]}]}`,
			drop: "same", policy: "reject", status: http.StatusBadRequest,
		},
		{
			name: "removed marked message",
			body: `{"model":%q,"max_tokens":32,"messages":[{"role":"user","content":[{"type":"text","text":"marked","cache_control":{"type":"ephemeral"}}]},{"role":"user","content":[{"type":"text","text":"tail"}]}]}`,
			drop: "marked", policy: "serve", status: http.StatusOK, wantSends: 1, wantNotice: true,
		},
		{
			name: "removed marked message strict",
			body: `{"model":%q,"max_tokens":32,"messages":[{"role":"user","content":[{"type":"text","text":"marked","cache_control":{"type":"ephemeral"}}]},{"role":"user","content":[{"type":"text","text":"tail"}]}]}`,
			drop: "marked", policy: "reject", status: http.StatusBadRequest,
		},
		{
			name: "reindexed marked message",
			body: `{"model":%q,"max_tokens":32,"messages":[{"role":"user","content":[{"type":"text","text":"earlier"}]},{"role":"user","content":[{"type":"text","text":"marked","cache_control":{"type":"ephemeral"}}]},{"role":"user","content":[{"type":"text","text":"tail"}]}]}`,
			drop: "earlier", policy: "serve", status: http.StatusOK, wantSends: 1, wantNotice: true,
		},
		{
			name: "reindexed marked message strict",
			body: `{"model":%q,"max_tokens":32,"messages":[{"role":"user","content":[{"type":"text","text":"earlier"}]},{"role":"user","content":[{"type":"text","text":"marked","cache_control":{"type":"ephemeral"}}]},{"role":"user","content":[{"type":"text","text":"tail"}]}]}`,
			drop: "earlier", policy: "reject", status: http.StatusBadRequest,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			capture := &orderedWireCapture{}
			var hookDone, postHookCounts atomic.Int32
			e := newTestOrderedWireExecutor(t)
			registry := candidateFieldLossRegistry(e)
			e.Bus = hooks.New(hooks.Config{RequestPartHooks: []sdkhooks.RequestPartHook{orderedWireMessageHook{drop: tc.drop, done: &hookDone}}})
			e.Preflight = accountingpreflight.NewChecker(orderedWireCountFunc(func(_ context.Context, _ accountingapp.CountCallInput) (accountingapp.CountResult, error) {
				if hookDone.Load() != 0 {
					postHookCounts.Add(1)
				}
				return accountingapp.CountResult{InputTokens: 11, TotalTokens: 11}, nil
			}), accountingpreflight.Config{Enabled: true, Mode: accountingpreflight.ModeAdvisory})
			w, logs, _ := orderedWireRequestWithExecutor(t, e,
				map[string]execbackend.Backend{"anthropic": orderedWireNativeBackend(t, capture.client())},
				"anthropic:"+cacheWireModel, tc.policy, fmt.Sprintf(tc.body, cacheWireModel))
			if w.Code != tc.status {
				t.Fatalf("status=%d want %d body=%s logs=%s", w.Code, tc.status, w.Body, logs)
			}
			if strings.Contains(w.Body.String(), "post-hook validate") {
				t.Fatalf("attempt-local anchor mismatch became an operation error: %s", w.Body)
			}
			bodies, _ := capture.snapshot()
			if len(bodies) != tc.wantSends {
				t.Fatalf("provider sends=%d want %d", len(bodies), tc.wantSends)
			}
			if tc.policy == "reject" && postHookCounts.Load() != 0 {
				t.Fatalf("excluded candidate was counted %d times after rejection", postHookCounts.Load())
			}
			assertCandidateFieldLoss(t, registry, logs, "cache_control", "anthropic",
				"ordered_cache_breakpoints_unsupported", "anthropic", "post_request_hooks", tc.wantNotice)
			for _, body := range bodies {
				if strings.Contains(string(body), "cache_control") {
					t.Fatalf("unresolved anchor was attached to shifted content: %s", body)
				}
			}
		})
	}
}

func boolCount(ok bool) int {
	if ok {
		return 1
	}
	return 0
}

func TestOrderedCacheWire_AutomaticCanTargetUnmarkedImage(t *testing.T) {
	t.Parallel()
	capture := &orderedWireCapture{}
	body := fmt.Sprintf(`{"model":%q,"max_tokens":32,"cache_control":%s,"messages":[{"role":"user","content":[{"type":"text","text":"marked","cache_control":%s},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}]}`, cacheWireModel, cacheWire5m, cacheWire1h)
	w, logs, _ := orderedWireRequest(t,
		map[string]execbackend.Backend{"anthropic": orderedWireNativeBackend(t, capture.client())},
		"anthropic:"+cacheWireModel, "serve", body)
	sends, _ := capture.snapshot()
	if w.Code != http.StatusOK || len(sends) != 1 {
		t.Fatalf("status=%d sends=%d body=%s logs=%s", w.Code, len(sends), w.Body, logs)
	}
	wire := decodeOrderedWireBody(t, sends[0])
	assertOrderedControl(t, wire.CacheControl, cacheWire5m)
	assertOrderedControl(t, wire.Messages[0].Content[0].CacheControl, cacheWire1h)
}

func TestOrderedCacheWire_MixedAutomaticTTLUsesLastEligibleBlock(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, top, marker, wantTop, wantTool, wantSystem string
		status                                           int
		wantSends                                        int
	}{
		{
			name: "valid tool 1h before automatic 5m", top: cacheWire5m, marker: cacheWire1h,
			status: http.StatusOK, wantSends: 1, wantTop: cacheWire5m, wantTool: cacheWire1h,
		},
		{
			name: "invalid omitted TTL before automatic 1h", top: cacheWire1h, marker: cacheWireDefault,
			status: http.StatusBadRequest,
		},
		{
			name: "invalid system 5m before automatic 1h", top: cacheWire1h, marker: cacheWire5m,
			status: http.StatusBadRequest,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			capture := &orderedWireCapture{}
			var body string
			if strings.Contains(tc.name, "system") {
				body = fmt.Sprintf(`{"model":%q,"max_tokens":32,"cache_control":%s,"system":[{"type":"text","text":"instruction","cache_control":%s}],"messages":[{"role":"user","content":[{"type":"text","text":"unmarked"}]}]}`, cacheWireModel, tc.top, tc.marker)
			} else {
				body = fmt.Sprintf(`{"model":%q,"max_tokens":32,"cache_control":%s,"tools":[{"name":"lookup","input_schema":{"type":"object"},"cache_control":%s}],"messages":[{"role":"user","content":[{"type":"text","text":"unmarked"}]}]}`, cacheWireModel, tc.top, tc.marker)
			}
			w, logs, _ := orderedWireRequest(t,
				map[string]execbackend.Backend{"anthropic": orderedWireNativeBackend(t, capture.client())},
				"anthropic:"+cacheWireModel, "serve", body)
			if w.Code != tc.status {
				t.Fatalf("status=%d want %d body=%s logs=%s", w.Code, tc.status, w.Body, logs)
			}
			sends, _ := capture.snapshot()
			if len(sends) != tc.wantSends {
				t.Fatalf("provider sends=%d want %d", len(sends), tc.wantSends)
			}
			if tc.status != http.StatusOK {
				return
			}
			wire := decodeOrderedWireBody(t, sends[0])
			assertOrderedControl(t, wire.CacheControl, tc.wantTop)
			if len(wire.Tools) == 1 {
				assertOrderedControl(t, wire.Tools[0].CacheControl, tc.wantTool)
			}
			if len(wire.System) == 1 {
				assertOrderedControl(t, wire.System[0].CacheControl, tc.wantSystem)
			}
		})
	}
}

// Serve mode intentionally omits block-level cache_control on incapable targets.
// https://platform.claude.com/docs/en/build-with-claude/prompt-caching
func TestOrderedCacheWire_IncapableCandidateIsExplicitAndStrictlyExcluded(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, policy, selector string
		status                 int
		wantSends              []string
		wantNotice             bool
		restoreSupport         bool
	}{
		{name: "serve downgrade", policy: "serve", selector: "compatible", status: http.StatusOK, wantSends: []string{"compatible.invalid"}, wantNotice: true},
		{name: "retained after recheck", policy: "serve", selector: "anthropic", status: http.StatusOK, wantSends: []string{"api.anthropic.com"}, restoreSupport: true},
		{name: "strict fallback", policy: "reject", selector: "compatible|anthropic", status: http.StatusOK, wantSends: []string{"api.anthropic.com"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compatCapture, nativeCapture := &orderedWireCapture{}, &orderedWireCapture{}
			var compatCounts atomic.Int32
			e := newTestOrderedWireExecutor(t)
			registry := candidateFieldLossRegistry(e)
			e.DefaultBackend = strings.Split(tc.selector, "|")[0]
			e.Preflight = accountingpreflight.NewChecker(orderedWireCountFunc(func(_ context.Context, in accountingapp.CountCallInput) (accountingapp.CountResult, error) {
				if in.Backend == "compatible" {
					compatCounts.Add(1)
				}
				return accountingapp.CountResult{InputTokens: 11, TotalTokens: 11}, nil
			}), accountingpreflight.Config{Enabled: true, Mode: accountingpreflight.ModeAdvisory})
			backends := map[string]execbackend.Backend{
				"compatible": orderedWireCompatibleBackend(t, compatCapture.client()),
				"anthropic":  orderedWireNativeBackend(t, nativeCapture.client()),
			}
			if tc.restoreSupport {
				var hookRan atomic.Bool
				e.Bus = hooks.New(hooks.Config{RequestPartHooks: []sdkhooks.RequestPartHook{candidateWireRestoreToolHook{ran: &hookRan}}})
				native := backends["anthropic"]
				resolveCaps := native.ResolveCaps
				native.ResolveCaps = func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) aipapi.BackendCaps {
					caps := resolveCaps(ctx, call, cand)
					if !hookRan.Load() {
						delete(caps, aipapi.CapabilityOrderedCacheBreakpoints)
					}
					return caps
				}
				backends["anthropic"] = native
			}
			leaves := strings.Split(tc.selector, "|")
			for i := range leaves {
				leaves[i] += ":" + cacheWireModel
			}
			w, logs, _ := orderedWireRequestWithExecutor(t, e, backends, strings.Join(leaves, "|"), tc.policy, orderedWirePreservedBody)
			if w.Code != tc.status {
				t.Fatalf("status=%d want %d body=%s logs=%s", w.Code, tc.status, w.Body, logs)
			}
			compatBodies, _ := compatCapture.snapshot()
			nativeBodies, _ := nativeCapture.snapshot()
			if len(compatBodies)+len(nativeBodies) != len(tc.wantSends) {
				t.Fatalf("sends compat=%d native=%d want %d", len(compatBodies), len(nativeBodies), len(tc.wantSends))
			}
			if tc.wantNotice {
				if len(compatBodies) != 1 || strings.Contains(string(compatBodies[0]), "cache_control") {
					t.Fatalf("did not send exactly one request with all breakpoints removed: %s", compatBodies)
				}
			} else {
				if len(compatBodies) != 0 || len(nativeBodies) != 1 {
					t.Fatal("request did not use only the capable backend")
				}
				wire := decodeOrderedWireBody(t, nativeBodies[0])
				if len(wire.Tools) != 1 || len(wire.System) != 1 || len(wire.Messages) != 1 || len(wire.Messages[0].Content) < 1 {
					t.Fatalf("unexpected native request: %+v", wire)
				}
				assertOrderedControl(t, wire.Tools[0].CacheControl, cacheWireDefault)
				assertOrderedControl(t, wire.System[0].CacheControl, cacheWire5m)
				assertOrderedControl(t, wire.Messages[0].Content[0].CacheControl, cacheWireDefault)
			}
			assertCandidateFieldLoss(t, registry, logs, "cache_control", "anthropic",
				"ordered_cache_breakpoints_unsupported", "compatible", "initial_admission", tc.wantNotice)
			if tc.name == "strict fallback" && compatCounts.Load() != 0 {
				t.Fatalf("excluded count target was contacted %d times", compatCounts.Load())
			}
		})
	}
}

func candidateFieldLossRegistry(e *runtime.Executor) *prometheus.Registry {
	registry := prometheus.NewRegistry()
	e.Metrics = metrics.NewExecutorPromSink(metrics.RegisterExecutorProm(registry))
	return registry
}

func assertCandidateFieldLoss(t *testing.T, registry *prometheus.Registry, logs, field, protocol, reason, backend, phase string, want bool) {
	t.Helper()
	const metric = "aip_protocol_field_degradations_total"
	var expected string
	if want {
		expected = fmt.Sprintf(`# HELP aip_protocol_field_degradations_total Protocol request fields lost during adaptation (bounded field, protocol, reason, and policy).
# TYPE aip_protocol_field_degradations_total counter
aip_protocol_field_degradations_total{field=%q,policy="serve",protocol=%q,reason=%q} 1
`, field, protocol, reason)
	}
	if err := testutil.GatherAndCompare(registry, strings.NewReader(expected), metric); err != nil {
		t.Error(err)
	}
	const warning = "level=WARN msg=protocol_field_degraded"
	if got := strings.Count(logs, warning); got != boolCount(want) {
		t.Fatalf("degradation warnings=%d want %t: %s", got, want, logs)
	}
	if want {
		_, line, _ := strings.Cut(logs, warning)
		line, _, _ = strings.Cut(line, "\n")
		for _, token := range []string{
			"field=" + field, "protocol=" + protocol, "reason=" + reason,
			"backend=" + backend, "phase=" + phase, "policy=serve", "candidate_key=", "call_id=",
		} {
			if !strings.Contains(line, token) {
				t.Errorf("missing %q in %s", token, line)
			}
		}
		for _, value := range []string{"lookup", "instruction", "test-compat", "5m", "original declaration", "customer"} {
			if strings.Contains(line, value) {
				t.Errorf("warning includes request data %q: %s", value, line)
			}
		}
	}
}

type candidateWireRestoreToolHook struct{ ran *atomic.Bool }

func (candidateWireRestoreToolHook) ID() string                        { return "restore-wire-tool" }
func (candidateWireRestoreToolHook) Order() int                        { return 0 }
func (candidateWireRestoreToolHook) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }

func (h candidateWireRestoreToolHook) HandleRequestParts(_ context.Context, call *aipapi.Call, _ sdkhooks.PartMeta) error {
	call.Tools = []aipapi.ToolDef{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}
	h.ran.Store(true)
	return nil
}

// The adapter intentionally omits the declared tools for an explicitly configured incapable backend.
// https://platform.claude.com/docs/en/api/messages/create?version=2023-06-01
func TestOptionalClientToolsWire_Degradation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, choice, extraTool, description, schema    string
		restore, capableAfterHook, wantTool, wantNotice bool
		status                                          int
	}{
		{name: "serve", wantNotice: true, status: http.StatusOK},
		{name: "recheck strips restored tool once", restore: true, wantNotice: true, status: http.StatusOK},
		{name: "recheck keeps restored tool", restore: true, capableAfterHook: true, wantTool: true, status: http.StatusOK},
		{
			name: "recheck restores only one declaration", restore: true, capableAfterHook: true, wantTool: true, wantNotice: true,
			extraTool: `,{"name":"search","input_schema":{"type":"object"}}`, status: http.StatusOK,
		},
		{
			name: "same name with changed description", restore: true, capableAfterHook: true, wantTool: true, wantNotice: true,
			description: "original declaration", status: http.StatusOK,
		},
		{
			name: "same name with changed schema", restore: true, capableAfterHook: true, wantTool: true, wantNotice: true,
			schema: `{"type":"object","required":["customer"],"properties":{"customer":{"type":"string"}}}`, status: http.StatusOK,
		},
		{
			name: "one of two identical declarations restored", restore: true, capableAfterHook: true, wantTool: true, wantNotice: true,
			extraTool: `,{"name":"lookup","input_schema":{"type":"object"}}`, status: http.StatusOK,
		},
		{
			name: "formatting-only schema difference restored", restore: true, capableAfterHook: true, wantTool: true,
			schema: `{ "type": "object" }`, status: http.StatusOK,
		},
		{name: "mandatory tool refused", choice: `,"tool_choice":{"type":"any"}`, status: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			capture := &orderedWireCapture{}
			be := orderedWireCompatibleBackend(t, capture.client())
			be.IgnoreOptionalClientTools = true
			var hookRan atomic.Bool
			resolveCaps := be.ResolveCaps
			be.ResolveCaps = func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) aipapi.BackendCaps {
				caps := resolveCaps(ctx, call, cand)
				if !tc.capableAfterHook || !hookRan.Load() {
					delete(caps, aipapi.CapabilityTools)
				}
				return caps
			}
			ex := newTestOrderedWireExecutor(t)
			if tc.restore {
				ex.Bus = hooks.New(hooks.Config{RequestPartHooks: []sdkhooks.RequestPartHook{candidateWireRestoreToolHook{ran: &hookRan}}})
			}
			registry := candidateFieldLossRegistry(ex)
			schema := tc.schema
			if schema == "" {
				schema = `{"type":"object"}`
			}
			body := fmt.Sprintf(`{"model":%q,"max_tokens":32,"tools":[{"name":"lookup","description":%q,"input_schema":%s}%s],"messages":[{"role":"user","content":"hello"}]%s}`,
				cacheWireModel, tc.description, schema, tc.extraTool, tc.choice)
			w, logs, _ := orderedWireRequestWithExecutor(t, ex, map[string]execbackend.Backend{"compatible": be},
				"compatible:"+cacheWireModel, "serve", body)
			if w.Code != tc.status {
				t.Fatalf("status=%d want %d: %s", w.Code, tc.status, w.Body)
			}
			sent, _ := capture.snapshot()
			if tc.status != http.StatusOK {
				if len(sent) != 0 {
					t.Fatalf("mandatory tools reached provider: %s", sent)
				}
			} else {
				if len(sent) != 1 {
					t.Fatalf("provider sends=%d want 1", len(sent))
				}
				wire := decodeOrderedWireBody(t, sent[0])
				if len(wire.Tools) != boolCount(tc.wantTool) || (tc.wantTool && wire.Tools[0].Name != "lookup") {
					t.Fatalf("unexpected provider tools: %+v", wire.Tools)
				}
				if tc.wantTool && (strings.Contains(string(sent[0]), "original declaration") || strings.Contains(string(sent[0]), "customer")) {
					t.Fatalf("the replacement should contain neither the original optional description nor schema: %s", sent[0])
				}
			}
			assertCandidateFieldLoss(t, registry, logs, "tools", "canonical",
				"optional_client_tools_ignored", "compatible", "initial_admission", tc.wantNotice)
		})
	}
}

func TestOrderedCacheWire_ReportsLossUnlessAdapterProvesNoDispatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		noDispatch bool
	}{
		{name: "prepared-send refusal", noDispatch: true},
		{name: "legacy error after sending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			capture := &orderedWireCapture{}
			be := orderedWireCompatibleBackend(t, capture.client())
			open := be.Open
			invoked := false
			be.Open = func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				invoked = true
				if tc.noDispatch {
					return nil, fmt.Errorf("adapter refusal: %w", sdkbilling.ErrPreparedSendNotDispatched)
				}
				stream, err := open(ctx, call, cand)
				if err != nil {
					return nil, err
				}
				_ = stream.Close()
				return nil, errors.New("adapter failed after provider I/O")
			}
			ex := newTestOrderedWireExecutor(t)
			registry := candidateFieldLossRegistry(ex)
			w, logs, _ := orderedWireRequestWithExecutor(t, ex, map[string]execbackend.Backend{"compatible": be},
				"compatible:"+cacheWireModel, "serve", orderedWirePreservedBody)
			sent, _ := capture.snapshot()
			if !invoked || w.Code == http.StatusOK || len(sent) != boolCount(!tc.noDispatch) {
				t.Fatalf("adapter invoked=%t status=%d sends=%d, want adapter failure and no-send=%t", invoked, w.Code, len(sent), tc.noDispatch)
			}
			assertCandidateFieldLoss(t, registry, logs, "cache_control", "anthropic",
				"ordered_cache_breakpoints_unsupported", "compatible", "initial_admission", !tc.noDispatch)
		})
	}
}

func TestOrderedCacheWire_UnsupportedNestedPositionIsExplicit(t *testing.T) {
	t.Parallel()
	const body = `{"model":"claude-sonnet-4-6","max_tokens":32,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-1","content":[{"type":"text","text":"result","cache_control":{"type":"ephemeral"}}]}]}]}`
	for _, tc := range []struct {
		name, policy string
		status       int
		sends        int
	}{
		{name: "serve", policy: "serve", status: http.StatusOK, sends: 1},
		{name: "reject", policy: "reject", status: http.StatusBadRequest, sends: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := &orderedWireCapture{}
			w, logs, _ := orderedWireRequest(t,
				map[string]execbackend.Backend{"anthropic": orderedWireNativeBackend(t, capture.client())},
				"anthropic:"+cacheWireModel, tc.policy, body)
			if w.Code != tc.status {
				t.Fatalf("status=%d want %d body=%s logs=%s", w.Code, tc.status, w.Body, logs)
			}
			bodies, _ := capture.snapshot()
			if len(bodies) != tc.sends {
				t.Fatalf("provider sends=%d want %d", len(bodies), tc.sends)
			}
			if tc.name == "serve" {
				if got := strings.Count(logs, "class=message_content"); got != 1 {
					t.Fatalf("reduction notices=%d, want 1: %s", got, logs)
				}
				wire := decodeOrderedWireBody(t, bodies[0])
				raw := string(bodies[0])
				if strings.Contains(raw, `"cache_control"`) {
					t.Fatalf("unsupported marker reached provider: %s", wire.Messages[0].Content[0].Text)
				}
			}
		})
	}
}
