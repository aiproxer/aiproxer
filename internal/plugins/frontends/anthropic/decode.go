package anthropic

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/aiproxer/aiproxer/internal/capabilityfacts"
	"github.com/aiproxer/aiproxer/internal/core/jsonpresence"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/identitywire"
	frontendlimits "github.com/aiproxer/aiproxer/internal/plugins/frontends/limits"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openaiwire"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/toolprovenance"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/appmetadata"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Extension keys for round-trip metadata on the canonical call.
const (
	extModelJSONKey = "anthropic.model"
	// emptyContentBlocksMessage is the wire refusal text for a content array
	// that carries no blocks at all.
	emptyContentBlocksMessage = "anthropic: content blocks are empty"
	// messageOutputConfigKey is the per-message `output_config` key on an inline
	// system message. The request-level field is decoded separately: its `effort`
	// maps onto canonical generation options and its JSON schema format is carried for route negotiation.
	messageOutputConfigKey = "output_config"

	cacheControlWireKey       = "cache_control"
	cacheControlTypeField     = "type"
	cacheControlTTLField      = "ttl"
	cacheControlTypeEphemeral = "ephemeral"

	cacheControlClassTool           = "tool"
	cacheControlClassSystem         = "system"
	cacheControlClassMessageContent = "message_content"
)

var (
	// errEmptyContentBlocks is the refusal for a content array with no blocks.
	errEmptyContentBlocks = errors.New(emptyContentBlocksMessage)
	// errEmptySystemCarrier carries the same wire text but a distinct identity,
	// so the decoder can apply the empty_system_messages policy without changing
	// the refusal text operators already know.
	errEmptySystemCarrier = errors.New(emptyContentBlocksMessage)
	// errPerMessageControls refuses an inline system message that declares a
	// per-message control this frontend cannot forward, under the reject policy.
	errPerMessageControls = errors.New("anthropic: inline system message declares controls this frontend cannot forward")
	// errCacheControlBlock refuses a breakpoint declared in a structural
	// location this frontend cannot represent, under the reject policy.
	errCacheControlBlock = errors.New("anthropic: cache_control is not supported in this location")
)

// DecodeOptions configures decoding of a Messages API request.
type DecodeOptions struct {
	// RouteSelector is required (e.g. "stub:claude-3-5-haiku"); usually from X-AIP-Route header.
	RouteSelector string
	// AnthropicVersion is the optional anthropic-version header; empty means default for decode.
	AnthropicVersion string
	Headers          http.Header
	// HTTPHeaders carries configured header aliases; zero value uses defaults.
	HTTPHeaders              aipsdk.HTTPHeaders
	AllowBodySessionMetadata bool
	// syntaxValidated marks body as the unchanged bytes of a completed ingress
	// scan, so decode can skip validating them again.
	syntaxValidated bool
	// EmptySystemMessages is the operator policy for an inline `role: system`
	// message whose content array is empty. Empty means [EmptySystemMessagesServe].
	EmptySystemMessages string
	// PerMessageControls is the operator policy for an inline `role: system`
	// message that declares a per-message control this frontend cannot forward.
	// Empty means [PerMessageControlsServe].
	PerMessageControls string
	// CacheControlPolicy is the operator policy for cache controls this frontend
	// cannot represent. Empty means [CacheControlPolicyServe].
	CacheControlPolicy string
}

// DecodedMessage is the result of decoding POST /v1/messages JSON.
type DecodedMessage struct {
	DirectiveSourceMappingComplete bool
	Call                           *aipapi.Call
	Stream                         bool
	Model                          string
	// EmptySystemCarrier records how contentless inline system carriers were
	// handled, including every semantic the canonical call could not carry.
	EmptySystemCarrier EmptySystemCarrierReduction
	// RequestControls records request-level controls that could not be carried.
	RequestControls RequestControlReduction
	// ContentSystemControls records per-message controls dropped from served
	// content-bearing inline system messages.
	ContentSystemControls ContentSystemControlReduction
	// CacheControlBlocks records breakpoints found in structural locations.
	// Their content is never carried onto the canonical call.
	CacheControlBlocks CacheControlBlockReduction
}

// CacheControlBlockReduction counts unsupported cache_control breakpoints by
// the structural location that declared them. Only presence is retained.
type CacheControlBlockReduction struct {
	Tool           int
	System         int
	MessageContent int

	messageBreakpointDropped bool
}

// Applied reports whether any structural breakpoint was found.
func (r CacheControlBlockReduction) Applied() bool {
	return r.Tool > 0 || r.System > 0 || r.MessageContent > 0
}

// ClassCounts returns the bounded location classes in a fixed order.
func (r CacheControlBlockReduction) ClassCounts() []ReductionClassCount {
	out := make([]ReductionClassCount, 0, 3)
	if r.Tool > 0 {
		out = append(out, ReductionClassCount{Class: cacheControlClassTool, Count: r.Tool})
	}
	if r.System > 0 {
		out = append(out, ReductionClassCount{Class: cacheControlClassSystem, Count: r.System})
	}
	if r.MessageContent > 0 {
		out = append(out, ReductionClassCount{Class: cacheControlClassMessageContent, Count: r.MessageContent})
	}
	return out
}

type wireCreate struct {
	Model         jsoncodec.RawMessage   `json:"model"`
	MaxTokens     int                    `json:"max_tokens"`
	Messages      []jsoncodec.RawMessage `json:"messages"`
	Stream        bool                   `json:"stream"`
	System        jsoncodec.RawMessage   `json:"system"`
	Metadata      jsoncodec.RawMessage   `json:"metadata"`
	Temperature   *float64               `json:"temperature"`
	TopP          *float64               `json:"top_p"`
	TopK          jsoncodec.RawMessage   `json:"top_k"`
	StopSequences []string               `json:"stop_sequences"`
	Thinking      *wireThinking          `json:"thinking"`
	Tools         jsoncodec.RawMessage   `json:"tools"`
	ToolChoice    jsoncodec.RawMessage   `json:"tool_choice"`
	OutputConfig  jsoncodec.RawMessage   `json:"output_config"`
	CacheControl  wireCacheControl       `json:"cache_control"`
}

// DecodeMessageRequest maps Anthropic Messages JSON into a canonical call.
func DecodeMessageRequest(body []byte, opts DecodeOptions) (*DecodedMessage, error) {
	return decodeMessageRequest(body, opts, func() bool { return toolprovenance.ValidCarrier(body) })
}

func decodeMessageRequest(body []byte, opts DecodeOptions, validCarrier func() bool) (*DecodedMessage, error) {
	sel := strings.TrimSpace(opts.RouteSelector)
	if sel == "" {
		return nil, errors.New("anthropic: route selector is required: send a model with a route prefix (for example \"backend:model\")")
	}
	var w wireCreate
	unmarshal := jsoncodec.Unmarshal
	if opts.syntaxValidated {
		unmarshal = jsoncodec.UnmarshalValidated
	}
	if err := unmarshal(body, &w); err != nil {
		return nil, fmt.Errorf("anthropic: invalid json: %w", err)
	}
	topK, thinking, err := parseGenerationControls(w, opts.AnthropicVersion)
	if err != nil {
		return nil, err
	}
	modelBody := routeselect.ModelFromBody
	if opts.syntaxValidated {
		modelBody = routeselect.ModelFromValidatedBody
	}
	model, err := modelBody(body)
	if err != nil {
		return nil, fmt.Errorf("anthropic: invalid json: %w", err)
	}
	if model == "" {
		return nil, errors.New("anthropic: model is required")
	}
	if w.MaxTokens <= 0 {
		return nil, errors.New("anthropic: max_tokens is required and must be positive")
	}
	if len(w.Messages) == 0 {
		return nil, errors.New("anthropic: messages is required")
	}
	if err := frontendlimits.Count("messages", len(w.Messages), frontendlimits.MaxMessages); err != nil {
		return nil, fmt.Errorf("anthropic: %w", err)
	}
	cachePolicy, err := normalizeCacheControlPolicy(opts.CacheControlPolicy)
	if err != nil {
		return nil, err
	}

	instructions, err := parseSystem(w.System)
	if err != nil {
		return nil, fmt.Errorf("anthropic: system: %w", err)
	}
	emptyPolicy, err := normalizeEmptySystemMessagesPolicy(opts.EmptySystemMessages)
	if err != nil {
		return nil, err
	}
	perMessagePolicy, err := normalizePerMessageControlsPolicy(opts.PerMessageControls)
	if err != nil {
		return nil, err
	}
	msgs, messageIndex, reduction, contentControls, err := parseAnthropicMessages(w.Messages, emptyPolicy == EmptySystemMessagesServe, perMessagePolicy == PerMessageControlsReject)
	if err != nil {
		return nil, fmt.Errorf("anthropic: messages: %w", err)
	}
	tools, strictTools, err := parseTools(w.Tools)
	if err != nil {
		return nil, fmt.Errorf("anthropic: tools: %w", err)
	}
	toolChoice, err := parseToolChoice(w.ToolChoice)
	if err != nil {
		return nil, fmt.Errorf("anthropic: tool_choice: %w", err)
	}
	if len(tools) > 0 && !validCarrier() {
		toolprovenance.InvalidateCarrier(tools)
	}
	anchors, blocks, err := extractOrderedCacheBreakpoints(w, instructions, msgs, tools, messageIndex)
	if err != nil {
		return nil, err
	}
	if cachePolicy == CacheControlPolicyReject && blocks.Applied() {
		return nil, errCacheControlBlock
	}

	modelRaw, err := jsoncodec.Marshal(model)
	if err != nil {
		return nil, fmt.Errorf("anthropic: marshal model extension: %w", err)
	}
	ext := map[string]jsoncodec.RawMessage{extModelJSONKey: modelRaw}
	if len(strictTools) != 0 {
		raw, err := jsoncodec.Marshal(strictTools)
		if err != nil {
			return nil, err
		}
		ext[capabilityfacts.AnthropicStrictTools] = raw
	}

	maxOut := w.MaxTokens
	call := &aipapi.Call{
		Route:        aipapi.RouteIntent{Selector: sel},
		Instructions: instructions,
		Messages:     msgs,
		Tools:        tools,
		ToolChoice:   toolChoice,
		Extensions:   ext,
		Invocation: aipapi.Invocation{
			Operation:    aipapi.OperationAnthropicMessages,
			DeliveryMode: aipapi.DeliveryModeFromClientStream(w.Stream),
		},
		Options: aipapi.GenerationOptions{
			Temperature:     w.Temperature,
			TopP:            w.TopP,
			TopK:            topK,
			StopSequences:   w.StopSequences,
			Thinking:        thinking,
			MaxOutputTokens: &maxOut,
		},
	}
	requestControls := applyRequestOutputConfig(w.OutputConfig, call)
	var metadata map[string]string
	if jsonpresence.IsPresentNonNullJSON(w.Metadata) {
		if err := jsoncodec.UnmarshalValidated(w.Metadata, &metadata); err != nil {
			metadata = nil
		}
	}
	if err := frontendlimits.Count("metadata", len(metadata), frontendlimits.MaxMetadata); err != nil {
		return nil, fmt.Errorf("anthropic: %w", err)
	}
	appmetadata.Capture(ext, appmetadata.Anthropic, metadata)
	if err := sessionwire.ApplyRequestSession(&call.Session, opts.Headers, opts.HTTPHeaders, metadata, opts.AllowBodySessionMetadata); err != nil {
		return nil, fmt.Errorf("anthropic: %w", err)
	}
	if opts.Headers != nil {
		identitywire.CaptureClientUserAgent(&call.Invocation, opts.Headers)
	}
	if err := sessionwire.ApplyWorkspaceHint(call, opts.Headers, opts.HTTPHeaders); err != nil {
		return nil, fmt.Errorf("anthropic: %w", err)
	}
	if w.CacheControl.ttl != "" {
		ext, err := aipapi.NewAutomaticCacheControl(w.CacheControl.ttl)
		if err != nil {
			return nil, fmt.Errorf("anthropic: cache_control: %w", err)
		}
		call.SemanticExtensions = append(call.SemanticExtensions, ext)
	}
	if len(anchors) > 0 {
		ext, err := aipapi.NewOrderedCacheBreakpoints(anchors)
		if err != nil {
			return nil, fmt.Errorf("anthropic: cache_control: %w", err)
		}
		call.SemanticExtensions = append(call.SemanticExtensions, ext)
		if err := aipapi.ValidateOrderedCacheBreakpoints(*call); err != nil {
			return nil, errOrderedCacheLayout
		}
	}
	return &DecodedMessage{
		DirectiveSourceMappingComplete: len(msgs) == len(w.Messages), Call: call,
		Stream:                w.Stream,
		Model:                 model,
		EmptySystemCarrier:    reduction,
		RequestControls:       requestControls,
		ContentSystemControls: contentControls,
		CacheControlBlocks:    blocks,
	}, nil
}

type wireCacheControl struct {
	ttl  aipapi.AutomaticCacheTTL
	seen bool
}

func (w *wireCacheControl) UnmarshalJSON(raw []byte) error {
	if w.seen {
		return errors.New("anthropic: cache_control is duplicated")
	}
	w.seen = true
	ttl, err := parseAutomaticCacheControl(raw)
	if err == nil {
		w.ttl = ttl
	}
	return err
}

func parseAutomaticCacheControl(raw jsoncodec.RawMessage) (aipapi.AutomaticCacheTTL, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return "", nil
	}
	if err := frontendlimits.Bytes("cache_control", len(raw), frontendlimits.MaxRawJSONPayload); err != nil {
		return "", fmt.Errorf("anthropic: %w", err)
	}
	dec := jsoncodec.NewDecoder(bytes.NewReader(raw))
	token, err := dec.Token()
	if err != nil {
		return "", errors.New("anthropic: cache_control must be an object")
	}
	if delim, ok := token.(jsoncodec.Delim); !ok || delim != '{' {
		return "", errors.New("anthropic: cache_control must be an object")
	}
	fields := make(map[string]jsoncodec.RawMessage, 2)
	for dec.More() {
		token, err = dec.Token()
		if err != nil {
			return "", errors.New("anthropic: cache_control has an invalid field")
		}
		key, ok := token.(string)
		if !ok {
			return "", errors.New("anthropic: cache_control has an invalid field")
		}
		if key != cacheControlTypeField && key != cacheControlTTLField {
			return "", errors.New("anthropic: cache_control has an unknown field")
		}
		if _, duplicate := fields[key]; duplicate {
			return "", fmt.Errorf("anthropic: cache_control.%s is duplicated", key)
		}
		var value jsoncodec.RawMessage
		if err := dec.Decode(&value); err != nil {
			return "", errors.New("anthropic: cache_control has an invalid field")
		}
		fields[key] = value
	}
	typeRaw, ok := fields[cacheControlTypeField]
	if !ok {
		return "", errors.New("anthropic: cache_control.type is required")
	}
	var directiveType string
	if jsoncodec.UnmarshalValidated(typeRaw, &directiveType) != nil || directiveType != cacheControlTypeEphemeral {
		return "", errors.New("anthropic: cache_control.type must be ephemeral")
	}
	ttlRaw, ok := fields[cacheControlTTLField]
	if !ok {
		return aipapi.AutomaticCacheTTLDefault, nil
	}
	if jsonpresence.IsAbsentOrJSONNull(ttlRaw) {
		return "", errors.New("anthropic: cache_control.ttl is invalid")
	}
	var ttl string
	if jsoncodec.UnmarshalValidated(ttlRaw, &ttl) != nil {
		return "", errors.New("anthropic: cache_control.ttl is invalid")
	}
	switch aipapi.AutomaticCacheTTL(ttl) {
	case aipapi.AutomaticCacheTTL5m, aipapi.AutomaticCacheTTL1h:
		return aipapi.AutomaticCacheTTL(ttl), nil
	default:
		return "", errors.New("anthropic: cache_control.ttl is invalid")
	}
}

func parseSystem(raw jsoncodec.RawMessage) ([]aipapi.Message, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return nil, nil
	}
	// Plain string system prompt.
	var s string
	if err := jsoncodec.UnmarshalValidated(raw, &s); err == nil && strings.TrimSpace(s) != "" {
		return []aipapi.Message{{
			Role:  aipapi.RoleSystem,
			Parts: []aipapi.Part{aipapi.TextPart(s)},
		}}, nil
	}
	// Array of content blocks (text only for v1 subset).
	var blocks []jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(raw, &blocks); err != nil {
		return nil, fmt.Errorf("anthropic: system: %w", err)
	}
	if err := frontendlimits.Count("system", len(blocks), frontendlimits.MaxParts); err != nil {
		return nil, err
	}
	parts := make([]aipapi.Part, 0, len(blocks))
	for i, blk := range blocks {
		p, err := parseContentBlock(blk)
		if err != nil {
			return nil, fmt.Errorf("anthropic: system block[%d]: %w", i, err)
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return nil, nil
	}
	return []aipapi.Message{{Role: aipapi.RoleSystem, Parts: parts}}, nil
}

func parseAnthropicMessages(raw []jsoncodec.RawMessage, serveEmptySystem, rejectControls bool) ([]aipapi.Message, []int, EmptySystemCarrierReduction, ContentSystemControlReduction, error) {
	out := make([]aipapi.Message, 0, len(raw))
	// Served empty system carriers are removed from out; a raw wire index is
	// not a canonical message index. Keep the mapping so block breakpoints
	// bind to the canonical content they were authored on.
	messageIndex := make([]int, len(raw))
	for i := range messageIndex {
		messageIndex[i] = -1
	}
	var reduction EmptySystemCarrierReduction
	var contentControls ContentSystemControlReduction
	firstCarrier := 0
	for i, it := range raw {
		m, facts, err := parseAnthropicMessage(it)
		if err != nil {
			if errors.Is(err, errEmptySystemCarrier) && serveEmptySystem {
				// Serving the turn requires removing the carrier. The message
				// holds no instruction text, but any per-turn control it declares
				// is real semantics this frontend does not forward, so each class
				// is counted instead of being called loss-free.
				if rejectControls && facts.declaresAny() {
					return nil, nil, EmptySystemCarrierReduction{}, ContentSystemControlReduction{}, fmt.Errorf("anthropic: messages[%d]: %w", i, errPerMessageControls)
				}
				if reduction.EmptyContent == 0 {
					firstCarrier = i
				}
				reduction.EmptyContent++
				if facts.perTurnEffort {
					reduction.PerTurnEffort++
					reduction.perTurnEffortDropped = reduction.perTurnEffortDropped || facts.knownPerTurnEffort
				}
				if facts.otherFields {
					reduction.MessageFields++
				}
				continue
			}
			return nil, nil, EmptySystemCarrierReduction{}, ContentSystemControlReduction{}, fmt.Errorf("anthropic: messages[%d]: %w", i, err)
		}
		if m.Role == aipapi.RoleSystem && facts.declaresAny() {
			if rejectControls {
				return nil, nil, EmptySystemCarrierReduction{}, ContentSystemControlReduction{}, fmt.Errorf("anthropic: messages[%d]: %w", i, errPerMessageControls)
			}
			if facts.perTurnEffort {
				contentControls.PerTurnEffort++
				contentControls.perTurnEffortDropped = contentControls.perTurnEffortDropped || facts.knownPerTurnEffort
			}
			if facts.otherFields {
				contentControls.MessageFields++
				contentControls.clearAtDropped = contentControls.clearAtDropped || facts.clearAtEligible
			}
		}
		messageIndex[i] = len(out)
		out = append(out, m)
	}
	if len(out) == 0 {
		// Removing contentless carriers cannot leave a request with no
		// content-bearing turn; keep the historical refusal for that
		// pathological body instead of inventing a turn.
		return nil, nil, EmptySystemCarrierReduction{}, ContentSystemControlReduction{}, fmt.Errorf("anthropic: messages[%d]: %w", firstCarrier, errEmptyContentBlocks)
	}
	return out, messageIndex, reduction, contentControls, nil
}

func parseAnthropicMessage(raw jsoncodec.RawMessage) (aipapi.Message, inlineSystemControlFacts, error) {
	var probe struct {
		Role    string               `json:"role"`
		Content jsoncodec.RawMessage `json:"content"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &probe); err != nil {
		return aipapi.Message{}, inlineSystemControlFacts{}, err
	}
	role, err := mapAnthropicRole(probe.Role)
	if err != nil {
		return aipapi.Message{}, inlineSystemControlFacts{}, err
	}
	parts, err := parseMessageContent(probe.Content)
	if err != nil {
		if role == aipapi.RoleSystem && errors.Is(err, errEmptyContentBlocks) {
			// The role is the only fact that distinguishes a contentless
			// instruction carrier from an empty conversation turn. Only the
			// former has a defined reduction, and the facts it declares are
			// what make that reduction explicit instead of silent.
			facts, ferr := emptySystemCarrierDeclaredFacts(raw)
			if ferr != nil {
				return aipapi.Message{}, inlineSystemControlFacts{}, ferr
			}
			return aipapi.Message{}, facts, errEmptySystemCarrier
		}
		return aipapi.Message{}, inlineSystemControlFacts{}, err
	}
	var facts inlineSystemControlFacts
	if role == aipapi.RoleSystem {
		facts = declaredInlineSystemControls(raw)
	}
	return aipapi.Message{Role: role, Parts: parts}, facts, nil
}

// emptySystemCarrierDeclaredFacts reports which per-message controls a
// contentless inline system message declares. It keeps the historical refusal
// for a carrier whose `output_config` is not an object; a served content-bearing
// message must never gain that refusal, so it uses declaredInlineSystemControls.
func emptySystemCarrierDeclaredFacts(raw jsoncodec.RawMessage) (inlineSystemControlFacts, error) {
	var probe map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(raw, &probe); err != nil {
		return inlineSystemControlFacts{}, err
	}
	if rawOutputConfig, ok := probe[messageOutputConfigKey]; ok && !jsonpresence.IsAbsentOrJSONNull(rawOutputConfig) {
		var fields map[string]jsoncodec.RawMessage
		if err := jsoncodec.UnmarshalValidated(rawOutputConfig, &fields); err != nil {
			return inlineSystemControlFacts{}, fmt.Errorf("anthropic: output_config: %w", err)
		}
	}
	return declaredInlineSystemControls(raw), nil
}

// declaredInlineSystemControls reports which per-message controls an inline
// system message declares. Only presence is retained: no effort value, no other
// field value, and no client text leaves this function. A malformed
// `output_config` is itself an unmodelled field, never a refusal.
func declaredInlineSystemControls(raw jsoncodec.RawMessage) inlineSystemControlFacts {
	var probe map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(raw, &probe); err != nil {
		return inlineSystemControlFacts{otherFields: true}
	}
	var facts inlineSystemControlFacts
	var clearAt string
	turnScoped := jsoncodec.UnmarshalValidated(probe["clear_at"], &clearAt) == nil && clearAt == "next_user_message"
	rawOutputConfig, hasOutputConfig := probe[messageOutputConfigKey]
	facts.clearAtEligible = turnScoped && !hasOutputConfig && isTurnScopedSystemContent(probe[fieldContent])
	for key := range probe {
		switch key {
		case fieldRole, fieldContent, messageOutputConfigKey:
		default:
			// `clear_at` lands here too: a per-message rendering lifetime this
			// frontend does not model, so it is reported as an unforwarded field.
			facts.otherFields = true
		}
	}
	if jsonpresence.IsAbsentOrJSONNull(rawOutputConfig) {
		return facts
	}
	var fields map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(rawOutputConfig, &fields); err != nil {
		facts.otherFields = true
		return facts
	}
	for key := range fields {
		switch key {
		case perTurnEffortFieldKey:
		default:
			// `format` is top-level only per the vendor schema, so any sibling
			// field is outside what this frontend models.
			facts.otherFields = true
		}
	}
	if raw, ok := fields[perTurnEffortFieldKey]; ok && !jsonpresence.IsAbsentOrJSONNull(raw) {
		var effort string
		if jsoncodec.UnmarshalValidated(raw, &effort) != nil {
			facts.otherFields = true
			return facts
		}
		facts.perTurnEffort = true
		if !turnScoped {
			switch effort {
			case "low", "medium", "high", "xhigh", "max":
				facts.knownPerTurnEffort = true
			}
		}
	}
	return facts
}

func isTurnScopedSystemContent(raw jsoncodec.RawMessage) bool {
	if isNonemptyText(raw) {
		return true
	}
	blocks := rawObjectArray(raw)
	for _, rawBlock := range blocks {
		fields, err := decodeObjectFields(rawBlock)
		if err != nil || blockType(fields) != "text" || !isNonemptyText(fields["text"]) {
			return false
		}
		if _, hasCacheControl := fields[cacheControlWireKey]; hasCacheControl {
			return false
		}
	}
	return len(blocks) > 0
}

func isNonemptyText(raw jsoncodec.RawMessage) bool {
	var text string
	return jsoncodec.UnmarshalValidated(raw, &text) == nil && strings.TrimSpace(text) != ""
}

// applyRequestOutputConfig carries `output_config.effort` onto the canonical
// generation options and reports every request-level control it cannot carry.
// It never fails: a malformed value is reported, not rejected, so a body the
// baseline served stays served.
func applyRequestOutputConfig(raw jsoncodec.RawMessage, call *aipapi.Call) RequestControlReduction {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return RequestControlReduction{}
	}
	var fields map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(raw, &fields); err != nil {
		return RequestControlReduction{FieldsNotForwarded: 1}
	}
	var reduction RequestControlReduction
	for key, value := range fields {
		if key != perTurnEffortFieldKey {
			if key == "format" {
				format, err := decodeObjectFields(value)
				var formatType string
				if err == nil && jsoncodec.UnmarshalValidated(format["type"], &formatType) == nil &&
					formatType == "json_schema" &&
					bytes.HasPrefix(bytes.TrimSpace(format["schema"]), []byte("{")) {
					call.Extensions[capabilityfacts.AnthropicOutputFormat] = value
					continue
				}
			}
			reduction.FieldsNotForwarded++
			continue
		}
		if jsonpresence.IsAbsentOrJSONNull(value) {
			continue
		}
		var effort string
		if err := jsoncodec.UnmarshalValidated(value, &effort); err != nil || strings.TrimSpace(effort) == "" {
			reduction.EffortNotForwarded++
			continue
		}
		call.Options.ReasoningEffort = strings.TrimSpace(effort)
	}
	return reduction
}

func mapAnthropicRole(r string) (aipapi.Role, error) {
	switch strings.TrimSpace(r) {
	case "user":
		return aipapi.RoleUser, nil
	case "assistant":
		return aipapi.RoleAssistant, nil
	case "system":
		// Stock worker histories carry inline instructions. Keep their role and
		// position; hoisting them into top-level instructions would reorder history.
		return aipapi.RoleSystem, nil
	default:
		return "", fmt.Errorf("anthropic: unsupported message role %q", r)
	}
}

func parseMessageContent(raw jsoncodec.RawMessage) ([]aipapi.Part, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return nil, errors.New("anthropic: message content is required")
	}
	// Shorthand string content.
	var s string
	if err := jsoncodec.UnmarshalValidated(raw, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, errors.New("anthropic: empty text content")
		}
		return []aipapi.Part{aipapi.TextPart(s)}, nil
	}
	var blocks []jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(raw, &blocks); err != nil {
		return nil, fmt.Errorf("anthropic: content: %w", err)
	}
	if err := frontendlimits.Count("content", len(blocks), frontendlimits.MaxParts); err != nil {
		return nil, err
	}
	out := make([]aipapi.Part, 0, len(blocks))
	for i, blk := range blocks {
		p, err := parseContentBlock(blk)
		if err != nil {
			return nil, fmt.Errorf("anthropic: content[%d]: %w", i, err)
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, errEmptyContentBlocks
	}
	return out, nil
}

func parseToolResultBlock(blk jsoncodec.RawMessage) (aipapi.Part, error) {
	var w struct {
		ToolUseID string               `json:"tool_use_id"`
		Content   jsoncodec.RawMessage `json:"content"`
	}
	if err := jsoncodec.UnmarshalValidated(blk, &w); err != nil {
		return aipapi.Part{}, err
	}
	if strings.TrimSpace(w.ToolUseID) == "" {
		return aipapi.Part{}, errors.New("anthropic: tool_result requires tool_use_id")
	}
	// Content may be a string or array of text blocks; flatten to plain text.
	var resultText string
	if jsonpresence.IsPresentNonNullJSON(w.Content) {
		if err := frontendlimits.Bytes("tool_result.content", len(w.Content), frontendlimits.MaxRawJSONPayload); err != nil {
			return aipapi.Part{}, err
		}
		var s string
		if err := jsoncodec.UnmarshalValidated(w.Content, &s); err == nil {
			resultText = s
		} else {
			var blocks []jsoncodec.RawMessage
			if err := jsoncodec.UnmarshalValidated(w.Content, &blocks); err == nil {
				var sb strings.Builder
				for _, b := range blocks {
					var tb struct {
						Type string `json:"type"`
						Text string `json:"text"`
					}
					if err := jsoncodec.UnmarshalValidated(b, &tb); err == nil && tb.Type == "text" {
						sb.WriteString(tb.Text)
					}
				}
				resultText = sb.String()
			}
		}
	}
	return aipapi.Part{
		Kind:       aipapi.PartToolResult,
		ToolCallID: w.ToolUseID,
		Text:       resultText,
	}, nil
}

func parseToolUseBlock(blk jsoncodec.RawMessage) (aipapi.Part, error) {
	var w struct {
		ID    string               `json:"id"`
		Name  string               `json:"name"`
		Input jsoncodec.RawMessage `json:"input"`
	}
	if err := jsoncodec.UnmarshalValidated(blk, &w); err != nil {
		return aipapi.Part{}, err
	}
	if strings.TrimSpace(w.ID) == "" {
		return aipapi.Part{}, errors.New("anthropic: tool_use requires id")
	}
	if strings.TrimSpace(w.Name) == "" {
		return aipapi.Part{}, errors.New("anthropic: tool_use requires name")
	}
	input := w.Input
	if len(input) == 0 {
		input = jsoncodec.RawMessage(`{}`)
	}
	if err := frontendlimits.Bytes("tool_use.input", len(input), frontendlimits.MaxRawJSONPayload); err != nil {
		return aipapi.Part{}, err
	}
	return aipapi.Part{
		Kind:       aipapi.PartJSON,
		ToolCallID: w.ID,
		ToolName:   w.Name,
		Content:    input,
	}, nil
}

func parseMediaBlock(blk jsoncodec.RawMessage, kind string) (aipapi.Part, error) {
	var wire struct {
		Source struct {
			Type      string `json:"type"`
			MediaType string `json:"media_type"`
			Data      string `json:"data"`
			URL       string `json:"url"`
		} `json:"source"`
	}
	if err := jsoncodec.UnmarshalValidated(blk, &wire); err != nil {
		return aipapi.Part{}, err
	}
	source := wire.Source
	switch source.Type {
	case "url":
		u, err := url.Parse(source.URL)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return aipapi.Part{}, frontendpipe.DecodeFieldError(kind + " source.url must be an absolute HTTP or HTTPS URL")
		}
		if kind == "image" {
			return aipapi.Part{Kind: aipapi.PartImageRef, ImageRef: source.URL}, nil
		}
		return aipapi.FilePart(source.URL, "application/pdf", "document.pdf"), nil
	case "base64":
		data := strings.TrimSpace(source.Data)
		if data == "" {
			return aipapi.Part{}, frontendpipe.DecodeFieldError(kind + " source.data is required for a base64 source")
		}
		if err := frontendlimits.StringBytes(kind+" source.data", data, frontendlimits.MaxBase64Data); err != nil {
			return aipapi.Part{}, err
		}
		mime := strings.TrimSpace(source.MediaType)
		if kind == "image" {
			if mime == "" {
				mime = "image/png"
			}
			ref := "data:" + mime + ";base64," + data
			return aipapi.Part{Kind: aipapi.PartImageRef, ImageRef: ref, ImageMIME: mime}, nil
		}
		if mime == "" {
			mime = "application/pdf"
		}
		name := "document"
		if mime == "application/pdf" {
			name = "document.pdf"
		}
		return aipapi.FilePart("data:"+mime+";base64,"+data, mime, name), nil
	case "file", "text", "content":
		return aipapi.Part{}, frontendpipe.DecodeFieldError(fmt.Sprintf("%s source.type %q is not supported", kind, source.Type))
	default:
		return aipapi.Part{}, frontendpipe.DecodeFieldError(kind + " source.type must be base64 or url")
	}
}

func parseTextBlock(blk jsoncodec.RawMessage) (aipapi.Part, error) {
	var s struct {
		Text string `json:"text"`
	}
	if err := jsoncodec.UnmarshalValidated(blk, &s); err != nil {
		return aipapi.Part{}, err
	}
	t := strings.TrimSpace(s.Text)
	if t == "" {
		return aipapi.Part{}, errors.New("anthropic: text block requires text")
	}
	return aipapi.TextPart(t), nil
}

func parseContentBlock(blk jsoncodec.RawMessage) (aipapi.Part, error) {
	var probe struct {
		Type string `json:"type"`
	}
	if err := jsoncodec.UnmarshalValidated(blk, &probe); err != nil {
		return aipapi.Part{}, err
	}
	switch probe.Type {
	case "text":
		return parseTextBlock(blk)
	case "image":
		return parseMediaBlock(blk, "image")
	case "document":
		return parseMediaBlock(blk, "document")
	case "tool_use":
		return parseToolUseBlock(blk)
	case "tool_result":
		return parseToolResultBlock(blk)
	case "thinking":
		return parseThinkingBlock(blk)
	case "redacted_thinking":
		return parseRedactedThinkingBlock(blk)
	default:
		return aipapi.Part{}, frontendpipe.DecodeFieldError("unsupported content block type")
	}
}

func parseThinkingBlock(blk jsoncodec.RawMessage) (aipapi.Part, error) {
	var w struct {
		Thinking  string `json:"thinking"`
		Signature string `json:"signature"`
	}
	if err := jsoncodec.UnmarshalValidated(blk, &w); err != nil {
		return aipapi.Part{}, err
	}
	thinking := w.Thinking
	if err := frontendlimits.StringBytes("thinking", thinking, aipapi.MaxReasoningTextBytes); err != nil {
		return aipapi.Part{}, err
	}
	if err := frontendlimits.StringBytes("thinking.signature", w.Signature, aipapi.MaxReasoningSignatureBytes); err != nil {
		return aipapi.Part{}, err
	}
	if strings.TrimSpace(thinking) == "" && strings.TrimSpace(w.Signature) == "" {
		return aipapi.Part{}, errors.New("anthropic: thinking block requires thinking or signature")
	}
	return aipapi.Part{
		Kind: aipapi.PartReasoning,
		Reasoning: &aipapi.ReasoningPart{
			Dialect:   aipapi.ReasoningDialectAnthropicThinkingV1,
			Text:      thinking,
			Signature: w.Signature,
		},
	}, nil
}

func parseRedactedThinkingBlock(blk jsoncodec.RawMessage) (aipapi.Part, error) {
	var w struct {
		Data string `json:"data"`
	}
	if err := jsoncodec.UnmarshalValidated(blk, &w); err != nil {
		return aipapi.Part{}, err
	}
	if err := frontendlimits.StringBytes("redacted_thinking.data", w.Data, aipapi.MaxReasoningOpaqueBytes); err != nil {
		return aipapi.Part{}, err
	}
	opaque, err := jsoncodec.Marshal(map[string]string{
		"type": "redacted_thinking",
		"data": w.Data,
	})
	if err != nil {
		return aipapi.Part{}, fmt.Errorf("anthropic: redacted_thinking opaque: %w", err)
	}
	return aipapi.Part{
		Kind: aipapi.PartReasoning,
		Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectAnthropicRedactedThinkingV1,
			Opaque:  opaque,
		},
	}, nil
}

func parseTools(raw jsoncodec.RawMessage) ([]aipapi.ToolDef, []string, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return nil, nil, nil
	}
	var items []jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(raw, &items); err != nil {
		return nil, nil, fmt.Errorf("anthropic: tools: %w", err)
	}
	if err := frontendlimits.Count("tools", len(items), frontendlimits.MaxTools); err != nil {
		return nil, nil, err
	}
	out := make([]aipapi.ToolDef, 0, len(items))
	var strict []string
	for i, it := range items {
		original := toolprovenance.Capture(it)
		var w struct {
			Strict      bool                 `json:"strict"`
			Name        string               `json:"name"`
			Description string               `json:"description"`
			InputSchema jsoncodec.RawMessage `json:"input_schema"`
		}
		if err := jsoncodec.UnmarshalValidated(it, &w); err != nil {
			return nil, nil, fmt.Errorf("anthropic: tools[%d]: %w", i, err)
		}
		if strings.TrimSpace(w.Name) == "" {
			return nil, nil, fmt.Errorf("anthropic: tools[%d]: name is required", i)
		}
		params := w.InputSchema
		if len(params) == 0 {
			params = jsoncodec.RawMessage(`{}`)
		}
		if err := frontendlimits.Bytes("input_schema", len(params), frontendlimits.MaxToolSchema); err != nil {
			return nil, nil, fmt.Errorf("anthropic: tools[%d]: %w", i, err)
		}
		if w.Strict {
			strict = append(strict, w.Name)
		}
		out = append(out, aipapi.ToolDef{
			Name:                w.Name,
			Description:         w.Description,
			Parameters:          params,
			OriginalDeclaration: original.Function(false, false, "input_schema"),
		})
	}
	return out, strict, nil
}

func parseToolChoice(raw jsoncodec.RawMessage) (aipapi.ToolChoice, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return aipapi.ToolChoice{Mode: aipapi.ToolChoiceAuto}, nil
	}
	var s string
	if err := jsoncodec.UnmarshalValidated(raw, &s); err == nil {
		switch strings.TrimSpace(s) {
		case "", "auto":
			return aipapi.ToolChoice{Mode: aipapi.ToolChoiceAuto}, nil
		case "none":
			return aipapi.ToolChoice{Mode: aipapi.ToolChoiceNone}, nil
		case "any":
			return aipapi.ToolChoice{Mode: aipapi.ToolChoiceAny}, nil
		default:
			return aipapi.ToolChoice{}, fmt.Errorf("anthropic: unsupported tool_choice string %q", s)
		}
	}
	var obj struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &obj); err != nil {
		return aipapi.ToolChoice{}, fmt.Errorf("anthropic: tool_choice: %w", err)
	}
	switch obj.Type {
	case "auto", "":
		return aipapi.ToolChoice{Mode: aipapi.ToolChoiceAuto}, nil
	case "none":
		return aipapi.ToolChoice{Mode: aipapi.ToolChoiceNone}, nil
	case "any":
		return aipapi.ToolChoice{Mode: aipapi.ToolChoiceAny}, nil
	case "tool":
		if strings.TrimSpace(obj.Name) == "" {
			return aipapi.ToolChoice{}, errors.New("anthropic: tool_choice tool requires name")
		}
		return aipapi.ToolChoice{Mode: aipapi.ToolChoiceRequired, Name: obj.Name}, nil
	default:
		return aipapi.ToolChoice{}, fmt.Errorf("anthropic: unsupported tool_choice type %q", obj.Type)
	}
}

// ModelFromCall returns the wire model string stored during decode.
func ModelFromCall(c *aipapi.Call) string {
	return openaiwire.ModelFromExtensions(c, extModelJSONKey)
}
