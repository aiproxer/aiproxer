package frontend

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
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
		p := call.Messages[0].Parts[0]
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
		{"gemini", gemini.Mount, "/v1beta/models/m:generateContent", fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"text":%s}]}]}`, quote), payload, text},
		{"gemini tool output", gemini.Mount, "/v1beta/models/m:generateContent", fmt.Sprintf(`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"data": %s}}}]}]}`, quote), `{"data": ` + string(quote) + `}`, text},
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
				if len(executor.Calls) != 1 {
					t.Fatalf("injected=%t: executor calls=%d, HTTP %d: %s", injected, len(executor.Calls), rec.Code, rec.Body)
				}
				call := executor.Calls[0]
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
	exec := &CapturingExecutor{Script: EventScript{Events: []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventResponseFinished}}}}
	h := &anthropic.Handler{Exec: exec, DefaultRouteSelector: "stub:default", DecodeAdmission: decodeqos.New(1, spill.Threshold)}
	a, b := " "+strings.Repeat("alpha ", 13000), strings.Repeat("β", 39000)+" "
	body := fmt.Sprintf(`{"model":"m","max_tokens":16,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":[{"type":"text","text":%q},{"type":"text","text":"between"},{"type":"text","text":%q}]}]}]}`, a, b)
	ctx := frontendpipe.WithCanonicalSpillLedger(t.Context(), spill.NewLedger())
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || len(exec.Calls) != 1 {
		t.Fatalf("HTTP %d with %d calls: %s", rec.Code, len(exec.Calls), rec.Body)
	}
	part := exec.Calls[0].Messages[1].Parts[0]
	if part.TextBlob == nil || part.Text != "" || part.TextBlob.SHA256() != sha256.Sum256([]byte(a+"between"+b)) {
		t.Fatal("expected the exact joined text in one canonical spill")
	}
}
