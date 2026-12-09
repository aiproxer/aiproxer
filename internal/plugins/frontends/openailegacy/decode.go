package openailegacy

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/jsonpresence"
	"github.com/aiproxer/aiproxer/internal/jsonshape"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/identitywire"
	frontendlimits "github.com/aiproxer/aiproxer/internal/plugins/frontends/limits"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openaiwire"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/toolprovenance"
	"github.com/aiproxer/aiproxer/internal/plugins/openrouterwire"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/appmetadata"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Extension keys for round-trip metadata on the canonical call.
const (
	extModelJSONKey      = "openailegacy.model"
	extStreamOptsJSONKey = "openailegacy.stream_options"
)

// DecodeOptions configures decoding of a Chat Completions request.
type DecodeOptions struct {
	// RouteSelector is required (e.g. "stub:gpt-4o-mini"); usually from X-AIP-Route header.
	RouteSelector string
	Headers       http.Header
	// HTTPHeaders carries configured header aliases; zero value uses defaults.
	HTTPHeaders              aipsdk.HTTPHeaders
	AllowBodySessionMetadata bool
	// Native Batch uses this decoder to extract facts for an original provider body.
	singleChoiceOnly bool
	syntaxValidated  bool
	historySpan      jsonshape.Span
	historyItems     []jsonshape.Span
}

// DecodedChat is the result of decoding POST /v1/chat/completions JSON.
type DecodedChat struct {
	DirectiveSourceMappingComplete bool
	Call                           *aipapi.Call
	Stream                         bool
	Model                          string
}

type wireCreate struct {
	Stream              bool                   `json:"stream"`
	Messages            []jsoncodec.RawMessage `json:"messages"`
	Tools               jsoncodec.RawMessage   `json:"tools"`
	ToolChoice          jsoncodec.RawMessage   `json:"tool_choice"`
	Logprobs            *bool                  `json:"logprobs"`
	TopLogprobs         *int64                 `json:"top_logprobs"`
	Temperature         *float64               `json:"temperature"`
	TopP                *float64               `json:"top_p"`
	MaxTokens           *int                   `json:"max_tokens"`
	MaxCompletionTokens *int                   `json:"max_completion_tokens"`
	ParallelToolCalls   *bool                  `json:"parallel_tool_calls"`
	ReasoningEffort     string                 `json:"reasoning_effort"`
	Verbosity           string                 `json:"verbosity"`
	StreamOptions       jsoncodec.RawMessage   `json:"stream_options"`
	Metadata            map[string]string      `json:"metadata,omitempty"`
	PromptCacheKey      string                 `json:"prompt_cache_key"`
}

var legacyKnownBodyKeys = map[string]bool{
	"model": true, "stream": true, "messages": true, "tools": true,
	"tool_choice": true, "temperature": true, "top_p": true, "max_tokens": true,
	"parallel_tool_calls": true, "stream_options": true, "metadata": true,
	"max_completion_tokens": true, "n": true, "stop": true, "presence_penalty": true,
	"frequency_penalty": true, "logit_bias": true, "logprobs": true, "top_logprobs": true,
	"seed": true, "suffix": true, "reasoning_effort": true, "verbosity": true,
	"prompt_cache_key": true,
}

var (
	errConflictingOutputCaps = errors.New("max_tokens and max_completion_tokens cannot both be set")
	errMultipleChoices       = errors.New("n > 1 is unsupported, so set n to 1 or omit it")
	errInvalidChoiceCount    = errors.New("invalid value for n, which must be 1, null, or omitted")
	errEmptyAssistantMessage = errors.New("empty assistant message")
	errEmptyChatContent      = errors.New("message content string is empty")
	// errSkipMalformedHistory marks replayed garbage that clients sometimes
	// persist (empty-name tool_calls / empty tool_call_id results). Drop these
	// instead of failing the whole request so agent harness sessions continue.
	errSkipMalformedHistory = errors.New("skip malformed history fragment")
)

// DecodeChatRequest maps a Chat Completions JSON body into a canonical call.
func DecodeChatRequest(body []byte, opts DecodeOptions) (*DecodedChat, error) {
	decoded, _, err := decodeChatRequest(body, opts, nil, func() bool { return toolprovenance.ValidCarrier(body) })
	return decoded, err
}

// A nil prefix leaves source coverage disabled for ordinary cold callers.
func decodeChatRequest(body []byte, opts DecodeOptions, prefix *prefixreuse.VerifiedPrefix, validCarrier func() bool) (*DecodedChat, []prefixreuse.DecodedItem, error) {
	sel := strings.TrimSpace(opts.RouteSelector)
	if sel == "" {
		return nil, nil, errors.New("openailegacy: route selector is required: send a model with a route prefix (for example \"backend:model\")")
	}
	envelope, captured := capturedChatEnvelope(body, opts, prefix)
	unmarshal := jsoncodec.Unmarshal
	if opts.syntaxValidated && !captured {
		unmarshal = jsoncodec.UnmarshalValidated
	}
	var w wireCreate
	err := unmarshal(envelope, &w)
	if captured && err != nil {
		// Typed errors retain their original field order and absolute offsets.
		envelope, captured, w = body, false, wireCreate{}
		err = jsoncodec.Unmarshal(body, &w)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("openailegacy: invalid json: %w", err)
	}
	var rawBody map[string]jsoncodec.RawMessage
	rawBodyErr := jsoncodec.UnmarshalValidated(envelope, &rawBody)
	if captured {
		w.Messages = make([]jsoncodec.RawMessage, len(opts.historyItems))
		for i := len(prefix.Items); i < len(w.Messages); i++ {
			span := opts.historyItems[i]
			w.Messages[i] = body[span.Offset : span.Offset+span.Length]
		}
	}
	if rawN := rawBody["n"]; opts.singleChoiceOnly && jsonpresence.IsPresentNonNullJSON(rawN) {
		var count int64
		if err := jsoncodec.UnmarshalValidated(rawN, &count); err != nil || count < 1 {
			return nil, nil, errInvalidChoiceCount
		}
		if count > 1 {
			return nil, nil, errMultipleChoices
		}
	}
	maxOutputTokens := w.MaxTokens
	if w.MaxCompletionTokens != nil {
		if maxOutputTokens != nil {
			return nil, nil, errConflictingOutputCaps
		}
		maxOutputTokens = w.MaxCompletionTokens
	}
	stop, scalarStop, err := decodeStop(rawBody["stop"])
	if err != nil {
		return nil, nil, err
	}
	var control chatRequestControls
	if err := control.decode(rawBody); err != nil {
		return nil, nil, err
	}
	model, err := routeselect.ModelFromFields(rawBody)
	if err != nil {
		return nil, nil, fmt.Errorf("openailegacy: invalid json: %w", err)
	}
	if model == "" {
		return nil, nil, errors.New("openailegacy: model is required")
	}
	if len(w.Messages) == 0 {
		return nil, nil, errors.New("openailegacy: messages is required")
	}
	if err := frontendlimits.Count("messages", len(w.Messages), frontendlimits.MaxMessages); err != nil {
		return nil, nil, fmt.Errorf("openailegacy: %w", err)
	}
	if err := frontendlimits.Count("metadata", len(w.Metadata), frontendlimits.MaxMetadata); err != nil {
		return nil, nil, fmt.Errorf("openailegacy: %w", err)
	}

	msgs, items, err := parseMessages(w.Messages, prefix)
	if err != nil {
		return nil, nil, fmt.Errorf("openailegacy: messages: %w", err)
	}
	tools, err := parseTools(w.Tools)
	if err != nil {
		return nil, nil, fmt.Errorf("openailegacy: tools: %w", err)
	}
	if len(tools) > 0 && !validCarrier() {
		toolprovenance.InvalidateCarrier(tools)
	}
	toolChoice, err := parseToolChoice(w.ToolChoice)
	if err != nil {
		return nil, nil, fmt.Errorf("openailegacy: tool_choice: %w", err)
	}
	verbosity, err := aipapi.ParseVerbosityLevel(w.Verbosity)
	if err != nil {
		return nil, nil, fmt.Errorf("openailegacy: %w", err)
	}

	modelRaw, err := jsoncodec.Marshal(model)
	if err != nil {
		return nil, nil, fmt.Errorf("openailegacy: marshal model extension: %w", err)
	}
	ext := map[string]jsoncodec.RawMessage{extModelJSONKey: modelRaw}
	if scalarStop {
		ext[openaicontrols.ChatScalarStop] = jsoncodec.RawMessage("true")
	}
	if b, err := jsoncodec.Marshal(openrouterwire.FlavorChat); err == nil {
		ext[openrouterwire.ExtUpstreamFlavor] = b
	}
	if jsonpresence.IsPresentNonNullJSON(w.StreamOptions) {
		ext[extStreamOptsJSONKey] = w.StreamOptions
	}

	if rawBodyErr == nil {
		openrouterwire.CaptureBodyFields(rawBody, ext)
		openaicontrols.CaptureLogprobs(rawBody, ext, true)
		openrouterwire.CaptureExtraBodyFields(rawBody, ext, legacyKnownBodyKeys)
	}
	if opts.Headers != nil {
		openrouterwire.CaptureHeaders(opts.Headers, ext)
	}

	call := &aipapi.Call{
		Route:          aipapi.RouteIntent{Selector: sel},
		Messages:       msgs,
		Tools:          tools,
		ToolChoice:     toolChoice,
		Extensions:     ext,
		PromptCacheKey: strings.TrimSpace(w.PromptCacheKey),
		Invocation: aipapi.Invocation{
			Operation:    aipapi.OperationOpenAIChatCompletions,
			DeliveryMode: aipapi.DeliveryModeFromClientStream(w.Stream),
		},
		Options: aipapi.GenerationOptions{
			Temperature:       w.Temperature,
			TopP:              w.TopP,
			StopSequences:     stop,
			Seed:              control.seed,
			PresencePenalty:   control.presencePenalty,
			FrequencyPenalty:  control.frequencyPenalty,
			LogitBias:         control.logitBias,
			Suffix:            control.suffix,
			MaxOutputTokens:   maxOutputTokens,
			ParallelToolCalls: w.ParallelToolCalls,
			ReasoningEffort:   strings.TrimSpace(w.ReasoningEffort),
			Verbosity:         verbosity,
		},
	}
	appmetadata.Capture(ext, appmetadata.ChatCompletions, w.Metadata)
	if err := sessionwire.ApplyRequestSession(&call.Session, opts.Headers, opts.HTTPHeaders, w.Metadata, opts.AllowBodySessionMetadata); err != nil {
		return nil, nil, fmt.Errorf("openailegacy: %w", err)
	}
	if opts.Headers != nil {
		identitywire.CaptureClientUserAgent(&call.Invocation, opts.Headers)
	}
	if err := sessionwire.ApplyWorkspaceHint(call, opts.Headers, opts.HTTPHeaders); err != nil {
		return nil, nil, fmt.Errorf("openailegacy: %w", err)
	}
	return &DecodedChat{DirectiveSourceMappingComplete: len(msgs) == len(w.Messages), Call: call, Stream: w.Stream, Model: model}, items, nil
}

func parseMessages(raw []jsoncodec.RawMessage, prefix *prefixreuse.VerifiedPrefix) ([]aipapi.Message, []prefixreuse.DecodedItem, error) {
	out := make([]aipapi.Message, 0, len(raw))
	var items []prefixreuse.DecodedItem
	start := 0
	if prefix != nil {
		items = make([]prefixreuse.DecodedItem, len(raw))
		if prefix.Present && prefix.SourceCount == len(raw) && len(prefix.Items) > 0 && len(prefix.Items) <= len(raw) {
			start = len(prefix.Items)
			copy(items, prefix.Items)
			for _, item := range prefix.Items {
				if item.Outcome == prefixreuse.DecodedMessage {
					out = append(out, item.Message)
				}
			}
		}
	}
	for i := start; i < len(raw); i++ {
		m, err := parseMessage(raw[i])
		item := prefixreuse.DecodedItem{SourceIndex: i, Outcome: prefixreuse.DecodedMessage}
		switch {
		case err == nil:
			item.Message = m
			out = append(out, m)
		case errors.Is(err, errEmptyAssistantMessage):
			item.Outcome = prefixreuse.OmittedEmptyAssistant
		case errors.Is(err, errSkipMalformedHistory):
			item.Outcome = prefixreuse.OmittedMalformedHistory
		default:
			return nil, nil, fmt.Errorf("openailegacy: messages[%d]: %w", i, err)
		}
		if items != nil {
			items[i] = item
		}
	}
	return out, items, nil
}

func parseMessage(raw jsoncodec.RawMessage) (aipapi.Message, error) {
	var probe struct {
		Role             string               `json:"role"`
		Name             jsoncodec.RawMessage `json:"name"`
		Content          jsoncodec.RawMessage `json:"content"`
		Refusal          jsoncodec.RawMessage `json:"refusal"`
		ToolCallID       string               `json:"tool_call_id"`
		ToolCalls        jsoncodec.RawMessage `json:"tool_calls"`
		FunctionCall     jsoncodec.RawMessage `json:"function_call"`
		ReasoningContent *string              `json:"reasoning_content"`
		Reasoning        *string              `json:"reasoning"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &probe); err != nil {
		return aipapi.Message{}, fmt.Errorf("openailegacy: message json: %w", err)
	}
	role, err := mapRole(probe.Role)
	if err != nil {
		return aipapi.Message{}, fmt.Errorf("openailegacy: role: %w", err)
	}

	name, err := decodeParticipantName(raw, probe.Name)
	if err != nil {
		return aipapi.Message{}, err
	}
	if name != nil && strings.EqualFold(strings.TrimSpace(probe.Role), "developer") {
		role = aipapi.RoleDeveloper
	}
	if role != aipapi.RoleAssistant && jsonpresence.IsPresentNonNullJSON(probe.Refusal) {
		return aipapi.Message{}, frontendpipe.DecodeFieldError("refusal is only supported on assistant messages")
	}
	switch role {
	case aipapi.RoleTool:
		if strings.TrimSpace(probe.ToolCallID) == "" {
			// Orphan tool result for a dropped unnamed tool_call (e.g. pi
			// "Tool  not found" stub). Skip rather than fail the request.
			return aipapi.Message{}, errSkipMalformedHistory
		}
		content, err := parseToolMessageContent(probe.Content)
		if err != nil {
			return aipapi.Message{}, fmt.Errorf("openailegacy: tool message content: %w", err)
		}
		rawJSON, err := jsoncodec.Marshal(content)
		if err != nil {
			return aipapi.Message{}, fmt.Errorf("openailegacy: tool message marshal: %w", err)
		}
		return aipapi.Message{
			Role: aipapi.RoleTool,
			Name: name,
			Parts: []aipapi.Part{{
				Kind:       aipapi.PartToolResult,
				ToolCallID: strings.TrimSpace(probe.ToolCallID),
				Content:    rawJSON,
			}},
		}, nil
	case aipapi.RoleAssistant:
		refusal, err := topLevelAssistantRefusal(probe.Refusal, probe.Content)
		if err != nil {
			return aipapi.Message{}, err
		}
		parts, err := parseAssistantParts(probe.Content, probe.ToolCalls, probe.FunctionCall, probe.ReasoningContent, probe.Reasoning, refusal)
		if err != nil {
			return aipapi.Message{}, fmt.Errorf("openailegacy: assistant message: %w", err)
		}
		return aipapi.Message{Role: aipapi.RoleAssistant, Name: name, Parts: parts}, nil
	}

	parts, err := parseChatContent(probe.Content)
	if err != nil {
		return aipapi.Message{}, fmt.Errorf("openailegacy: message content: %w", err)
	}
	if hasRefusal(parts) {
		return aipapi.Message{}, frontendpipe.DecodeFieldError("content.refusal is only supported on assistant messages")
	}
	return aipapi.Message{Role: role, Name: name, Parts: parts}, nil
}

func parseAssistantParts(content, toolCalls, functionCall jsoncodec.RawMessage, reasoningContent, reasoningAlias *string, topRefusal *aipapi.Part) ([]aipapi.Part, error) {
	contentParts := []aipapi.Part{}
	toolCallParts := []jsoncodec.RawMessage{}
	functionCallPart := jsoncodec.RawMessage(nil)

	if jsonpresence.IsPresentNonNullJSON(content) {
		cp, err := parseAssistantContent(content, topRefusal)
		switch {
		case err == nil:
			contentParts = cp
		case errors.Is(err, errEmptyChatContent):
			// treat empty content as absent for tool-call-only turns.
		default:
			return nil, fmt.Errorf("openailegacy: assistant content: %w", err)
		}
	}
	if jsonpresence.IsPresentNonNullJSON(toolCalls) {
		if err := frontendlimits.Bytes("tool_calls", len(toolCalls), frontendlimits.MaxRawJSONPayload); err != nil {
			return nil, err
		}
		var rawCalls []jsoncodec.RawMessage
		if err := jsoncodec.UnmarshalValidated(toolCalls, &rawCalls); err != nil {
			return nil, fmt.Errorf("openailegacy: tool_calls: %w", err)
		}
		toolCallParts = rawCalls
	}
	if jsonpresence.IsPresentNonNullJSON(functionCall) {
		if err := frontendlimits.Bytes("function_call", len(functionCall), frontendlimits.MaxRawJSONPayload); err != nil {
			return nil, err
		}
		if !jsoncodec.Valid(functionCall) {
			return nil, errors.New("openailegacy: invalid function_call")
		}
		functionCallPart = append(jsoncodec.RawMessage(nil), functionCall...)
	}

	reasoningText, _ := chatAssistantReasoningText(reasoningContent, reasoningAlias)

	capHint := len(contentParts) + len(toolCallParts)
	if len(functionCallPart) > 0 {
		capHint++
	}
	if reasoningText != "" {
		capHint++
	}
	parts := make([]aipapi.Part, 0, capHint)
	if reasoningText != "" {
		if err := frontendlimits.StringBytes("reasoning", reasoningText, aipapi.MaxReasoningTextBytes); err != nil {
			return nil, err
		}
		parts = append(parts, aipapi.Part{
			Kind: aipapi.PartReasoning,
			Reasoning: &aipapi.ReasoningPart{
				Dialect: aipapi.ReasoningDialectOpenAIChatTextV1,
				Text:    reasoningText,
			},
		})
	}
	parts = append(parts, contentParts...)
	if topRefusal != nil {
		parts = append(parts, *topRefusal)
	}
	for _, rc := range toolCallParts {
		if !jsoncodec.Valid(rc) {
			return nil, errors.New("openailegacy: invalid tool_calls entry")
		}
		part, err := assistantToolCallPart(rc)
		if err != nil {
			if errors.Is(err, errSkipMalformedHistory) {
				continue
			}
			return nil, err
		}
		parts = append(parts, part)
	}
	if len(functionCallPart) > 0 {
		parts = append(parts, legacyFunctionCallPart(functionCallPart))
	}
	if len(parts) == 0 {
		return nil, errEmptyAssistantMessage
	}
	return parts, nil
}

func chatAssistantReasoningText(reasoningContent, reasoningAlias *string) (text string, officialPresent bool) {
	if reasoningContent != nil {
		return *reasoningContent, true
	}
	if reasoningAlias != nil {
		return *reasoningAlias, false
	}
	return "", false
}

// legacyFunctionCallPart keeps a deprecated function_call object as the part
// content and names the call with its function name, so name-keyed consumers
// (history rails, terminal evidence) see it. The legacy field has no wire id,
// so ToolCallID stays empty. The name is advisory: a function_call that is not
// an object keeps its exact bytes with an empty name.
func legacyFunctionCallPart(raw jsoncodec.RawMessage) aipapi.Part {
	var wire struct {
		Name string `json:"name"`
	}
	_ = jsoncodec.UnmarshalValidated(raw, &wire)
	return aipapi.Part{
		Kind:     aipapi.PartJSON,
		ToolName: strings.TrimSpace(wire.Name),
		Content:  raw,
	}
}

// assistantToolCallPart normalizes a wire tool_calls entry into PartJSON matching
// stream-observer shape: ToolCallID/ToolName set and Content holding arguments JSON.
func assistantToolCallPart(rc jsoncodec.RawMessage) (aipapi.Part, error) {
	var wire struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string               `json:"name"`
			Arguments jsoncodec.RawMessage `json:"arguments"`
		} `json:"function"`
	}
	if err := jsoncodec.UnmarshalValidated(rc, &wire); err != nil {
		return aipapi.Part{}, fmt.Errorf("openailegacy: tool_calls entry: %w", err)
	}
	id := strings.TrimSpace(wire.ID)
	name := strings.TrimSpace(wire.Function.Name)
	if id == "" || name == "" {
		return aipapi.Part{}, errSkipMalformedHistory
	}
	args := jsoncodec.RawMessage(`{}`)
	if jsonpresence.IsPresentNonNullJSON(wire.Function.Arguments) {
		switch wire.Function.Arguments[0] {
		case '"':
			var s string
			if err := jsoncodec.UnmarshalValidated(wire.Function.Arguments, &s); err != nil {
				return aipapi.Part{}, fmt.Errorf("openailegacy: tool_calls.arguments: %w", err)
			}
			if strings.TrimSpace(s) == "" {
				args = jsoncodec.RawMessage(`{}`)
			} else if jsoncodec.Valid([]byte(s)) {
				args = jsoncodec.RawMessage(s)
			} else {
				b, err := jsoncodec.Marshal(s)
				if err != nil {
					return aipapi.Part{}, err
				}
				args = b
			}
		default:
			if !jsoncodec.Valid(wire.Function.Arguments) {
				return aipapi.Part{}, errors.New("openailegacy: tool_calls.arguments invalid json")
			}
			args = append(jsoncodec.RawMessage(nil), wire.Function.Arguments...)
		}
	}
	return aipapi.Part{
		Kind:       aipapi.PartJSON,
		ToolCallID: id,
		ToolName:   name,
		Content:    args,
	}, nil
}

func parseToolMessageContent(raw jsoncodec.RawMessage) (any, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return nil, errors.New("tool message content is required")
	}
	if raw[0] == '"' {
		var s string
		if err := jsoncodec.UnmarshalValidated(raw, &s); err != nil {
			return nil, fmt.Errorf("openailegacy: tool message content string: %w", err)
		}
		if strings.TrimSpace(s) == "" {
			return nil, errors.New("tool message content is required")
		}
		return s, nil
	}
	var v any
	if err := frontendlimits.Bytes("tool message content", len(raw), frontendlimits.MaxRawJSONPayload); err != nil {
		return nil, err
	}
	if err := jsoncodec.UnmarshalValidated(raw, &v); err != nil {
		return nil, fmt.Errorf("openailegacy: tool message content json: %w", err)
	}
	return v, nil
}

func mapRole(r string) (aipapi.Role, error) {
	switch strings.TrimSpace(strings.ToLower(r)) {
	case "user":
		return aipapi.RoleUser, nil
	case "assistant":
		return aipapi.RoleAssistant, nil
	case "system":
		return aipapi.RoleSystem, nil
	case "developer":
		return aipapi.RoleSystem, nil
	case "tool":
		return aipapi.RoleTool, nil
	case "function":
		return "", frontendpipe.DecodeFieldError(`message role "function" is not supported; use role "tool"`)
	case "":
		return "", errors.New("message role is required")
	default:
		return "", fmt.Errorf("openailegacy: unsupported role %q", r)
	}
}

func parseChatContent(raw jsoncodec.RawMessage) ([]aipapi.Part, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return nil, errors.New("message content is required")
	}
	if raw[0] == '"' {
		var s string
		if err := jsoncodec.UnmarshalValidated(raw, &s); err != nil {
			return nil, fmt.Errorf("openailegacy: message content string: %w", err)
		}
		if strings.TrimSpace(s) == "" {
			return nil, errEmptyChatContent
		}
		return []aipapi.Part{aipapi.TextPart(s)}, nil
	}
	if raw[0] != '[' {
		return nil, errors.New("message content must be a string or array")
	}
	return parseChatContentArray(raw, false)
}

func parseChatContentArray(raw jsoncodec.RawMessage, preserveWhitespace bool) ([]aipapi.Part, error) {
	var blocks []map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(raw, &blocks); err != nil {
		return nil, fmt.Errorf("openailegacy: message content array: %w", err)
	}
	if err := frontendlimits.Count("content", len(blocks), frontendlimits.MaxParts); err != nil {
		return nil, err
	}
	parts := make([]aipapi.Part, 0, len(blocks))
	for i, blk := range blocks {
		p, err := parseChatContentBlock(blk, preserveWhitespace)
		if err != nil {
			return nil, fmt.Errorf("content[%d]: %w", i, err)
		}
		parts = append(parts, p)
	}
	return parts, nil
}

func parseChatContentBlock(blk map[string]jsoncodec.RawMessage, preserveWhitespace bool) (aipapi.Part, error) {
	tRaw, ok := blk["type"]
	if !ok {
		return aipapi.Part{}, frontendpipe.DecodeFieldError("content.type is required")
	}
	var typ string
	if err := jsoncodec.UnmarshalValidated(tRaw, &typ); err != nil {
		return aipapi.Part{}, fmt.Errorf("openailegacy: content block type: %w", err)
	}
	switch strings.TrimSpace(typ) {
	case "text":
		var s struct {
			Text string `json:"text"`
		}
		raw, err := openaiwire.MarshalBlock(blk)
		if err != nil {
			return aipapi.Part{}, fmt.Errorf("openailegacy: text block wire: %w", err)
		}
		if err := jsoncodec.UnmarshalValidated(raw, &s); err != nil {
			return aipapi.Part{}, fmt.Errorf("openailegacy: text block json: %w", err)
		}
		if s.Text == "" || (!preserveWhitespace && strings.TrimSpace(s.Text) == "") {
			return aipapi.Part{}, errors.New("text part requires text")
		}
		return aipapi.TextPart(s.Text), nil
	case "refusal":
		return refusalPart(blk["refusal"], "content.refusal")
	case "image_url":
		var s struct {
			ImageURL struct {
				URL string `json:"url"`
			} `json:"image_url"`
		}
		raw, err := openaiwire.MarshalBlock(blk)
		if err != nil {
			return aipapi.Part{}, fmt.Errorf("openailegacy: image_url block wire: %w", err)
		}
		if err := jsoncodec.UnmarshalValidated(raw, &s); err != nil {
			return aipapi.Part{}, fmt.Errorf("openailegacy: image_url block json: %w", err)
		}
		u := strings.TrimSpace(s.ImageURL.URL)
		if u == "" {
			return aipapi.Part{}, frontendpipe.DecodeFieldError("image_url.url is required")
		}
		return openaiwire.ImagePartFromURL(u)
	case "file":
		var s struct {
			File struct {
				FileID   string `json:"file_id"`
				FileData string `json:"file_data"`
				Filename string `json:"filename"`
			} `json:"file"`
		}
		raw, err := openaiwire.MarshalBlock(blk)
		if err != nil {
			return aipapi.Part{}, fmt.Errorf("openailegacy: file block wire: %w", err)
		}
		if err := jsoncodec.UnmarshalValidated(raw, &s); err != nil {
			return aipapi.Part{}, fmt.Errorf("openailegacy: file block json: %w", err)
		}
		fd := strings.TrimSpace(s.File.FileData)
		if fd == "" {
			if s.File.FileID != "" {
				return aipapi.Part{}, frontendpipe.DecodeFieldError("file.file_id is not supported; provide file.file_data")
			}
			return aipapi.Part{}, frontendpipe.DecodeFieldError("file.file_data is required")
		}
		if err := frontendlimits.StringBytes("file.file_data", fd, frontendlimits.MaxBase64Data); err != nil {
			return aipapi.Part{}, err
		}
		return openaiwire.FilePartFromBase64(s.File.Filename, fd), nil
	case "input_audio":
		return aipapi.Part{}, frontendpipe.DecodeFieldError(fmt.Sprintf("unsupported content block type %q", strings.TrimSpace(typ)))
	default:
		return aipapi.Part{}, frontendpipe.DecodeFieldError("unsupported content block type")
	}
}

func parseTools(raw jsoncodec.RawMessage) ([]aipapi.ToolDef, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return []aipapi.ToolDef{}, nil
	}
	var items []jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(raw, &items); err != nil {
		return nil, fmt.Errorf("openailegacy: tools: %w", err)
	}
	if err := frontendlimits.Count("tools", len(items), frontendlimits.MaxTools); err != nil {
		return nil, err
	}
	out := make([]aipapi.ToolDef, 0, len(items))
	for i, it := range items {
		original := toolprovenance.Capture(it)
		var probe struct {
			Type string `json:"type"`
		}
		if err := jsoncodec.UnmarshalValidated(it, &probe); err != nil {
			return nil, fmt.Errorf("openailegacy: tools[%d]: %w", i, err)
		}
		if probe.Type != "" && probe.Type != "function" {
			return nil, fmt.Errorf("openailegacy: tools[%d]: unsupported type %q", i, probe.Type)
		}
		var w struct {
			Function struct {
				Name        string               `json:"name"`
				Description string               `json:"description"`
				Parameters  jsoncodec.RawMessage `json:"parameters"`
			} `json:"function"`
		}
		if err := jsoncodec.UnmarshalValidated(it, &w); err != nil {
			return nil, fmt.Errorf("openailegacy: tools[%d]: %w", i, err)
		}
		if strings.TrimSpace(w.Function.Name) == "" {
			return nil, fmt.Errorf("openailegacy: tools[%d]: function name is required", i)
		}
		params := w.Function.Parameters
		if len(params) == 0 {
			params = jsoncodec.RawMessage(`{}`)
		}
		if err := frontendlimits.Bytes("function parameters", len(params), frontendlimits.MaxToolSchema); err != nil {
			return nil, fmt.Errorf("openailegacy: tools[%d]: %w", i, err)
		}
		out = append(out, aipapi.ToolDef{
			Name:                w.Function.Name,
			Description:         w.Function.Description,
			Parameters:          params,
			OriginalDeclaration: original.Function(true, false, "parameters"),
		})
	}
	return out, nil
}

func parseToolChoice(raw jsoncodec.RawMessage) (aipapi.ToolChoice, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return aipapi.ToolChoice{Mode: aipapi.ToolChoiceAuto}, nil
	}
	if raw[0] == '"' {
		var s string
		if err := jsoncodec.UnmarshalValidated(raw, &s); err != nil {
			return aipapi.ToolChoice{}, fmt.Errorf("openailegacy: tool_choice string json: %w", err)
		}
		switch strings.TrimSpace(strings.ToLower(s)) {
		case "auto", "":
			return aipapi.ToolChoice{Mode: aipapi.ToolChoiceAuto}, nil
		case "none":
			return aipapi.ToolChoice{Mode: aipapi.ToolChoiceNone}, nil
		case "required":
			// OpenAI: model must call one or more tools. Canonical ToolChoiceRequired
			// always carries a specific tool name; use ToolChoiceAny for "any declared tool".
			return aipapi.ToolChoice{Mode: aipapi.ToolChoiceAny}, nil
		default:
			return aipapi.ToolChoice{}, fmt.Errorf("openailegacy: unsupported tool_choice string %q", s)
		}
	}
	var obj struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &obj); err != nil {
		return aipapi.ToolChoice{}, fmt.Errorf("openailegacy: tool_choice: %w", err)
	}
	switch strings.TrimSpace(obj.Type) {
	case "function":
		name := strings.TrimSpace(obj.Function.Name)
		if name == "" {
			return aipapi.ToolChoice{}, errors.New("openailegacy: tool_choice function name is required")
		}
		return aipapi.ToolChoice{Mode: aipapi.ToolChoiceRequired, Name: name}, nil
	default:
		return aipapi.ToolChoice{}, fmt.Errorf("openailegacy: unsupported tool_choice type %q", obj.Type)
	}
}

// ModelFromCall returns the wire model string stored during decode.
func ModelFromCall(c *aipapi.Call) string {
	return openaiwire.ModelFromExtensions(c, extModelJSONKey)
}
