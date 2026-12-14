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

	compat "github.com/aiproxer/aiproxer/internal/plugins/backends/openaicompat"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	front "github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	refbackend "github.com/aiproxer/aiproxer/internal/refbackend/openairesponses"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"gopkg.in/yaml.v3"
)

func TestHandler_StorageOptOut(t *testing.T) {
	t.Parallel()
	t.Run("supporting backend", func(t *testing.T) {
		var outgoing sync.Map
		upstream := httptest.NewServer(refbackend.NewHandler(refbackend.Config{
			OnRequestBody: func(body []byte) { outgoing.Store("body", string(body)) },
		}))
		t.Cleanup(upstream.Close)
		ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), "unused", nil)
		ex.Backends["stub"] = backend.New(backend.Config{BaseURL: upstream.URL + "/v1", APIKey: "sk-test"})
		for _, tc := range []struct {
			field, want, truncation string
			strict                  bool
		}{
			{`,"store":false`, "false", "", false},
			{`,"truncation":"auto"`, "", `"auto"`, false},
			{`,"truncation":"auto"`, "", `"auto"`, true},
			{`,"truncation":"disabled"`, "", `"disabled"`, false},
			{`,"store":null`, "", "", false},
			{"", "", "", false},
		} {
			h := &front.Handler{Exec: ex, DefaultRouteSelector: "stub:gpt-4o-mini", Config: front.Config{StrictTruncation: tc.strict}}
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-4o-mini","input":"hi"`+tc.field+`}`))
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rr.Code, rr.Body)
			}
			captured, _ := outgoing.LoadAndDelete("body")
			raw, ok := captured.(string)
			if !ok {
				t.Fatal("no upstream request")
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal([]byte(raw), &body); err != nil {
				t.Fatal(err)
			}
			if got := string(body["truncation"]); got != tc.truncation {
				t.Fatalf("upstream truncation = %q, want %q for %q", got, tc.truncation, tc.field)
			}
			if got := string(body["store"]); got != tc.want {
				t.Fatalf("upstream store = %q, want %q for %q", got, tc.want, tc.field)
			}
		}
	})
	t.Run("compatible responses backend forwards store=false", func(t *testing.T) {
		var outgoing sync.Map
		upstream := httptest.NewServer(refbackend.NewHandler(refbackend.Config{
			OnRequestBody: func(body []byte) { outgoing.Store("body", string(body)) },
		}))
		t.Cleanup(upstream.Close)
		var logs bytes.Buffer
		ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), "unused", nil)
		ex.Log = slog.New(slog.NewTextHandler(&logs, nil))
		ex.Backends["stub"] = compat.NewBackend(compat.BackendSpec{
			ID: "stub", BaseURL: upstream.URL + "/v1", APIKey: "sk-test",
			ResolveFlavor: func(aipapi.Call) compat.Flavor { return compat.FlavorResponses },
		})
		h := &front.Handler{Exec: ex, DefaultRouteSelector: "stub:gpt-4o-mini"}
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-4o-mini","input":"hi","store":false}`))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rr.Code, rr.Body)
		}
		captured, _ := outgoing.Load("body")
		raw, ok := captured.(string)
		if !ok {
			t.Fatal("no upstream request")
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &body); err != nil {
			t.Fatal(err)
		}
		if got := string(body["store"]); got != "false" {
			t.Fatalf("upstream store = %q, want %q", got, "false")
		}
		if strings.Contains(logs.String(), "reason=store_not_forwarded") {
			t.Fatalf("unexpected store degradation in logs: %s", &logs)
		}
	})
	t.Run("unsupported backend serves with logged degradation", func(t *testing.T) {
		var outgoing sync.Map
		var logs bytes.Buffer
		ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOpaqueExtensions), "unused", &outgoing)
		ex.Log = slog.New(slog.NewTextHandler(&logs, nil))
		h := &front.Handler{Exec: ex, DefaultRouteSelector: "stub:gpt-4o-mini"}
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-4o-mini","input":"hi","store":false}`))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rr.Code, rr.Body)
		}
		last, opened := outgoing.Load("last")
		if !opened {
			t.Fatal("backend was not opened")
		}
		call, ok := last.(aipapi.Call)
		if !ok {
			t.Fatalf("expected canonical call, got %+v", last)
		}
		if _, present := call.Extensions[openaicontrols.ResponsesStore]; present {
			t.Fatalf("exact store extension leaked to unsupported backend: %+v", call.Extensions)
		}
		if _, present := call.Extensions[openaicontrols.BestEffortResponsesStore]; present {
			t.Fatalf("best-effort store extension leaked to unsupported backend: %+v", call.Extensions)
		}
		if !strings.Contains(logs.String(), "protocol_field_degraded") || !strings.Contains(logs.String(), "field=store") || !strings.Contains(logs.String(), "reason=store_not_forwarded") {
			t.Fatalf("missing store degradation warning in logs: %s", &logs)
		}
	})
	t.Run("unsupported backend refused under strict store", func(t *testing.T) {
		var outgoing sync.Map
		ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOpaqueExtensions), "unused", &outgoing)
		h := &front.Handler{Exec: ex, DefaultRouteSelector: "stub:gpt-4o-mini", Config: front.Config{StrictStore: true}}
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-4o-mini","input":"hi","store":false}`))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), `"param":"store"`) {
			t.Fatalf("status = %d, body = %s", rr.Code, rr.Body)
		}
		if _, opened := outgoing.Load("last"); opened {
			t.Fatal("unsupported backend was opened")
		}
	})
}

func TestHandler_AutomaticTruncation(t *testing.T) {
	t.Parallel()
	const body = `{"model":"gpt-4o-mini","input":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"hi"}],"truncation":"auto"}`
	for _, tc := range []struct {
		name, config string
		wantStatus   int
	}{
		{"full input", "{}", http.StatusOK},
		{"strict", "strict_truncation: true", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var node yaml.Node
			if err := yaml.Unmarshal([]byte(tc.config), &node); err != nil {
				t.Fatal(err)
			}
			cfg, err := front.DecodeConfig(node)
			if err != nil {
				t.Fatal(err)
			}
			var outgoing sync.Map
			var logs bytes.Buffer
			ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), "ok", &outgoing)
			ex.Log = slog.New(slog.NewTextHandler(&logs, nil))
			h := &front.Handler{Exec: ex, DefaultRouteSelector: "stub:gpt-4o-mini", Config: cfg}
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body)))
			if rr.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body = %s", rr.Code, tc.wantStatus, rr.Body)
			}
			last, opened := outgoing.Load("last")
			if tc.wantStatus == http.StatusBadRequest {
				if opened {
					t.Fatalf("opened = %t, body = %s", opened, rr.Body)
				}
				return
			}
			call, ok := last.(aipapi.Call)
			if !ok {
				t.Fatalf("expected canonical call, got %+v", last)
			}
			items := aipapi.NormalizedItems(call)
			if len(items) != 3 {
				t.Fatalf("expected complete history, got %+v", items)
			}
			for i, want := range []struct {
				role aipapi.Role
				text string
			}{{aipapi.RoleUser, "first"}, {aipapi.RoleAssistant, "reply"}, {aipapi.RoleUser, "hi"}} {
				item := items[i]
				if item.Kind != aipapi.ItemKindMessage || item.Role != want.role || len(item.Content) != 1 || item.Content[0].Kind != aipapi.ContentPartText || item.Content[0].Text != want.text {
					t.Fatalf("history item %d changed: %+v", i, item)
				}
			}
			if !strings.Contains(logs.String(), "protocol_field_degraded") || !strings.Contains(logs.String(), "field=truncation") {
				t.Fatalf("missing truncation warning in logs: %s", &logs)
			}
		})
	}
}
