package frontend

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestAnthropicSpilledOrderedCacheMatchesInline(t *testing.T) {
	text := strings.Repeat("cache text <é>\n", 8192)
	for _, tc := range []struct {
		name     string
		body     string
		userText string
		field    func(*aipapi.Call) (string, *aipapi.ContentBlob)
	}{
		{"system", fmt.Sprintf(`{"model":"m","max_tokens":16,"system":[{"type":"text","text":%q,"cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hi"}]}`, text), "hi", func(c *aipapi.Call) (string, *aipapi.ContentBlob) {
			p := c.Instructions[0].Parts[0]
			return p.Text, p.TextBlob
		}},
		{"message", fmt.Sprintf(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":%q,"cache_control":{"type":"ephemeral"}}]}]}`, text), strings.TrimSuffix(text, "\n"), func(c *aipapi.Call) (string, *aipapi.ContentBlob) {
			p := c.Items[0].Content[0]
			return p.Text, p.TextBlob
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bodies := make(chan map[string]any, 2)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode upstream body: %v", err)
					http.Error(w, "invalid", http.StatusBadRequest)
					return
				}
				bodies <- body
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"m\",\"content\":[],\"stop_reason\":null,\"stop_sequence\":null,\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			}))
			t.Cleanup(upstream.Close)
			backend := anthropicmessages.NewBackend(anthropicmessages.Config{BaseURL: upstream.URL, APIKey: "test-key", HTTPClient: upstream.Client(), SupportsClientOrderedCacheBreakpoints: true})
			var want []aipapi.OrderedCacheAnchor
			for _, withSpill := range []bool{false, true} {
				exec := &CapturingExecutor{}
				exec.Script.Stream = func(ctx context.Context) aipapi.EventStream {
					call := exec.Calls[0]
					if len(call.Messages) != 0 || len(call.Items) != 1 || call.Items[0].Role != aipapi.RoleUser || len(call.Items[0].Content) != 1 || call.Items[0].Content[0].Kind != aipapi.ContentPartText {
						t.Fatal("expected ordered user text without a Messages mirror")
					}
					inline, blob := tc.field(call)
					if (blob != nil) != withSpill || (withSpill && inline != "") || (!withSpill && inline != strings.TrimSuffix(text, "\n")) {
						t.Errorf("unexpected text representation, spill=%v", withSpill)
					}
					if err := aipapi.ValidateOrderedCacheBreakpoints(*call); err != nil {
						t.Errorf("validate cache layout: %v", err)
					}
					if err := aipapi.ResolveOrderedCacheBreakpoints(*call); err != nil {
						t.Errorf("resolve cache identity: %v", err)
					}
					anchors, present, err := call.OrderedCacheBreakpoints()
					if err != nil || !present || len(anchors) != 1 {
						t.Errorf("ordered cache carrier absent or invalid: %v", err)
					} else if !withSpill {
						want = anchors
					} else if !reflect.DeepEqual(anchors, want) {
						t.Error("spill changed ordered cache anchor identity")
					}
					cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}}
					target := aipapi.DefaultLegacyProjectionTarget(backend.ResolveCaps(ctx, *call, cand), backend.ReplaySupport)
					target.SupportedExtensions = backend.DialectSupport.ExtensionTypes
					adapted, err := aipapi.AdaptCallForCandidate(*call, target)
					if err != nil {
						t.Fatalf("adapt for actual Anthropic candidate: %v", err)
					}
					stream, err := backend.Open(ctx, adapted, cand)
					if err != nil {
						t.Errorf("open actual Anthropic adapter: %v", err)
					} else {
						_ = stream.Close()
					}
					return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventResponseFinished}})
				}
				budget := int64(4 * spill.Threshold)
				ctx := t.Context()
				if withSpill {
					ctx = frontendpipe.WithCanonicalSpillLedger(ctx, spill.NewLedger())
					budget = spill.Threshold
				}
				h := &anthropic.Handler{Exec: exec, DefaultRouteSelector: "stub:default", DecodeAdmission: decodeqos.New(1, budget)}
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/messages", strings.NewReader(tc.body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK || len(exec.Calls) != 1 {
					t.Fatalf("spill=%v: HTTP %d, calls=%d, %s", withSpill, rec.Code, len(exec.Calls), rec.Body)
				}
			}
			if len(bodies) != 2 {
				t.Fatalf("expected both inline and spilled sends, got %d", len(bodies))
			}
			inline, spilled := <-bodies, <-bodies
			if !reflect.DeepEqual(inline, spilled) {
				t.Fatal("provider request changed under spilling")
			}
			wantContent := map[string]any{"type": "text", "text": tc.userText}
			if tc.name == "message" {
				wantContent["cache_control"] = map[string]any{"type": "ephemeral"}
			}
			wantMessages := []any{map[string]any{"role": "user", "content": []any{wantContent}}}
			if !reflect.DeepEqual(spilled["messages"], wantMessages) {
				t.Fatal("provider request changed the user message")
			}
			raw, err := json.Marshal(spilled)
			if err != nil || !strings.Contains(string(raw), `"cache_control":{"type":"ephemeral"}`) {
				t.Fatal("provider request omitted the explicit cache marker")
			}
		})
	}
}
