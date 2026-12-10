package geminigenerate_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/geminigenerate"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestGeminiToolReplay_PreservesStockClientHistoryOnWire(t *testing.T) {
	t.Parallel()
	const modelPart = `{"functionCall":{"id":"call_weather_fixture","name":"get_weather","args":{"city":"Paris"}}}`
	const resultPart = `{"functionResponse":{"id":"call_weather_fixture","name":"get_weather","response":{"celsius":18}}}`
	for _, tc := range []struct {
		name   string
		decode func() (*aipapi.Call, error)
		want   string
	}{
		{
			name: "chat",
			decode: func() (*aipapi.Call, error) {
				decoded, err := openailegacy.DecodeChatRequest([]byte(`{
					"model":"gemini-2.0-flash","messages":[
						{"role":"user","content":"Weather?"},
						{"role":"assistant","content":"Checking","tool_calls":[{"id":"call_weather_fixture","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]},
						{"role":"tool","tool_call_id":"call_weather_fixture","content":"{\"celsius\":18}"}
					]}`), openailegacy.DecodeOptions{RouteSelector: "gemini:gemini-2.0-flash"})
				if err != nil {
					return nil, err
				}
				return decoded.Call, nil
			},
			want: `[{"role":"user","parts":[{"text":"Weather?"}]},
				{"role":"model","parts":[{"text":"Checking"},` + modelPart + `]},
				{"role":"user","parts":[` + resultPart + `]}]`,
		},
		{
			name: "responses",
			decode: func() (*aipapi.Call, error) {
				decoded, err := openairesponses.DecodeCreateRequest([]byte(`{
					"model":"gemini-2.0-flash","input":[
						{"role":"user","content":"Weather?"},
						{"type":"function_call","call_id":"call_weather_fixture","name":"get_weather","arguments":"{\"city\":\"Paris\"}"},
						{"type":"function_call_output","call_id":"call_weather_fixture","output":"{\"celsius\":18}"}
					]}`), openairesponses.DecodeOptions{RouteSelector: "gemini:gemini-2.0-flash"})
				if err != nil {
					return nil, err
				}
				return decoded.Call, nil
			},
			want: `[{"role":"user","parts":[{"text":"Weather?"}]},
				{"role":"model","parts":[` + modelPart + `]},
				{"role":"user","parts":[` + resultPart + `]}]`,
		},
		{
			name: "anthropic",
			decode: func() (*aipapi.Call, error) {
				decoded, err := anthropic.DecodeMessageRequest([]byte(`{
					"model":"gemini-2.0-flash","max_tokens":64,"messages":[
						{"role":"user","content":"Weather?"},
						{"role":"assistant","content":[
							{"type":"text","text":"Checking"},
							{"type":"tool_use","id":"call_weather_fixture","name":"get_weather","input":{"city":"Paris"}},
							{"type":"text","text":"Please wait"}
						]},
						{"role":"user","content":[
							{"type":"tool_result","tool_use_id":"call_weather_fixture","content":"{\"celsius\":18}"},
							{"type":"text","text":"Use the result"}
						]}
					]}`), anthropic.DecodeOptions{RouteSelector: "gemini:gemini-2.0-flash"})
				if err != nil {
					return nil, err
				}
				return decoded.Call, nil
			},
			want: `[{"role":"user","parts":[{"text":"Weather?"}]},
				{"role":"model","parts":[{"text":"Checking"},` + modelPart + `,{"text":"Please wait"}]},
				{"role":"user","parts":[` + resultPart + `,{"text":"Use the result"}]}]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call, err := tc.decode()
			if err != nil {
				t.Fatal(err)
			}
			if call.HasItemAuthority() {
				view, err := aipapi.ProjectItemsToLegacyView(*call, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
				if err != nil {
					t.Fatal(err)
				}
				call.Items, call.Instructions, call.Messages = nil, view.Instructions, view.Messages
			}
			got := make(chan json.RawMessage, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct{ Contents json.RawMessage }
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode Gemini request: %v", err)
				}
				got <- body.Contents
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"Done\"}],\"role\":\"model\"},\"finishReason\":\"STOP\"}]}\n\n")
			}))
			t.Cleanup(srv.Close)
			backend := geminigenerate.NewBackend(geminigenerate.Config{BaseURL: srv.URL, APIKey: "fixture", HTTPClient: srv.Client()})
			stream, err := backend.Open(t.Context(), *call, routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = stream.Close() })
			select {
			case raw := <-got:
				assertToolReplayJSON(t, raw, tc.want)
			default:
				t.Fatal("Gemini never received the replay request")
			}
		})
	}
}

func TestGeminiToolReplay_ResultPayloads(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		content string
		text    string
		tool    string
		want    string
		wantErr string
	}{
		{name: "native response", content: `{"weather":{"celsius":18}}`, tool: "get_weather", want: `{"weather":{"celsius":18}}`},
		{name: "plain result", text: "No forecast available", tool: "get_weather", want: `{"output":"No forecast available"}`},
		{name: "string containing number", content: `"18"`, tool: "get_weather", want: `{"output":"18"}`},
		{name: "structured array", content: `[1,2]`, tool: "get_weather", want: `{"output":[1,2]}`},
		{name: "empty native result", content: `{}`, tool: "get_weather", want: `{"output":{}}`},
		{name: "malformed result JSON", content: `{"bad":`, tool: "get_weather", wantErr: "tool result JSON"},
		{name: "unknown result name", content: `{"celsius":18}`, wantErr: "tool result requires a name or a matching prior call"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := &aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleTool, Parts: []aipapi.Part{{
				Kind: aipapi.PartToolResult, ToolCallID: "call_fixture", ToolName: tc.tool,
				Content: json.RawMessage(tc.content), Text: tc.text,
			}}}}}
			sp, err := geminigenerate.StreamParamsForCall(call, routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-2.0-flash"}})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(sp.Contents[0].Parts[0].FunctionResponse.Response)
			if err != nil {
				t.Fatal(err)
			}
			assertToolReplayJSON(t, raw, tc.want)
		})
	}
}

func assertToolReplayJSON(t *testing.T, got []byte, want string) {
	t.Helper()
	var actual, expected any
	if err := json.Unmarshal(got, &actual); err != nil {
		t.Fatalf("invalid actual JSON %q: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Errorf("Gemini JSON = %s, want %s", got, want)
	}
}
