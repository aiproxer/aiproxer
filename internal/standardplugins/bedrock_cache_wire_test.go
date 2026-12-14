package standardplugins

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/identity"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"gopkg.in/yaml.v3"
)

type bedrockCacheTransport func(*http.Request) (*http.Response, error)

func (f bedrockCacheTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestBedrockCacheSystemPrefixRejectsUnsupportedTTL(t *testing.T) {
	var root yaml.Node
	if err := yaml.Unmarshal([]byte("cache_system_prefix_ttl: 30m\n"), &root); err != nil {
		t.Fatal(err)
	}
	if _, err := backendBedrock(root, nil, identity.Config{}); err == nil || !strings.Contains(err.Error(), "cache_system_prefix_ttl") {
		t.Fatalf("expected explicit config rejection, got %v", err)
	}
}

func TestBedrockCacheSystemPrefixWire(t *testing.T) {
	const eligible = "us.anthropic.claude-sonnet-4-6"
	for _, tc := range []struct {
		name, settings, model string
		blank, cache          bool
	}{
		{name: "default", model: eligible},
		{name: "enabled", settings: "cache_system_prefix_ttl: 5m\n", model: eligible, cache: true},
		{name: "one hour", settings: "cache_system_prefix_ttl: 1h\n", model: eligible, cache: true},
		{name: "different model", settings: "cache_system_prefix_ttl: 5m\n", model: "amazon.nova-2-lite-v1:0"},
		{name: "bare model", settings: "cache_system_prefix_ttl: 5m\n", model: "anthropic.claude-sonnet-4-6"},
		{name: "different region", settings: "cache_system_prefix_ttl: 5m\nregion: us-west-2\n", model: eligible},
		{name: "no system content", settings: "cache_system_prefix_ttl: 5m\n", model: eligible, blank: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := func(settings string, call aipapi.Call) map[string]any {
				t.Helper()
				var root yaml.Node
				err := yaml.Unmarshal([]byte("access_key_id: fake-access-key\nsecret_access_key: fake-secret\n"+settings), &root)
				if err != nil {
					t.Fatal(err)
				}
				var body map[string]any
				sends := 0
				client := &http.Client{Transport: bedrockCacheTransport(func(r *http.Request) (*http.Response, error) {
					sends++
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						return nil, err
					}
					// An intentional nonretryable response is enough to exercise SDK serialization.
					return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": {"application/json"}, "X-Amzn-Errortype": {"ValidationException"}}, Body: io.NopCloser(strings.NewReader(`{"message":"end wire capture"}`))}, nil
				})}
				be, err := backendBedrock(root, client, identity.Config{})
				if err != nil {
					t.Fatal(err)
				}
				es, openErr := be.Open(t.Context(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: tc.model}})
				if es != nil {
					_ = es.Close()
				}
				if openErr == nil || sends != 1 || body == nil {
					t.Fatalf("mock capture: sends=%d, open error=%v", sends, openErr)
				}
				return body
			}

			call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "first turn"}}}}}
			if !tc.blank {
				call.Instructions = []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("stable system text")}}}
			}
			for turn := range 5 {
				if turn == 4 {
					call.Items = append(call.Items,
						aipapi.Item{Kind: aipapi.ItemKindToolCall, ID: "m-call", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "tool-1", Name: "lookup", Arguments: `{}`}},
						aipapi.Item{Kind: aipapi.ItemKindToolResult, ID: "m-result", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "tool-1", Output: `"result"`, RawOutput: true}},
					)
				}
				baseline, picked := capture(strings.NewReplacer("cache_system_prefix_ttl: 5m\n", "", "cache_system_prefix_ttl: 1h\n", "").Replace(tc.settings), call), capture(tc.settings, call)
				if tc.cache {
					system, _ := picked["system"].([]any)
					point := map[string]any{"type": "default"}
					if tc.name == "one hour" {
						point["ttl"] = "1h"
					}
					checkpoint := map[string]any{"cachePoint": point}
					if len(system) != 2 || !reflect.DeepEqual(system[1], checkpoint) {
						t.Fatalf("turn %d: system=%#v, want system text followed by %#v", turn, system, checkpoint)
					}
					picked["system"] = system[:1]
				}
				if !reflect.DeepEqual(picked, baseline) {
					t.Fatalf("turn %d: cache option modified other provider fields", turn)
				}
				call.Items = append(call.Items,
					aipapi.Item{Kind: aipapi.ItemKindMessage, ID: fmt.Sprintf("m-asst-%d", turn), Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "assistant history"}}},
					aipapi.Item{Kind: aipapi.ItemKindMessage, ID: fmt.Sprintf("m-next-%d", turn), Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "next turn"}}},
				)
			}
		})
	}
}
