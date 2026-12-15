package stdhttp_test

import (
	"encoding/json"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"
)

const (
	pairToolName   = "weather"
	pairToolID     = "call_1"
	pairToolArgs   = `{"city":"Warsaw"}`
	pairToolResult = `{"output":"sunny"}`
	pairToolPrompt = "What is the weather in Warsaw?"
)

// OpenAI function-call and output correlation:
// https://developers.openai.com/api/docs/guides/function-calling
// Anthropic tool_use and tool_result blocks:
// https://platform.claude.com/docs/en/agents-and-tools/tool-use/handle-tool-calls
// Gemini functionCall and functionResponse parts:
// https://ai.google.dev/api/generate-content
func TestProtocolPairTools(t *testing.T) {
	t.Parallel()
	frontends := []struct {
		name      string
		roundTrip func(*testing.T, dogfoodHarness) string
	}{
		{name: "chat", roundTrip: pairChatToolRoundTrip},
		{name: "responses", roundTrip: pairResponsesToolRoundTrip},
		{name: "anthropic", roundTrip: pairAnthropicToolRoundTrip},
		{name: "gemini", roundTrip: pairGeminiToolRoundTrip},
		{name: "openresponses", roundTrip: pairOpenResponsesToolRoundTrip},
	}
	for _, backend := range pairBackends {
		t.Run(backend.name, func(t *testing.T) {
			t.Parallel()
			for _, frontend := range frontends {
				t.Run(frontend.name, func(t *testing.T) {
					stack, capture := startPairStack(t, backend, pairTools)
					callID := frontend.roundTrip(t, stack)
					requests := capture.Requests()
					require.Len(t, requests, 2)
					if frontend.name == "gemini" {
						expectedID := pairToolID
						if backend.name == "responses" {
							expectedID = "fc_" + pairToolID
						}
						require.Equal(t, expectedID, callID)
					}
					initial := pairRequestBody(t, requests[0])
					fromMessages := frontend.name == "anthropic"
					if fromMessages && backend.name == "chat" {
						declaration := pairObject(t, pairOnlyObject(t, initial["tools"])["function"])
						require.Equal(t, false, declaration["strict"])
					}
					assertPairToolRequest(t, backend.name, initial, pairRequestBody(t, requests[1]), callID, fromMessages)
				})
			}
		})
	}
}

// https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/tools/function-calling#parallel_function_calling
func TestProtocolPairToolsGeminiCorrelation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		callNames []string
		callIDs   []string
		resultIDs []string
		resultTo  []int
	}{
		{
			name: "legacy_name_collides_with_explicit_id", callNames: []string{"lookup", "other"},
			callIDs: []string{"", "lookup"}, resultIDs: []string{"", "lookup"}, resultTo: []int{0, 1},
		},
		{
			name: "generated_id_skips_reserved_id", callNames: []string{"lookup", "other"},
			callIDs: []string{"", "gemini-call-1"}, resultIDs: []string{"", "gemini-call-1"}, resultTo: []int{0, 1},
		},
		{
			name: "same_name_parallel_without_ids", callNames: []string{"lookup", "lookup"},
			callIDs: []string{"", ""}, resultIDs: []string{"", ""}, resultTo: []int{0, 1},
		},
		{
			name: "stock_result_helper_omits_model_id", callNames: []string{"lookup"},
			callIDs: []string{"explicit-82"}, resultIDs: []string{""}, resultTo: []int{0},
		},
		{
			name: "explicit_ids_allow_reversed_results", callNames: []string{"lookup", "lookup"},
			callIDs: []string{"id-1", "id-2"}, resultIDs: []string{"id-2", "id-1"}, resultTo: []int{1, 0},
		},
		{
			name: "implicit_result_skips_later_explicit_match", callNames: []string{"lookup", "lookup"},
			callIDs: []string{"id-1", ""}, resultIDs: []string{"", "id-1"}, resultTo: []int{1, 0},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			stack, capture := startPairStack(t, pairBackend{name: "gemini", kind: "gemini"}, pairText)
			cli := newPairGemini(t, stack)
			calls := make([]*genai.Part, 0, len(c.callIDs))
			results := make([]*genai.Part, 0, len(c.resultIDs))
			for i, id := range c.callIDs {
				call := genai.NewPartFromFunctionCall(c.callNames[i], map[string]any{"position": i})
				call.FunctionCall.ID = id
				calls = append(calls, call)
			}
			for i, id := range c.resultIDs {
				callIndex := c.resultTo[i]
				result := genai.NewPartFromFunctionResponse(c.callNames[callIndex], map[string]any{"output": callIndex})
				result.FunctionResponse.ID = id
				results = append(results, result)
			}
			reply, err := cli.GenerateContent(t.Context(), pairModel, []*genai.Content{
				genai.NewContentFromText(pairToolPrompt, genai.RoleUser),
				genai.NewContentFromParts(calls, genai.RoleModel),
				genai.NewContentFromParts(results, genai.RoleUser),
			}, nil)
			require.NoError(t, err)
			require.Equal(t, pairAnswer, reply.Text())
			requests := capture.Requests()
			require.Len(t, requests, 1)
			items := pairObjects(t, pairRequestBody(t, requests[0])["contents"])
			require.NotEmpty(t, items)
			require.Equal(t, pairToolPrompt, pairContentText(t, items[0]["parts"]))
			// Gemini requires strict user/model alternation: the grouped calls
			// must travel in the single model content and the grouped results in
			// the single following user content, never as consecutive same-role
			// contents.
			require.Len(t, items, 3)
			require.Equal(t, "user", items[0]["role"])
			require.Equal(t, "model", items[1]["role"])
			require.Equal(t, "user", items[2]["role"])
			var sentCalls, sentResults []map[string]any
			for index, item := range items {
				for _, part := range pairObjects(t, item["parts"]) {
					if _, ok := part["functionCall"]; ok {
						require.Equal(t, 1, index, "functionCall parts must be grouped in the model content")
						sentCalls = append(sentCalls, part)
					}
					if _, ok := part["functionResponse"]; ok {
						require.Equal(t, 2, index, "functionResponse parts must be grouped in the user content after the calls")
						sentResults = append(sentResults, part)
					}
				}
			}
			require.Len(t, sentCalls, len(calls))
			require.Len(t, sentResults, len(results))
			ids := make([]string, 0, len(calls))
			for i, part := range sentCalls {
				call := pairObject(t, part["functionCall"])
				id := pairString(t, call["id"])
				require.NotEmpty(t, id)
				require.NotContains(t, ids, id)
				if c.callIDs[i] != "" {
					require.Equal(t, c.callIDs[i], id)
				}
				require.Equal(t, c.callNames[i], call["name"])
				require.Equal(t, map[string]any{"position": float64(i)}, call["args"])
				ids = append(ids, id)
			}
			for i, part := range sentResults {
				result := pairObject(t, part["functionResponse"])
				callIndex := c.resultTo[i]
				require.Equal(t, ids[callIndex], result["id"])
				require.Equal(t, c.callNames[callIndex], result["name"])
				require.Equal(t, map[string]any{"output": float64(callIndex)}, result["response"])
			}
		})
	}
}

func pairToolProperties() map[string]any {
	return map[string]any{"city": map[string]any{"type": "string"}}
}

func pairAnthropicToolProperties() map[string]any {
	properties := pairToolProperties()
	properties["allow_large"] = map[string]any{"type": "boolean"}
	return properties
}

func pairToolSchema() map[string]any {
	return map[string]any{"type": "object", "properties": pairToolProperties(), "required": []string{"city"}}
}

func pairChatToolRoundTrip(t *testing.T, stack dogfoodHarness) string {
	t.Helper()
	cli := newPairChat(stack)
	params := pairChatParams(pairOptions{})
	params.Messages = []openai.ChatCompletionMessageParamUnion{openai.UserMessage(pairToolPrompt)}
	params.StreamOptions = openai.ChatCompletionStreamOptionsParam{}
	params.Tools = []openai.ChatCompletionToolUnionParam{{OfFunction: &openai.ChatCompletionFunctionToolParam{
		Function: shared.FunctionDefinitionParam{
			Name: pairToolName, Parameters: pairToolSchema(),
		},
	}}}
	first, err := cli.CreateChatCompletion(t.Context(), params)
	require.NoError(t, err)
	require.Len(t, first.Choices, 1)
	require.Equal(t, "tool_calls", first.Choices[0].FinishReason)
	require.Len(t, first.Choices[0].Message.ToolCalls, 1)
	call := first.Choices[0].Message.ToolCalls[0].AsFunction()
	require.Equal(t, pairToolName, call.Function.Name)
	require.JSONEq(t, pairToolArgs, call.Function.Arguments)
	require.NotEmpty(t, call.ID)
	assistant := openai.ChatCompletionAssistantMessageParam{
		ToolCalls: []openai.ChatCompletionMessageToolCallUnionParam{{OfFunction: new(call.ToParam())}},
	}
	params.Messages = append(params.Messages, openai.ChatCompletionMessageParamUnion{OfAssistant: &assistant}, openai.ToolMessage(pairToolResult, call.ID))
	second, err := cli.CreateChatCompletion(t.Context(), params)
	require.NoError(t, err)
	require.Len(t, second.Choices, 1)
	require.Equal(t, pairAnswer, second.Choices[0].Message.Content)
	return call.ID
}

func pairResponsesToolRoundTrip(t *testing.T, stack dogfoodHarness) string {
	t.Helper()
	cli := newPairResponses(stack)
	params := pairResponsesParams(pairOptions{})
	params.Input.OfInputItemList = []responses.ResponseInputItemUnionParam{responses.ResponseInputItemParamOfMessage(pairToolPrompt, responses.EasyInputMessageRoleUser)}
	params.Tools = []responses.ToolUnionParam{{OfFunction: &responses.FunctionToolParam{
		Name: pairToolName, Parameters: pairToolSchema(),
	}}}
	first, err := cli.CreateResponse(t.Context(), params)
	require.NoError(t, err)
	require.Len(t, first.Output, 1)
	require.Equal(t, "function_call", first.Output[0].Type)
	call := first.Output[0].AsFunctionCall()
	require.Equal(t, pairToolName, call.Name)
	require.JSONEq(t, pairToolArgs, call.Arguments)
	require.NotEmpty(t, call.CallID)
	result := responses.ResponseInputItemParamOfFunctionCallOutput(pairToolResult)
	result.OfFunctionCallOutput.CallID = openai.String(call.CallID)
	params.Input.OfInputItemList = append(params.Input.OfInputItemList,
		responses.ResponseInputItemParamOfFunctionCall(call.Arguments, call.CallID, call.Name), result)
	second, err := cli.CreateResponse(t.Context(), params)
	require.NoError(t, err)
	require.Equal(t, pairAnswer, second.OutputText())
	return call.CallID
}

func pairAnthropicToolRoundTrip(t *testing.T, stack dogfoodHarness) string {
	t.Helper()
	cli := newPairAnthropic(stack)
	params := pairAnthropicParams(pairOptions{})
	params.Messages = []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(pairToolPrompt))}
	params.Tools = []anthropic.ToolUnionParam{{OfTool: &anthropic.ToolParam{
		Name: pairToolName, InputSchema: anthropic.ToolInputSchemaParam{Properties: pairAnthropicToolProperties(), Required: []string{"city"}},
	}}}
	first, err := cli.CreateMessage(t.Context(), params)
	require.NoError(t, err)
	require.Equal(t, anthropic.StopReasonToolUse, first.StopReason)
	require.Len(t, first.Content, 1)
	require.Equal(t, "tool_use", first.Content[0].Type)
	call := first.Content[0].AsToolUse()
	require.Equal(t, pairToolName, call.Name)
	require.JSONEq(t, pairToolArgs, string(call.Input))
	require.NotEmpty(t, call.ID)
	params.Messages = append(params.Messages,
		anthropic.NewAssistantMessage(anthropic.NewToolUseBlock(call.ID, json.RawMessage(call.Input), call.Name)),
		anthropic.NewUserMessage(anthropic.NewToolResultBlock(call.ID, pairToolResult, false)))
	second, err := cli.CreateMessage(t.Context(), params)
	require.NoError(t, err)
	require.Len(t, second.Content, 1)
	require.Equal(t, pairAnswer, second.Content[0].Text)
	return call.ID
}

func pairGeminiToolRoundTrip(t *testing.T, stack dogfoodHarness) string {
	t.Helper()
	cli := newPairGemini(t, stack)
	contents := []*genai.Content{genai.NewContentFromText(pairToolPrompt, genai.RoleUser)}
	cfg := &genai.GenerateContentConfig{Tools: []*genai.Tool{{
		FunctionDeclarations: []*genai.FunctionDeclaration{{
			Name: pairToolName, ParametersJsonSchema: pairToolSchema(),
		}},
	}}}
	first, err := cli.GenerateContent(t.Context(), pairModel, contents, cfg)
	require.NoError(t, err)
	require.Len(t, first.Candidates, 1)
	require.NotNil(t, first.Candidates[0].Content)
	calls := first.FunctionCalls()
	require.Len(t, calls, 1)
	call := calls[0]
	require.Equal(t, pairToolName, call.Name)
	require.NotEmpty(t, call.ID)
	require.Equal(t, map[string]any{"city": "Warsaw"}, call.Args)
	part := genai.NewPartFromFunctionResponse(call.Name, map[string]any{"output": "sunny"})
	part.FunctionResponse.ID = call.ID
	contents = append(contents, first.Candidates[0].Content, genai.NewContentFromParts([]*genai.Part{part}, genai.RoleUser))
	second, err := cli.GenerateContent(t.Context(), pairModel, contents, cfg)
	require.NoError(t, err)
	require.Equal(t, pairAnswer, second.Text())
	return call.ID
}

func assertPairToolRequest(t *testing.T, backend string, initial, followup map[string]any, callID string, fromMessages bool) {
	t.Helper()
	tools := pairObjects(t, initial["tools"])
	require.Len(t, tools, 1)
	switch backend {
	case "chat":
		declaration := pairObject(t, tools[0]["function"])
		require.Equal(t, pairToolName, declaration["name"])
		assertPairToolSchema(t, declaration["parameters"], fromMessages)
		items := pairObjects(t, followup["messages"])
		require.Len(t, items, 3)
		require.Equal(t, pairToolPrompt, pairContentText(t, items[0]["content"]))
		calls := pairObjects(t, items[1]["tool_calls"])
		require.Len(t, calls, 1)
		function := pairObject(t, calls[0]["function"])
		require.Equal(t, pairToolName, function["name"])
		require.JSONEq(t, pairToolArgs, pairString(t, function["arguments"]))
		require.Equal(t, "tool", items[2]["role"])
		require.Equal(t, callID, calls[0]["id"])
		require.Equal(t, calls[0]["id"], items[2]["tool_call_id"])
		require.JSONEq(t, pairToolResult, pairContentText(t, items[2]["content"]))
	case "responses":
		require.Equal(t, pairToolName, tools[0]["name"])
		assertPairToolSchema(t, tools[0]["parameters"], fromMessages)
		items := pairObjects(t, followup["input"])
		require.Len(t, items, 3)
		require.Equal(t, pairToolPrompt, pairContentText(t, items[0]["content"]))
		require.Equal(t, "function_call", items[1]["type"])
		require.Equal(t, pairToolName, items[1]["name"])
		require.JSONEq(t, pairToolArgs, pairString(t, items[1]["arguments"]))
		require.Equal(t, "function_call_output", items[2]["type"])
		require.Equal(t, callID, items[1]["call_id"])
		require.Equal(t, items[1]["call_id"], items[2]["call_id"])
		require.JSONEq(t, pairToolResult, pairContentText(t, items[2]["output"]))
	case "anthropic":
		require.Equal(t, pairToolName, tools[0]["name"])
		assertPairToolSchema(t, tools[0]["input_schema"], fromMessages)
		items := pairObjects(t, followup["messages"])
		require.Len(t, items, 3)
		require.Equal(t, pairToolPrompt, pairContentText(t, items[0]["content"]))
		call := pairOnlyObject(t, items[1]["content"])
		result := pairOnlyObject(t, items[2]["content"])
		require.Equal(t, "tool_use", call["type"])
		require.Equal(t, pairToolName, call["name"])
		require.Equal(t, map[string]any{"city": "Warsaw"}, call["input"])
		require.Equal(t, "tool_result", result["type"])
		require.Equal(t, callID, call["id"])
		require.Equal(t, call["id"], result["tool_use_id"])
		require.JSONEq(t, pairToolResult, pairContentText(t, result["content"]))
	case "openresponses":
		require.Equal(t, pairToolName, tools[0]["name"])
		assertPairToolSchema(t, tools[0]["parameters"], fromMessages)
		items := pairObjects(t, followup["input"])
		require.Len(t, items, 3)
		require.Equal(t, pairToolPrompt, pairContentText(t, items[0]["content"]))
		require.Equal(t, "function_call", items[1]["type"])
		require.Equal(t, pairToolName, items[1]["name"])
		require.JSONEq(t, pairToolArgs, pairString(t, items[1]["arguments"]))
		require.Equal(t, "function_call_output", items[2]["type"])
		require.Equal(t, callID, items[1]["call_id"])
		require.Equal(t, items[1]["call_id"], items[2]["call_id"])
		require.JSONEq(t, pairToolResult, pairString(t, items[2]["output"]))
	case "gemini":
		declaration := pairOnlyObject(t, tools[0]["functionDeclarations"])
		require.Equal(t, pairToolName, declaration["name"])
		assertPairToolSchema(t, declaration["parametersJsonSchema"], fromMessages)
		items := pairObjects(t, followup["contents"])
		require.Len(t, items, 3)
		require.Equal(t, pairToolPrompt, pairContentText(t, items[0]["parts"]))
		call := pairObject(t, pairOnlyObject(t, items[1]["parts"])["functionCall"])
		result := pairObject(t, pairOnlyObject(t, items[2]["parts"])["functionResponse"])
		require.Equal(t, pairToolName, call["name"])
		require.Equal(t, map[string]any{"city": "Warsaw"}, call["args"])
		require.Equal(t, pairToolName, result["name"])
		require.Equal(t, callID, call["id"])
		require.Equal(t, callID, result["id"])
		require.Equal(t, map[string]any{"output": "sunny"}, result["response"])
	}
}

func assertPairToolSchema(t *testing.T, value any, fromMessages bool) {
	t.Helper()
	schema := pairObject(t, value)
	require.Equal(t, "object", schema["type"])
	properties := pairToolProperties()
	if fromMessages {
		properties = pairAnthropicToolProperties()
	}
	require.Equal(t, properties, schema["properties"])
	require.Equal(t, []any{"city"}, schema["required"])
}

func pairOnlyObject(t *testing.T, value any) map[string]any {
	t.Helper()
	items := pairObjects(t, value)
	require.Len(t, items, 1)
	return items[0]
}

func pairString(t *testing.T, value any) string {
	t.Helper()
	text, ok := value.(string)
	require.True(t, ok, "wanted a JSON string, got %v", value)
	return text
}
