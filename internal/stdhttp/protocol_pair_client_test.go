package stdhttp_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	clientanthropic "github.com/aiproxer/aiproxer/internal/refclient/anthropicmessages"
	clientgemini "github.com/aiproxer/aiproxer/internal/refclient/gemini"
	clientchat "github.com/aiproxer/aiproxer/internal/refclient/openaichat"
	clientresponses "github.com/aiproxer/aiproxer/internal/refclient/openairesponses"
	clientopenresponses "github.com/aiproxer/aiproxer/internal/refclient/openresponses"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"
)

const pairClientKey = "sk-protocol-pair"

type pairOptions struct {
	history  bool
	sampling bool
	effort   bool
}

type pairFrontend struct {
	name          string
	stream        func(*testing.T, dogfoodHarness, pairOptions)
	upstreamError func(*testing.T, dogfoodHarness)
}

var pairFrontends = []pairFrontend{
	{name: "chat", stream: streamPairChat, upstreamError: failedPairChat},
	{name: "responses", stream: streamPairResponses, upstreamError: failedPairResponses},
	{name: "anthropic", stream: streamPairAnthropic, upstreamError: failedPairAnthropic},
	{name: "gemini", stream: streamPairGemini, upstreamError: failedPairGemini},
	{name: "openresponses", stream: streamPairOpenResponses, upstreamError: failedPairOpenResponses},
}

func newPairChat(stack dogfoodHarness) *clientchat.Client {
	return clientchat.New(clientchat.Config{
		BaseURL: stack.baseURL + "/v1", APIKey: pairClientKey,
		HTTPClient: stack.srv.Client(), DisableSDKRetries: true,
	})
}

func pairChatParams(opts pairOptions) openai.ChatCompletionNewParams {
	params := openai.ChatCompletionNewParams{
		Model:         pairModel,
		Messages:      []openai.ChatCompletionMessageParamUnion{openai.UserMessage(pairLastTurn)},
		StreamOptions: openai.ChatCompletionStreamOptionsParam{IncludeUsage: openai.Bool(true)},
	}
	if opts.history {
		params.Messages = []openai.ChatCompletionMessageParamUnion{
			openai.SystemMessage(pairInstruction), openai.UserMessage(pairFirstTurn),
			openai.AssistantMessage(pairPriorAnswer), openai.UserMessage(pairLastTurn),
		}
	}
	if opts.sampling {
		params.Temperature = openai.Float(pairTemperature)
		params.MaxCompletionTokens = openai.Int(pairMaxTokens)
	}
	if opts.effort {
		params.ReasoningEffort = shared.ReasoningEffortLow
	}
	return params
}

func streamPairChat(t *testing.T, stack dogfoodHarness, opts pairOptions) {
	t.Helper()
	stream := newPairChat(stack).CreateChatCompletionStream(t.Context(), pairChatParams(opts))
	defer func() { require.NoError(t, stream.Close()) }()
	var text strings.Builder
	var finish string
	var usage int64
	for stream.Next() {
		chunk := stream.Current()
		for _, choice := range chunk.Choices {
			text.WriteString(choice.Delta.Content)
			if choice.FinishReason != "" {
				finish = choice.FinishReason
			}
		}
		usage += chunk.Usage.TotalTokens
	}
	require.NoError(t, stream.Err())
	require.Equal(t, pairAnswer, text.String())
	require.Equal(t, "stop", finish)
	require.EqualValues(t, 10, usage)
}

func failedPairChat(t *testing.T, stack dogfoodHarness) {
	t.Helper()
	params := pairChatParams(pairOptions{})
	params.StreamOptions = openai.ChatCompletionStreamOptionsParam{}
	_, err := newPairChat(stack).CreateChatCompletion(t.Context(), params)
	requirePairOpenAIError(t, err)
}

func newPairResponses(stack dogfoodHarness) *clientresponses.Client {
	return clientresponses.New(clientresponses.Config{
		BaseURL: stack.baseURL + "/v1", APIKey: pairClientKey,
		HTTPClient: stack.srv.Client(), DisableSDKRetries: true,
	})
}

func pairResponsesParams(opts pairOptions) responses.ResponseNewParams {
	params := responses.ResponseNewParams{
		Model: shared.ResponsesModel(pairModel),
		Input: responses.ResponseNewParamsInputUnion{
			OfInputItemList: []responses.ResponseInputItemUnionParam{
				responses.ResponseInputItemParamOfMessage(pairLastTurn, responses.EasyInputMessageRoleUser),
			},
		},
	}
	if opts.history {
		params.Instructions = openai.String(pairInstruction)
		params.Input.OfInputItemList = []responses.ResponseInputItemUnionParam{
			responses.ResponseInputItemParamOfMessage(pairFirstTurn, responses.EasyInputMessageRoleUser),
			responses.ResponseInputItemParamOfMessage(pairPriorAnswer, responses.EasyInputMessageRoleAssistant),
			responses.ResponseInputItemParamOfMessage(pairLastTurn, responses.EasyInputMessageRoleUser),
		}
	}
	if opts.sampling {
		params.Temperature = openai.Float(pairTemperature)
		params.MaxOutputTokens = openai.Int(pairMaxTokens)
	}
	if opts.effort {
		params.Reasoning.Effort = shared.ReasoningEffortLow
	}
	return params
}

func streamPairResponses(t *testing.T, stack dogfoodHarness, opts pairOptions) {
	t.Helper()
	stream := newPairResponses(stack).CreateResponseStream(t.Context(), pairResponsesParams(opts))
	defer func() { require.NoError(t, stream.Close()) }()
	var text strings.Builder
	var completed *responses.Response
	for stream.Next() {
		event := stream.Current()
		switch event.Type {
		case "response.output_text.delta":
			text.WriteString(event.AsResponseOutputTextDelta().Delta)
		case "response.completed":
			completed = &event.Response
		}
	}
	require.NoError(t, stream.Err())
	require.Equal(t, pairAnswer, text.String())
	require.NotNil(t, completed, "missing response.completed")
	require.Equal(t, responses.ResponseStatusCompleted, completed.Status)
	require.Equal(t, pairAnswer, completed.OutputText())
	require.EqualValues(t, 10, completed.Usage.TotalTokens)
}

func failedPairResponses(t *testing.T, stack dogfoodHarness) {
	t.Helper()
	_, err := newPairResponses(stack).CreateResponse(t.Context(), pairResponsesParams(pairOptions{}))
	requirePairOpenAIError(t, err)
}

func requirePairOpenAIError(t *testing.T, err error) {
	t.Helper()
	var e *openai.Error
	require.ErrorAs(t, err, &e)
	require.Equal(t, 500, e.StatusCode)
	require.Equal(t, "api_error", e.Type)
	require.Equal(t, "internal error", e.Message)
	require.NotContains(t, err.Error(), pairPrivateError)
}

func newPairAnthropic(stack dogfoodHarness) *clientanthropic.Client {
	return clientanthropic.New(clientanthropic.Config{
		BaseURL: stack.baseURL, APIKey: pairClientKey,
		HTTPClient: stack.srv.Client(), DisableSDKRetries: true,
	})
}

func pairAnthropicParams(opts pairOptions) anthropic.MessageNewParams {
	params := anthropic.MessageNewParams{
		Model: pairModel, MaxTokens: pairMaxTokens,
		Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(pairLastTurn))},
	}
	if opts.history {
		params.System = []anthropic.TextBlockParam{{Text: pairInstruction}}
		params.Messages = []anthropic.MessageParam{
			anthropic.NewUserMessage(anthropic.NewTextBlock(pairFirstTurn)),
			anthropic.NewAssistantMessage(anthropic.NewTextBlock(pairPriorAnswer)),
			anthropic.NewUserMessage(anthropic.NewTextBlock(pairLastTurn)),
		}
	}
	if opts.sampling {
		params.Temperature = anthropic.Float(pairTemperature)
	}
	if opts.effort {
		params.OutputConfig.Effort = anthropic.OutputConfigEffortLow
	}
	return params
}

func streamPairAnthropic(t *testing.T, stack dogfoodHarness, opts pairOptions) {
	t.Helper()
	stream := newPairAnthropic(stack).CreateMessageStream(t.Context(), pairAnthropicParams(opts))
	defer func() { require.NoError(t, stream.Close()) }()
	var message anthropic.Message
	var stopped bool
	for stream.Next() {
		event := stream.Current()
		require.NoError(t, message.Accumulate(event))
		stopped = stopped || event.Type == "message_stop"
	}
	require.NoError(t, stream.Err())
	require.True(t, stopped, "missing message_stop")
	require.Len(t, message.Content, 1)
	require.Equal(t, pairAnswer, message.Content[0].Text)
	require.Equal(t, anthropic.StopReasonEndTurn, message.StopReason)
	require.EqualValues(t, 3, message.Usage.InputTokens)
	require.EqualValues(t, 7, message.Usage.OutputTokens)
}

func failedPairAnthropic(t *testing.T, stack dogfoodHarness) {
	t.Helper()
	_, err := newPairAnthropic(stack).CreateMessage(t.Context(), pairAnthropicParams(pairOptions{}))
	var e *anthropic.Error
	require.ErrorAs(t, err, &e)
	require.Equal(t, 500, e.StatusCode)
	require.JSONEq(t, `{"type":"error","error":{"type":"api_error","message":"internal error"}}`, e.RawJSON())
	require.NotContains(t, err.Error(), pairPrivateError)
}

func newPairGemini(t *testing.T, stack dogfoodHarness) *clientgemini.Client {
	t.Helper()
	client, err := clientgemini.New(t.Context(), clientgemini.Config{
		BaseURL: stack.baseURL + "/v1beta", APIKey: pairClientKey, HTTPClient: stack.srv.Client(),
	})
	require.NoError(t, err)
	return client
}

func pairGeminiParams(opts pairOptions) ([]*genai.Content, *genai.GenerateContentConfig) {
	contents := []*genai.Content{genai.NewContentFromText(pairLastTurn, genai.RoleUser)}
	config := &genai.GenerateContentConfig{}
	if opts.history {
		config.SystemInstruction = genai.NewContentFromText(pairInstruction, genai.RoleUser)
		contents = []*genai.Content{
			genai.NewContentFromText(pairFirstTurn, genai.RoleUser),
			genai.NewContentFromText(pairPriorAnswer, genai.RoleModel),
			genai.NewContentFromText(pairLastTurn, genai.RoleUser),
		}
	}
	if opts.sampling {
		config.Temperature = new(float32(pairTemperature))
		config.MaxOutputTokens = pairMaxTokens
	}
	return contents, config
}

func streamPairGemini(t *testing.T, stack dogfoodHarness, opts pairOptions) {
	t.Helper()
	client := newPairGemini(t, stack)
	contents, cfg := pairGeminiParams(opts)
	var text strings.Builder
	var finish genai.FinishReason
	var total int32
	for chunk, err := range client.GenerateContentStream(t.Context(), pairModel, contents, cfg) {
		require.NoError(t, err)
		require.NotNil(t, chunk)
		text.WriteString(chunk.Text())
		for _, candidate := range chunk.Candidates {
			if candidate.FinishReason != "" {
				finish = candidate.FinishReason
			}
		}
		if chunk.UsageMetadata != nil {
			total = chunk.UsageMetadata.TotalTokenCount
		}
	}
	require.Equal(t, pairAnswer, text.String())
	require.Equal(t, genai.FinishReasonStop, finish)
	require.EqualValues(t, 10, total)
}

func newPairOpenResponses(stack dogfoodHarness) *clientopenresponses.Client {
	return clientopenresponses.New(clientopenresponses.Config{
		BaseURL: stack.baseURL + "/openresponses/v1", APIKey: pairClientKey,
		HTTPClient: stack.srv.Client(),
	})
}

func pairOpenResponsesParams(opts pairOptions) clientopenresponses.CreateParams {
	items := []clientopenresponses.Item{
		clientopenresponses.NewMessageItem("user", "input_text", pairLastTurn),
	}
	// The pair stack carries no continuation scope, so the client opts out of
	// response storage (store:false); continuation itself is covered by the
	// openresponses frontend suites, not by the protocol-pair matrix.
	store := false
	params := clientopenresponses.CreateParams{
		Model:  pairModel,
		Input:  clientopenresponses.Input{Items: items},
		Stream: true,
		Store:  &store,
	}
	if opts.history {
		instructions := pairInstruction
		params.Instructions = &instructions
		params.Input.Items = []clientopenresponses.Item{
			clientopenresponses.NewMessageItem("user", "input_text", pairFirstTurn),
			clientopenresponses.NewMessageItem("assistant", "output_text", pairPriorAnswer),
			clientopenresponses.NewMessageItem("user", "input_text", pairLastTurn),
		}
	}
	if opts.sampling {
		params.Temperature = new(pairTemperature)
		params.MaxOutputTokens = new(pairMaxTokens)
	}
	return params
}

func streamPairOpenResponses(t *testing.T, stack dogfoodHarness, opts pairOptions) {
	t.Helper()
	var text strings.Builder
	completed := false
	final, err := newPairOpenResponses(stack).CreateStream(t.Context(), pairOpenResponsesParams(opts), func(event clientopenresponses.Event) error {
		switch event.Type {
		case "response.output_text.delta":
			text.WriteString(event.Delta)
		case "response.completed":
			completed = true
		}
		return nil
	})
	require.NoError(t, err)
	require.True(t, completed, "missing response.completed")
	require.NotNil(t, final)
	require.Equal(t, "completed", final.Status)
	require.Equal(t, pairAnswer, text.String())
	require.EqualValues(t, 10, final.Usage.TotalTokens)
}

func failedPairOpenResponses(t *testing.T, stack dogfoodHarness) {
	t.Helper()
	cli := newPairOpenResponses(stack)
	params := pairOpenResponsesParams(pairOptions{})
	params.Stream = false
	_, err := cli.Create(t.Context(), params)
	require.Error(t, err)
	require.Equal(t, 500, cli.LastStatusCode())
	require.Contains(t, err.Error(), "internal error")
	require.NotContains(t, err.Error(), pairPrivateError)
}

func pairOpenResponsesToolRoundTrip(t *testing.T, stack dogfoodHarness) string {
	t.Helper()
	cli := newPairOpenResponses(stack)
	schema, err := json.Marshal(pairToolSchema())
	require.NoError(t, err)
	params := pairOpenResponsesParams(pairOptions{})
	params.Input = clientopenresponses.Input{Items: []clientopenresponses.Item{
		clientopenresponses.NewMessageItem("user", "input_text", pairToolPrompt),
	}}
	params.Tools = []clientopenresponses.Tool{{
		Type: "function", Name: pairToolName, Parameters: schema,
	}}
	first, err := cli.Create(t.Context(), params)
	require.NoError(t, err)
	var call *clientopenresponses.Item
	for i := range first.Output {
		if first.Output[i].Type == "function_call" {
			call = &first.Output[i]
		}
	}
	require.NotNil(t, call, "missing function_call item in first response")
	require.Equal(t, pairToolName, call.Name)
	require.JSONEq(t, pairToolArgs, call.Arguments)
	require.NotEmpty(t, call.CallID)
	params.Input.Items = append(params.Input.Items,
		clientopenresponses.NewFunctionCallItem(call.ID, call.CallID, call.Name, call.Arguments),
		clientopenresponses.NewFunctionCallOutputItem(call.CallID, pairToolResult),
	)
	second, err := cli.Create(t.Context(), params)
	require.NoError(t, err)
	var text string
	for _, item := range second.Output {
		for _, part := range item.Content {
			text += part.Text
		}
	}
	require.Equal(t, pairAnswer, text)
	return call.CallID
}

func failedPairGemini(t *testing.T, stack dogfoodHarness) {
	t.Helper()
	contents, cfg := pairGeminiParams(pairOptions{})
	_, err := newPairGemini(t, stack).GenerateContent(t.Context(), pairModel, contents, cfg)
	e, ok := errors.AsType[genai.APIError](err)
	require.True(t, ok, "expected Gemini API error, got %v", err)
	require.Equal(t, 500, e.Code)
	require.Equal(t, "INTERNAL", e.Status)
	require.Equal(t, "internal error", e.Message)
	require.NotContains(t, err.Error(), pairPrivateError)
}
