package openresponsescompat

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	proto "github.com/aiproxer/aiproxer/internal/plugins/protocols/openresponses"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// Wire oracle: OpenResponses 92c12d96 schema/components/schemas/
// {Developer,User}MessageItemParam.json: developer text; user text/image/file.
// https://github.com/openresponses/openresponses/tree/92c12d96d7b61d6d15e2214daa5e9c6000ab6e1c/schema/components/schemas
func TestInstructionEnvelope_OpenPreservesWireContent(t *testing.T) {
	for _, rich := range []bool{false, true} {
		name := "single-system-text"
		instructions := []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("  exact\n\t")}}}
		if rich {
			name = "rich-leading-messages"
			instructions = []aipapi.Message{
				{Role: aipapi.RoleDeveloper, Parts: []aipapi.Part{aipapi.TextPart("  exact\n\t")}},
				{Role: aipapi.RoleUser, Parts: []aipapi.Part{
					aipapi.TextPart(" instruction user \n"),
					{Kind: aipapi.PartImageRef, ImageRef: "data:image/png;base64,AAAA", ImageMIME: "image/png"},
					{Kind: aipapi.PartFileRef, FileRef: "https://example.com/document.pdf"},
				}},
			}
		}
		t.Run(name, func(t *testing.T) {
			be, obs := newObserverBackend(t, "", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, completeResourceJSON)
			})
			history := []aipapi.Message{
				{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart(" in-input system \n")}},
				{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("history")}},
			}
			call := aipapi.Call{
				Invocation: openResponsesCreateInvocation(), Instructions: instructions,
				Items: []aipapi.Item{
					{Kind: aipapi.ItemKindMessage, ID: "history-system", Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: " in-input system \n"}}},
					{Kind: aipapi.ItemKindMessage, ID: "history-user", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "history"}}},
				},
			}
			before := aipapi.CloneCall(call)
			require.NoError(t, call.Validate())
			es, err := be.Open(t.Context(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}})
			require.NoError(t, err)
			_ = drainManagedEvents(t, es)
			require.Equal(t, before, call, "wire construction must not fold instructions into canonical history")

			type message struct {
				Type, Role string
				Content    json.RawMessage
			}
			var got struct {
				Instructions *string
				Input        []message
			}
			require.NoError(t, json.Unmarshal(obs.last(t).Body, &got))
			if !rich {
				require.NotNil(t, got.Instructions)
				require.Equal(t, "  exact\n\t", *got.Instructions)
				require.Len(t, got.Input, 2)
			} else {
				require.Nil(t, got.Instructions, "rich messages must not also be flattened")
				require.Len(t, got.Input, 4)
				require.Equal(t, "developer", got.Input[0].Role)
				require.JSONEq(t, `[{"type":"input_text","text":"  exact\n\t"}]`, string(got.Input[0].Content))
				require.Equal(t, "user", got.Input[1].Role)
				require.JSONEq(t, `[{"type":"input_text","text":" instruction user \n"},{"type":"input_image","text":"","image_url":"data:image/png;base64,AAAA"},{"type":"input_file","text":"","file_url":"https://example.com/document.pdf"}]`, string(got.Input[1].Content))

				legacy := aipapi.Call{Invocation: call.Invocation, Instructions: instructions, Messages: history}
				require.NoError(t, legacy.Validate())
				es, err = be.Open(t.Context(), legacy, routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}})
				require.NoError(t, err)
				_ = drainManagedEvents(t, es)
				var control struct{ Input []message }
				require.NoError(t, json.Unmarshal(obs.last(t).Body, &control))
				require.Equal(t, control.Input, got.Input, "existing message encoding is a representable backend control")
			}
			tail := got.Input[len(got.Input)-2:]
			require.Equal(t, "system", tail[0].Role)
			require.JSONEq(t, `[{"type":"input_text","text":" in-input system \n"}]`, string(tail[0].Content))
			require.Equal(t, "user", tail[1].Role)
			require.JSONEq(t, `[{"type":"input_text","text":"history"}]`, string(tail[1].Content))
		})
	}
}

func TestInstructionEnvelope_OpenUnrepresentableUsesPreOutputError(t *testing.T) {
	cases := []struct {
		name        string
		instruction aipapi.Message
	}{
		{name: "json", instruction: aipapi.Message{Role: aipapi.RoleDeveloper, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, Content: json.RawMessage(`{"x":1}`)}}}},
		{name: "named", instruction: aipapi.Message{Role: aipapi.RoleDeveloper, Name: new("participant"), Parts: []aipapi.Part{aipapi.TextPart("exact")}}},
	}
	for _, role := range []aipapi.Role{aipapi.RoleDeveloper, aipapi.RoleSystem, aipapi.RoleAssistant} {
		for _, part := range []aipapi.Part{
			{Kind: aipapi.PartImageRef, ImageRef: "data:image/png;base64,AAAA", ImageMIME: "image/png"},
			{Kind: aipapi.PartFileRef, FileRef: "file-privileged"},
		} {
			cases = append(cases, struct {
				name        string
				instruction aipapi.Message
			}{name: fmt.Sprintf("%s/%s", role, part.Kind), instruction: aipapi.Message{Role: role, Parts: []aipapi.Part{aipapi.TextPart("exact"), part}}})
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			be, obs := newObserverBackend(t, "", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, completeResourceJSON)
			})
			instruction := tc.instruction
			call := aipapi.Call{
				Invocation:   openResponsesCreateInvocation(),
				Instructions: []aipapi.Message{instruction},
				Items:        []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "history"}}}},
			}
			require.NoError(t, call.Validate())
			es, err := be.Open(t.Context(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}})
			require.ErrorIs(t, err, ErrUnrepresentable, "use the existing target representability error instead of silently filtering")
			require.ErrorContains(t, err, "Instructions[0]")
			require.Nil(t, es)
			require.Zero(t, obs.count(), "unrepresentable semantics must never reach the provider")
		})
	}
}

func openResponsesCreateInvocation() aipapi.Invocation {
	return aipapi.Invocation{
		Operation:     aipapi.OperationOpenResponsesCreate,
		DeliveryMode:  aipapi.DeliveryModeNonStreaming,
		TransportMode: aipapi.TransportModeNonStreaming,
	}
}

// legacyFamilyFixture is one canonical legacy message-authority call as produced
// by a bundled frontend family. Fixtures identify the source family only for
// evidence; the backend consumes every family through the single explicit
// legacy→ordered-items projector (no pairwise translator code).
type legacyFamilyFixture struct {
	source     string
	call       aipapi.Call
	wantTypes  []string
	wantRoles  []string
	wantTools  int
	wantImage  bool
	wantCallID string
	wantOutput string
	wantTemp   *float64
	wantMax    *int
}

func legacyFamilyFixtures() []legacyFamilyFixture {
	// openai-chat: system in Messages, PartJSON tool calls, RoleTool results.
	chatCall := aipapi.Call{
		Invocation: openResponsesCreateInvocation(),
		Messages: []aipapi.Message{
			{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("You are a helpful assistant.")}},
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("What is the weather in Paris?")}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{
				Kind:       aipapi.PartJSON,
				ToolCallID: "call_abc",
				ToolName:   "get_weather",
				Content:    json.RawMessage(`{"location":"Paris"}`),
			}}},
			{Role: aipapi.RoleTool, Parts: []aipapi.Part{{
				Kind:       aipapi.PartToolResult,
				ToolCallID: "call_abc",
				ToolName:   "get_weather",
				Text:       "Sunny 22C",
			}}},
		},
		Tools: []aipapi.ToolDef{{
			Name:        "get_weather",
			Description: "Get the current weather",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"location":{"type":"string"}}}`),
		}},
		Options: aipapi.GenerationOptions{Temperature: new(0.7)},
		Extensions: map[string]json.RawMessage{
			"openailegacy.model": json.RawMessage(`"gpt-4o-mini"`),
		},
	}

	// openai-responses: system in Instructions, PartJSON tool calls, RoleTool results.
	responsesCall := aipapi.Call{
		Invocation:   openResponsesCreateInvocation(),
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("You are concise.")}}},
		Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{
				Kind:       aipapi.PartJSON,
				ToolCallID: "call_r1",
				ToolName:   "lookup",
				Content:    json.RawMessage(`{"q":"codex"}`),
			}}},
			{Role: aipapi.RoleTool, Parts: []aipapi.Part{{
				Kind:       aipapi.PartToolResult,
				ToolCallID: "call_r1",
				ToolName:   "lookup",
				Text:       `{"hits":2}`,
			}}},
		},
		Extensions: map[string]json.RawMessage{
			"openairesponses.model": json.RawMessage(`"gpt-5"`),
		},
	}

	// anthropic: system in Instructions, user/assistant text plus an image part.
	anthropicCall := aipapi.Call{
		Invocation:   openResponsesCreateInvocation(),
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("Be brief.")}}},
		Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("ping")}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("pong")}},
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{{
				Kind:      aipapi.PartImageRef,
				ImageRef:  "data:image/png;base64,AAAA",
				ImageMIME: "image/png",
			}}},
		},
		Options: aipapi.GenerationOptions{MaxOutputTokens: new(64)},
		Extensions: map[string]json.RawMessage{
			"anthropic.model": json.RawMessage(`"claude-3-5-haiku-20241022"`),
		},
	}

	// gemini: system in Instructions, user text+inline image, model text.
	geminiCall := aipapi.Call{
		Invocation:   openResponsesCreateInvocation(),
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("answer tersely")}}},
		Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{
				aipapi.TextPart("describe this"),
				{Kind: aipapi.PartImageRef, ImageRef: "data:image/jpeg;base64,BBBB", ImageMIME: "image/jpeg"},
			}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("a green field")}},
		},
		Extensions: map[string]json.RawMessage{
			"gemini.model": json.RawMessage(`"gemini-2.0-flash"`),
		},
	}

	return []legacyFamilyFixture{
		{
			source:     "openai-chat",
			call:       chatCall,
			wantTypes:  []string{"message", "message", "function_call", "function_call_output"},
			wantRoles:  []string{"system", "user", "", ""},
			wantTools:  1,
			wantCallID: "call_abc",
			wantOutput: "Sunny 22C",
			wantTemp:   new(0.7),
		},
		{
			source:     "openai-responses",
			call:       responsesCall,
			wantTypes:  []string{"message", "message", "function_call", "function_call_output"},
			wantRoles:  []string{"system", "user", "", ""},
			wantCallID: "call_r1",
			wantOutput: `{"hits":2}`,
		},
		{
			source:    "anthropic",
			call:      anthropicCall,
			wantTypes: []string{"message", "message", "message", "message"},
			wantRoles: []string{"system", "user", "assistant", "user"},
			wantImage: true,
			wantMax:   new(64),
		},
		{
			source:    "gemini",
			call:      geminiCall,
			wantTypes: []string{"message", "message", "message"},
			wantRoles: []string{"system", "user", "assistant"},
			wantImage: true,
		},
	}
}

func TestLegacyAuthority_Open_ProjectsFourFamiliesIntoOrderedRequests(t *testing.T) {
	for _, tc := range legacyFamilyFixtures() {
		t.Run(tc.source, func(t *testing.T) {
			t.Parallel()
			be, obs := newObserverBackend(t, "", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, completeResourceJSON)
			})

			before := snapshotCall(tc.call)
			es, err := be.Open(context.Background(), tc.call, routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}})
			if err != nil {
				t.Fatal(err)
			}
			_ = drainManagedEvents(t, es)
			assertSnapshotUnchanged(t, before, tc.call)

			if obs.count() != 1 {
				t.Fatalf("observer request count = %d, want exactly 1", obs.count())
			}
			req := obs.last(t)
			if req.Method != http.MethodPost || req.Path != "/responses" {
				t.Fatalf("method/path = %s %s, want POST /responses", req.Method, req.Path)
			}
			if string(req.Body) == "" {
				t.Fatal("empty request body")
			}

			var payload map[string]json.RawMessage
			if err := json.Unmarshal(req.Body, &payload); err != nil {
				t.Fatalf("body is not valid JSON: %v body=%s", err, string(req.Body))
			}
			if got := string(payload["model"]); got != `"model-x"` {
				t.Fatalf("model = %s, want model-x", got)
			}
			assertOrderedInput(t, payload, tc.wantTypes, tc.wantRoles)

			var tools []json.RawMessage
			if len(payload["tools"]) > 0 {
				if err := json.Unmarshal(payload["tools"], &tools); err != nil {
					t.Fatalf("tools unmarshal: %v", err)
				}
			}
			if len(tools) != tc.wantTools {
				t.Fatalf("tools count = %d, want %d", len(tools), tc.wantTools)
			}

			body := string(req.Body)
			if tc.wantImage && !strings.Contains(body, `"input_image"`) {
				t.Fatalf("multimodal image part missing from ordered request: %s", body)
			}
			if tc.wantCallID != "" && !strings.Contains(body, `"call_id":"`+tc.wantCallID+`"`) {
				t.Fatalf("tool call id %q missing from ordered request: %s", tc.wantCallID, body)
			}
			if tc.wantOutput != "" {
				assertToolResultOutput(t, payload, tc.wantOutput)
			}
			if tc.wantTemp != nil {
				if got := string(payload["temperature"]); got != "0.7" {
					t.Fatalf("temperature = %s, want 0.7", got)
				}
			}
			if tc.wantMax != nil {
				if got := string(payload["max_output_tokens"]); got != "64" {
					t.Fatalf("max_output_tokens = %s, want 64", got)
				}
			}

			for _, forbidden := range []string{
				"previous_response_id", `"store"`, `"stream"`, `"background"`,
				"openailegacy.model", "openairesponses.model", "anthropic.model", "gemini.model",
				"proxy_call", "client-session", "auth-session", "resume_secret",
			} {
				if bodyHasForbiddenField(req.Body, forbidden) {
					t.Fatalf("request forwarded forbidden field %q: %s", forbidden, string(req.Body))
				}
			}
		})
	}
}

func TestLegacyAuthority_ProjectedItemsCarryExactOrderedFields(t *testing.T) {
	t.Parallel()
	be, obs := newObserverBackend(t, "", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, completeResourceJSON)
	})
	call := legacyFamilyFixtures()[0].call // openai-chat family
	es, err := be.Open(context.Background(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = drainManagedEvents(t, es)

	req := obs.last(t)
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(req.Body, &payload); err != nil {
		t.Fatal(err)
	}
	var input []map[string]json.RawMessage
	if err := json.Unmarshal(payload["input"], &input); err != nil {
		t.Fatal(err)
	}
	if len(input) != 4 {
		t.Fatalf("input items = %d, want 4", len(input))
	}
	if got := string(input[0]["content"]); got != `[{"type":"input_text","text":"You are a helpful assistant."}]` {
		t.Fatalf("system message content = %s", got)
	}
	if got := string(input[2]["arguments"]); got != `"{\"location\":\"Paris\"}"` {
		t.Fatalf("arguments must be a JSON string on the wire, got %s", got)
	}
	if got := string(input[2]["name"]); got != `"get_weather"` {
		t.Fatalf("tool call name = %s", got)
	}
	if got := string(input[3]["output"]); got != `"Sunny 22C"` {
		t.Fatalf("tool result output = %s", got)
	}
	if string(payload["tools"]) == "" {
		t.Fatal("tools must be forwarded when the legacy call declares them")
	}
}

// TestLegacyAuthority_ResponsesFrontendArgumentsReachWireExactly decodes a real
// Responses function_call item through the shipped frontend and proves the
// compatible backend forwards its argument text byte-for-byte, including JSON
// string documents and surrounding document whitespace. Ordered and legacy
// decoded calls are paired with the existing native-item carrier convention.
// Wire oracle: OpenResponses 92c12d96 FunctionCallItemParam.arguments.
// https://github.com/openresponses/openresponses/blob/92c12d96d7b61d6d15e2214daa5e9c6000ab6e1c/schema/components/schemas/FunctionCallItemParam.json
func TestLegacyAuthority_ResponsesFrontendArgumentsReachWireExactly(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		wireArguments string
		want          string
	}{
		{name: "object document", wireArguments: `"{\"target\":\"nope\"}"`, want: `"{\"target\":\"nope\"}"`},
		{name: "whitespace object document", wireArguments: `"\t { \"a\" : 1 }\r\n"`, want: `"\t { \"a\" : 1 }\r\n"`},
		{name: "string document", wireArguments: `"\"hello\""`, want: `"\"hello\""`},
	}
	for _, tc := range cases {
		for _, authority := range []string{"ordered", "legacy", "native"} {
			t.Run(tc.name+"/"+authority, func(t *testing.T) {
				t.Parallel()
				body := []byte(`{"model":"m","input":[{"type":"function_call","call_id":"c1","name":"t","arguments":` + tc.wireArguments + `}]}`)
				decoded, err := openairesponses.DecodeCreateRequest(body, openairesponses.DecodeOptions{
					RouteSelector: "stub:m",
				})
				if err != nil {
					t.Fatal(err)
				}
				be, obs := newObserverBackend(t, "", func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, completeResourceJSON)
				})
				call := *decoded.Call
				require.True(t, call.HasItemAuthority(), "exercise the default ordered producer")
				switch authority {
				case "legacy":
					view, err := aipapi.ProjectItemsToLegacyView(call, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
					require.NoError(t, err)
					call.Items, call.Instructions, call.Messages = nil, view.Instructions, view.Messages
				case "native":
					_, call, err = proto.DecodeRequest(body)
					require.NoError(t, err)
					call.Invocation.Operation = aipapi.OperationOpenResponsesCreate
				}
				before := aipapi.CloneCall(call)
				es, err := be.Open(context.Background(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}})
				if err != nil {
					t.Fatal(err)
				}
				_ = drainManagedEvents(t, es)

				require.Equal(t, before, call, "argument normalization must not mutate canonical authority")
				req := obs.last(t)
				var payload struct {
					Input []map[string]json.RawMessage `json:"input"`
				}
				if err := json.Unmarshal(req.Body, &payload); err != nil {
					t.Fatal(err)
				}
				if len(payload.Input) != 1 {
					t.Fatalf("input items = %d, want 1: %s", len(payload.Input), req.Body)
				}
				if got := string(payload.Input[0]["arguments"]); got != tc.want {
					t.Fatalf("wire arguments = %s, want %s", got, tc.want)
				}
			})
		}
	}
}

// Open Responses specification: Items / Function Call Output requires string output.
// https://www.openresponses.org/specification
func TestLegacyAuthority_RawResultCandidateBodyAndCompletion(t *testing.T) {
	for _, tc := range []struct{ raw, text string }{
		{" \t{\"x\":\"雪\\u003c<>&\"}\r\n", " \t{\"x\":\"雪\\u003c<>&\"}\r\n"},
		{"[ 1,\"é\" ]", "[ 1,\"é\" ]"},
		{"\"contents\"", "contents"},
		{"\"\"", ""},
		{"null", ""},
		{" 1.20e+3 ", " 1.20e+3 "},
		{"false", "false"},
		{"", ""},
	} {
		raw := tc.raw
		t.Run(raw, func(t *testing.T) {
			be, obs := newObserverBackend(t, "", func(w http.ResponseWriter, _ *http.Request) {
				writeSSE(w, textSSEBody())
			})
			call := aipapi.Call{Invocation: streamingCreateCall().Invocation, Messages: []aipapi.Message{
				{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, ToolCallID: "c", ToolName: "work", Content: json.RawMessage(`{"a":1}`)}}},
				{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "c", ToolName: "work", Content: json.RawMessage(raw)}}},
			}}
			var want []byte
			for _, entry := range []string{"inline", "direct-spilled", "candidate-inline", "candidate-spilled", "explicit-text"} {
				t.Run(entry, func(t *testing.T) {
					input := aipapi.CloneCall(call)
					if strings.HasSuffix(entry, "spilled") {
						p := &input.Messages[1].Parts[0]
						p.Content = nil
						p.ContentBlob, _ = blobfixture.New(t, raw)
					}
					if entry == "explicit-text" {
						p := &input.Messages[1].Parts[0]
						p.Content, p.Text = nil, tc.text
					}
					before := aipapi.CloneCall(input)
					if strings.HasPrefix(entry, "candidate-") {
						var err error
						input, err = aipapi.AdaptCallForCandidate(input, aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{}))
						require.NoError(t, err)
					}
					es, err := be.Open(t.Context(), input, streamingCandidate())
					require.NoError(t, err)
					events := drainManagedEvents(t, es)
					require.True(t, hasTextDelta(events, "Hello"))
					require.True(t, hasTextDelta(events, " world"))
					require.True(t, hasEventKind(events, aipapi.EventUsageDelta))
					require.True(t, hasEventKind(events, aipapi.EventResponseFinished), "successful terminal must actually be observed")
					got := obs.last(t).Body
					if want == nil {
						want = bytes.Clone(got)
					} else {
						require.Equal(t, string(want), string(got))
					}
					var payload map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(got, &payload))
					assertToolResultOutput(t, payload, tc.text)
					var items []map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(payload["input"], &items))
					require.Equal(t, `"{\"a\":1}"`, string(items[0]["arguments"]), "provider argument normalization must remain")
					if !strings.HasPrefix(entry, "candidate-") {
						require.Equal(t, before, input)
					}
				})
			}
			require.Equal(t, 5, obs.count())
		})
	}
}

func BenchmarkLegacyAuthorityRawResultRequest(b *testing.B) {
	for _, size := range []struct {
		name         string
		width, count int
	}{
		{"32KiB", 32 << 10, 1}, {"1MiB", 1 << 20, 1}, {"5MiB", 5 << 20, 1}, {"20MiB", 5 << 20, 4},
	} {
		for _, kind := range []string{"object", "inline", "text", "quoted", "long-whitespace", "same-authority"} {
			b.Run(size.name+"/"+kind, func(b *testing.B) {
				raw := `{"data":"` + strings.Repeat("x", size.width-11) + `"}`
				if kind == "quoted" {
					raw = `"` + strings.Repeat("x", size.width-2) + `"`
				}
				if kind == "long-whitespace" {
					raw = strings.Repeat(" ", 4096) + `{"data":"` + strings.Repeat("x", size.width-4107) + `"}`
				}
				ledger, err := spill.NewLedgerWithOptions(spill.Options{ThresholdBytes: 1})
				require.NoError(b, err)
				session := spill.NewSession(ledger, nil)
				defer session.Close()
				src, err := session.Store(strings.NewReader(raw), int64(len(raw)))
				require.NoError(b, err)
				require.NotNil(b, src)
				blob, err := aipapi.NewContentBlob(src)
				require.NoError(b, err)
				call := aipapi.Call{Invocation: streamingCreateCall().Invocation}
				for i := range size.count {
					p := aipapi.Part{Kind: aipapi.PartToolResult, ToolCallID: fmt.Sprint(i), ContentBlob: blob}
					if kind == "inline" {
						p.ContentBlob, p.Content = nil, json.RawMessage(raw)
					}
					if kind == "text" {
						p.ContentBlob, p.TextBlob = nil, blob
					}
					call.Messages = append(call.Messages,
						aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, ToolCallID: p.ToolCallID, ToolName: "work", Content: json.RawMessage(`{}`)}}},
						aipapi.Message{Role: aipapi.RoleTool, Parts: []aipapi.Part{p}})
				}
				target := aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems, aipapi.CapabilityTools, aipapi.CapabilityStreaming), aipapi.ReasoningReplaySupport{})
				if kind == "same-authority" {
					call, err = aipapi.AdaptCallForCandidate(call, target)
					require.NoError(b, err)
				}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						http.Error(w, "read body", 400)
						return
					}
					writeSSE(w, textSSEBody())
				}))
				defer srv.Close()
				limits := defaultRequestLimits()
				limits.MaxItemBytes, limits.MaxRequestBytes = 8<<20, 32<<20
				be := NewBackend(BackendSpec{ID: "benchmark", BaseURL: srv.URL + "/v1", HTTPClient: srv.Client(), Caps: target.Caps, RequestLimits: limits})
				b.Logf("fixture bytes=%d parts=%d sha256=%x storage=encrypted-spill max_item_bytes=8388608 max_request_bytes=33554432", len(raw), size.count, sha256.Sum256([]byte(raw)))
				b.SetBytes(int64(len(raw) * size.count))
				b.ReportAllocs()
				for b.Loop() {
					adapted, err := aipapi.AdaptCallForCandidate(call, target)
					if err != nil {
						b.Fatal(err)
					}
					es, err := be.Open(b.Context(), adapted, streamingCandidate())
					if err != nil {
						b.Fatal(err)
					}
					out, err := aipapi.Collect(b.Context(), es)
					closeErr := es.Close()
					if err != nil || closeErr != nil || !out.FinishReceived || out.Text.String() != "Hello world" {
						b.Fatalf("request did not complete: %v close=%v text=%q terminal=%v", err, closeErr, out.Text.String(), out.FinishReceived)
					}
				}
			})
		}
	}
}

func TestLegacyAuthority_ConflictRejectedZeroRoundTrips(t *testing.T) {
	t.Parallel()
	be, obs := newObserverBackend(t, "", unexpectedRequest)
	call := aipapi.Call{
		Invocation: openResponsesCreateInvocation(),
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, ID: "msg_1", Status: aipapi.ItemStatusCompleted,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}},
		}},
		Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("y")}}},
	}
	_, err := be.Open(context.Background(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}})
	if err == nil {
		t.Fatal("expected conflicting authority rejection")
	}
	if !strings.Contains(err.Error(), "conflicting") {
		t.Fatalf("error must name conflicting authority: %v", err)
	}
	if obs.count() != 0 {
		t.Fatalf("conflicting authority caused %d round trips, want 0", obs.count())
	}
}

func TestLegacyAuthority_ReplayDialectRejectedZeroRoundTrips(t *testing.T) {
	// Reasoning is preserved only when lossless. The established legacy→ordered
	// projector carries PartReasoning as a message-content reasoning part, which
	// the pinned profile wire cannot encode without downgrading to text; every
	// family replay dialect therefore rejects before network work, even when a
	// matching reasoning dialect is declared.
	reasons := []struct {
		name    string
		dialect aipapi.ReasoningDialect
		extra   string
	}{
		{name: "openai_chat_reasoning", dialect: aipapi.ReasoningDialectOpenAIChatTextV1},
		{name: "openai_responses_reasoning", dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1},
		{name: "anthropic_thinking", dialect: aipapi.ReasoningDialectAnthropicThinkingV1},
		{name: "anthropic_redacted_thinking", dialect: aipapi.ReasoningDialectAnthropicRedactedThinkingV1},
		{
			name:    "declared_reasoning_never_downgraded",
			dialect: aipapi.ReasoningDialectOpenAIChatTextV1,
			extra: `capabilities: [streaming, tools, vision, documents, reasoning, parallel_tool_calls,
  ordered_items, assistant_phase, item_references, compaction, opaque_extensions, reasoning_replay]
dialects:
  reasoning:
    - dialect: openai.chat.reasoning_text.v1
`,
		},
	}
	for _, tc := range reasons {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			be, obs := newObserverBackend(t, tc.extra, unexpectedRequest)
			call := aipapi.Call{
				Invocation: openResponsesCreateInvocation(),
				Messages: []aipapi.Message{{
					Role: aipapi.RoleAssistant,
					Parts: []aipapi.Part{{
						Kind:      aipapi.PartReasoning,
						Reasoning: &aipapi.ReasoningPart{Dialect: tc.dialect, Text: "think"},
					}},
				}},
			}
			_, err := be.Open(context.Background(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}})
			if err == nil {
				t.Fatal("expected replay rejection before network work")
			}
			if !errors.Is(err, ErrUnrepresentable) {
				t.Fatalf("error = %v, want ErrUnrepresentable", err)
			}
			if obs.count() != 0 {
				t.Fatalf("replay dialect caused %d round trips, want 0", obs.count())
			}
		})
	}
}

func TestLegacyAuthority_SourceExtensionRejectedZeroRoundTrips(t *testing.T) {
	sourceExtensions := []struct {
		name string
		ext  map[string]json.RawMessage
	}{
		{name: "anthropic_cache_control", ext: map[string]json.RawMessage{"anthropic.cache_control": json.RawMessage(`{"ephemeral":true}`)}},
		{name: "gemini_cached_content", ext: map[string]json.RawMessage{"gemini.cached_content": json.RawMessage(`{"ttl":"3600s"}`)}},
		{name: "proprietary_vendor", ext: map[string]json.RawMessage{"acme:widget": json.RawMessage(`{"a":1}`)}},
	}
	for _, tc := range sourceExtensions {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			be, obs := newObserverBackend(t, "", unexpectedRequest)
			call := aipapi.Call{
				Invocation: openResponsesCreateInvocation(),
				Messages:   []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}}},
				Extensions: tc.ext,
			}
			_, err := be.Open(context.Background(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}})
			if err == nil {
				t.Fatal("expected source-specific extension rejection")
			}
			var pe *aipapi.ProjectionError
			if !errors.As(err, &pe) || pe.Reason != aipapi.ProjectionReasonOpaqueExtension {
				t.Fatalf("error = %v, want ProjectionError(OpaqueExtension)", err)
			}
			if obs.count() != 0 {
				t.Fatalf("source extension caused %d round trips, want 0", obs.count())
			}
		})
	}
}

func TestLegacyAuthority_UnsupportedContentRejectedZeroRoundTrips(t *testing.T) {
	cases := []struct {
		name       string
		call       aipapi.Call
		wantReason aipapi.ProjectionReason
	}{
		{
			name: "anthropic_user_tool_result_orphan remains validation rejection",
			call: aipapi.Call{
				Invocation: openResponsesCreateInvocation(),
				Messages: []aipapi.Message{{
					Role:  aipapi.RoleUser,
					Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "toolu_1", Text: "Sunny"}},
				}},
			},
			wantReason: aipapi.ProjectionReason(""),
		},
		{
			name: "gemini_function_call_without_call_id",
			call: aipapi.Call{
				Invocation: openResponsesCreateInvocation(),
				Messages: []aipapi.Message{{
					Role:  aipapi.RoleAssistant,
					Parts: []aipapi.Part{{Kind: aipapi.PartJSON, ToolName: "my_tool", Content: json.RawMessage(`{"a":1}`)}},
				}},
			},
			wantReason: aipapi.ProjectionReasonUnsupportedContent,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			be, obs := newObserverBackend(t, "", unexpectedRequest)
			_, err := be.Open(context.Background(), tc.call, routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}})
			if err == nil {
				t.Fatal("expected unsupported-content rejection before network work")
			}
			if tc.wantReason != "" {
				var pe *aipapi.ProjectionError
				if !errors.As(err, &pe) || pe.Reason != tc.wantReason {
					t.Fatalf("error = %v, want ProjectionError(%s)", err, tc.wantReason)
				}
			} else if strings.Contains(tc.name, "orphan") {
				if !strings.Contains(err.Error(), "orphan tool result") {
					t.Fatalf("error = %v, want canonical orphan validation", err)
				}
			} else if !errors.Is(err, ErrUnrepresentable) {
				t.Fatalf("error = %v, want ErrUnrepresentable", err)
			}
			if obs.count() != 0 {
				t.Fatalf("unsupported content caused %d round trips, want 0", obs.count())
			}
		})
	}
}

func TestLegacyAuthority_SourceNonMutationOnRejection(t *testing.T) {
	t.Parallel()
	be, obs := newObserverBackend(t, "", unexpectedRequest)
	call := aipapi.Call{
		Invocation:   openResponsesCreateInvocation(),
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("system prompt")}}},
		Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("user prompt")}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{
				Kind:      aipapi.PartReasoning,
				Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "think"},
			}}},
		},
		Extensions: map[string]json.RawMessage{"openailegacy.model": json.RawMessage(`"gpt-4o-mini"`)},
	}
	before := snapshotCall(call)
	_, err := be.Open(context.Background(), call, routing.AttemptCandidate{Primary: routing.Primary{Model: "model-x"}})
	if err == nil {
		t.Fatal("expected rejection")
	}
	if obs.count() != 0 {
		t.Fatalf("rejection caused %d round trips, want 0", obs.count())
	}
	assertSnapshotUnchanged(t, before, call)
}

type callSnapshot struct {
	instructions int
	messages     int
	extensions   int
	firstText    string
}

func snapshotCall(c aipapi.Call) callSnapshot {
	s := callSnapshot{instructions: len(c.Instructions), messages: len(c.Messages), extensions: len(c.Extensions)}
	if len(c.Messages) > 0 && len(c.Messages[0].Parts) > 0 {
		s.firstText = c.Messages[0].Parts[0].Text
	}
	return s
}

func assertSnapshotUnchanged(t *testing.T, before callSnapshot, c aipapi.Call) {
	t.Helper()
	if len(c.Instructions) != before.instructions || len(c.Messages) != before.messages || len(c.Extensions) != before.extensions {
		t.Fatalf("source call mutated: instructions=%d messages=%d extensions=%d (want %d/%d/%d)",
			len(c.Instructions), len(c.Messages), len(c.Extensions), before.instructions, before.messages, before.extensions)
	}
	if len(c.Messages) > 0 && c.Messages[0].Parts[0].Text != before.firstText {
		t.Fatalf("source call message text mutated: %q", c.Messages[0].Parts[0].Text)
	}
}

func assertToolResultOutput(t *testing.T, payload map[string]json.RawMessage, want string) {
	t.Helper()
	var input []map[string]json.RawMessage
	if err := json.Unmarshal(payload["input"], &input); err != nil {
		t.Fatalf("input unmarshal: %v", err)
	}
	for i, item := range input {
		if string(item["type"]) != `"function_call_output"` {
			continue
		}
		var got string
		if err := json.Unmarshal(item["output"], &got); err != nil {
			t.Fatalf("input[%d].output is not a JSON string: %v (raw=%s)", i, err, string(item["output"]))
		}
		if got != want {
			t.Fatalf("input[%d].output = %q, want %q", i, got, want)
		}
		return
	}
	t.Fatalf("no function_call_output item found: %s", string(payload["input"]))
}

func assertOrderedInput(t *testing.T, payload map[string]json.RawMessage, wantTypes, wantRoles []string) {
	t.Helper()
	var input []map[string]json.RawMessage
	if err := json.Unmarshal(payload["input"], &input); err != nil {
		t.Fatalf("input unmarshal: %v", err)
	}
	if len(input) != len(wantTypes) {
		t.Fatalf("input item count = %d, want %d (types=%v)", len(input), len(wantTypes), wantTypes)
	}
	for i, want := range wantTypes {
		if got := string(input[i]["type"]); got != `"`+want+`"` {
			t.Fatalf("input[%d].type = %s, want %q", i, got, want)
		}
		wantRole := ""
		if i < len(wantRoles) {
			wantRole = wantRoles[i]
		}
		if wantRole == "" {
			if _, present := input[i]["role"]; present {
				t.Fatalf("input[%d] must not carry a role, got %q", i, string(input[i]["role"]))
			}
			continue
		}
		if got := string(input[i]["role"]); got != `"`+wantRole+`"` {
			t.Fatalf("input[%d].role = %s, want %q", i, got, wantRole)
		}
	}
}

func unexpectedRequest(w http.ResponseWriter, r *http.Request) {
	http.Error(w, "unexpected upstream request", http.StatusInternalServerError)
}
