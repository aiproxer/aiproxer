package anthropicmessages

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/mediaurl"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/streamjson"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/appmetadata"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Extension key for wire model stored by the Anthropic frontend decoder.
const extModelJSONKey = "anthropic.model"

const defaultMaxTokens int64 = 4096

func newSDKClientForSecret(cfg Config, apiSecret string) anthropic.Client {
	opts := make([]option.RequestOption, 0, 4)
	if cfg.CompatibleModeAuth {
		opts = append(opts, option.WithoutEnvironmentDefaults())
	}
	opts = append(opts, option.WithBaseURL(cfg.BaseURL))
	if secret := strings.TrimSpace(apiSecret); secret != "" {
		opts = append(opts, option.WithAPIKey(secret))
	}
	if cfg.HTTPClient != nil {
		opts = append(opts, option.WithHTTPClient(httpclient.StreamingClient(cfg.HTTPClient)))
	}
	if cfg.SDKMaxRetries != nil {
		opts = append(opts, option.WithMaxRetries(*cfg.SDKMaxRetries))
	}
	return anthropic.NewClient(opts...)
}

type bodySender func(*http.Request) (*http.Response, error)

func (s bodySender) Do(req *http.Request) (*http.Response, error) { return s(req) }

func spillHTTPClient(hc *http.Client, fragments streamjson.Fragments) bodySender {
	if hc == nil {
		// Match the pinned SDK's default without enrolling a custom credential
		// middleware. Do not mutate the process-wide transport.
		transport := http.DefaultTransport
		if base, ok := transport.(*http.Transport); ok {
			clone := base.Clone()
			clone.ResponseHeaderTimeout = 10 * time.Minute
			transport = clone
		}
		hc = &http.Client{Transport: transport}
	}
	return func(req *http.Request) (*http.Response, error) {
		return fragments.Middleware(req, hc.Do)
	}
}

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

// resolveNormalizedModel resolves the candidate/call model and applies the
// backend's model normalization, so admission decisions and wire
// serialization judge the same model identity.
func resolveNormalizedModel(cand routing.AttemptCandidate, call aipapi.Call, normalizeModel func(string) string) string {
	model := resolveModel(cand, call)
	if normalizeModel != nil {
		model = normalizeModel(model)
	}
	return model
}

// ParamsForCall builds a native Anthropic Messages payload from inline or projected content.
func ParamsForCall(call *aipapi.Call, cand routing.AttemptCandidate) (anthropic.MessageNewParams, error) {
	if call != nil && aipapi.HasContentBlobs(*call) {
		return anthropic.MessageNewParams{}, aipapi.ErrUnmaterializedContentBlob
	}
	return paramsForCall(call, cand, false, nil)
}

func paramsForCall(call *aipapi.Call, cand routing.AttemptCandidate, compatibleSystemPlacement bool, normalizeModel func(string) string) (anthropic.MessageNewParams, error) {
	return paramsForCallWithOrdered(call, cand, compatibleSystemPlacement, normalizeModel, false)
}

// paramsForCallWithOrdered is the native-ordered path. The support flag is the
// adapter fact rechecked at serialization; a carrier on an unsupported adapter
// is a local error, never a silent strip.
func paramsForCallWithOrdered(call *aipapi.Call, cand routing.AttemptCandidate, compatibleSystemPlacement bool, normalizeModel func(string) string, orderedSupport bool) (anthropic.MessageNewParams, error) {
	marks, err := resolveOrderedCacheMarks(call, orderedSupport)
	if err != nil {
		return anthropic.MessageNewParams{}, err
	}
	return paramsForCallWithCache(call, cand, compatibleSystemPlacement, normalizeModel, marks)
}

func paramsForCallWithCache(call *aipapi.Call, cand routing.AttemptCandidate, compatibleSystemPlacement bool, normalizeModel func(string) string, marks orderedCacheMarks) (anthropic.MessageNewParams, error) {
	model := resolveNormalizedModel(cand, *call, normalizeModel)
	if model == "" {
		return anthropic.MessageNewParams{}, fmt.Errorf("anthropic: model is required (route candidate or %s extension)", extModelJSONKey)
	}

	orderedPresent := marks.count != 0
	if orderedPresent {
		if err := aipapi.ValidateOrderedCacheBreakpoints(*call); err != nil {
			return anthropic.MessageNewParams{}, fmt.Errorf("anthropic: ordered cache breakpoint layout: %w", err)
		}
	}

	view, err := legacyViewForCall(call, model)
	if err != nil {
		return anthropic.MessageNewParams{}, err
	}

	messages := view.Messages
	var leadingInstructions []string
	if !orderedPresent {
		if compatibleSystemPlacement {
			messages, leadingInstructions, err = protocols.SplitLeadingSystemInstructions(view.Messages)
		} else {
			switch call.Invocation.Operation {
			case aipapi.OperationOpenAIChatCompletions, aipapi.OperationOpenAIResponses:
				messages, leadingInstructions, err = protocols.SplitLeadingSystemInstructions(view.Messages)
			}
		}
		if err != nil {
			return anthropic.MessageNewParams{}, err
		}
	}

	msgs, err := buildAnthropicMessagesWithCache(messages, marks.messages, !compatibleSystemPlacement)
	if err != nil {
		return anthropic.MessageNewParams{}, fmt.Errorf("anthropic: build messages: %w", err)
	}

	p := anthropic.MessageNewParams{
		Model:     anthropic.Model(model),
		MaxTokens: maxTokensForCall(call.Options),
		Messages:  msgs,
	}

	if metadata := appmetadata.Read(call.Extensions, appmetadata.Anthropic); len(metadata) > 0 {
		p.SetExtraFields(map[string]any{"metadata": metadata})
	}

	viewCall := *call
	viewCall.Instructions = view.Instructions
	system := buildSystemBlocksWithCache(&viewCall, marks.system, orderedPresent)
	for _, text := range leadingInstructions {
		system = append(system, anthropic.TextBlockParam{Text: text})
	}
	if len(system) > 0 {
		p.System = system
	}

	if len(call.Tools) > 0 {
		tools, err := buildToolsWithCache(call.Tools, marks.tools)
		if err != nil {
			return anthropic.MessageNewParams{}, fmt.Errorf("anthropic: build tools: %w", err)
		}
		p.Tools = tools
		p.ToolChoice = toolChoiceUnion(call, len(call.Tools))
	}

	o := call.Options
	p.StopSequences = o.StopSequences
	if o.TopK != nil {
		p.TopK = param.NewOpt(*o.TopK)
	}
	if o.Thinking != nil {
		p.Thinking = thinkingParams(*o.Thinking)
	}
	if o.Temperature != nil {
		p.Temperature = param.NewOpt(*o.Temperature)
	}
	if o.TopP != nil {
		p.TopP = param.NewOpt(*o.TopP)
	}

	return p, nil
}

func maxTokensForCall(o aipapi.GenerationOptions) int64 {
	if o.MaxOutputTokens != nil {
		return int64(*o.MaxOutputTokens)
	}
	return defaultMaxTokens
}

func thinkingParams(t aipapi.ThinkingControl) anthropic.ThinkingConfigParamUnion {
	switch t.Mode {
	case aipapi.ThinkingEnabled:
		return anthropic.ThinkingConfigParamUnion{OfEnabled: &anthropic.ThinkingConfigEnabledParam{
			BudgetTokens: t.BudgetTokens,
			Display:      anthropic.ThinkingConfigEnabledDisplay(t.Display),
		}}
	case aipapi.ThinkingAdaptive:
		return anthropic.ThinkingConfigParamUnion{OfAdaptive: &anthropic.ThinkingConfigAdaptiveParam{
			Display: anthropic.ThinkingConfigAdaptiveDisplay(t.Display),
		}}
	case aipapi.ThinkingBetweenTools:
		return anthropic.ThinkingConfigParamUnion{OfBetweenTools: &anthropic.ThinkingConfigBetweenToolsParam{}}
	default:
		return anthropic.ThinkingConfigParamUnion{OfDisabled: &anthropic.ThinkingConfigDisabledParam{}}
	}
}

// thinkingRequestOptions maps a reasoning-effort hint onto Alibaba Token Plan's
// Anthropic-compatible thinking switch. "none" disables thinking; any other
// non-empty value enables it. When enabled is false (the connector did not opt
// in) or effort is empty, no option is returned and the provider default is left
// unchanged. The effort name only selects on/off, not graded intensity.
func thinkingRequestOptions(effort string, enabled bool) []option.RequestOption {
	if !enabled || strings.TrimSpace(effort) == "" {
		return nil
	}
	thinkingType := "disabled"
	if reasoningEffortEnablesThinking(effort) {
		thinkingType = "enabled"
	}
	return []option.RequestOption{option.WithJSONSet("thinking", map[string]string{"type": thinkingType})}
}

func reasoningEffortEnablesThinking(effort string) bool {
	effort = strings.TrimSpace(effort)
	return effort != "" && !strings.EqualFold(effort, "none")
}

func buildSystemBlocksWithCache(call *aipapi.Call, marks map[cachePartKey]anthropic.CacheControlEphemeralParam, orderedPresent bool) []anthropic.TextBlockParam {
	if orderedPresent {
		// A carrier binds markers to the client's part boundaries, so keep
		// one text block per part instead of joining them.
		var marked []anthropic.TextBlockParam
		for i, msg := range call.Instructions {
			for j, part := range msg.Parts {
				if part.Kind != aipapi.PartText || strings.TrimSpace(part.Text) == "" {
					continue
				}
				block := anthropic.TextBlockParam{Text: part.Text}
				if cc, ok := marks[cachePartKey{index: i, part: j}]; ok {
					block.CacheControl = cc
				}
				marked = append(marked, block)
			}
		}
		return marked
	}
	if len(call.Instructions) == 0 {
		return nil
	}
	t := aipapi.JoinInstructionText(call.Instructions)
	if t == "" {
		return nil
	}
	return []anthropic.TextBlockParam{{Text: t}}
}

// legacyViewForCall derives the adapter-local legacy view for one wire
// build. An item-authority call goes through checked projection with
// this adapter's caps and replay dialects, so unrepresentable items are
// rejected before any upstream I/O; a call without item authority
// returns its instructions only. The view is never retained. Cache
// carriers are admitted as projection sidecars here;
// resolveOrderedCacheMarks has already rechecked support.
func legacyViewForCall(call *aipapi.Call, model string) (aipapi.LegacyProjectionResult, error) {
	caps := ModelCapabilities(model)
	delete(caps, aipapi.CapabilityOrderedItems)
	target := aipapi.LegacyProjectionTargetFromCaps(caps, ModelReplaySupport(model, *call))
	target.SupportedExtensions = []aipapi.ExtensionRequirement{aipapi.AutomaticCacheControlRequirement(), aipapi.OrderedCacheBreakpointRequirement()}
	normalized := *call
	if !normalized.HasItemAuthority() {
		return aipapi.LegacyProjectionResult{Instructions: normalized.Instructions}, nil
	}
	if len(normalized.SemanticExtensions) > 0 {
		if err := aipapi.CheckProjectionFeasibility(normalized, target); err != nil {
			return aipapi.LegacyProjectionResult{}, fmt.Errorf("anthropic: project ordered call: %w", err)
		}
		normalized.SemanticExtensions = nil
	}
	view, err := aipapi.ProjectItemsToLegacyView(normalized, target)
	if err != nil {
		return aipapi.LegacyProjectionResult{}, fmt.Errorf("anthropic: project ordered call: %w", err)
	}
	return view, nil
}

func buildAnthropicMessages(call *aipapi.Call) ([]anthropic.MessageParam, error) {
	view, err := legacyViewForCall(call, "")
	if err != nil {
		return nil, err
	}
	return buildAnthropicMessagesWithCache(view.Messages, nil, true)
}

func buildAnthropicMessagesWithCache(messages []aipapi.Message, marks map[cachePartKey]anthropic.CacheControlEphemeralParam, nativeSystemPlacement bool) ([]anthropic.MessageParam, error) {
	out := make([]anthropic.MessageParam, 0, len(messages))
	for i, message := range messages {
		wire, err := messageToParamWithCache(message, marksForMessage(marks, i))
		if err != nil {
			return nil, fmt.Errorf("anthropic: message param: %w", err)
		}
		out = append(out, wire)
	}
	merged := mergeConsecutiveAnthropicMessages(out)
	if nativeSystemPlacement {
		if err := validateSystemMessagePlacement(merged); err != nil {
			return nil, err
		}
	}
	return merged, nil
}

// validateSystemMessagePlacement enforces the vendor placement rules for a
// mid-conversation `role: "system"` input message: it cannot be the first entry,
// it must immediately follow a user message, and it must be either the last
// entry or be followed by an assistant turn. Anything else is refused before
// upstream I/O as a client error instead of emitting a shape the provider
// answers with 400. Verifying placement locally keeps the refusal attributable
// and avoids a provider round-trip for a request this adapter can already prove
// invalid.
func validateSystemMessagePlacement(msgs []anthropic.MessageParam) error {
	for i, m := range msgs {
		if m.Role != anthropic.MessageParamRoleSystem {
			continue
		}
		if i == 0 {
			return &aipapi.RejectError{Reason: "mid-history system message cannot be the first message"}
		}
		if msgs[i-1].Role != anthropic.MessageParamRoleUser {
			return &aipapi.RejectError{Reason: "mid-history system message must follow a user message"}
		}
		if i != len(msgs)-1 && msgs[i+1].Role != anthropic.MessageParamRoleAssistant {
			return &aipapi.RejectError{Reason: "mid-history system message must be followed by an assistant turn or end the request"}
		}
	}
	return nil
}

func mergeConsecutiveAnthropicMessages(msgs []anthropic.MessageParam) []anthropic.MessageParam {
	if len(msgs) == 0 {
		return msgs
	}
	merged := make([]anthropic.MessageParam, 0, len(msgs))
	for _, m := range msgs {
		if len(merged) == 0 {
			merged = append(merged, m)
			continue
		}
		prev := &merged[len(merged)-1]
		if prev.Role == m.Role {
			combined := make([]anthropic.ContentBlockParamUnion, 0, len(prev.Content)+len(m.Content))
			combined = append(combined, prev.Content...)
			combined = append(combined, m.Content...)
			prev.Content = combined
		} else {
			merged = append(merged, m)
		}
	}
	return merged
}

func messageToParam(m aipapi.Message) (anthropic.MessageParam, error) {
	return messageToParamWithCache(m, nil)
}

func messageToParamWithCache(m aipapi.Message, marks map[int]anthropic.CacheControlEphemeralParam) (anthropic.MessageParam, error) {
	switch m.Role {
	case aipapi.RoleUser, aipapi.RoleDeveloper:
		// aipapi.RoleDeveloper carries proxy-owned continuation steering text
		// (internal/core/runtime/terminal_decision_continuation.go places it at
		// AfterIngressTail) and Anthropic's Messages role vocabulary has no
		// developer value, so it is deliberately coerced onto the user wire role:
		// the provider reads proxy-owned instruction text as a client utterance,
		// and the canonical role survives only in the proxy's own record, never
		// on the provider wire. This is the lossy-but-modeled downgrade; it is not
		// lifted into System, because a mid-conversation system block is
		// model-gated, placement-constrained, and would destroy the trajectory
		// ordering the generic runtime depends on.
		return userMessageParamWithCache(m, marks)
	case aipapi.RoleAssistant:
		return assistantMessageParamWithCache(m, marks)
	case aipapi.RoleTool:
		if len(m.Parts) != 1 || m.Parts[0].Kind != aipapi.PartToolResult {
			return anthropic.MessageParam{}, fmt.Errorf("anthropic: tool message must have one tool_result part")
		}
		b, err := toolResultBlockFromPart(m.Parts[0])
		if err != nil {
			return anthropic.MessageParam{}, err
		}
		return anthropic.NewUserMessage(b), nil
	case aipapi.RoleSystem:
		// A mid-conversation instruction stays a system message in place. The
		// vendor wire vocabulary only accepts text blocks here, so anything
		// else is refused instead of being coerced to a user utterance.
		return systemMessageParamWithCache(m, marks)
	default:
		return anthropic.MessageParam{}, fmt.Errorf("anthropic: unsupported message role %q", m.Role)
	}
}

// systemMessageParam renders one canonical system message as a system-role wire
// message with text blocks only.
func systemMessageParam(m aipapi.Message) (anthropic.MessageParam, error) {
	return systemMessageParamWithCache(m, nil)
}

func systemMessageParamWithCache(m aipapi.Message, marks map[int]anthropic.CacheControlEphemeralParam) (anthropic.MessageParam, error) {
	blocks := make([]anthropic.ContentBlockParamUnion, 0, len(m.Parts))
	var textArena []anthropic.TextBlockParam
	textCount := 0
	for i, p := range m.Parts {
		if p.Kind != aipapi.PartText {
			return anthropic.MessageParam{}, &aipapi.RejectError{Reason: "system message supports text parts only"}
		}
		if strings.TrimSpace(p.Text) == "" {
			continue
		}
		if textArena == nil {
			textArena = make([]anthropic.TextBlockParam, len(m.Parts))
		}
		tp := &textArena[textCount]
		textCount++
		tp.Text = p.Text
		if cc, ok := marks[i]; ok {
			tp.CacheControl = cc
		}
		blocks = append(blocks, anthropic.ContentBlockParamUnion{OfText: tp})
	}
	if len(blocks) == 0 {
		return anthropic.MessageParam{}, &aipapi.RejectError{Reason: "system message is empty after trimming"}
	}
	return anthropic.MessageParam{
		Role:    anthropic.MessageParamRoleSystem,
		Content: blocks,
	}, nil
}

func userMessageParam(m aipapi.Message) (anthropic.MessageParam, error) {
	return userMessageParamWithCache(m, nil)
}

func userMessageParamWithCache(m aipapi.Message, marks map[int]anthropic.CacheControlEphemeralParam) (anthropic.MessageParam, error) {
	if len(m.Parts) == 1 && m.Parts[0].Kind == aipapi.PartText && strings.TrimSpace(m.Parts[0].Text) != "" {
		textArena := make([]anthropic.TextBlockParam, 1)
		textArena[0].Text = m.Parts[0].Text
		if cc, ok := marks[0]; ok {
			textArena[0].CacheControl = cc
		}
		return anthropic.NewUserMessage(anthropic.ContentBlockParamUnion{OfText: &textArena[0]}), nil
	}
	blocks, err := userPartsToBlocksWithCache(m.Parts, marks)
	if err != nil {
		return anthropic.MessageParam{}, fmt.Errorf("anthropic: user parts: %w", err)
	}
	return anthropic.NewUserMessage(blocks...), nil
}

func assistantMessageParam(m aipapi.Message) (anthropic.MessageParam, error) {
	return assistantMessageParamWithCache(m, nil)
}

func assistantMessageParamWithCache(m aipapi.Message, marks map[int]anthropic.CacheControlEphemeralParam) (anthropic.MessageParam, error) {
	blocks := make([]anthropic.ContentBlockParamUnion, 0, len(m.Parts))
	var textArena []anthropic.TextBlockParam
	textCount := 0
	for i, p := range m.Parts {
		switch p.Kind {
		case aipapi.PartText:
			if strings.TrimSpace(p.Text) == "" {
				continue
			}
			if textArena == nil {
				textArena = make([]anthropic.TextBlockParam, len(m.Parts))
			}
			tp := &textArena[textCount]
			textCount++
			tp.Text = p.Text
			if cc, ok := marks[i]; ok {
				tp.CacheControl = cc
			}
			blocks = append(blocks, anthropic.ContentBlockParamUnion{OfText: tp})
		case aipapi.PartReasoning:
			blk, err := reasoningPartToAnthropicBlock(p)
			if err != nil {
				return anthropic.MessageParam{}, err
			}
			blocks = append(blocks, blk)
		case aipapi.PartJSON:
			if strings.TrimSpace(p.ToolCallID) == "" || strings.TrimSpace(p.ToolName) == "" {
				return anthropic.MessageParam{}, fmt.Errorf("anthropic: assistant tool_use part requires tool_call_id and tool_name")
			}
			var input any
			if len(p.Content) > 0 {
				if err := jsoncodec.Unmarshal(p.Content, &input); err != nil {
					return anthropic.MessageParam{}, fmt.Errorf("anthropic: tool_use input: %w", err)
				}
			} else {
				input = map[string]any{}
			}
			blocks = append(blocks, anthropic.NewToolUseBlock(p.ToolCallID, input, p.ToolName))
		default:
			return anthropic.MessageParam{}, fmt.Errorf("anthropic: unsupported assistant part kind %q", p.Kind)
		}
	}
	if len(blocks) == 0 {
		return anthropic.MessageParam{}, fmt.Errorf("anthropic: assistant message is empty after trimming")
	}
	return anthropic.NewAssistantMessage(blocks...), nil
}

func reasoningPartToAnthropicBlock(p aipapi.Part) (anthropic.ContentBlockParamUnion, error) {
	if p.Reasoning == nil {
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("anthropic: reasoning part missing payload")
	}
	d := aipapi.NormalizeReasoningDialect(p.Reasoning.Dialect)
	switch d {
	case aipapi.ReasoningDialectAnthropicThinkingV1:
		if isUnsignedAnthropicThinking(p.Reasoning) {
			// Fail closed like every other unrepresentable reasoning part:
			// admission (ModelReplaySupport) is the only degradation path,
			// where the strip/reject is explicit and counted. Unsigned
			// thinking is never given a fabricated signature or downgraded
			// to visible text, and the error must not leak its content.
			return anthropic.ContentBlockParamUnion{}, fmt.Errorf("anthropic: unsigned thinking block not supported for anthropic replay")
		}
		return anthropic.NewThinkingBlock(p.Reasoning.Signature, p.Reasoning.Text), nil
	case aipapi.ReasoningDialectAnthropicRedactedThinkingV1:
		data := ""
		if len(p.Reasoning.Opaque) > 0 {
			var opaque struct {
				Type string `json:"type"`
				Data string `json:"data"`
			}
			if err := jsoncodec.Unmarshal(p.Reasoning.Opaque, &opaque); err != nil {
				return anthropic.ContentBlockParamUnion{}, fmt.Errorf("anthropic: redacted_thinking opaque: %w", err)
			}
			data = opaque.Data
		}
		return anthropic.NewRedactedThinkingBlock(data), nil
	default:
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("anthropic: reasoning dialect %q not supported for anthropic replay", d)
	}
}

func userPartsToBlocks(parts []aipapi.Part) ([]anthropic.ContentBlockParamUnion, error) {
	return userPartsToBlocksWithCache(parts, nil)
}

func userPartsToBlocksWithCache(parts []aipapi.Part, marks map[int]anthropic.CacheControlEphemeralParam) ([]anthropic.ContentBlockParamUnion, error) {
	out := make([]anthropic.ContentBlockParamUnion, 0, len(parts))
	var textArena []anthropic.TextBlockParam
	textCount := 0
	for i, p := range parts {
		switch p.Kind {
		case aipapi.PartText:
			if strings.TrimSpace(p.Text) == "" {
				continue
			}
			if textArena == nil {
				textArena = make([]anthropic.TextBlockParam, len(parts))
			}
			tp := &textArena[textCount]
			textCount++
			tp.Text = p.Text
			if cc, ok := marks[i]; ok {
				tp.CacheControl = cc
			}
			out = append(out, anthropic.ContentBlockParamUnion{OfText: tp})
		case aipapi.PartToolResult:
			blk, err := toolResultBlockFromPart(p)
			if err != nil {
				return nil, err
			}
			out = append(out, blk)
		case aipapi.PartImageRef:
			blk, err := imageBlockFromPart(p)
			if err != nil {
				return nil, err
			}
			out = append(out, blk)
		case aipapi.PartFileRef:
			blk, err := documentBlockFromPart(p)
			if err != nil {
				return nil, err
			}
			out = append(out, blk)
		default:
			return nil, fmt.Errorf("anthropic: unsupported part kind %q in user message", p.Kind)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("anthropic: user message has no mappable content blocks")
	}
	return out, nil
}

func toolResultBlockFromPart(p aipapi.Part) (anthropic.ContentBlockParamUnion, error) {
	if strings.TrimSpace(p.ToolCallID) == "" {
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("anthropic: tool_result requires tool_call_id")
	}
	content := p.Text
	if content == "" && len(p.Content) > 0 {
		content = string(p.Content)
		var text *string
		if err := jsoncodec.Unmarshal(p.Content, &text); err == nil && text != nil {
			content = *text
		}
	}
	result := anthropic.NewToolResultBlock(p.ToolCallID, content, false)
	if content == "" {
		result.OfToolResult.Content = nil
	}
	return result, nil
}

func imageBlockFromPart(p aipapi.Part) (anthropic.ContentBlockParamUnion, error) {
	ref := p.ImageRef
	if strings.HasPrefix(ref, "data:") {
		mime, b64, ok := aipapi.StripDataURLBase64(ref)
		if !ok {
			return anthropic.ContentBlockParamUnion{}, fmt.Errorf("anthropic: invalid data URL in image part")
		}
		_ = mime
		return anthropic.NewImageBlock(anthropic.Base64ImageSourceParam{
			Data:      b64,
			MediaType: anthropic.Base64ImageSourceMediaType(pickImageMediaType(mime, p.ImageMIME)),
		}), nil
	}
	if mediaurl.IsHTTP(ref) {
		return anthropic.NewImageBlock(anthropic.URLImageSourceParam{URL: ref}), nil
	}
	return anthropic.ContentBlockParamUnion{}, &aipapi.RejectError{Reason: "anthropic: imageRef must be a data URL or an HTTP or HTTPS URL"}
}

func pickImageMediaType(fromDataURL, fromPart string) string {
	if s := strings.TrimSpace(fromPart); s != "" {
		return s
	}
	return fromDataURL
}

func documentBlockFromPart(p aipapi.Part) (anthropic.ContentBlockParamUnion, error) {
	ref := p.FileRef
	if mediaurl.IsHTTP(ref) {
		return anthropic.NewDocumentBlock(anthropic.URLPDFSourceParam{URL: ref}), nil
	}
	if !strings.HasPrefix(ref, "data:") {
		return anthropic.ContentBlockParamUnion{}, &aipapi.RejectError{Reason: "anthropic: file part requires a data URL or an HTTP or HTTPS URL"}
	}
	mime, b64, ok := aipapi.StripDataURLBase64(ref)
	if !ok {
		return anthropic.ContentBlockParamUnion{}, fmt.Errorf("anthropic: invalid data URL in file part")
	}
	_ = mime
	// v1: PDF and similar via base64 application/pdf
	return anthropic.NewDocumentBlock(anthropic.Base64PDFSourceParam{
		Data: b64,
	}), nil
}

func buildTools(tools []aipapi.ToolDef) ([]anthropic.ToolUnionParam, error) {
	return buildToolsWithCache(tools, nil)
}

func buildToolsWithCache(tools []aipapi.ToolDef, marks map[int]anthropic.CacheControlEphemeralParam) ([]anthropic.ToolUnionParam, error) {
	out := make([]anthropic.ToolUnionParam, 0, len(tools))
	for i, t := range tools {
		schema, err := toolInputSchema(t)
		if err != nil {
			return nil, err
		}
		tool := anthropic.ToolParam{
			Name:        t.Name,
			InputSchema: schema,
		}
		if strings.TrimSpace(t.Description) != "" {
			tool.Description = param.NewOpt(t.Description)
		}
		tool.Strict = anthropic.Bool(true)
		if cc, ok := marks[i]; ok {
			tool.CacheControl = cc
		}
		out = append(out, anthropic.ToolUnionParam{OfTool: &tool})
	}
	return out, nil
}

func toolInputSchema(t aipapi.ToolDef) (anthropic.ToolInputSchemaParam, error) {
	if len(t.Parameters) == 0 {
		return anthropic.ToolInputSchemaParam{
			Type:       "object",
			Properties: map[string]any{},
		}, nil
	}
	var s anthropic.ToolInputSchemaParam
	if err := jsoncodec.Unmarshal(t.Parameters, &s); err != nil {
		return anthropic.ToolInputSchemaParam{}, fmt.Errorf("anthropic: tool %q parameters: %w", t.Name, err)
	}
	return s, nil
}

func toolChoiceUnion(call *aipapi.Call, nTools int) anthropic.ToolChoiceUnionParam {
	if nTools == 0 {
		return anthropic.ToolChoiceUnionParam{}
	}
	dpar := disableParallelToolUseOpt(call)
	mode := call.ToolChoice.Mode
	if mode == "" {
		mode = aipapi.ToolChoiceAuto
	}
	switch mode {
	case aipapi.ToolChoiceNone:
		n := anthropic.NewToolChoiceNoneParam()
		return anthropic.ToolChoiceUnionParam{OfNone: &n}
	case aipapi.ToolChoiceAny:
		a := anthropic.ToolChoiceAnyParam{DisableParallelToolUse: dpar}
		return anthropic.ToolChoiceUnionParam{OfAny: &a}
	case aipapi.ToolChoiceRequired:
		if call.ToolChoice.Name != "" {
			t := anthropic.ToolChoiceToolParam{
				Name:                   call.ToolChoice.Name,
				DisableParallelToolUse: dpar,
			}
			return anthropic.ToolChoiceUnionParam{OfTool: &t}
		}
		a := anthropic.ToolChoiceAnyParam{DisableParallelToolUse: dpar}
		return anthropic.ToolChoiceUnionParam{OfAny: &a}
	case aipapi.ToolChoiceAuto, "":
		fallthrough
	default:
		au := anthropic.ToolChoiceAutoParam{DisableParallelToolUse: dpar}
		return anthropic.ToolChoiceUnionParam{OfAuto: &au}
	}
}

// When ParallelToolCalls is false, set Anthropic disable_parallel_tool_use to true.
func disableParallelToolUseOpt(call *aipapi.Call) param.Opt[bool] {
	if call == nil || call.Options.ParallelToolCalls == nil {
		return param.Opt[bool]{}
	}
	if *call.Options.ParallelToolCalls {
		return param.Opt[bool]{}
	}
	return param.NewOpt(true)
}
