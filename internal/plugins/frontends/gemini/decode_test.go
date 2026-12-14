package gemini_test

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/gemini"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestDecodeGenerateContent_minimalUserText(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "contents": [{"role":"user","parts":[{"text":"ping"}]}],
  "generationConfig": {"maxOutputTokens": 128, "temperature": 0.5, "topP": 0.9}
}`)
	d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash",
		Model:         "gemini-2.0-flash",
		Stream:        false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Stream {
		t.Fatal("expected stream false")
	}
	if d.Model != "gemini-2.0-flash" {
		t.Fatalf("model %q", d.Model)
	}
	if gemini.ModelFromCall(d.Call) != "gemini-2.0-flash" {
		t.Fatal("model extension")
	}
	if got := d.Call.Route.Selector; got != "stub:gemini-2.0-flash" {
		t.Fatalf("route %q", got)
	}
	if d.Call.Options.MaxOutputTokens == nil || *d.Call.Options.MaxOutputTokens != 128 {
		t.Fatalf("maxOutputTokens: %+v", d.Call.Options.MaxOutputTokens)
	}
	if d.Call.Options.Temperature == nil || *d.Call.Options.Temperature != 0.5 {
		t.Fatalf("temperature: %+v", d.Call.Options.Temperature)
	}
	if d.Call.Options.TopP == nil || *d.Call.Options.TopP != 0.9 {
		t.Fatalf("topP: %+v", d.Call.Options.TopP)
	}
	if !d.Call.HasItemAuthority() {
		t.Fatalf("decode must produce item authority: %+v", d.Call.Items)
	}
	require.Len(t, d.Call.Items, 1)
	if d.Call.Items[0].Kind != aipapi.ItemKindMessage || d.Call.Items[0].Role != aipapi.RoleUser {
		t.Fatalf("item: %+v", d.Call.Items[0])
	}
	require.Equal(t, []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ping"}}, d.Call.Items[0].Content)
	if err := d.Call.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeGenerateContent_systemInstruction(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "systemInstruction": {"role":"user","parts":[{"text":"Be brief."}]},
  "contents": [{"role":"user","parts":[{"text":"hi"}]}]
}`)
	d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash",
		Model:         "gemini-2.0-flash",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Call.Instructions) != 1 || d.Call.Instructions[0].Role != aipapi.RoleSystem {
		t.Fatalf("instructions: %+v", d.Call.Instructions)
	}
	if d.Call.Instructions[0].Parts[0].Text != "Be brief." {
		t.Fatal(d.Call.Instructions[0].Parts[0].Text)
	}
	require.Len(t, d.Call.Items, 1)
	require.Equal(t, aipapi.RoleUser, d.Call.Items[0].Role)
	require.Equal(t, []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}, d.Call.Items[0].Content)
	if err := d.Call.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeGenerateContent_streamFlag(t *testing.T) {
	t.Parallel()
	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:x",
		Model:         "gemini-2.0-flash",
		Stream:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !d.Stream {
		t.Fatal("expected stream true")
	}
	if d.Call.Invocation.DeliveryMode != aipapi.DeliveryModeStreaming {
		t.Fatalf("delivery mode = %q, want %q", d.Call.Invocation.DeliveryMode, aipapi.DeliveryModeStreaming)
	}
}

func TestDecodeGenerateContent_nonStreamFlag(t *testing.T) {
	t.Parallel()
	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:x",
		Model:         "gemini-2.0-flash",
		Stream:        false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Stream {
		t.Fatal("expected stream false")
	}
	if d.Call.Invocation.DeliveryMode != aipapi.DeliveryModeNonStreaming {
		t.Fatalf("delivery mode = %q, want %q", d.Call.Invocation.DeliveryMode, aipapi.DeliveryModeNonStreaming)
	}
}

func TestDecodeGenerateContent_operationGeminiGenerateContent(t *testing.T) {
	t.Parallel()
	for _, stream := range []bool{false, true} {
		body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
		d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{RouteSelector: "stub:x", Model: "gemini-2.0-flash", Stream: stream})
		if err != nil {
			t.Fatalf("stream=%v: %v", stream, err)
		}
		if d.Call.Invocation.Operation != aipapi.OperationGeminiGenerateContent {
			t.Fatalf("stream=%v operation %q want %q", stream, d.Call.Invocation.Operation, aipapi.OperationGeminiGenerateContent)
		}
	}
}

func TestDecodeGenerateContent_invalidJSON(t *testing.T) {
	t.Parallel()
	_, err := gemini.DecodeGenerateContentRequest([]byte(`{`), gemini.DecodeOptions{
		RouteSelector: "stub:x",
		Model:         "m",
	})
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestDecodeGenerateContent_missingRouteSelector(t *testing.T) {
	t.Parallel()
	_, err := gemini.DecodeGenerateContentRequest([]byte(`{"contents":[{"parts":[{"text":"x"}]}]}`), gemini.DecodeOptions{
		Model: "m",
	})
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestDecodeGenerateContent_missingModel(t *testing.T) {
	t.Parallel()
	_, err := gemini.DecodeGenerateContentRequest([]byte(`{"contents":[{"parts":[{"text":"x"}]}]}`), gemini.DecodeOptions{
		RouteSelector: "stub:x",
	})
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestDecodeGenerateContent_multimodalInline(t *testing.T) {
	t.Parallel()
	pngB64 := base64.StdEncoding.EncodeToString([]byte{0x89, 0x50})
	pdfB64 := base64.StdEncoding.EncodeToString([]byte("%PDF-1."))
	body := []byte(`{
  "contents": [{
    "role": "user",
    "parts": [
      {"text": "describe"},
      {"inlineData": {"mimeType": "image/png", "data": "` + pngB64 + `"}},
      {"inline_data": {"mime_type": "application/pdf", "data": "` + pdfB64 + `"}}
    ]
  }]
}`)
	d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash",
		Model:         "gemini-2.0-flash",
	})
	if err != nil {
		t.Fatal(err)
	}
	require.Len(t, d.Call.Items, 1)
	content := d.Call.Items[0].Content
	require.Len(t, content, 3)
	if content[1].Kind != aipapi.ContentPartImageRef || !strings.Contains(content[1].ImageRef, "base64,") {
		t.Fatalf("image part: %+v", content[1])
	}
	if content[2].Kind != aipapi.ContentPartFileRef || content[2].FileMIME != "application/pdf" {
		t.Fatalf("file part: %+v", content[2])
	}
	if err := d.Call.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeGenerateContent_modelRole(t *testing.T) {
	t.Parallel()
	body := []byte(`{"contents":[{"role":"model","parts":[{"text":"hello"}]}]}`)
	d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:x",
		Model:         "gemini-2.0-flash",
	})
	if err != nil {
		t.Fatal(err)
	}
	require.Len(t, d.Call.Items, 1)
	if d.Call.Items[0].Role != aipapi.RoleAssistant {
		t.Fatalf("role %q", d.Call.Items[0].Role)
	}
}

func TestDecodeGenerateContent_generationConfig(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "contents": [{"role":"user","parts":[{"text":"x"}]}],
  "generationConfig": {"temperature": 0.7, "topP": 0.95, "maxOutputTokens": 123}
}`)
	d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash",
		Model:         "gemini-2.0-flash",
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Call.Options.Temperature == nil || *d.Call.Options.Temperature != 0.7 {
		t.Fatalf("temperature %+v", d.Call.Options.Temperature)
	}
	if d.Call.Options.TopP == nil || *d.Call.Options.TopP != 0.95 {
		t.Fatalf("topP %+v", d.Call.Options.TopP)
	}
	if d.Call.Options.MaxOutputTokens == nil || *d.Call.Options.MaxOutputTokens != 123 {
		t.Fatalf("maxOutputTokens %+v", d.Call.Options.MaxOutputTokens)
	}
	if err := d.Call.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeGenerateContent_toolsAndToolConfig(t *testing.T) {
	t.Parallel()
	t.Run("tools_and_auto_tool_config", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{
  "contents": [{"role":"user","parts":[{"text":"x"}]}],
  "tools": [{
    "functionDeclarations": [
      {"name": "todo_add", "description": "Add item", "parameters": {"type": "object"}}
    ]
  }],
  "toolConfig": {"functionCallingConfig": {"mode": "AUTO"}}
}`)
		d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
			RouteSelector: "stub:gemini-2.0-flash",
			Model:         "gemini-2.0-flash",
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(d.Call.Tools) != 1 || d.Call.Tools[0].Name != "todo_add" {
			t.Fatalf("tools %+v", d.Call.Tools)
		}
		if d.Call.ToolChoice.Mode != aipapi.ToolChoiceAuto {
			t.Fatal(d.Call.ToolChoice.Mode)
		}
		if err := d.Call.Validate(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("tool_config_any", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{
  "contents": [{"role":"user","parts":[{"text":"x"}]}],
  "tools": [{"functionDeclarations": [{"name": "a", "parameters": {}}]}],
  "toolConfig": {"functionCallingConfig": {"mode": "ANY"}}
}`)
		d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
			RouteSelector: "stub:gemini-2.0-flash",
			Model:         "gemini-2.0-flash",
		})
		if err != nil {
			t.Fatal(err)
		}
		if d.Call.ToolChoice.Mode != aipapi.ToolChoiceAny {
			t.Fatal(d.Call.ToolChoice.Mode)
		}
		if err := d.Call.Validate(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("tool_config_none_without_tools", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{
  "contents": [{"role":"user","parts":[{"text":"x"}]}],
  "toolConfig": {"functionCallingConfig": {"mode": "NONE"}}
}`)
		d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
			RouteSelector: "stub:gemini-2.0-flash",
			Model:         "gemini-2.0-flash",
		})
		if err != nil {
			t.Fatal(err)
		}
		if d.Call.ToolChoice.Mode != aipapi.ToolChoiceNone {
			t.Fatal(d.Call.ToolChoice.Mode)
		}
		if err := d.Call.Validate(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("tool_config_allowed_function_names_mode_auto", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{
  "contents": [{"role":"user","parts":[{"text":"x"}]}],
  "tools": [{"functionDeclarations": [{"name": "only_one", "parameters": {}}]}],
  "toolConfig": {"functionCallingConfig": {"mode": "AUTO", "allowedFunctionNames": ["only_one"]}}
}`)
		d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
			RouteSelector: "stub:gemini-2.0-flash",
			Model:         "gemini-2.0-flash",
		})
		if err != nil {
			t.Fatal(err)
		}
		if d.Call.ToolChoice.Mode != aipapi.ToolChoiceAuto {
			t.Fatalf("mode %+v (allowedFunctionNames are not mapped to canonical ToolChoice.Name in v1)", d.Call.ToolChoice)
		}
		if err := d.Call.Validate(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestDecodeGenerateContent_unsupportedContentRole(t *testing.T) {
	t.Parallel()
	body := []byte(`{"contents":[{"role":"system","parts":[{"text":"bad"}]}]}`)
	_, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash",
		Model:         "gemini-2.0-flash",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "unsupported role") {
		t.Fatalf("unexpected err: %v", err)
	}
}

func TestDecodeGenerateContent_toolConfigUnsupportedMode(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "contents": [{"role":"user","parts":[{"text":"x"}]}],
  "toolConfig": {"functionCallingConfig": {"mode": "UNKNOWN_MODE_X"}}
}`)
	_, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash",
		Model:         "gemini-2.0-flash",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "unsupported toolConfig.functionCallingConfig.mode") {
		t.Fatalf("unexpected err: %v", err)
	}
}

func TestDecodeGenerateContent_emptyPartsRejected(t *testing.T) {
	t.Parallel()
	_, err := gemini.DecodeGenerateContentRequest([]byte(`{"contents":[{"role":"user","parts":[]}]}`), gemini.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash",
		Model:         "gemini-2.0-flash",
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "parts is required") {
		t.Fatalf("unexpected err: %v", err)
	}
}

func TestDecodeGenerateContent_functionCallPart(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"my_tool","args":{"a":1}}}]}]}`)
		d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
			RouteSelector: "stub:gemini-2.0-flash",
			Model:         "gemini-2.0-flash",
		})
		if err != nil {
			t.Fatal(err)
		}
		require.Len(t, d.Call.Items, 1)
		require.Equal(t, aipapi.ItemKindToolCall, d.Call.Items[0].Kind)
		require.NotNil(t, d.Call.Items[0].ToolCall)
		p := d.Call.Items[0].ToolCall
		if p.Name != "my_tool" || p.Arguments != `{"a":1}` {
			t.Fatalf("unexpected tool call: %+v", p)
		}
		if p.CallID != "gemini-call-1" {
			t.Fatalf("synthetic call id: %q", p.CallID)
		}
	})
	t.Run("missing_name", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"args":{"a":1}}}]}]}`)
		_, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
			RouteSelector: "stub:gemini-2.0-flash",
			Model:         "gemini-2.0-flash",
		})
		if err == nil {
			t.Fatal("expected error for missing name")
		}
	})
	t.Run("empty_args", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"my_tool"}}]}]}`)
		d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
			RouteSelector: "stub:gemini-2.0-flash",
			Model:         "gemini-2.0-flash",
		})
		if err != nil {
			t.Fatal(err)
		}
		require.Len(t, d.Call.Items, 1)
		require.NotNil(t, d.Call.Items[0].ToolCall)
		p := d.Call.Items[0].ToolCall
		if p.Arguments != `{}` || p.CallID != "gemini-call-1" {
			t.Fatalf("unexpected args fallback: %+v", p)
		}
	})
}

func TestDecodeGenerateContent_unsupportedPartRejected(t *testing.T) {
	t.Parallel()
	body := []byte(`{"contents":[{"role":"user","parts":[{"executableCode":{"language":"PYTHON","code":"1"}}]}]}`)
	_, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash",
		Model:         "gemini-2.0-flash",
	})
	if err == nil {
		t.Fatal("expected error for unsupported part shape")
	}
	if !strings.Contains(err.Error(), "unsupported part") {
		t.Fatalf("unexpected err: %v", err)
	}
}

func TestDecodeGenerateContent_functionResponse(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "contents": [
    {"role":"user","parts":[{"text":"call the tool"}]},
    {"role":"model","parts":[{"functionCall":{"name":"get_weather","args":{"city":"NY"}}}]},
    {"role":"user","parts":[{
      "functionResponse":{
        "name":"get_weather",
        "response":{"temperature":22,"unit":"C"}
      }
    }]}
  ]
}`)
	d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash",
		Model:         "gemini-2.0-flash",
	})
	if err != nil {
		t.Fatal(err)
	}
	items := d.Call.Items
	require.Len(t, items, 3)
	require.NoError(t, d.Call.Validate())
	require.Equal(t, aipapi.RoleUser, items[0].Role)
	require.Equal(t, []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "call the tool"}}, items[0].Content)
	require.Equal(t, aipapi.ItemKindToolCall, items[1].Kind)
	require.NotNil(t, items[1].ToolCall)
	callID := items[1].ToolCall.CallID
	require.NotEmpty(t, callID)
	require.Equal(t, "get_weather", items[1].ToolCall.Name)
	require.Equal(t, `{"city":"NY"}`, items[1].ToolCall.Arguments)
	require.Equal(t, aipapi.ItemKindToolResult, items[2].Kind)
	require.NotNil(t, items[2].ToolResult)
	p := items[2].ToolResult
	require.Equal(t, callID, p.CallID)
	require.Equal(t, "get_weather", p.Name)
	if !strings.Contains(p.Output, "temperature") {
		t.Fatalf("response output: %q", p.Output)
	}
}

func TestDecodeGenerateContent_functionResponseID(t *testing.T) {
	t.Parallel()
	const history = `{
	  "contents": [
	    {"role":"model","parts":[
	      {"text":"before"},
	      {"functionCall":{"id":"call_1","name":"lookup","args":{"q":"go"}}},
	      {"text":"after"}
	    ]},
	    {"role":"user","parts":[
	      {"functionResponse":{"id":"call_1","name":"lookup","response":{"result":"ok"}}},
	      {"text":"continue"}
	    ]}
	  ]
	}`
	opts := gemini.DecodeOptions{RouteSelector: "stub:gemini-2.0-flash", Model: "gemini-2.0-flash"}
	decoded, err := gemini.DecodeGenerateContentRequest([]byte(history), opts)
	require.NoError(t, err)
	require.NoError(t, decoded.Call.Validate())
	items := decoded.Call.Items
	require.Len(t, items, 5)
	require.Equal(t, aipapi.RoleAssistant, items[0].Role)
	require.Equal(t, []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "before"}}, items[0].Content)
	require.NotNil(t, items[1].ToolCall)
	require.Equal(t, "call_1", items[1].ToolCall.CallID)
	require.Equal(t, "lookup", items[1].ToolCall.Name)
	require.Equal(t, `{"q":"go"}`, items[1].ToolCall.Arguments)
	require.Equal(t, []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "after"}}, items[2].Content)
	require.NotNil(t, items[3].ToolResult)
	require.Equal(t, "call_1", items[3].ToolResult.CallID)
	require.Equal(t, "lookup", items[3].ToolResult.Name)
	require.Equal(t, `{"result":"ok"}`, items[3].ToolResult.Output)
	require.Equal(t, aipapi.RoleUser, items[4].Role)
	require.Equal(t, []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "continue"}}, items[4].Content)

	wrongName := strings.Replace(history, `"functionResponse":{"id":"call_1","name":"lookup"`, `"functionResponse":{"id":"call_1","name":"different"`, 1)
	_, err = gemini.DecodeGenerateContentRequest([]byte(wrongName), opts)
	require.ErrorAs(t, err, new(*aipapi.RejectError))
	require.ErrorContains(t, err, "function call and response names must match for the same ID")
}

func TestDecodeGenerateContent_standaloneResultSyntheticIDWhenNameTaken(t *testing.T) {
	t.Parallel()
	body := []byte(`{"contents":[` +
		`{"role":"model","parts":[{"functionCall":{"id":"lookup","name":"other","args":{}}}]},` +
		`{"role":"user","parts":[{"functionResponse":{"name":"lookup","response":{"result":"ok"}}}]}]}`)
	d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{RouteSelector: "stub:x", Model: "m"})
	require.NoError(t, err)
	var prefix string
	require.NoError(t, json.Unmarshal(d.Call.Extensions["aip.internal.gemini.synthetic_tool_id_prefix.v1"], &prefix))
	require.Equal(t, "gemini-call-", prefix)
	require.Equal(t, `"m"`, string(d.Call.Extensions["gemini.model"]))
	require.Len(t, d.Call.Items, 2)
	require.NotNil(t, d.Call.Items[1].ToolResult)
	require.Equal(t, "gemini-call-1", d.Call.Items[1].ToolResult.CallID)
	require.Equal(t, "lookup", d.Call.Items[1].ToolResult.Name)
	// Orphan correlation is marked unavailable at projection (#2797
	// semantics) instead of failing trajectory validation.
	require.NoError(t, d.Call.Validate())
	require.NotNil(t, d.Call.Items[1].MessageEnvelope)
	require.True(t, d.Call.Items[1].MessageEnvelope.ToolCorrelationUnavailable)
}

func TestDecodeGenerateContent_syntheticToolNamespaceAvoidsLaterExplicitIDs(t *testing.T) {
	t.Parallel()
	const contents = `{"role":"model","parts":[{"functionCall":{"name":"lookup","args":{}}}]},
	  {"role":"user","parts":[{"functionResponse":{"name":"lookup","response":{}}}]}`
	const later = `{"role":"model","parts":[
	  {"functionCall":{"id":"gemini-call-1","name":"lookup","args":{}}},
	  {"functionCall":{"id":"gemini-call-1-1","name":"lookup","args":{}}},
	  {"functionCall":{"id":"gemini-call-2-1","name":"lookup","args":{}}}
	]}`
	opts := gemini.DecodeOptions{RouteSelector: "stub:gemini-2.0-flash", Model: "gemini-2.0-flash"}
	base, err := gemini.DecodeGenerateContentRequest([]byte(`{"contents":[`+contents+`]}`), opts)
	require.NoError(t, err)
	extended, err := gemini.DecodeGenerateContentRequest([]byte(`{"contents":[`+contents+`,`+later+`]}`), opts)
	require.NoError(t, err)
	require.NoError(t, base.Call.Validate())
	require.NoError(t, extended.Call.Validate())
	const marker = "aip.internal.gemini.synthetic_tool_id_prefix.v1"
	var basePrefix, extendedPrefix string
	require.NoError(t, json.Unmarshal(base.Call.Extensions[marker], &basePrefix))
	require.NoError(t, json.Unmarshal(extended.Call.Extensions[marker], &extendedPrefix))
	require.NotEqual(t, basePrefix, extendedPrefix)
	require.NotNil(t, base.Call.Items[0].ToolCall)
	baseOrdinal, ok := strings.CutPrefix(base.Call.Items[0].ToolCall.CallID, basePrefix)
	require.True(t, ok)
	require.NotNil(t, extended.Call.Items[0].ToolCall)
	extendedID := extended.Call.Items[0].ToolCall.CallID
	extendedOrdinal, ok := strings.CutPrefix(extendedID, extendedPrefix)
	require.True(t, ok)
	require.Equal(t, baseOrdinal, extendedOrdinal)
	require.Equal(t, extendedID, extended.Call.Items[1].ToolResult.CallID)
	for i, exact := range []string{"gemini-call-1", "gemini-call-1-1", "gemini-call-2-1"} {
		require.NotNil(t, extended.Call.Items[2+i].ToolCall)
		require.Equal(t, exact, extended.Call.Items[2+i].ToolCall.CallID)
		require.False(t, strings.HasPrefix(exact, extendedPrefix))
	}
}

func TestDecodeGenerateContent_functionDeclarationSchemaForms(t *testing.T) {
	t.Parallel()
	body := []byte(`{
	  "contents": [{"role":"user","parts":[{"text":"call lookup"}]}],
	  "tools": [{"functionDeclarations":[{"name":"lookup","parameters":{},"parametersJsonSchema":{"type":"object"}}]}]
	}`)
	opts := gemini.DecodeOptions{RouteSelector: "stub:gemini-2.0-flash", Model: "gemini-2.0-flash"}
	_, err := gemini.DecodeGenerateContentRequest(body, opts)
	require.ErrorContains(t, err, "parameters and parametersJsonSchema are mutually exclusive")

	// The stock Python SDK emits the proto snake_case spelling; both forms
	// carry the same JSON schema.
	snake := []byte(`{
	  "contents": [{"role":"user","parts":[{"text":"call lookup"}]}],
	  "tools": [{"functionDeclarations":[{"name":"lookup","parameters_json_schema":{"type":"object","properties":{"city":{"type":"string"}}}}]}]
	}`)
	decoded, err := gemini.DecodeGenerateContentRequest(snake, opts)
	require.NoError(t, err)
	require.Len(t, decoded.Call.Tools, 1)
	require.JSONEq(t, `{"type":"object","properties":{"city":{"type":"string"}}}`, string(decoded.Call.Tools[0].Parameters))
}

func TestDecodeGenerateContent_functionResponse_snakeCase(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "contents": [
    {"role":"user","parts":[{"text":"x"}]},
    {"role":"user","parts":[{
      "function_response":{
        "name":"lookup",
        "response":{"result":"ok"}
      }
    }]}
  ]
}`)
	d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash",
		Model:         "gemini-2.0-flash",
	})
	if err != nil {
		t.Fatal(err)
	}
	require.Len(t, d.Call.Items, 2)
	require.Equal(t, aipapi.ItemKindToolResult, d.Call.Items[1].Kind)
	require.NotNil(t, d.Call.Items[1].ToolResult)
	tr := d.Call.Items[1].ToolResult
	require.Equal(t, "lookup", tr.CallID)
	require.Equal(t, "lookup", tr.Name)
	require.Equal(t, `{"result":"ok"}`, tr.Output)
	require.NoError(t, d.Call.Validate())
	require.NotNil(t, d.Call.Items[1].MessageEnvelope)
	require.True(t, d.Call.Items[1].MessageEnvelope.ToolCorrelationUnavailable)
}

func TestDecodeGenerateContent_functionCall_snakeCase(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "contents": [
    {"role":"model","parts":[{"function_call":{"name":"search","args":{"q":"go"}}}]}
  ]
}`)
	d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash",
		Model:         "gemini-2.0-flash",
	})
	if err != nil {
		t.Fatal(err)
	}
	require.Len(t, d.Call.Items, 1)
	require.NotNil(t, d.Call.Items[0].ToolCall)
	p := d.Call.Items[0].ToolCall
	if p.Name != "search" {
		t.Fatalf("tool name: %q", p.Name)
	}
	if p.CallID != "gemini-call-1" {
		t.Fatalf("synthetic call id: %q", p.CallID)
	}
	if !strings.Contains(p.Arguments, `"q"`) {
		t.Fatalf("arguments: %s", p.Arguments)
	}
	if err := d.Call.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeGenerateContent_functionResponse_missingName(t *testing.T) {
	t.Parallel()
	body := []byte(`{
  "contents": [
    {"role":"user","parts":[{
      "functionResponse":{"response":{"x":1}}
    }]}
  ]
}`)
	_, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash",
		Model:         "gemini-2.0-flash",
	})
	if err == nil {
		t.Fatal("expected error for missing name")
	}
}

func TestDecodeGenerateContent_capturesClientUserAgent(t *testing.T) {
	t.Parallel()
	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"ping"}]}]}`)
	h := http.Header{}
	h.Set("User-Agent", "GeminiClient/4.0")
	h.Set("Authorization", "Bearer sk-secret")
	d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash",
		Model:         "gemini-2.0-flash",
		Headers:       h,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Call.Invocation.ClientUserAgent != "GeminiClient/4.0" {
		t.Fatalf("ClientUserAgent: %q", d.Call.Invocation.ClientUserAgent)
	}
	if h.Get("Authorization") != "Bearer sk-secret" {
		t.Fatal("headers mutated")
	}
}

func TestDecodeGenerateContent_invalidUserAgentDropped(t *testing.T) {
	t.Parallel()
	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"ping"}]}]}`)
	h := http.Header{}
	h.Set("User-Agent", "bad\nagent")
	d, err := gemini.DecodeGenerateContentRequest(body, gemini.DecodeOptions{
		RouteSelector: "stub:gemini-2.0-flash",
		Model:         "gemini-2.0-flash",
		Headers:       h,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Call.Invocation.ClientUserAgent != "" {
		t.Fatalf("invalid UA should be dropped, got %q", d.Call.Invocation.ClientUserAgent)
	}
}
