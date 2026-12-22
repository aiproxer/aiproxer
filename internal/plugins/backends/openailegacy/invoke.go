package openailegacy

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/jsonpresence"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicaps"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/mediaurl"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/streamjson"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/appmetadata"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/chatreasoning"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/shared"
)

// Extension key for wire model stored by the legacy OpenAI Chat frontend decoder.
const (
	extModelJSONKey      = "openailegacy.model"
	extStreamOptsJSONKey = "openailegacy.stream_options"
)

func resolveModel(cand routing.AttemptCandidate, call aipapi.Call) string {
	m := strings.TrimSpace(cand.Primary.Model)
	if m != "" {
		return m
	}
	if call.Extensions != nil {
		raw, ok := call.Extensions[extModelJSONKey]
		if ok && len(raw) > 0 {
			var s string
			if jsoncodec.Unmarshal(raw, &s) == nil {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func resolveIncludeUsage(call aipapi.Call) bool {
	_ = call
	return true
}

func paramsForEndpoint(call *aipapi.Call, cand routing.AttemptCandidate, official bool, profile *FinancialProfile) (openai.ChatCompletionNewParams, error) {
	if _, optOut := call.Extensions[openaicontrols.ResponsesStore]; optOut && !official {
		return openai.ChatCompletionNewParams{}, aipapi.RecoverablePreOutputError(&aipapi.RejectError{Reason: "openailegacy: storage opt-out requires the official OpenAI endpoint"})
	}
	if !official || !openaicaps.IsGPT62(resolveModel(cand, *call)) {
		return ParamsForCall(call, cand)
	}
	controls, err := openaicaps.ResolveGPT62Controls(*call, openaicaps.FlavorChat)
	if err != nil {
		return openai.ChatCompletionNewParams{}, err
	}
	work := *call
	work.Options.ReasoningEffort = controls.Effort
	p, err := ParamsForCall(&work, cand)
	if err != nil {
		return openai.ChatCompletionNewParams{}, err
	}
	p.ServiceTier = openai.ChatCompletionNewParamsServiceTier(controls.ServiceTier)
	if p.MaxTokens.Valid() && profile != nil && !profile.OutputIncludesReasoning {
		return openai.ChatCompletionNewParams{}, aipapi.RecoverablePreOutputError(&aipapi.RejectError{
			Reason: "official OpenAI GPT-6.2 requires max_completion_tokens, incompatible with the configured output cap profile",
		})
	}
	p.MaxCompletionTokens, p.MaxTokens = p.MaxTokens, param.Opt[int64]{}
	if call.Invocation.TransportMode == aipapi.TransportModeNonStreaming {
		p.StreamOptions = openai.ChatCompletionStreamOptionsParam{}
	}
	return p, nil
}

// ParamsForCall builds an OpenAI Chat Completions create payload from a canonical call.
func ParamsForCall(call *aipapi.Call, cand routing.AttemptCandidate) (openai.ChatCompletionNewParams, error) {
	if call == nil {
		return openai.ChatCompletionNewParams{}, fmt.Errorf("openailegacy: nil call")
	}
	model := resolveModel(cand, *call)
	if model == "" {
		return openai.ChatCompletionNewParams{}, fmt.Errorf("openailegacy: model is required (route candidate or %s extension)", extModelJSONKey)
	}

	// Bridge plaintext-bearing foreign reasoning dialects into the
	// chat dialect before any projection encodes parts, mirroring the
	// Responses backend's pre-projection bridge. This is the one
	// conversion point shared by the builtin backend and the compat
	// Chat path (both funnel through ParamsForCall): admission
	// (openaicaps.ChatReplaySupportForCall) uses the same predicate,
	// so a dialect is claimed exactly when this conversion accepts
	// the call. The bridge clones lazily and never mutates the
	// caller's call.
	bridged, err := chatreasoning.BridgeReasoningCallToChat(*call)
	if err != nil {
		// An invalid native call must keep its canonical
		// validation diagnostic; the bridge runs before
		// projection validation and would otherwise mask it
		// as a bridge failure. A call that validates but
		// cannot bridge keeps the bridge error.
		if vErr := call.Validate(); vErr != nil {
			return openai.ChatCompletionNewParams{}, vErr
		}
		return openai.ChatCompletionNewParams{}, fmt.Errorf("openailegacy: bridge reasoning for chat: %w", err)
	}
	call = &bridged

	msgs, err := buildChatMessages(call)
	if err != nil {
		return openai.ChatCompletionNewParams{}, fmt.Errorf("openailegacy: build chat messages: %w", err)
	}

	p := openai.ChatCompletionNewParams{
		Model:    shared.ChatModel(model),
		Metadata: appmetadata.Read(call.Extensions, appmetadata.ChatCompletions),
		Messages: msgs,
	}
	if raw := call.Extensions[openaicontrols.Logprobs]; len(raw) != 0 {
		var enabled bool
		if err := jsoncodec.Unmarshal(raw, &enabled); err != nil {
			return p, fmt.Errorf("openailegacy: logprobs: %w", err)
		}
		p.Logprobs = openai.Bool(enabled)
	}
	if raw := call.Extensions[openaicontrols.TopLogprobs]; call.Invocation.Operation == aipapi.OperationOpenAIChatCompletions && len(raw) != 0 {
		var count int64
		if err := jsoncodec.Unmarshal(raw, &count); err != nil {
			return p, fmt.Errorf("openailegacy: top_logprobs: %w", err)
		}
		p.TopLogprobs = openai.Int(count)
	}
	if len(call.Options.StopSequences) == 1 && string(call.Extensions[openaicontrols.ChatScalarStop]) == "true" {
		p.Stop.OfString = openai.String(call.Options.StopSequences[0])
	} else {
		p.Stop.OfStringArray = call.Options.StopSequences
	}
	if raw, ok := call.Extensions[openaicontrols.ResponsesStore]; ok {
		if string(raw) != "false" {
			return openai.ChatCompletionNewParams{}, fmt.Errorf("openailegacy: storage opt-out must be false")
		}
		p.Store = openai.Bool(false)
	}
	pck, err := call.PromptCacheKeyValue()
	if err != nil {
		return openai.ChatCompletionNewParams{}, fmt.Errorf("openailegacy: %w", err)
	}
	if pck != "" {
		p.PromptCacheKey = openai.String(pck)
	}

	if includeUsage := resolveIncludeUsage(*call); includeUsage {
		p.StreamOptions = openai.ChatCompletionStreamOptionsParam{
			IncludeUsage: param.NewOpt(true),
		}
	}

	if len(call.Tools) > 0 {
		fromMessages := call.Invocation.Operation == aipapi.OperationAnthropicMessages
		strictTools := requestedMessagesToolStrictness(*call)
		tools, err := buildChatTools(call.Tools, !fromMessages, strictTools, model)
		if err != nil {
			return openai.ChatCompletionNewParams{}, fmt.Errorf("openailegacy: build chat tools: %w", err)
		}
		p.Tools = tools
		p.ToolChoice = chatToolChoiceUnion(call.ToolChoice, len(call.Tools))
	}

	o := call.Options
	if o.Seed != nil {
		p.Seed = openai.Int(*o.Seed)
	}
	if o.PresencePenalty != nil {
		p.PresencePenalty = openai.Float(*o.PresencePenalty)
	}
	if o.FrequencyPenalty != nil {
		p.FrequencyPenalty = openai.Float(*o.FrequencyPenalty)
	}
	if o.LogitBias != nil {
		p.LogitBias = *o.LogitBias
	}
	if o.Temperature != nil {
		p.Temperature = openai.Float(*o.Temperature)
	}
	if o.TopP != nil {
		p.TopP = openai.Float(*o.TopP)
	}
	if o.MaxOutputTokens != nil {
		p.MaxTokens = openai.Int(int64(*o.MaxOutputTokens))
	}
	if o.ParallelToolCalls != nil {
		p.ParallelToolCalls = openai.Bool(*o.ParallelToolCalls)
	}
	if e := strings.TrimSpace(o.ReasoningEffort); e != "" {
		p.ReasoningEffort = shared.ReasoningEffort(e)
	}
	if o.Verbosity != "" {
		p.Verbosity = openai.ChatCompletionNewParamsVerbosity(o.Verbosity)
	}

	return p, nil
}

// paramsForFinancialProfile applies the declared profile's output-cap field
// semantics to the legacy ParamsForCall result. A reasoning-inclusive cap uses
// max_completion_tokens; a proven non-reasoning cap keeps max_tokens. The two
// incompatible fields are never serialized together, and ParamsForCall's
// legacy behavior is unchanged for every caller without a profile.
func paramsForFinancialProfile(p openai.ChatCompletionNewParams, profile *FinancialProfile) (openai.ChatCompletionNewParams, error) {
	if profile == nil {
		return p, nil
	}
	if p.MaxTokens.Valid() && p.MaxCompletionTokens.Valid() {
		return p, fmt.Errorf("openailegacy: final payload carries both output cap fields")
	}
	if profile.OutputIncludesReasoning {
		if p.MaxTokens.Valid() {
			p.MaxCompletionTokens = p.MaxTokens
			p.MaxTokens = param.Opt[int64]{}
		}
		return p, nil
	}
	if p.MaxCompletionTokens.Valid() {
		p.MaxTokens = p.MaxCompletionTokens
		p.MaxCompletionTokens = param.Opt[int64]{}
	}
	return p, nil
}

// ProjectCall leaves named instruction messages as individual provider blocks.
func ProjectCall(ctx context.Context, call aipapi.Call) (aipapi.Call, streamjson.Fragments, error) {
	if hasNamedInstructions(call.Instructions) {
		return streamjson.Project(ctx, call, streamjson.ChatToolResult)
	}
	return streamjson.ProjectJoinedInstructions(ctx, call, streamjson.ChatToolResult)
}

func hasNamedInstructions(instructions []aipapi.Message) bool {
	return slices.ContainsFunc(instructions, func(m aipapi.Message) bool { return m.Name != nil })
}

func buildChatMessages(call *aipapi.Call) ([]openai.ChatCompletionMessageParamUnion, error) {
	return buildOrderedChatMessages(call)
}

func messageToChatParam(m aipapi.Message) (openai.ChatCompletionMessageParamUnion, error) {
	switch m.Role {
	case aipapi.RoleTool:
		if len(m.Parts) != 1 || m.Parts[0].Kind != aipapi.PartToolResult {
			return openai.ChatCompletionMessageParamUnion{}, fmt.Errorf("openailegacy: tool message must contain one tool_result part")
		}
		p := m.Parts[0]
		if p.CustomTool {
			return customToolResultMessage(p)
		}
		return openai.ToolMessage(toolResultString(p), p.ToolCallID), nil

	case aipapi.RoleAssistant:
		return assistantChatMessage(m)

	case aipapi.RoleUser:
		return userChatMessage(m)

	case aipapi.RoleSystem, aipapi.RoleDeveloper:
		return instructionChatMessage(m)

	default:
		return openai.ChatCompletionMessageParamUnion{}, fmt.Errorf("openailegacy: unsupported message role %q", m.Role)
	}
}

func assistantChatMessage(m aipapi.Message) (openai.ChatCompletionMessageParamUnion, error) {
	return assistantChatMessageWithCalls(m, nil)
}

func assistantChatMessageWithCalls(m aipapi.Message, toolCalls []openai.ChatCompletionMessageToolCallUnionParam) (openai.ChatCompletionMessageParamUnion, error) {
	var textParts []string
	var reasoningText string
	var legacyCall *legacyFunctionCallText
	var refusal, contentRefusal *aipapi.Part
	hasRefusal := slices.ContainsFunc(m.Parts, func(p aipapi.Part) bool { return p.Kind == aipapi.PartRefusal })
	for i := range m.Parts {
		p := m.Parts[i]
		switch p.Kind {
		case aipapi.PartText:
			if !hasRefusal && strings.TrimSpace(p.Text) == "" {
				continue
			}
			textParts = append(textParts, p.Text)
		case aipapi.PartRefusal:
			if p.ChatRefusalContent != "" && refusal == nil {
				refusal = &m.Parts[i]
			} else if p.ChatRefusalContent == "" && contentRefusal == nil {
				contentRefusal = &m.Parts[i]
			} else {
				return openai.ChatCompletionMessageParamUnion{}, errUnsupportedRefusalHistory
			}
		case aipapi.PartReasoning:
			if p.Reasoning == nil {
				return openai.ChatCompletionMessageParamUnion{}, fmt.Errorf("openailegacy: reasoning part missing payload")
			}
			d := aipapi.NormalizeReasoningDialect(p.Reasoning.Dialect)
			if d != aipapi.ReasoningDialectOpenAIChatTextV1 {
				return openai.ChatCompletionMessageParamUnion{}, fmt.Errorf("openailegacy: reasoning dialect %q not supported for chat replay (want %s)", d, aipapi.ReasoningDialectOpenAIChatTextV1)
			}
			if strings.TrimSpace(p.Reasoning.Text) != "" {
				if reasoningText != "" {
					reasoningText += "\n\n"
				}
				reasoningText += p.Reasoning.Text
			}
		case aipapi.PartJSON:
			if isLegacyFunctionCallPart(p) {
				if legacyCall != nil {
					return openai.ChatCompletionMessageParamUnion{}, fmt.Errorf("openailegacy: assistant message carries more than one legacy function_call")
				}
				fc, err := assistantPartLegacyFunctionCall(p)
				if err != nil {
					return openai.ChatCompletionMessageParamUnion{}, err
				}
				legacyCall = &fc
				continue
			}
			tc, err := assistantPartJSONToToolCall(p)
			if err != nil {
				return openai.ChatCompletionMessageParamUnion{}, err
			}
			toolCalls = append(toolCalls, tc)
		default:
			return openai.ChatCompletionMessageParamUnion{}, fmt.Errorf("openailegacy: assistant message part kind %q not supported", p.Kind)
		}
	}
	if !hasRefusal && len(textParts) == 0 && reasoningText == "" && len(toolCalls) == 0 && legacyCall == nil {
		return openai.ChatCompletionMessageParamUnion{}, fmt.Errorf("openailegacy: assistant message is empty after trimming")
	}
	u := openai.AssistantMessage(strings.Join(textParts, ""))
	if u.OfAssistant == nil {
		return openai.ChatCompletionMessageParamUnion{}, fmt.Errorf("openailegacy: assistant message param missing")
	}
	if m.Name != nil {
		u.OfAssistant.Name = openai.String(*m.Name)
	}
	if len(toolCalls) > 0 {
		u.OfAssistant.ToolCalls = toolCalls
	}
	// A tool-call or function_call turn with no text is sent as content:null,
	// the shape OpenAI itself emits and agent clients echo, rather than "".
	// Accepted trade-off: the canonical form cannot tell a client's explicit ""
	// from null (the frontend reads both as "no text"), so a rare explicit ""
	// alongside a call is also sent as null. Full fidelity needs a presence
	// marker in pkg/aipapi, which is out of scope here.
	if (len(toolCalls) > 0 || legacyCall != nil) && len(textParts) == 0 {
		u.OfAssistant.Content = openai.ChatCompletionAssistantMessageParamContentUnion{
			OfString: param.Null[string](),
		}
	}
	if legacyCall != nil {
		//nolint:staticcheck // the legacy function_call field is the only wire slot that replays a client's deprecated function_call history; no call id is invented for it
		u.OfAssistant.FunctionCall = openai.ChatCompletionAssistantMessageParamFunctionCall{Name: legacyCall.name, Arguments: legacyCall.arguments}
	}
	if err := applyAssistantRefusal(u.OfAssistant, textParts, refusal, contentRefusal); err != nil {
		return openai.ChatCompletionMessageParamUnion{}, err
	}
	if reasoningText != "" {
		u.OfAssistant.SetExtraFields(map[string]any{
			"reasoning_content": reasoningText,
		})
	}
	return u, nil
}

func assistantPartJSONToToolCall(p aipapi.Part) (openai.ChatCompletionMessageToolCallUnionParam, error) {
	id := strings.TrimSpace(p.ToolCallID)
	name := strings.TrimSpace(p.ToolName)
	args := "{}"
	if p.CustomTool {
		id, name = p.ToolCallID, p.ToolName
		var input *string
		if err := jsoncodec.Unmarshal(p.Content, &input); err != nil || input == nil {
			return openai.ChatCompletionMessageToolCallUnionParam{}, fmt.Errorf("openailegacy: custom tool requires string input")
		}
		wrapped, err := jsoncodec.Marshal(customToolInput{Input: *input})
		if err != nil {
			return openai.ChatCompletionMessageToolCallUnionParam{}, err
		}
		args = string(wrapped)
	} else if len(p.Content) > 0 {
		var wire struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Function struct {
				Name      string               `json:"name"`
				Arguments jsoncodec.RawMessage `json:"arguments"`
			} `json:"function"`
		}
		if err := jsoncodec.Unmarshal(p.Content, &wire); err == nil && (wire.ID != "" || wire.Function.Name != "" || len(wire.Function.Arguments) > 0) {
			if id == "" {
				id = strings.TrimSpace(wire.ID)
			}
			if name == "" {
				name = strings.TrimSpace(wire.Function.Name)
			}
			if len(wire.Function.Arguments) > 0 {
				switch wire.Function.Arguments[0] {
				case '"':
					var s string
					if err := jsoncodec.Unmarshal(wire.Function.Arguments, &s); err != nil {
						return openai.ChatCompletionMessageToolCallUnionParam{}, fmt.Errorf("openailegacy: tool_calls.arguments: %w", err)
					}
					args = s
				default:
					if !jsoncodec.Valid(wire.Function.Arguments) {
						return openai.ChatCompletionMessageToolCallUnionParam{}, fmt.Errorf("openailegacy: tool_calls.arguments invalid json")
					}
					args = string(wire.Function.Arguments)
				}
			}
		} else if jsoncodec.Valid(p.Content) {
			args = string(p.Content)
		} else {
			return openai.ChatCompletionMessageToolCallUnionParam{}, fmt.Errorf("openailegacy: assistant tool part content invalid")
		}
	}
	if id == "" || name == "" {
		return openai.ChatCompletionMessageToolCallUnionParam{}, fmt.Errorf("openailegacy: assistant tool_call requires id and name")
	}
	return openai.ChatCompletionMessageToolCallUnionParam{
		OfFunction: &openai.ChatCompletionMessageFunctionToolCallParam{
			ID: id,
			Function: openai.ChatCompletionMessageFunctionToolCallFunctionParam{
				Name:      name,
				Arguments: args,
			},
		},
	}, nil
}

// isLegacyFunctionCallPart reports whether a PartJSON is a deprecated
// function_call object. It has no call id on the part, and its content carries
// no id, call_id, type, or tool_calls-shaped "function" envelope. Any of those
// keeps the part on its existing path, so an identity is never dropped silently.
func isLegacyFunctionCallPart(p aipapi.Part) bool {
	if strings.TrimSpace(p.ToolCallID) != "" || len(p.Content) == 0 {
		return false
	}
	var probe struct {
		ID       jsoncodec.RawMessage `json:"id"`
		CallID   jsoncodec.RawMessage `json:"call_id"`
		Type     jsoncodec.RawMessage `json:"type"`
		Function jsoncodec.RawMessage `json:"function"`
	}
	if err := jsoncodec.Unmarshal(p.Content, &probe); err != nil {
		return false
	}
	return len(probe.ID) == 0 && len(probe.CallID) == 0 && len(probe.Type) == 0 && len(probe.Function) == 0
}

// legacyFunctionCallText is a deprecated function_call payload, held as plain
// text until the assistant message is built.
type legacyFunctionCallText struct {
	name      string
	arguments string
}

// assistantPartLegacyFunctionCall decodes a deprecated function_call part. The
// legacy field has no call id, so none is invented.
func assistantPartLegacyFunctionCall(p aipapi.Part) (legacyFunctionCallText, error) {
	var wire struct {
		Name      string               `json:"name"`
		Arguments jsoncodec.RawMessage `json:"arguments"`
	}
	if err := jsoncodec.Unmarshal(p.Content, &wire); err != nil {
		return legacyFunctionCallText{}, fmt.Errorf("openailegacy: function_call: %w", err)
	}
	name := strings.TrimSpace(p.ToolName)
	if name == "" {
		name = strings.TrimSpace(wire.Name)
	}
	if name == "" {
		return legacyFunctionCallText{}, fmt.Errorf("openailegacy: assistant function_call requires name")
	}
	args := "{}"
	if jsonpresence.IsPresentNonNullJSON(wire.Arguments) {
		if wire.Arguments[0] == '"' {
			var s string
			if err := jsoncodec.Unmarshal(wire.Arguments, &s); err != nil {
				return legacyFunctionCallText{}, fmt.Errorf("openailegacy: function_call.arguments: %w", err)
			}
			args = s
		} else {
			if !jsoncodec.Valid(wire.Arguments) {
				return legacyFunctionCallText{}, fmt.Errorf("openailegacy: function_call.arguments invalid json")
			}
			args = string(wire.Arguments)
		}
	}
	return legacyFunctionCallText{name: name, arguments: args}, nil
}

func instructionChatMessage(m aipapi.Message) (openai.ChatCompletionMessageParamUnion, error) {
	if len(m.Parts) == 0 {
		return openai.ChatCompletionMessageParamUnion{}, fmt.Errorf("openailegacy: %s message must be plain text for this adapter", m.Role)
	}
	var name, text param.Opt[string]
	if m.Name != nil {
		name = openai.String(*m.Name)
	}
	var parts []openai.ChatCompletionContentPartTextParam
	for _, part := range m.Parts {
		if part.Kind != aipapi.PartText {
			return openai.ChatCompletionMessageParamUnion{}, fmt.Errorf("openailegacy: %s message must be plain text for this adapter", m.Role)
		}
		if len(m.Parts) == 1 {
			text = openai.String(part.Text)
		} else {
			parts = append(parts, openai.ChatCompletionContentPartTextParam{Text: part.Text})
		}
	}
	if m.Role == aipapi.RoleDeveloper {
		return openai.ChatCompletionMessageParamUnion{OfDeveloper: &openai.ChatCompletionDeveloperMessageParam{
			Name: name,
			Content: openai.ChatCompletionDeveloperMessageParamContentUnion{
				OfString: text, OfArrayOfContentParts: parts,
			},
		}}, nil
	}
	return openai.ChatCompletionMessageParamUnion{OfSystem: &openai.ChatCompletionSystemMessageParam{
		Name: name,
		Content: openai.ChatCompletionSystemMessageParamContentUnion{
			OfString: text, OfArrayOfContentParts: parts,
		},
	}}, nil
}

func userChatMessage(m aipapi.Message) (openai.ChatCompletionMessageParamUnion, error) {
	var u openai.ChatCompletionMessageParamUnion
	if len(m.Parts) == 1 && m.Parts[0].Kind == aipapi.PartText {
		u = openai.UserMessage(m.Parts[0].Text)
	} else {
		parts, err := userPartsToContentUnion(m.Parts)
		if err != nil {
			return openai.ChatCompletionMessageParamUnion{}, err
		}
		u = openai.UserMessage(parts)
	}
	if m.Name != nil {
		u.OfUser.Name = openai.String(*m.Name)
	}
	return u, nil
}

func userPartsToContentUnion(parts []aipapi.Part) ([]openai.ChatCompletionContentPartUnionParam, error) {
	out := make([]openai.ChatCompletionContentPartUnionParam, 0, len(parts))
	for _, p := range parts {
		switch p.Kind {
		case aipapi.PartText:
			if strings.TrimSpace(p.Text) == "" {
				continue
			}
			out = append(out, openai.TextContentPart(p.Text))
		case aipapi.PartImageRef:
			out = append(out, openai.ImageContentPart(openai.ChatCompletionContentPartImageImageURLParam{
				URL: p.ImageRef,
			}))
		case aipapi.PartFileRef:
			b64, fname, err := fileDataFromPart(p)
			if err != nil {
				return nil, err
			}
			out = append(out, openai.FileContentPart(openai.ChatCompletionContentPartFileFileParam{
				FileData: openai.String(b64),
				Filename: openai.String(fname),
			}))
		default:
			return nil, fmt.Errorf("openailegacy: unsupported part kind %q in user message", p.Kind)
		}
	}
	return out, nil
}

func toolResultString(p aipapi.Part) string {
	if len(p.Content) == 0 {
		return p.Text
	}
	var s string
	if err := jsoncodec.Unmarshal(p.Content, &s); err == nil {
		return s
	}
	return string(p.Content)
}

func fileDataFromPart(p aipapi.Part) (dataB64, filename string, err error) {
	filename = strings.TrimSpace(p.FileName)
	ref := p.FileRef
	if strings.HasPrefix(ref, "data:") {
		_, b64, ok := stripDataURLBase64(ref)
		if !ok {
			return "", "", fmt.Errorf("openailegacy: invalid data URL in file part")
		}
		return b64, filename, nil
	}
	if mediaurl.IsHTTP(ref) {
		return "", "", aipapi.RecoverablePreOutputError(&aipapi.RejectError{Reason: "openailegacy: document_url is not supported; use an inline document"})
	}
	return ref, filename, nil
}

func stripDataURLBase64(dataURL string) (mime, b64 string, ok bool) {
	rest, ok := strings.CutPrefix(dataURL, "data:")
	if !ok {
		return "", "", false
	}
	mime, enc, found := strings.Cut(rest, ";")
	if !found {
		return "", "", false
	}
	const prefix = "base64,"
	encBody, ok := strings.CutPrefix(enc, prefix)
	if !ok {
		return "", "", false
	}
	return mime, encBody, true
}

func buildChatTools(tools []aipapi.ToolDef, strictByDefault bool, strictTools []string, model string) ([]openai.ChatCompletionToolUnionParam, error) {
	out := make([]openai.ChatCompletionToolUnionParam, 0, len(tools))
	for _, t := range tools {
		var schema map[string]any
		if t.Custom != nil {
			schema = customToolInputSchema()
		} else if len(t.Parameters) > 0 {
			if err := jsoncodec.Unmarshal(t.Parameters, &schema); err != nil {
				return nil, fmt.Errorf("openailegacy: tool %q parameters: %w", t.Name, err)
			}
		}
		if schema == nil {
			schema = map[string]any{}
		}
		fn := shared.FunctionDefinitionParam{
			Name:       t.Name,
			Parameters: schema,
			Strict:     param.NewOpt(strictByDefault || (slices.Contains(strictTools, t.Name) && chatStrictToolSchema(schema, model))),
		}
		if strings.TrimSpace(t.Description) != "" {
			fn.Description = param.NewOpt(t.Description)
		}
		out = append(out, openai.ChatCompletionFunctionTool(fn))
	}
	return out, nil
}

func chatToolChoiceUnion(tc aipapi.ToolChoice, nTools int) openai.ChatCompletionToolChoiceOptionUnionParam {
	mode := tc.Mode
	if mode == "" {
		mode = aipapi.ToolChoiceAuto
	}
	switch mode {
	case aipapi.ToolChoiceAuto:
		return openai.ChatCompletionToolChoiceOptionUnionParam{OfAuto: param.NewOpt("auto")}
	case aipapi.ToolChoiceNone:
		return openai.ChatCompletionToolChoiceOptionUnionParam{OfAuto: param.NewOpt("none")}
	case aipapi.ToolChoiceAny:
		return openai.ChatCompletionToolChoiceOptionUnionParam{OfAuto: param.NewOpt("required")}
	case aipapi.ToolChoiceRequired:
		if tc.Name != "" && nTools > 0 {
			return openai.ToolChoiceOptionFunctionToolChoice(openai.ChatCompletionNamedToolChoiceFunctionParam{
				Name: tc.Name,
			})
		}
		return openai.ChatCompletionToolChoiceOptionUnionParam{OfAuto: param.NewOpt("required")}
	default:
		return openai.ChatCompletionToolChoiceOptionUnionParam{OfAuto: param.NewOpt("auto")}
	}
}
