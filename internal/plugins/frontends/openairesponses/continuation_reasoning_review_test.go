package openairesponses_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

func TestResponsesContinuationSurface_AnthropicReasoningPreservesDialectAndSignature(t *testing.T) {
	for _, streamMode := range []bool{false, true} {
		name := "nonstream"
		if streamMode {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			var calls []aipapi.Call
			ex := runtime.TestExecutor()
			ex.Store = store
			ex.Bus = hooks.New(hooks.Config{})
			ex.Rand = routing.NewSeededRng(1)
			ex.Backends = map[string]execbackend.Backend{
				"provider-a": {
					Caps: aipapi.NewBackendCaps(
						aipapi.CapabilityStreaming,
						aipapi.CapabilityOrderedItems,
						aipapi.CapabilityReasoningReplay,
						aipapi.CapabilityVision,
					),
					ReplaySupport: aipapi.ReasoningReplaySupport{
						Dialects: []aipapi.ReasoningDialect{
							aipapi.ReasoningDialectAnthropicThinkingV1,
							aipapi.ReasoningDialectAnthropicRedactedThinkingV1,
						},
					},
					DialectSupport: aipapi.DialectSupport{
						ItemDialects: []aipapi.DialectRequirement{{
							Kind: "item", Dialect: string(aipapi.ReasoningDialectAnthropicThinkingV1),
						}},
						ReasoningDialects: []aipapi.DialectRequirement{{
							Kind: "reasoning", Dialect: string(aipapi.ReasoningDialectAnthropicThinkingV1),
						}},
					},
					Open: func(_ context.Context, call aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
						calls = append(calls, call)
						return aipapi.NewFixedEventStream([]aipapi.Event{
							{Kind: aipapi.EventResponseStarted},
							{Kind: aipapi.EventMessageStarted},
							{Kind: aipapi.EventReasoningDelta, Delta: "think"},
							{Kind: aipapi.EventReasoningSignatureDelta, Signature: "sig"},
							{Kind: aipapi.EventTextDelta, Delta: "answer"},
							{Kind: aipapi.EventAssistantImageRef, AssistantRef: "https://example.test/out.png", AssistantMIME: "image/png"},
							{Kind: aipapi.EventResponseFinished},
						}), nil
					},
				},
			}
			testkit.WireConformanceExecutorSecureSession(t, ex)
			contStore := aipcont.NewMemoryStore()
			handler := &openairesponses.Handler{
				Exec:                 ex,
				ContinuationStore:    contStore,
				DefaultRouteSelector: "provider-a:m",
				RoutePrefixes:        routeselect.NewPrefixSet([]string{"provider-a"}),
			}

			body := `{"model":"provider-a:m","input":"first","store":true}`
			if streamMode {
				body = `{"model":"provider-a:m","input":"first","store":true,"stream":true}`
			}
			first := postResponsesSurfaceTurn(t, handler, body)
			if first.Code != http.StatusOK {
				t.Fatalf("first status=%d body=%s", first.Code, first.Body.String())
			}
			wireID := ""
			if streamMode {
				wireID = decodeCompletedResponseIDFromSSE(t, first.Body.String())
			} else {
				var resource struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal(first.Body.Bytes(), &resource); err != nil || resource.ID == "" {
					t.Fatalf("decode first: %v body=%s", err, first.Body.String())
				}
				wireID = resource.ID
			}
			record, err := contStore.Get(context.Background(), aipcont.Scope{TenantID: "tenant-1", PrincipalID: "principal-1"}, storedRecordIDFromWire(t, wireID))
			if err != nil {
				t.Fatalf("get record: %v", err)
			}
			if !record.Lineage.ProviderBound || record.Lineage.ProviderID != "provider-a" || record.Lineage.CandidateKey != "provider-a:m" {
				t.Fatalf("record lineage = %+v, want provider-a:m pin", record.Lineage)
			}
			var stored *aipapi.ReasoningPart
			for _, item := range record.OutputItems {
				if item.Kind == aipapi.ItemKindReasoning && item.Reasoning != nil {
					stored = item.Reasoning.Reasoning
					break
				}
			}
			if stored == nil {
				t.Fatalf("record output items = %+v, want canonical reasoning item", record.OutputItems)
			}
			if stored.Dialect != aipapi.ReasoningDialectAnthropicThinkingV1 || stored.Text != "think" || stored.Signature != "sig" {
				t.Fatalf("stored reasoning = %+v, want anthropic thinking with signature sig", stored)
			}
			foundImage := false
			for _, item := range record.OutputItems {
				for _, part := range item.Content {
					if part.Kind == aipapi.ContentPartImageRef && part.ImageRef == "https://example.test/out.png" && part.ImageMIME == "image/png" {
						foundImage = true
					}
				}
			}
			if !foundImage {
				t.Fatalf("record output items = %+v, want preserved assistant image ref alongside native reasoning", record.OutputItems)
			}

			second := postResponsesSurfaceTurn(t, handler, `{"model":"provider-a:m","previous_response_id":"`+wireID+`","input":"second"}`)
			if second.Code != http.StatusOK {
				t.Fatalf("second turn status=%d body=%s", second.Code, second.Body.String())
			}
			if len(calls) != 2 {
				t.Fatalf("backend calls = %d, want 2", len(calls))
			}
			var replayed *aipapi.ReasoningPart
			for _, item := range calls[1].Items {
				if item.Kind == aipapi.ItemKindReasoning && item.Reasoning != nil {
					replayed = item.Reasoning.Reasoning
					break
				}
			}
			if replayed == nil {
				t.Fatalf("second call items = %+v, want replayed reasoning item", calls[1].Items)
			}
			if replayed.Dialect != aipapi.ReasoningDialectAnthropicThinkingV1 || replayed.Text != "think" || replayed.Signature != "sig" {
				t.Fatalf("replayed reasoning = %+v, want anthropic thinking with signature sig", replayed)
			}
		})
	}
}

func decodeCompletedResponseIDFromSSE(t *testing.T, body string) string {
	t.Helper()
	var lines []string
	start := 0
	for i := 0; i <= len(body); i++ {
		if i == len(body) || body[i] == '\n' {
			lines = append(lines, body[start:i])
			start = i + 1
		}
	}
	for _, line := range lines {
		if len(line) > 6 && line[:6] == "data: " && line[6:] != "[DONE]" {
			var env struct {
				Type     string `json:"type"`
				Response struct {
					ID string `json:"id"`
				} `json:"response"`
			}
			if err := json.Unmarshal([]byte(line[6:]), &env); err == nil && env.Type == "response.completed" && env.Response.ID != "" {
				return env.Response.ID
			}
		}
	}
	t.Fatalf("missing response.completed id in SSE body: %s", body)
	return ""
}

// TestResponsesContinuationSurface_ExplicitNativeReasoningPartPreservedWithoutDeclaredSupport
// proves a complete reasoning part carrying an explicit provider dialect is
// persisted exactly, even when the backend declares no replay/dialect
// support for that dialect: provenance comes from the emitted part itself,
// not from an input-replay declaration.
func TestResponsesContinuationSurface_ExplicitNativeReasoningPartPreservedWithoutDeclaredSupport(t *testing.T) {
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ex := runtime.TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(1)
	ex.Backends = map[string]execbackend.Backend{
		"provider-a": {
			Caps: aipapi.NewBackendCaps(
				aipapi.CapabilityStreaming,
				aipapi.CapabilityOrderedItems,
				aipapi.CapabilityReasoningReplay,
			),
			Open: func(_ context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventMessageStarted},
					{Kind: aipapi.EventReasoningPart, Reasoning: &aipapi.ReasoningPart{
						Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "think", Signature: "sig",
					}},
					{Kind: aipapi.EventTextDelta, Delta: "answer"},
					{Kind: aipapi.EventResponseFinished},
				}), nil
			},
		},
	}
	testkit.WireConformanceExecutorSecureSession(t, ex)
	contStore := aipcont.NewMemoryStore()
	handler := &openairesponses.Handler{
		Exec:                 ex,
		ContinuationStore:    contStore,
		DefaultRouteSelector: "provider-a:m",
		RoutePrefixes:        routeselect.NewPrefixSet([]string{"provider-a"}),
	}

	first := postResponsesSurfaceTurn(t, handler, `{"model":"provider-a:m","input":"first","store":true}`)
	if first.Code != http.StatusOK {
		t.Fatalf("first status=%d body=%s", first.Code, first.Body.String())
	}
	var resource struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &resource); err != nil || resource.ID == "" {
		t.Fatalf("decode first: %v body=%s", err, first.Body.String())
	}
	record, err := contStore.Get(context.Background(), aipcont.Scope{TenantID: "tenant-1", PrincipalID: "principal-1"}, storedRecordIDFromWire(t, resource.ID))
	if err != nil {
		t.Fatalf("get record: %v", err)
	}
	var stored *aipapi.ReasoningPart
	for _, item := range record.OutputItems {
		if item.Kind == aipapi.ItemKindReasoning && item.Reasoning != nil {
			stored = item.Reasoning.Reasoning
			break
		}
	}
	if stored == nil {
		t.Fatalf("record output items = %+v, want canonical reasoning item", record.OutputItems)
	}
	if stored.Dialect != aipapi.ReasoningDialectAnthropicThinkingV1 || stored.Text != "think" || stored.Signature != "sig" {
		t.Fatalf("stored reasoning = %+v, want explicit anthropic thinking think/sig", stored)
	}
}
