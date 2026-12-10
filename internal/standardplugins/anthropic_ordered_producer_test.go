package standardplugins

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	anthropicfrontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOrderedAnthropicWire_ReasoningRequiresAssistant(t *testing.T) {
	for _, block := range []struct{ name, content string }{
		{"thinking", `{"type":"thinking","thinking":"t","signature":"s"}`},
		{"redacted_thinking", `{"type":"redacted_thinking","data":"opaque"}`},
	} {
		for _, role := range []string{"user", "system", "assistant"} {
			t.Run(block.name+"/"+role, func(t *testing.T) {
				body := fmt.Sprintf(`{"model":%q,"max_tokens":64,"messages":[{"role":%q,"content":[%s]}]}`, cacheWireModel, role, block.content)
				_, err := anthropicfrontend.DecodeMessageRequest([]byte(body), anthropicfrontend.DecodeOptions{RouteSelector: "anthropic:" + cacheWireModel})
				if role == "assistant" {
					if err != nil {
						t.Errorf("assistant reasoning decode: %v", err)
					}
				} else if err == nil {
					t.Error("non-assistant reasoning must be rejected during decode")
				}
				capture := &orderedWireCapture{}
				w, logs, _ := orderedWireRequest(t, map[string]execbackend.Backend{"anthropic": orderedWireNativeBackend(t, capture.client())}, "anthropic:"+cacheWireModel, "serve", body)
				bodies, _ := capture.snapshot()
				if role != "assistant" {
					if w.Code != http.StatusBadRequest || len(bodies) != 0 {
						t.Errorf("want 400 without provider send; status=%d sends=%d body=%s logs=%s", w.Code, len(bodies), w.Body, logs)
					}
					var response struct {
						Error struct{ Type string }
					}
					if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
						t.Fatal(err)
					}
					if response.Error.Type != "invalid_request_error" {
						t.Fatalf("error type=%q", response.Error.Type)
					}
					return
				}
				if w.Code != http.StatusOK || len(bodies) != 1 {
					t.Fatalf("want 200 and one provider send; status=%d sends=%d body=%s logs=%s", w.Code, len(bodies), w.Body, logs)
				}
				var wire struct {
					Messages []struct {
						Role    string
						Content []map[string]string
					}
				}
				if err := json.Unmarshal(bodies[0], &wire); err != nil {
					t.Fatal(err)
				}
				if len(wire.Messages) != 1 || wire.Messages[0].Role != "assistant" || len(wire.Messages[0].Content) != 1 {
					t.Fatalf("assistant reasoning history changed: %s", bodies[0])
				}
				var want map[string]string
				if err := json.Unmarshal([]byte(block.content), &want); err != nil {
					t.Fatal(err)
				}
				if got := wire.Messages[0].Content[0]; !maps.Equal(got, want) {
					t.Fatalf("reasoning payload changed: got=%v want=%v", got, want)
				}
			})
		}
	}
}

// Orphans/repeated IDs are existing proxy compatibility (#2600), not a claim
// that the live Anthropic service accepts partial histories.
func TestOrderedAnthropicWire_AcceptedHistories(t *testing.T) {
	large := `{"patch":"` + strings.Repeat("x", 300*1024) + `"}`
	for _, tc := range []struct {
		name, history                     string
		messages, firstBlocks, lastBlocks int
	}{
		{name: "orphan null result", history: `{"role":"user","content":[{"type":"tool_result","tool_use_id":"past","content":null},{"type":"text","text":"continue"}]}`, messages: 1, firstBlocks: 2, lastBlocks: 2},
		{name: "repeated call IDs", history: `{"role":"assistant","content":[{"type":"text","text":"before"},{"type":"tool_use","id":"c","name":"work","input":{}},{"type":"tool_use","id":"c","name":"work","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"done"}]}`, messages: 2, firstBlocks: 3, lastBlocks: 1},
		{name: "expanded history and large arguments", history: `{"role":"assistant","content":[{"type":"text","text":"before"},{"type":"tool_use","id":"c","name":"work","input":` + large + `}]}` + strings.Repeat(`,{"role":"user","content":"next"}`, aipapi.MaxItems-1), messages: 2, firstBlocks: 2, lastBlocks: aipapi.MaxItems - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := &orderedWireCapture{}
			body := fmt.Sprintf(`{"model":%q,"max_tokens":32,"messages":[%s]}`, cacheWireModel, tc.history)
			w, logs, _ := orderedWireRequest(t, map[string]execbackend.Backend{"anthropic": orderedWireNativeBackend(t, capture.client())}, "anthropic:"+cacheWireModel, "serve", body)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s logs=%s", w.Code, w.Body, logs)
			}
			bodies, _ := capture.snapshot()
			if len(bodies) != 1 {
				t.Fatalf("provider sends=%d", len(bodies))
			}
			var wire struct {
				Messages []struct{ Content []map[string]json.RawMessage }
			}
			if err := json.Unmarshal(bodies[0], &wire); err != nil {
				t.Fatal(err)
			}
			if len(wire.Messages) != tc.messages || len(wire.Messages[0].Content) != tc.firstBlocks || len(wire.Messages[len(wire.Messages)-1].Content) != tc.lastBlocks {
				t.Fatalf("provider history shape: messages=%d", len(wire.Messages))
			}
			switch tc.name {
			case "orphan null result":
				if string(wire.Messages[0].Content[0]["tool_use_id"]) != `"past"` || wire.Messages[0].Content[0]["content"] != nil {
					t.Fatal("orphan result changed or empty text fabricated")
				}
			case "repeated call IDs":
				for _, block := range wire.Messages[0].Content[1:] {
					if string(block["id"]) != `"c"` || string(block["name"]) != `"work"` {
						t.Fatal("repeated tool identity changed")
					}
				}
			default:
				if string(wire.Messages[0].Content[1]["input"]) != large {
					t.Fatal("large arguments changed")
				}
			}
		})
	}
}
