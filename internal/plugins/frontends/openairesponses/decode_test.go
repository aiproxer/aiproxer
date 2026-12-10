package openairesponses_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/adapter"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/openrouterwire"
	"github.com/aiproxer/aiproxer/internal/refclient/refclienttest"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func readGolden(t *testing.T, name string) []byte {
	t.Helper()
	p := filepath.Join(refclienttest.ModuleRoot(t), "testdata", "openairesponses_frontend", name)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDecodeCreate_EmptyFunctionOutputSurvivesOrderedPreparation(t *testing.T) {
	for _, output := range []string{"", "ok"} {
		t.Run(fmt.Sprintf("output=%q", output), func(t *testing.T) {
			body := fmt.Appendf(nil, `{"model":"m","input":[{"type":"function_call","call_id":"c","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":%q}]}`, output)
			decoded, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "stub:m"})
			if err != nil {
				t.Fatal(err)
			}
			call := *decoded.Call
			if err := call.Validate(); err != nil {
				t.Fatalf("supported decoded input must validate: %v", err)
			}
			if !call.HasItemAuthority() {
				items, _, err := aipapi.ProjectLegacyToOrderedItems(aipapi.Call{
					Route: call.Route, Instructions: call.Instructions, Messages: call.Messages,
				}, aipapi.DefaultOrderedItemProjectionTarget())
				if err != nil {
					t.Fatal(err)
				}
				call.Items, call.Messages, call.Instructions = items, nil, nil
			}
			if len(call.Items) != 2 || call.Items[0].Kind != aipapi.ItemKindToolCall ||
				call.Items[1].Kind != aipapi.ItemKindToolResult || call.Items[1].ToolResult == nil {
				t.Fatalf("call/result history changed: %+v", call.Items)
			}
			result := call.Items[1].ToolResult
			if result.CallID != "c" || result.Output != output || len(result.Parts) != 0 {
				t.Fatalf("function result must retain its exact output without fabricated parts: %+v", result)
			}
			if err := call.Validate(); err != nil {
				t.Fatalf("ordered preparation must preserve the supported function result: %v", err)
			}
		})
	}
}

func TestDecodeCreate_OrderedFunctionResultReachesConnector(t *testing.T) {
	decoded, err := openairesponses.DecodeCreateRequest([]byte(`{"model":"m","input":[{"type":"function_call","call_id":"c","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"ok"}]}`), openairesponses.DecodeOptions{RouteSelector: "stub:m"})
	if err != nil {
		t.Fatal(err)
	}
	call := *decoded.Call
	if err := call.Validate(); err != nil {
		t.Fatal(err)
	}
	neg := backendplugin.Negotiation{
		Compatible: true, NegotiatedMinor: backendplugin.ProtocolMinorOrderedItems,
		EnabledFeatures: []string{backendplugin.FeatureOrderedItems},
	}
	if _, err := adapter.InvocationFromCall(call, routing.AttemptCandidate{}, neg); err != nil {
		t.Fatalf("existing decoded history must reach the connector: %v", err)
	}
	if !call.HasItemAuthority() {
		items, _, err := aipapi.ProjectLegacyToOrderedItems(aipapi.Call{
			Route: call.Route, Messages: call.Messages,
		}, aipapi.DefaultOrderedItemProjectionTarget())
		if err != nil {
			t.Fatal(err)
		}
		call.Items, call.Messages = items, nil
	}
	if err := call.Validate(); err != nil {
		t.Fatalf("ordered history must validate: %v", err)
	}
	inv, err := adapter.InvocationFromCall(call, routing.AttemptCandidate{}, neg)
	if err != nil {
		t.Fatalf("producer authority move must retain connector support: %v", err)
	}
	if len(inv.Items) != 2 || inv.Items[1].ToolResult == nil || inv.Items[1].ToolResult.CallID != "c" || inv.Items[1].ToolResult.Output == nil || *inv.Items[1].ToolResult.Output != "ok" {
		t.Fatalf("connector history changed: %+v", inv.Items)
	}
}

func TestDecodeCreate_textNonStream(t *testing.T) {
	t.Parallel()
	body := readGolden(t, "create_text_nonstream.json")
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Stream {
		t.Fatal("expected stream false")
	}
	if d.Model != "gpt-4o-mini" {
		t.Fatalf("model %q", d.Model)
	}
	if openairesponses.ModelFromCall(d.Call) != "gpt-4o-mini" {
		t.Fatal("model extension")
	}
	if got := d.Call.Route.Selector; got != "stub:gpt-4o-mini" {
		t.Fatalf("route %q", got)
	}
	if d.Call.Messages != nil || len(d.Call.Items) != 1 || d.Call.Items[0].Role != aipapi.RoleUser {
		t.Fatalf("messages: %+v", d.Call.Items)
	}
	if len(d.Call.Items[0].Content) != 1 || d.Call.Items[0].Content[0].Kind != aipapi.ContentPartText {
		t.Fatalf("parts: %+v", d.Call.Items[0].Content)
	}
	if d.Call.Items[0].Content[0].Text != "ping" {
		t.Fatalf("text %q", d.Call.Items[0].Content[0].Text)
	}
	if d.Call.Tools == nil {
		t.Fatal("expected empty tools slice, got nil")
	}
	if len(d.Call.Tools) != 0 {
		t.Fatalf("tools: %+v", d.Call.Tools)
	}
	if d.Call.Instructions == nil {
		t.Fatal("expected empty instructions slice, got nil")
	}
	if len(d.Call.Instructions) != 0 {
		t.Fatalf("instructions: %+v", d.Call.Instructions)
	}
	if err := d.Call.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeCreate_ContinuationControls(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, fields, wantError string
	}{
		{"omitted", "", ""},
		{"null", `,"previous_response_id":null,"store":null,"truncation":null`, ""},
		{"stateless", `,"store":false,"truncation":"disabled"`, ""},
		{"continuation", `,"previous_response_id":"resp_prev"`, "previous_response_id"},
		{"empty response ID", `,"previous_response_id":""`, "previous_response_id"},
		{"storage", `,"store":true`, "store"},
		{"automatic truncation", `,"truncation":"auto"`, ""},
		{"invalid truncation", `,"truncation":"unknown"`, "truncation"},
		{"invalid store type", `,"store":"false"`, "store"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"m","input":"hi"` + tc.fields + `}`)
			d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "stub:m"})
			if tc.wantError == "" {
				if err != nil || d == nil {
					t.Fatalf("expected successful decode, got %v", err)
				}
			} else if d != nil || err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("expected decode to reject %s, got decoded=%t, err=%v", tc.wantError, d != nil, err)
			}
		})
	}
}

func TestDecodeCreate_PromptCacheKey(t *testing.T) {
	for _, tc := range []struct {
		raw, want string
		invalid   bool
	}{
		{`" client-owned-key "`, "client-owned-key", false},
		{`null`, "", false},
		{`42`, "", true},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			d, err := openairesponses.DecodeCreateRequest([]byte(`{"model":"m","input":"hi","prompt_cache_key":`+tc.raw+`}`), openairesponses.DecodeOptions{RouteSelector: "stub:m"})
			if tc.invalid {
				if err == nil {
					t.Fatal("non-string key accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if d.Call.PromptCacheKey != tc.want {
				t.Fatalf("key = %q, want %q", d.Call.PromptCacheKey, tc.want)
			}
			if _, ok := d.Call.Extensions[openrouterwire.ExtraBodyExtPrefix+"prompt_cache_key"]; ok {
				t.Fatal("canonical key duplicated as provider extra body")
			}
		})
	}
}

func TestDecodeCreate_nestedTextVerbosityBecomesCanonicalAndPreservesSiblings(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt-4o-mini","input":"hi","text":{"verbosity":" HIGH ","format":{"type":"text"}}}`)
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "stub:gpt-4o-mini"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Call.Options.Verbosity != aipapi.VerbosityHigh {
		t.Fatalf("verbosity = %q, want high", d.Call.Options.Verbosity)
	}
	textRaw := d.Call.Extensions[openrouterwire.ExtraBodyExtPrefix+"text"]
	if string(textRaw) != `{"format":{"type":"text"}}` {
		t.Fatalf("preserved text fields = %s", textRaw)
	}

	bad := []byte(`{"model":"gpt-4o-mini","input":"hi","text":{"verbosity":"extreme"}}`)
	if _, err := openairesponses.DecodeCreateRequest(bad, openairesponses.DecodeOptions{RouteSelector: "stub:gpt-4o-mini"}); err == nil {
		t.Fatal("expected invalid verbosity error")
	}
}

func TestDecodeCreate_ReasoningEffortPreservesOpaqueConfig(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, config, effort string
	}{
		{name: "absent"},
		{name: "null config", config: "null"},
		{name: "null effort", config: `{"effort":null,"summary":"auto"}`},
		{name: "summary alone", config: `{"summary":"detailed"}`},
		{name: "documented effort", config: `{"effort":"low","summary":"auto"}`, effort: "low"},
		{name: "provider-specific effort stays opaque", config: `{"effort":"provider-specific"}`},
		{name: "padded effort stays opaque", config: `{"effort":" low "}`},
		{name: "newest documented effort", config: `{"effort":"max"}`, effort: "max"},
		{name: "non-string effort stays opaque", config: `{"effort":3}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reasoning := ""
			if tc.config != "" {
				reasoning = `,"reasoning":` + tc.config
			}
			body := fmt.Appendf(nil, `{"model":"model","input":"test"%s}`, reasoning)
			decoded, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "stub:model"})
			if err != nil {
				t.Fatal(err)
			}
			if got := decoded.Call.Options.ReasoningEffort; got != tc.effort {
				t.Errorf("effort = %q, want %q", got, tc.effort)
			}
			wantOpaque := tc.config
			if wantOpaque == "null" {
				wantOpaque = ""
			}
			if got := string(decoded.Call.Extensions[openrouterwire.ExtReasoning]); got != wantOpaque {
				t.Errorf("opaque reasoning = %q, want %q", got, wantOpaque)
			}
		})
	}
}

func TestDecodeCreate_textStream(t *testing.T) {
	t.Parallel()
	body := readGolden(t, "create_text_stream.json")
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !d.Stream {
		t.Fatal("expected stream true")
	}
}

func TestDecodeCreate_invocationMetadata_nonStream(t *testing.T) {
	t.Parallel()
	body := readGolden(t, "create_text_nonstream.json")
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Call.Invocation.Operation != aipapi.OperationOpenAIResponses {
		t.Fatalf("operation = %q, want %q", d.Call.Invocation.Operation, aipapi.OperationOpenAIResponses)
	}
	if d.Call.Invocation.DeliveryMode != aipapi.DeliveryModeNonStreaming {
		t.Fatalf("delivery mode = %q, want %q", d.Call.Invocation.DeliveryMode, aipapi.DeliveryModeNonStreaming)
	}
}

func TestDecodeCreate_invocationMetadata_stream(t *testing.T) {
	t.Parallel()
	body := readGolden(t, "create_text_stream.json")
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Call.Invocation.Operation != aipapi.OperationOpenAIResponses {
		t.Fatalf("operation = %q, want %q", d.Call.Invocation.Operation, aipapi.OperationOpenAIResponses)
	}
	if d.Call.Invocation.DeliveryMode != aipapi.DeliveryModeStreaming {
		t.Fatalf("delivery mode = %q, want %q", d.Call.Invocation.DeliveryMode, aipapi.DeliveryModeStreaming)
	}
}

func TestDecodeCreate_multimodal(t *testing.T) {
	t.Parallel()
	body := readGolden(t, "create_multimodal_nonstream.json")
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Call.Items) != 1 || d.Call.Items[0].Kind != aipapi.ItemKindMessage || d.Call.Messages != nil {
		t.Fatalf("ordered message: %+v", d.Call)
	}
	parts := d.Call.Items[0].Content
	if len(parts) != 3 {
		t.Fatalf("want 3 parts, got %d", len(parts))
	}
	if parts[0].Kind != aipapi.ContentPartText || parts[0].Text != "describe attachments" {
		t.Fatalf("part0: %+v", parts[0])
	}
	if parts[1].Kind != aipapi.ContentPartImageRef || !strings.Contains(parts[1].ImageRef, "base64,") {
		t.Fatalf("part1: %+v", parts[1])
	}
	if parts[1].ImageMIME != "image/png" {
		t.Fatalf("image mime %q", parts[1].ImageMIME)
	}
	if parts[2].Kind != aipapi.ContentPartFileRef || parts[2].FileMIME != "application/pdf" {
		t.Fatalf("part2: %+v", parts[2])
	}
	if err := d.Call.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeCreate_requiresRoute(t *testing.T) {
	t.Parallel()
	body := readGolden(t, "create_text_nonstream.json")
	_, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: ""})
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestDecodeCreate_invalidJSON(t *testing.T) {
	t.Parallel()
	_, err := openairesponses.DecodeCreateRequest([]byte("{"), openairesponses.DecodeOptions{
		RouteSelector: "stub:m",
	})
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestDecodeCreate_functionCallInputItem(t *testing.T) {
	t.Parallel()
	const body = `{"model":"gpt-4o-mini","input":[{"type":"function_call","id":"x","call_id":"c","name":"n","arguments":"{\"a\":1}"}]}`
	d, err := openairesponses.DecodeCreateRequest([]byte(body), openairesponses.DecodeOptions{
		RouteSelector: "stub:m",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Call.Items) != 1 || d.Call.Items[0].Kind != aipapi.ItemKindToolCall || d.Call.Items[0].ToolCall == nil || d.Call.Messages != nil {
		t.Fatalf("ordered call: %+v", d.Call)
	}
	tool := d.Call.Items[0].ToolCall
	if tool.CallID != "c" || tool.Name != "n" {
		t.Fatalf("tool identity: %+v", tool)
	}
	if got := string(tool.Arguments); got != `{"a":1}` {
		t.Fatalf("arguments = %s, want the exact argument document", got)
	}
	if err := d.Call.Validate(); err != nil {
		t.Fatal(err)
	}
}

// TestDecodeCreate_functionCallHistoryPreservesOrderAndExactArguments proves a
// two-call Responses history reaches the canonical message view with its exact
// tool identity, argument bytes, and item order, and that the ordered-item
// projector used by OpenResponses-compatible backends consumes it without an
// envelope or a reordering.
func TestDecodeCreate_functionCallHistoryPreservesOrderAndExactArguments(t *testing.T) {
	t.Parallel()
	const body = `{
  "model":"gpt-4o-mini",
  "stream":true,
  "input":[
    {"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},
    {"type":"function_call","id":"fc_1","call_id":"call_1","name":"close_agent","arguments":"{\"target\":\"nope\",\"nested\":{\"b\":2,\"a\":1}}"},
    {"type":"function_call_output","call_id":"call_1","output":"err"},
    {"type":"function_call","id":"fc_2","call_id":"call_2","name":"exec_command","arguments":"{\"cmd\":\"echo hi\"}"},
    {"type":"function_call_output","call_id":"call_2","output":"hi"}
  ]
}`
	d, err := openairesponses.DecodeCreateRequest([]byte(body), openairesponses.DecodeOptions{
		RouteSelector: "stub:m",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Call.Validate(); err != nil {
		t.Fatal(err)
	}
	wantCalls := []struct {
		callID, name, arguments string
	}{
		{"call_1", "close_agent", `{"target":"nope","nested":{"b":2,"a":1}}`},
		{"call_2", "exec_command", `{"cmd":"echo hi"}`},
	}
	if d.Call.Messages != nil {
		t.Fatalf("legacy history retained: %+v", d.Call.Messages)
	}
	items := d.Call.Items
	wantKinds := []aipapi.ItemKind{
		aipapi.ItemKindMessage,
		aipapi.ItemKindToolCall,
		aipapi.ItemKindToolResult,
		aipapi.ItemKindToolCall,
		aipapi.ItemKindToolResult,
	}
	if len(items) != len(wantKinds) {
		t.Fatalf("items = %d, want %d: %+v", len(items), len(wantKinds), items)
	}
	for i, want := range wantKinds {
		if items[i].Kind != want {
			t.Fatalf("Items[%d].Kind = %q, want %q", i, items[i].Kind, want)
		}
	}
	if items[0].Role != aipapi.RoleUser || len(items[0].Content) != 1 || items[0].Content[0].Text != "hi" {
		t.Fatalf("first user message: %+v", items[0])
	}
	for i, want := range wantCalls {
		result := items[2+i*2].ToolResult
		if result == nil || result.CallID != want.callID || result.Output != []string{"err", "hi"}[i] {
			t.Fatalf("result %d: %+v", i, result)
		}
		toolCall := items[1+i*2].ToolCall
		if toolCall == nil || toolCall.CallID != want.callID || toolCall.Name != want.name {
			t.Fatalf("item call %d identity: %+v", i, toolCall)
		}
		if got := string(toolCall.Arguments); got != want.arguments {
			t.Fatalf("item call %d arguments = %s, want %s", i, got, want.arguments)
		}
	}
}

// TestDecodeCreate_functionCallArgumentForms pins how the Responses wire
// argument string is decoded once without parsing its text as a document.
func TestDecodeCreate_functionCallArgumentSemanticByteLimit(t *testing.T) {
	for _, text := range []string{strings.Repeat("\n", aipapi.MaxToolParametersBytes), strings.Repeat("雪", 87381) + "x"} {
		encoded, err := json.Marshal(text)
		if err != nil {
			t.Fatal(err)
		}
		if len(encoded) <= aipapi.MaxToolParametersBytes {
			t.Fatal("control must distinguish wire bytes from semantic bytes")
		}
		body := `{"model":"m","input":[{"type":"function_call","call_id":"c","name":"work","arguments":` + string(encoded) + `}]}`
		decoded, err := openairesponses.DecodeCreateRequest([]byte(body), openairesponses.DecodeOptions{RouteSelector: "stub:m"})
		if err != nil {
			t.Fatal(err)
		}
		if decoded.Call.Items[0].ToolCall.Arguments != text {
			t.Fatal("semantic text at 262144 bytes changed")
		}
	}
}

func TestDecodeCreate_functionCallArgumentForms(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		argumentsJSON string
		want          string
	}{
		{name: "string object document", argumentsJSON: `"{\"a\": 1}"`, want: `{"a": 1}`},
		{name: "literal object document", argumentsJSON: `{"a": 1}`, want: `{"a": 1}`},
		{name: "array string", argumentsJSON: `"[1,2]"`, want: `[1,2]`},
		{name: "string document keeps its quoted argument text", argumentsJSON: `"\"hello\""`, want: `"hello"`},
		{name: "absent", argumentsJSON: ``, want: ""},
		{name: "null", argumentsJSON: `null`, want: ""},
		{name: "empty string", argumentsJSON: `""`, want: ""},
		{name: "whitespace", argumentsJSON: `" \t\r\n"`, want: " \t\r\n"},
		{name: "non-json string", argumentsJSON: `"not json"`, want: "not json"},
		{name: "null document", argumentsJSON: `" null "`, want: " null "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			arguments := ""
			if tc.argumentsJSON != "" {
				arguments = `,"arguments":` + tc.argumentsJSON
			}
			body := `{"model":"m","input":[{"type":"function_call","call_id":"c","name":"n"` + arguments + `}]}`
			d, err := openairesponses.DecodeCreateRequest([]byte(body), openairesponses.DecodeOptions{
				RouteSelector: "stub:m",
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(d.Call.Items) != 1 || d.Call.Items[0].ToolCall == nil {
				t.Fatalf("ordered call: %+v", d.Call.Items)
			}
			if got := string(d.Call.Items[0].ToolCall.Arguments); got != tc.want {
				t.Fatalf("arguments = %s, want %s", got, tc.want)
			}
			if err := d.Call.Validate(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDecodeCreate_skipsEmptyNamedFunctionCallFragments(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model":"gpt-4o-mini",
  "input":[
    {"type":"message","role":"user","content":"hi"},
    {"type":"function_call","call_id":"call_good","name":"bash","arguments":"{\"command\":\"ls\"}"},
    {"type":"function_call","call_id":"call_bad","name":"","arguments":"\"}\""},
    {"type":"function_call_output","call_id":"call_good","output":"{\"output\":\"ok\"}"},
    {"type":"function_call_output","call_id":"","output":"{\"output\":\"Tool  not found\"}"}
  ]
}`)
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:m",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Call.Items) != 3 {
		t.Fatalf("items len=%d want 3; got %+v", len(d.Call.Items), d.Call.Items)
	}
	if d.Call.Items[0].Kind != aipapi.ItemKindMessage || d.Call.Items[0].Role != aipapi.RoleUser ||
		d.Call.Items[1].Kind != aipapi.ItemKindToolCall || d.Call.Items[1].ToolCall == nil || d.Call.Items[1].ToolCall.CallID != "call_good" ||
		d.Call.Items[2].Kind != aipapi.ItemKindToolResult || d.Call.Items[2].ToolResult == nil || d.Call.Items[2].ToolResult.CallID != "call_good" {
		t.Fatalf("ordered user/call/result: %+v", d.Call.Items)
	}
	if err := d.Call.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeCreate_reasoningInputItem_RED(t *testing.T) {
	t.Parallel()
	const body = `{"model":"gpt-4o-mini","input":[{"type":"reasoning","id":"r1","summary":[{"type":"summary_text","text":"s"}],"content":[{"type":"reasoning_text","text":"c"}],"encrypted_content":"enc"}]}`
	d, err := openairesponses.DecodeCreateRequest([]byte(body), openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err != nil {
		t.Fatalf("RED: reasoning input item must decode: %v", err)
	}
	if len(d.Call.Items) != 1 || d.Call.Items[0].Kind != aipapi.ItemKindMessage || len(d.Call.Items[0].Content) != 1 {
		t.Fatalf("ordered reasoning message: %+v", d.Call.Items)
	}
	reasoning := &d.Call.Items[0].Content[0]
	if reasoning.Kind != aipapi.ContentPartReasoning || reasoning.Reasoning == nil || d.Call.Items[0].Role != aipapi.RoleAssistant {
		t.Fatalf("reasoning content: %+v", reasoning)
	}
	if reasoning.Reasoning.Dialect != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
		t.Fatalf("RED: dialect = %q, want %q", reasoning.Reasoning.Dialect, aipapi.ReasoningDialectOpenAIResponsesItemV1)
	}
	if len(reasoning.Reasoning.Opaque) == 0 {
		t.Fatal("RED: responses reasoning item must preserve wire fields in Opaque")
	}
	var wire struct {
		ID               string          `json:"id"`
		EncryptedContent string          `json:"encrypted_content"`
		Summary          json.RawMessage `json:"summary"`
		Content          json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(reasoning.Reasoning.Opaque, &wire); err != nil {
		t.Fatalf("RED: opaque must be valid reasoning item JSON: %v", err)
	}
	if wire.ID != "r1" {
		t.Fatalf("RED: opaque id = %q, want r1", wire.ID)
	}
	if wire.EncryptedContent != "enc" {
		t.Fatalf("RED: opaque encrypted_content = %q, want enc", wire.EncryptedContent)
	}
}

func TestDecodeCreate_unsupportedInputItemType(t *testing.T) {
	t.Parallel()
	const body = `{"model":"gpt-4o-mini","input":[{"type":"computer_call","id":"c1"}]}`
	_, err := openairesponses.DecodeCreateRequest([]byte(body), openairesponses.DecodeOptions{
		RouteSelector: "stub:m",
	})
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestDecodeCreate_inputString(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt-4o-mini","stream":false,"input":"plain user string"}`)
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Call.Items) != 1 || d.Call.Items[0].Role != aipapi.RoleUser {
		t.Fatalf("messages: %+v", d.Call.Items)
	}
	if len(d.Call.Items[0].Content) != 1 || d.Call.Items[0].Content[0].Text != "plain user string" {
		t.Fatalf("parts: %+v", d.Call.Items[0].Content)
	}
	if err := d.Call.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeCreate_instructionsNonStringRejected(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt-4o-mini","stream":false,"input":"hi","instructions":[{"type":"text","text":"sys"}]}`)
	_, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "instructions must be a JSON string") {
		t.Fatalf("unexpected err: %v", err)
	}
}

func TestDecodeCreate_emptyInstructionsYieldsEmptySlice(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt-4o-mini","stream":false,"input":"hi","instructions":"   "}`)
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Call.Instructions == nil {
		t.Fatal("expected empty instructions slice, got nil")
	}
	if len(d.Call.Instructions) != 0 {
		t.Fatalf("instructions: %+v", d.Call.Instructions)
	}
}

func TestDecodeCreate_toolsSamplingAndParallelToolCalls(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model": "gpt-4o-mini",
  "stream": false,
  "temperature": 0.25,
  "top_p": 0.9,
  "max_output_tokens": 512,
  "parallel_tool_calls": true,
  "tools": [
    {
      "type": "function",
      "function": {
        "name": "get_weather",
        "description": "Weather lookup",
        "parameters": {"type": "object", "properties": {"city": {"type": "string"}}}
      }
    }
  ],
  "input": [{"type": "message", "role": "user", "content": "ping"}]
}`)
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Call.ToolChoice.Mode != aipapi.ToolChoiceAuto {
		t.Fatalf("tool choice mode %q", d.Call.ToolChoice.Mode)
	}
	if len(d.Call.Tools) != 1 || d.Call.Tools[0].Name != "get_weather" {
		t.Fatalf("tools: %+v", d.Call.Tools)
	}
	if d.Call.Tools[0].Description != "Weather lookup" {
		t.Fatal(d.Call.Tools[0].Description)
	}
	if string(d.Call.Tools[0].Parameters) == "" {
		t.Fatal("expected parameters JSON")
	}
	if d.Call.Options.Temperature == nil || *d.Call.Options.Temperature != 0.25 {
		t.Fatalf("temperature %+v", d.Call.Options.Temperature)
	}
	if d.Call.Options.TopP == nil || *d.Call.Options.TopP != 0.9 {
		t.Fatalf("top_p %+v", d.Call.Options.TopP)
	}
	if d.Call.Options.MaxOutputTokens == nil || *d.Call.Options.MaxOutputTokens != 512 {
		t.Fatalf("max_output_tokens %+v", d.Call.Options.MaxOutputTokens)
	}
	if d.Call.Options.ParallelToolCalls == nil || !*d.Call.Options.ParallelToolCalls {
		t.Fatalf("parallel_tool_calls %+v", d.Call.Options.ParallelToolCalls)
	}
	if err := d.Call.Validate(); err != nil {
		t.Fatal(err)
	}
}

// Flat tool objects (type + name at top level) appear in some OpenAI SDK unions; decode must accept them.
func TestDecodeCreate_toolsFlatSDKShape(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model": "gpt-4o-mini",
  "stream": false,
  "tools": [
    {
      "type": "function",
      "name": "flat_fn",
      "description": "d",
      "parameters": {"type": "object", "properties": {"x": {"type": "string"}}}
    }
  ],
  "input": [{"type": "message", "role": "user", "content": "ping"}]
}`)
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Call.Tools) != 1 || d.Call.Tools[0].Name != "flat_fn" || d.Call.Tools[0].Description != "d" {
		t.Fatalf("tools: %+v", d.Call.Tools)
	}
	if string(d.Call.Tools[0].Parameters) == "" {
		t.Fatal("expected parameters JSON")
	}
	if err := d.Call.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeCreate_toolChoiceFunctionObject(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model": "gpt-4o-mini",
  "stream": false,
  "tool_choice": {"type": "function", "function": {"name": "get_weather"}},
  "tools": [{"type": "function", "function": {"name": "get_weather", "parameters": {}}}],
  "input": [{"type": "message", "role": "user", "content": "ping"}]
}`)
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Call.ToolChoice.Mode != aipapi.ToolChoiceRequired || d.Call.ToolChoice.Name != "get_weather" {
		t.Fatalf("tool_choice got %+v", d.Call.ToolChoice)
	}
	if err := d.Call.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeCreate_toolChoiceRequiredString(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model": "gpt-4o-mini",
  "stream": false,
  "tool_choice": "required",
  "tools": [{"type": "function", "function": {"name": "get_weather", "parameters": {}}}],
  "input": [{"type": "message", "role": "user", "content": "ping"}]
}`)
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Call.ToolChoice.Mode != aipapi.ToolChoiceAny || d.Call.ToolChoice.Name != "" {
		t.Fatalf("tool_choice got %+v (OpenAI required -> canonical any-tool)", d.Call.ToolChoice)
	}
	if err := d.Call.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeCreate_developerRoleMapsToSystem(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model": "gpt-4o-mini",
  "stream": false,
  "input": [{"type": "message", "role": "developer", "content": "You are helpful."}]
}`)
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Call.Items) != 1 || d.Call.Items[0].Role != aipapi.RoleSystem {
		t.Fatalf("messages: %+v", d.Call.Items)
	}
	if err := d.Call.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeCreate_functionCallOutputItem(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model": "gpt-4o-mini",
  "stream": false,
  "input": [{"type":"function_call_output","call_id":"call_1","output":"{\"ok\":true}"}]
}`)
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Call.Items) != 1 || d.Call.Items[0].Kind != aipapi.ItemKindToolResult || d.Call.Items[0].ToolResult == nil ||
		d.Call.Items[0].ToolResult.CallID != "call_1" || d.Call.Items[0].ToolResult.Output != `{"ok":true}` {
		t.Fatalf("result suffix: %+v", d.Call.Items)
	}
	if err := d.Call.Validate(); err == nil {
		t.Fatal("standalone orphan result must not be executable before assembly")
	}
	if err := d.Call.ValidateForAssembly(); err == nil {
		t.Fatal("orphan result without a parent must not pass assembly validation")
	}
	suffix := *d.Call
	suffix.PreviousResponseID = "resp_parent"
	if err := suffix.ValidateForAssembly(); err != nil {
		t.Fatalf("bounded result suffix with a parent must await assembly: %v", err)
	}
}

func TestDecodeCreate_unsupportedRoleInMessage(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model": "gpt-4o-mini",
  "stream": false,
  "input": [{"type":"message","role":"narrator","content":"x"}]
}`)
	_, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err == nil {
		t.Fatal("expected error for unsupported role")
	}
	if !strings.Contains(err.Error(), "unsupported role") {
		t.Fatalf("unexpected err: %v", err)
	}
}

func TestDecodeCreate_unsupportedContentBlockInMessage(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model": "gpt-4o-mini",
  "stream": false,
  "input": [{"type":"message","role":"user","content":[{"type":"output_text","text":"x"}]}]
}`)
	_, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err == nil {
		t.Fatal("expected error for unsupported content block type")
	}
	if !strings.Contains(err.Error(), "unsupported content block type") {
		t.Fatalf("unexpected err: %v", err)
	}
}

func TestDecodeCreate_unsupportedToolType(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model": "gpt-4o-mini",
  "stream": false,
  "tools": [{"type":"file_search"}],
  "input": [{"type":"message","role":"user","content":"q"}]
}`)
	_, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "unsupported type") {
		t.Fatalf("unexpected err: %v", err)
	}
}

func TestDecodeCreate_instructionsPlusMessagesTurn(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model": "gpt-4o-mini",
  "stream": false,
  "instructions": "You are concise.",
  "input": [
    {"type":"message","role":"user","content":"first"},
    {"type":"message","role":"assistant","content":"ack"},
    {"type":"message","role":"user","content":"second"}
  ]
}`)
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Call.Instructions) != 1 || d.Call.Instructions[0].Parts[0].Text != "You are concise." {
		t.Fatalf("instructions: %+v", d.Call.Instructions)
	}
	if len(d.Call.Items) != 3 {
		t.Fatalf("messages count %d", len(d.Call.Items))
	}
	if d.Call.Items[0].Role != aipapi.RoleUser || d.Call.Items[1].Role != aipapi.RoleAssistant {
		t.Fatalf("roles: %+v / %+v", d.Call.Items[0].Role, d.Call.Items[1].Role)
	}
	if err := d.Call.Validate(); err != nil {
		t.Fatal(err)
	}
}

// The wire shape is the existing create_text_nonstream.json corpus plus the
// instructions/input-message combination pinned by instructionsPlusMessagesTurn.
// The snapshot uses the pre-envelope v1 role/content atom, not a runtime-generated anchor.
const pinnedV1InstructionSnapshot = `{"state_revision":1,"never_backend":[],"steering":[{"overlay_id":"steer","revision":1,"slot_ordinal":1,"active":true,"message":{"role":"system","text":"steering"},"placement":{"kind":"after_message","anchor":{"identity":"v1:426acae3ed09c79038f72a7394ed6b4c24da2b311c7da56f84dfbb04032312fb","occurrence":1}},"anchor_missing_policy":"fail_closed"}]}`

func TestDecodeCreate_PinnedV1InstructionAnchorProjection(t *testing.T) {
	t.Parallel()
	const stored = pinnedV1InstructionSnapshot
	for _, tc := range []struct {
		name       string
		embed      bool
		duplicate  bool
		occurrence uint32
	}{
		{name: "embedded_control", embed: true, occurrence: 1},
		{name: "envelope_only", occurrence: 1},
		{name: "duplicate_envelope_occurrence", duplicate: true, occurrence: 1},
		{name: "duplicate_history_occurrence", duplicate: true, occurrence: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := `{"type":"message","role":"user","content":"hello"}`
			if tc.duplicate {
				input = `{"type":"message","role":"system","content":"You are concise."},` + input
			}
			body := []byte(`{"model":"m","instructions":"You are concise.","input":[` + input + `]}`)
			decoded, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "stub:m"})
			if err != nil {
				t.Fatal(err)
			}
			call := *decoded.Call
			if !call.HasItemAuthority() || len(call.Instructions) != 1 {
				t.Fatalf("fixture requires current decoded envelope/item authority: %+v", call)
			}
			anchors, err := conversationprojection.ComputeCallAnchors(call)
			if err != nil {
				t.Fatal(err)
			}
			if len(anchors) == 0 || anchors[0] != (conversationprojection.MessageAnchor{Identity: "v1:426acae3ed09c79038f72a7394ed6b4c24da2b311c7da56f84dfbb04032312fb", Occurrence: 1}) {
				t.Fatalf("decoded envelope lost its pinned v1 anchor: %+v", anchors)
			}
			if tc.embed {
				call.Items = aipapi.NormalizedItems(call)
				call.Instructions = nil
			}
			pinned := strings.Replace(stored, `"occurrence":1`, fmt.Sprintf(`"occurrence":%d`, tc.occurrence), 1)
			var snap conversationprojection.Snapshot
			if err := json.Unmarshal([]byte(pinned), &snap); err != nil {
				t.Fatal(err)
			}
			state := conversationprojection.NewDirectiveState(call, true)
			ctx := conversationprojection.WithDirectiveState(t.Context(), state)
			projected, evidence, err := conversationprojection.Project(call, snap)
			if err != nil {
				t.Fatalf("pinned v1 instruction anchor must project without fallback: %v", err)
			}
			if len(evidence.Provenance) != 1 || len(evidence.Fallbacks) != 0 {
				t.Fatalf("expected one exact injection, no fallback: %+v", evidence)
			}
			if tc.embed || tc.occurrence == 2 {
				if len(projected.Items) < 2 || projected.Items[1].Content[0].Text != "steering" {
					t.Fatalf("overlay must follow its pinned history occurrence: %+v", projected.Items)
				}
			} else if len(projected.Instructions) != 2 || projected.Instructions[1].Parts[0].Text != "steering" {
				t.Fatalf("overlay must follow the envelope occurrence, not an inline duplicate: instructions=%+v items=%+v", projected.Instructions, projected.Items)
			}
			conversationprojection.ApplyDirectiveProjection(ctx, call, projected, evidence, false)
			reasserted, finalEvidence, err := conversationprojection.Reassert(projected, snap, evidence.Provenance, call)
			if err != nil {
				t.Fatal(err)
			}
			if err := conversationprojection.VerifyAdaptationPreservesProjection(reasserted, reasserted, snap, finalEvidence.Provenance); err != nil {
				t.Fatal(err)
			}
			conversationprojection.ApplyDirectiveProjection(ctx, projected, reasserted, finalEvidence, true)
			target := aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{})
			adapted, destinations, err := aipapi.AdaptCallForCandidateWithPositions(reasserted, target)
			if err != nil {
				t.Fatal(err)
			}
			verified, err := conversationprojection.VerifyAdaptationPreservesProjectionWithPositions(reasserted, adapted, snap, finalEvidence.Provenance)
			if err != nil || len(verified) != 1 || verified[0].TrajectoryIndex != int(tc.occurrence) {
				t.Fatalf("exact decoded projection must verify after real adaptation: positions=%+v err=%v", verified, err)
			}
			conversationprojection.ApplyDirectiveAdaptation(ctx, reasserted, adapted, destinations, verified)
			facts := state.Facts(adapted)
			if !facts.Complete || !facts.SourceMappingComplete || len(facts.Owned) != 1 {
				t.Fatalf("one-to-one adaptation must retain only the projected directive: %+v", facts)
			}
			after, err := json.Marshal(snap)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != pinned {
				t.Fatalf("stored snapshot changed: got %s want %s", after, pinned)
			}
		})
	}
}

func TestDecodeCreate_EnvelopeAnchorAdaptationVerification(t *testing.T) {
	t.Parallel()
	decoded, err := openairesponses.DecodeCreateRequest([]byte(`{"model":"m","instructions":"You are concise.","input":[{"type":"message","role":"user","content":"hello"}]}`), openairesponses.DecodeOptions{RouteSelector: "stub:m"})
	if err != nil {
		t.Fatal(err)
	}
	current := *decoded.Call
	view, err := aipapi.ProjectItemsToLegacyView(current, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
	if err != nil {
		t.Fatal(err)
	}
	legacy := aipapi.Call{Instructions: view.Instructions, Messages: view.Messages}
	anchor := conversationprojection.MessageAnchor{Identity: "v1:426acae3ed09c79038f72a7394ed6b4c24da2b311c7da56f84dfbb04032312fb", Occurrence: 1}
	snap := conversationprojection.Snapshot{Steering: []conversationprojection.Overlay{{
		OverlayID: "steer", Revision: 1, SlotOrdinal: 1, Active: true,
		Message:             conversationprojection.OverlayMessage{Role: aipapi.RoleSystem, Text: "steering"},
		Placement:           conversationprojection.Placement{Kind: conversationprojection.PlacementAfterMessage, Anchor: &anchor},
		AnchorMissingPolicy: conversationprojection.AnchorFailClosed,
	}}}
	projected, evidence, err := conversationprojection.Project(legacy, snap)
	if err != nil {
		t.Fatal(err)
	}
	if len(projected.Instructions) != 2 || len(evidence.Provenance) != 1 {
		t.Fatalf("legacy control must inject after the envelope instruction: %+v / %+v", projected, evidence)
	}
	if err := conversationprojection.VerifyAdaptationPreservesProjection(projected, projected, snap, evidence.Provenance); err != nil {
		t.Fatalf("legacy control must verify: %v", err)
	}
	// Adapt only the history to the decoded current authority; both calls retain
	// the exact same projected envelope, so its placement is already proven.
	adapted := aipapi.CloneCall(current)
	adapted.Instructions = aipapi.CloneCall(projected).Instructions
	if err := adapted.Validate(); err != nil {
		t.Fatal(err)
	}
	positions, err := conversationprojection.VerifyAdaptationPreservesProjectionWithPositions(projected, adapted, snap, evidence.Provenance)
	if err != nil {
		t.Fatalf("unchanged projected envelope must verify across history authority adaptation: %v", err)
	}
	if len(positions) != 1 || positions[0].TrajectoryIndex != 1 {
		t.Fatalf("projected envelope directive must remain at logical index 1: %+v", positions)
	}
}

func TestDecodeCreate_EnvelopeProjectionIsolationAndExclusion(t *testing.T) {
	t.Parallel()
	for _, paired := range []bool{false, true} {
		t.Run(fmt.Sprintf("paired=%t", paired), func(t *testing.T) {
			decoded, err := openairesponses.DecodeCreateRequest([]byte(`{"model":"m","instructions":"You are concise.","input":[{"type":"message","role":"user","content":"hello"}]}`), openairesponses.DecodeOptions{RouteSelector: "stub:m"})
			if err != nil {
				t.Fatal(err)
			}
			call := *decoded.Call
			call.Instructions[0].Metadata = map[string]string{"source": "client"}
			private := aipapi.Message{Role: aipapi.RoleDeveloper, Parts: []aipapi.Part{aipapi.TextPart("private directive")}}
			call.Instructions = append(call.Instructions, private)
			var snap conversationprojection.Snapshot
			if err := json.Unmarshal([]byte(pinnedV1InstructionSnapshot), &snap); err != nil {
				t.Fatal(err)
			}
			snap.NeverBackend = []conversationprojection.Tag{{Identity: "v1:dbc8f91ab81d227565b77ef6124f483556a7fb25ca087844e28d46031cc948ac"}}
			var projected, baseline aipapi.Call
			var evidence *conversationprojection.ProjectionEvidence
			if paired {
				var baselineErr error
				projected, evidence, baseline, baselineErr, err = conversationprojection.ProjectWithFilteredBaseline(call, snap)
				if baselineErr != nil {
					t.Fatal(baselineErr)
				}
			} else {
				projected, evidence, err = conversationprojection.Project(call, snap)
				if err != nil {
					t.Fatal(err)
				}
				baseline, err = conversationprojection.FilterNeverBackend(call, snap)
			}
			if err != nil {
				t.Fatal(err)
			}
			if evidence.FilteredCount != 1 || len(projected.Instructions) != 2 || projected.Instructions[1].Parts[0].Text != "steering" || len(baseline.Instructions) != 1 {
				t.Fatalf("exclude only the private envelope directive before exact injection: %+v / %+v", projected, evidence)
			}
			sibling, _, err := conversationprojection.Project(call, snap)
			if err != nil {
				t.Fatal(err)
			}
			late := aipapi.CloneCall(projected)
			late.Instructions = append(late.Instructions, private)
			reasserted, finalEvidence, err := conversationprojection.Reassert(late, snap, evidence.Provenance, baseline)
			if err != nil {
				t.Fatal(err)
			}
			if len(reasserted.Instructions) != 2 || reasserted.Instructions[1].Parts[0].Text != "steering" {
				t.Fatalf("reassert must exclude the reintroduced instruction without duplicating steering: %+v", reasserted.Instructions)
			}
			target := aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{})
			adapted, _, err := aipapi.AdaptCallForCandidateWithPositions(reasserted, target)
			if err != nil {
				t.Fatal(err)
			}
			adaptedSibling, _, err := aipapi.AdaptCallForCandidateWithPositions(reasserted, target)
			if err != nil {
				t.Fatal(err)
			}
			if err := conversationprojection.VerifyAdaptationPreservesProjection(reasserted, adapted, snap, finalEvidence.Provenance); err != nil {
				t.Fatal(err)
			}
			forbidden := aipapi.CloneCall(adapted)
			forbidden.Instructions = append(forbidden.Instructions, private)
			if err := conversationprojection.VerifyAdaptationPreservesProjection(reasserted, forbidden, snap, finalEvidence.Provenance); err == nil {
				t.Fatal("adaptation must reject a reintroduced never_backend envelope instruction")
			}
			projected.Instructions[0].Parts[0].Text = "projected mutation"
			projected.Instructions[0].Metadata["source"] = "projected"
			adapted.Instructions[0].Parts[0].Text = "adapted mutation"
			adapted.Instructions[0].Metadata["source"] = "adapted"
			for _, isolated := range []aipapi.Call{call, sibling, baseline, reasserted, adaptedSibling} {
				if isolated.Instructions[0].Parts[0].Text != "You are concise." || isolated.Instructions[0].Metadata["source"] != "client" {
					t.Fatalf("envelope mutation leaked across a clone boundary: %+v", isolated.Instructions)
				}
			}
		})
	}
}

func TestDecodeCreate_EnvelopeAnchorExpandedAdaptationUnavailable(t *testing.T) {
	t.Parallel()
	decoded, err := openairesponses.DecodeCreateRequest([]byte(`{"model":"m","instructions":"You are concise.","input":[{"type":"message","role":"user","content":"hello"}]}`), openairesponses.DecodeOptions{RouteSelector: "stub:m"})
	if err != nil {
		t.Fatal(err)
	}
	call, _, err := aipapi.AdaptCallForCandidateWithPositions(*decoded.Call, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
	if err != nil {
		t.Fatal(err)
	}
	raw := aipapi.Part{Kind: aipapi.PartToolResult, ToolCallID: "c", Content: []byte(`{"ok":true}`)}
	call.Messages = append(call.Messages, aipapi.Message{Role: aipapi.RoleTool, Parts: []aipapi.Part{raw, raw}})
	var snap conversationprojection.Snapshot
	if err := json.Unmarshal([]byte(pinnedV1InstructionSnapshot), &snap); err != nil {
		t.Fatal(err)
	}
	state := conversationprojection.NewDirectiveState(call, true)
	ctx := conversationprojection.WithDirectiveState(t.Context(), state)
	projected, evidence, err := conversationprojection.Project(call, snap)
	if err != nil {
		t.Fatal(err)
	}
	conversationprojection.ApplyDirectiveProjection(ctx, call, projected, evidence, false)
	target := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{})
	adapted, destinations, err := aipapi.AdaptCallForCandidateWithPositions(projected, target)
	if err != nil {
		t.Fatal(err)
	}
	if destinations != nil {
		t.Fatal("expanded tool results must not invent occurrence correspondence")
	}
	verified, err := conversationprojection.VerifyAdaptationPreservesProjectionWithPositions(projected, adapted, snap, evidence.Provenance)
	if err != nil {
		t.Fatal(err)
	}
	conversationprojection.ApplyDirectiveAdaptation(ctx, projected, adapted, destinations, verified)
	if facts := state.Facts(adapted); facts.Complete || facts.SourceMappingComplete || len(facts.Owned) != 0 {
		t.Fatalf("matching envelope text must not invent directive coverage after expansion: %+v", facts)
	}
	drifted := aipapi.CloneCall(*decoded.Call)
	drifted.Instructions[0].Parts[0].Text = "You are concise!"
	if _, _, err := conversationprojection.Project(drifted, snap); !errors.Is(err, conversationprojection.ErrAnchorMissing) {
		t.Fatalf("similar envelope text must report the missing pinned anchor: %v", err)
	}
}

func TestDecodeCreate_toolChoice_auto(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model": "gpt-4o-mini",
  "input": "hi",
  "tools": [{"type":"function","name":"fn","parameters":{}}],
  "tool_choice": "auto"
}`)
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "stub:gpt-4o-mini"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Call.ToolChoice.Mode != aipapi.ToolChoiceAuto {
		t.Fatalf("mode: %q", d.Call.ToolChoice.Mode)
	}
}

func TestDecodeCreate_toolChoice_none(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model": "gpt-4o-mini",
  "input": "hi",
  "tool_choice": "none"
}`)
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "stub:gpt-4o-mini"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Call.ToolChoice.Mode != aipapi.ToolChoiceNone {
		t.Fatalf("mode: %q", d.Call.ToolChoice.Mode)
	}
}

func TestDecodeCreate_toolChoice_required(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model": "gpt-4o-mini",
  "input": "hi",
  "tools": [{"type":"function","name":"fn","parameters":{}}],
  "tool_choice": "required"
}`)
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "stub:gpt-4o-mini"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Call.ToolChoice.Mode != aipapi.ToolChoiceAny {
		t.Fatalf("mode: %q", d.Call.ToolChoice.Mode)
	}
}

func TestDecodeCreate_toolChoice_functionObject(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model": "gpt-4o-mini",
  "input": "hi",
  "tools": [{"type":"function","name":"pick_me","parameters":{}}],
  "tool_choice": {"type":"function","function":{"name":"pick_me"}}
}`)
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "stub:gpt-4o-mini"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Call.ToolChoice.Mode != aipapi.ToolChoiceRequired || d.Call.ToolChoice.Name != "pick_me" {
		t.Fatalf("choice: %+v", d.Call.ToolChoice)
	}
}

func TestDecodeCreate_toolChoice_functionObject_missingName(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model": "gpt-4o-mini",
  "input": "hi",
  "tool_choice": {"type":"function","function":{}}
}`)
	_, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "stub:gpt-4o-mini"})
	if err == nil {
		t.Fatal("expected error for missing function name")
	}
}

func TestDecodeCreate_modelExtensionMatchesJSONMarshal(t *testing.T) {
	t.Parallel()
	model := "a<b"
	body, err := json.Marshal(map[string]any{
		"model": model,
		"input": "hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "stub:x"})
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(model)
	if err != nil {
		t.Fatal(err)
	}
	raw := d.Call.Extensions["openairesponses.model"]
	if string(raw) != string(want) {
		t.Fatalf("extension %q want %q", raw, want)
	}
	if openairesponses.ModelFromCall(d.Call) != model {
		t.Fatalf("ModelFromCall got %q", openairesponses.ModelFromCall(d.Call))
	}
}

func TestDecodeCreate_openRouterBodyFieldsPassthrough(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "model": "openai/gpt-4o-mini",
  "input": "hi",
  "provider": {"order":["OpenAI"]},
  "models": ["openai/gpt-4o"],
  "route": "fallback",
  "plugins": [{"id":"web"}],
  "debug": true,
  "service_tier": "default",
  "session_id": "sess-abc",
  "stop_server_tools_when": "tool_call",
  "reasoning": {"effort":"high"}
}`)
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "openrouter:openai/gpt-4o-mini"})
	if err != nil {
		t.Fatal(err)
	}
	ext := d.Call.Extensions
	if openrouterwire.GetRaw(ext, openrouterwire.ExtProvider) == nil {
		t.Error("missing provider extension")
	}
	if openrouterwire.GetRaw(ext, openrouterwire.ExtModels) == nil {
		t.Error("missing models extension")
	}
	if openrouterwire.GetString(ext, openrouterwire.ExtRoute) != "fallback" {
		t.Errorf("route: %s", ext[openrouterwire.ExtRoute])
	}
	if openrouterwire.GetRaw(ext, openrouterwire.ExtPlugins) == nil {
		t.Error("missing plugins extension")
	}
	if openrouterwire.GetRaw(ext, openrouterwire.ExtDebug) == nil {
		t.Error("missing debug extension")
	}
	if openrouterwire.GetString(ext, openrouterwire.ExtServiceTier) != "default" {
		t.Errorf("service_tier: %s", ext[openrouterwire.ExtServiceTier])
	}
	if openrouterwire.GetString(ext, openrouterwire.ExtSessionID) != "sess-abc" {
		t.Errorf("session_id: %s", ext[openrouterwire.ExtSessionID])
	}
	if openrouterwire.GetRaw(ext, openrouterwire.ExtReasoning) == nil {
		t.Error("missing reasoning extension")
	}
	if got := openrouterwire.GetString(ext, openrouterwire.ExtUpstreamFlavor); got != openrouterwire.FlavorResponses {
		t.Errorf("upstream flavor: got %q want %q", got, openrouterwire.FlavorResponses)
	}
}

func TestDecodeCreate_openRouterHeadersPassthrough(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt-4o-mini","input":"hi"}`)
	h := http.Header{}
	h.Set("HTTP-Referer", "https://myapp.com")
	h.Set("X-Title", "FallbackTitle")
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "openrouter:gpt-4o-mini",
		Headers:       h,
	})
	if err != nil {
		t.Fatal(err)
	}
	ext := d.Call.Extensions
	if openrouterwire.GetString(ext, openrouterwire.ExtHTTPReferer) != "https://myapp.com" {
		t.Errorf("referer: %s", ext[openrouterwire.ExtHTTPReferer])
	}
	if openrouterwire.GetString(ext, openrouterwire.ExtTitle) != "FallbackTitle" {
		t.Errorf("title: %s", ext[openrouterwire.ExtTitle])
	}
}

func TestDecodeCreate_extraBodyFieldsCaptured(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"nvidia/test","input":"hi","chat_template_kwargs":{"enable_thinking":true},"custom_number":42}`)
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "nvidia:nvidia/test",
	})
	if err != nil {
		t.Fatal(err)
	}
	ext := d.Call.Extensions
	ctk := ext[openrouterwire.ExtraBodyExtPrefix+"chat_template_kwargs"]
	if string(ctk) != `{"enable_thinking":true}` {
		t.Errorf("chat_template_kwargs: got %s", ctk)
	}
	cn := ext[openrouterwire.ExtraBodyExtPrefix+"custom_number"]
	if string(cn) != `42` {
		t.Errorf("custom_number: got %s", cn)
	}
	if _, ok := ext[openrouterwire.ExtraBodyExtPrefix+"model"]; ok {
		t.Error("known field 'model' should not be captured as extra_body")
	}
}

func TestDecodeCreate_capturesClientUserAgent(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt-4o-mini","input":"hi"}`)
	h := http.Header{}
	h.Set("User-Agent", "ResponsesClient/1.0")
	h.Set("Authorization", "Bearer sk-secret")
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
		Headers:       h,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Call.Invocation.ClientUserAgent != "ResponsesClient/1.0" {
		t.Fatalf("ClientUserAgent: %q", d.Call.Invocation.ClientUserAgent)
	}
	if h.Get("Authorization") != "Bearer sk-secret" {
		t.Fatal("headers mutated")
	}
}

func TestDecodeCreate_credentialsOnlyLeavesUserAgentEmpty(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt-4o-mini","input":"hi"}`)
	h := http.Header{}
	h.Set("Authorization", "Bearer sk-secret")
	h.Set("Cookie", "session=abc")
	h.Set("HTTP-Referer", "https://example.com/")
	h.Set("X-Title", "Example")
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
		Headers:       h,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Call.Invocation.ClientUserAgent != "" {
		t.Fatalf("ClientUserAgent: %q", d.Call.Invocation.ClientUserAgent)
	}
}

func TestDecodeCreate_invalidUserAgentDropped(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt-4o-mini","input":"hi"}`)
	h := http.Header{}
	h.Set("User-Agent", "bad\ragent")
	d, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
		RouteSelector: "stub:gpt-4o-mini",
		Headers:       h,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Call.Invocation.ClientUserAgent != "" {
		t.Fatalf("invalid UA should be dropped, got %q", d.Call.Invocation.ClientUserAgent)
	}
}

func TestDecodeCreate_RejectsInvalidUTF8Arguments(t *testing.T) {
	for _, tc := range []struct{ kind, field string }{
		{"custom_tool_call", "input"},
		{"function_call", "arguments"},
	} {
		body := []byte(`{"model":"m","input":[{"type":"` + tc.kind + `","call_id":"c","name":"f","` + tc.field + `":"`)
		body = append(body, 0xff)
		body = append(body, []byte(`"}]}`)...)
		if _, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{RouteSelector: "stub:m"}); err == nil {
			t.Fatalf("%s invalid UTF-8 must be rejected before canonical text", tc.kind)
		}
	}
}
