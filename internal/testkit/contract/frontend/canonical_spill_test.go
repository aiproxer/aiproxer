package frontend

import (
	"context"
	"crypto/sha256"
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
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/gemini"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openresponses"
	"github.com/aiproxer/aiproxer/internal/testkit/contract/semantic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestBundledCreateMountsStayInlineUnlessSpillInjected(t *testing.T) {
	payload := strings.Repeat("α🙂xy", spill.Threshold/8)
	if len(payload) != spill.Threshold {
		t.Fatalf("fixture is not at threshold: %d", len(payload))
	}
	quote, _ := json.Marshal(payload)
	text := func(call *aipapi.Call) (string, *aipapi.ContentBlob) {
		p := aipapi.NormalizedItems(*call)[0].Content[0]
		if p.Kind == aipapi.ContentPartRefusal {
			return p.Refusal, p.RefusalBlob
		}
		return p.Text, p.TextBlob
	}
	type fragmentCase struct {
		name       string
		mount      funcFrontendMount
		path, body string
		want       string
		field      func(*aipapi.Call) (string, *aipapi.ContentBlob)
	}
	for _, tc := range []fragmentCase{
		{"openai chat", openailegacy.Mount, "/v1/chat/completions", fmt.Sprintf(`{"model":"m","messages":[{"content":%s,"role":"user"}]}`, quote), payload, text},
		{"openai chat refusal", openailegacy.Mount, "/v1/chat/completions", fmt.Sprintf(`{"model":"m","messages":[{"role":"assistant","refusal":%s}]}`, quote), payload, text},
		{"openai responses", openairesponses.Mount, "/v1/responses", fmt.Sprintf(`{"model":"m","input":%s}`, quote), payload, func(c *aipapi.Call) (string, *aipapi.ContentBlob) {
			p := c.Items[0].Content[0]
			return p.Text, p.TextBlob
		}},
		{"openresponses", openresponses.Mount, "/openresponses/v1/responses", fmt.Sprintf(`{"model":"m","store":false,"input":%s}`, quote), payload, func(c *aipapi.Call) (string, *aipapi.ContentBlob) {
			p := c.Items[0].Content[0]
			return p.Text, p.TextBlob
		}},
		{"anthropic", anthropic.Mount, "/v1/messages", fmt.Sprintf(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":%s}]}`, quote), payload, text},
		{"gemini", gemini.Mount, "/v1beta/models/m:generateContent", fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"text":%s}]}]}`, quote), payload, func(c *aipapi.Call) (string, *aipapi.ContentBlob) {
			p := c.Items[0].Content[0]
			return p.Text, p.TextBlob
		}},
		{"gemini tool output", gemini.Mount, "/v1beta/models/m:generateContent", fmt.Sprintf(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"data": %s}}}]}]}`, quote), `{"data": ` + string(quote) + `}`, func(c *aipapi.Call) (string, *aipapi.ContentBlob) {
			p := c.Items[1].ToolResult
			return p.Output, p.OutputBlob
		}},
		{"openai responses tool JSON", openairesponses.Mount, "/v1/responses", fmt.Sprintf(`{"model":"m","input":[{"role":"user","content":"hi"},{"type":"function_call","name":"read","call_id":"c1","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":{"result": %s}}]}`, quote), `{"result": ` + string(quote) + `}`, func(c *aipapi.Call) (string, *aipapi.ContentBlob) {
			p := c.Items[2].ToolResult
			return p.Output, p.OutputBlob
		}},
		{"openresponses tool text", openresponses.Mount, "/openresponses/v1/responses", fmt.Sprintf(`{"model":"m","store":false,"input":[{"type":"function_call","name":"read","call_id":"c1","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":%s}]}`, quote), payload, func(c *aipapi.Call) (string, *aipapi.ContentBlob) {
			p := c.Items[1].ToolResult
			return p.Output, p.OutputBlob
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := &CapturingExecutor{Script: EventScript{Events: []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventResponseFinished}}}}
			id := "fixture"
			if strings.HasPrefix(tc.name, "openresponses") {
				id = "openresponses"
			}
			h := &MountedHarness{Descriptor: semantic.SubjectDescriptor{ID: id}, Mount: tc.mount, ExecutorBoundary: executor, AuthProvider: allowFrontendTCKAuth{}}
			if err := h.Reset(); err != nil {
				t.Fatal(err)
			}
			var inlineID string
			for _, injected := range []bool{false, true} {
				ctx := t.Context()
				if injected {
					ctx = frontendpipe.WithCanonicalSpillLedger(ctx, spill.NewLedger())
				}
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, tc.path, strings.NewReader(tc.body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				executor.Calls = nil
				h.Handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK || len(executor.Calls) != 1 {
					t.Fatalf("injected=%t: executor calls=%d, HTTP %d: %s", injected, len(executor.Calls), rec.Code, rec.Body)
				}
				call := executor.Calls[0]
				if tc.name == "anthropic" || strings.HasPrefix(tc.name, "openai chat") {
					if !call.HasItemAuthority() || len(call.Items) != 1 || call.Items[0].Kind != aipapi.ItemKindMessage || len(call.Items[0].Content) != 1 {
						t.Fatal("expected ordered content without a Messages mirror")
					}
				}
				inline, blob := tc.field(call)
				if !injected {
					if blob != nil || inline != tc.want {
						t.Fatalf("live mount: blob=%t and %d inline bytes, want %d exact inline", blob != nil, len(inline), len(tc.want))
					}
					inlineID = call.ID
				} else {
					if blob == nil || inline != "" {
						t.Fatalf("injected mount: blob=%t and %d inline bytes", blob != nil, len(inline))
					}
					if blob.Len() != int64(len(tc.want)) || blob.SHA256() != sha256.Sum256([]byte(tc.want)) {
						t.Fatal("wrong spilled payload length or digest")
					}
					if call.ID == "" || call.ID == inlineID {
						t.Fatalf("separate ID-less submissions must have distinct request IDs: %q vs %q", call.ID, inlineID)
					}
				}
			}
		})
	}
}

func TestAnthropicCreate_SpillsJoinedToolResultWithinDecodeBudget(t *testing.T) {
	a, b := " "+strings.Repeat("alpha ", 13000), strings.Repeat("β", 39000)+" "
	want := a + "between" + b
	body := fmt.Sprintf(`{"model":"m","max_tokens":16,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":[{"type":"text","text":%q},{"type":"text","text":"between"},{"type":"text","text":%q}]}]}]}`, a, b)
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
	backend := anthropicmessages.NewBackend(anthropicmessages.Config{BaseURL: upstream.URL, APIKey: "test-key", HTTPClient: upstream.Client()})
	for _, withSpill := range []bool{false, true} {
		exec := &CapturingExecutor{}
		exec.Script.Stream = func(ctx context.Context) aipapi.EventStream {
			call := exec.Calls[0]
			if !call.HasItemAuthority() || len(call.Items) != 2 || call.Items[0].Kind != aipapi.ItemKindToolCall || call.Items[1].Kind != aipapi.ItemKindToolResult || call.Items[1].ToolResult == nil {
				t.Fatal("expected ordered tool call and result without a Messages mirror")
			}
			result := call.Items[1].ToolResult
			if result.CallID != "c1" || result.OutputLen() != int64(len(want)) || result.OutputSHA256() != sha256.Sum256([]byte(want)) {
				t.Fatal("expected the exact joined text in one canonical result")
			}
			if (result.OutputBlob != nil) != withSpill || (withSpill && result.Output != "") || (!withSpill && result.Output != want) {
				t.Fatalf("unexpected result representation, spill=%v", withSpill)
			}
			for range 2 {
				r, err := result.OpenOutput()
				if err != nil {
					t.Fatalf("open joined result: %v", err)
				}
				got, err := io.ReadAll(r)
				closeErr := r.Close()
				if err != nil || closeErr != nil || string(got) != want {
					t.Fatalf("reopen changed joined result: read=%v close=%v", err, closeErr)
				}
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
				t.Fatalf("open actual Anthropic adapter: %v", err)
			}
			if err := stream.Close(); err != nil {
				t.Fatalf("close actual Anthropic stream: %v", err)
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
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || len(exec.Calls) != 1 {
			t.Fatalf("spill=%v: HTTP %d with %d calls: %s", withSpill, rec.Code, len(exec.Calls), rec.Body)
		}
	}
	if len(bodies) != 2 {
		t.Fatalf("expected both inline and spilled sends, got %d", len(bodies))
	}
	inline, spilled := <-bodies, <-bodies
	if !reflect.DeepEqual(inline, spilled) {
		t.Fatal("provider request changed under spilling")
	}
	wantMessages := []any{
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "c1", "name": "read", "input": map[string]any{}}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "c1", "is_error": false, "content": []any{map[string]any{"type": "text", "text": want}}}}},
	}
	if !reflect.DeepEqual(spilled["messages"], wantMessages) {
		t.Fatalf("provider request changed tool identity, order or joined result text: %s", strings.ReplaceAll(fmt.Sprint(spilled["messages"]), want, "<joined result>"))
	}
}
