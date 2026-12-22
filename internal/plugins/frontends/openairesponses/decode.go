package openairesponses

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/jsonpresence"
	"github.com/aiproxer/aiproxer/internal/core/jsonshape"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	sharedjson "github.com/aiproxer/aiproxer/internal/jsonshape"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/identitywire"
	frontendlimits "github.com/aiproxer/aiproxer/internal/plugins/frontends/limits"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openaiwire"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/toolprovenance"
	"github.com/aiproxer/aiproxer/internal/plugins/openrouterwire"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/appmetadata"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openairesponsesitem"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// errSkipMalformedHistory marks replayed garbage (empty-name function_call /
// empty call_id outputs) that should be dropped instead of failing decode.
var errSkipMalformedHistory = errors.New("skip malformed history fragment")

// Extension keys used by this frontend. extModelJSONKey is round-trip metadata;
// extWebSearchDeclarationsKey is a deliberately protocol-facing opaque carrier.
const (
	extModelJSONKey = "openairesponses.model"

	// extWebSearchDeclarationsKey is the documented cross-module wire contract:
	// the OpenAI Responses frontend preserves the closed hosted web-search
	// declaration table under this opaque extension key, and the SIWC connector
	// consumes the same literal. Both modules define it privately; the staged
	// end-to-end proof pins the two definitions together.
	extWebSearchDeclarationsKey = "openairesponses.web_search_declarations"

	// maxWebSearchDeclarationsBytes bounds the carrier value to the same 64 KiB
	// the backend-plugin extension metadata carrier accepts.
	maxWebSearchDeclarationsBytes = 64 << 10
)

// supportedWebSearchDeclarationTypes is the closed OpenAI Responses hosted
// web-search declaration table. A new/unknown variant fails closed until a
// reviewed table update; a function or custom tool that happens to be named
// web_search is not in this table and stays a caller-executed tool.
var supportedWebSearchDeclarationTypes = map[string]struct{}{
	"web_search":                    {},
	"web_search_preview":            {},
	"web_search_2025_08_26":         {},
	"web_search_preview_2025_03_11": {},
}

func isSupportedWebSearchDeclarationType(typ string) bool {
	_, ok := supportedWebSearchDeclarationTypes[typ]
	return ok
}

// isHostedWebSearchDeclarationCandidate reports whether a raw tool type belongs
// to the hosted web-search family, including an unknown/new variant. The proof
// fast path uses this broad check to decline to canonical processing before
// parseTools runs; canonical decode then decides whether the exact type is in
// the closed table. It is intentionally name-blind and namespace-blind.
func isHostedWebSearchDeclarationCandidate(typ string) bool {
	return strings.HasPrefix(typ, "web_search")
}

// hasHostedWebSearchDeclaration scans raw top-level tools bytes for a hosted
// web-search declaration without calling parseTools.
func hasHostedWebSearchDeclaration(raw jsoncodec.RawMessage) bool {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return false
	}
	var items []jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(raw, &items); err != nil {
		return false
	}
	for _, item := range items {
		var probe struct {
			Type string `json:"type"`
		}
		if err := jsoncodec.UnmarshalValidated(item, &probe); err != nil {
			continue
		}
		if isHostedWebSearchDeclarationCandidate(probe.Type) {
			return true
		}
	}
	return false
}

// DecodeOptions configures decoding of a Responses API create request.
type DecodeOptions struct {
	// RouteSelector is required (e.g. "stub:gpt-4o-mini"); usually from X-AIP-Route header.
	RouteSelector string
	// Headers carries optional HTTP carriers (e.g. AIProxer session resume headers).
	Headers http.Header
	// HTTPHeaders carries configured header aliases; zero value uses defaults.
	HTTPHeaders              aipsdk.HTTPHeaders
	AllowBodySessionMetadata bool
	// NamespaceTools selects the operator policy for OpenAI Responses namespace
	// tool declarations: "project" (default) or "reject".
	NamespaceTools   string
	StrictTruncation bool
	// StrictStore makes an explicit store:false an exact requirement: only
	// backends declaring the storage opt-out may serve the request. Off, the
	// opt-out rides the best-effort carrier and a backend that cannot honor
	// it serves with a logged degradation instead.
	StrictStore       bool
	AllowContinuation bool
	StatelessCodex    bool
	// storeFalseByDefault reports that the operator enabled
	// stateless_by_default for an authenticated request, so decode treats
	// an omitted or null store (without previous_response_id) like explicit
	// store:false for the stateless_codex projection. Retention itself is
	// still decided in prepareContinuation.
	storeFalseByDefault bool
	// storeTrueWithoutPrincipal reports that an unauthenticated explicit
	// store:true will be degraded to store:false (strict_store off), so the
	// same projection applies.
	storeTrueWithoutPrincipal bool
	// syntaxValidated marks body as the unchanged bytes of a completed ingress
	// scan, so decode can skip validating them again.
	syntaxValidated bool
	// historySpan and historyItems borrow the capture scan's input array
	// layout for this synchronous decode, mirroring openailegacy: the
	// controls envelope replaces the array so the typed and raw-body
	// decodes skip every input item, and items are sliced from the
	// scanned body.
	historySpan  jsonshape.Span
	historyItems []jsonshape.Span
}

// DecodedCreate is the result of decoding POST /v1/responses JSON.
type DecodedCreate struct {
	DirectiveSourceMappingComplete bool
	Call                           *aipapi.Call
	Stream                         bool
	Model                          string
	// namespaceTools is the per-request reversible projection built from the
	// request's namespace declarations. It is consumed by the same handler's
	// response encoder and never persisted or sent upstream.
	namespaceTools     *namespaceToolMapping
	previousResponseID string
	store              *bool
	continuation       *continuationTurn
	degradations       []diag.ProtocolDegradation
	statelessCodex     bool
	// continuationConstraint pins the stored parent lineage this turn replays.
	continuationConstraint *routing.ContinuationConstraint
}

func responsesStoreFalseKey(strictStore bool) string {
	if strictStore {
		return openaicontrols.ResponsesStore
	}
	return openaicontrols.BestEffortResponsesStore
}

type wireCreate struct {
	Stream        bool                 `json:"stream"`
	Input         jsoncodec.RawMessage `json:"input"`
	Instructions  jsoncodec.RawMessage `json:"instructions"`
	Tools         jsoncodec.RawMessage `json:"tools"`
	ToolChoice    jsoncodec.RawMessage `json:"tool_choice"`
	ParallelTools *bool                `json:"parallel_tool_calls"`
	Temperature   *float64             `json:"temperature"`
	TopP          *float64             `json:"top_p"`
	MaxOut        *int                 `json:"max_output_tokens"`
	Text          jsoncodec.RawMessage `json:"text"`
	// Metadata may include AIProxer session keys ([sessionwire.MetaKeyAuthoritativeSessionID]).
	Metadata           map[string]string `json:"metadata,omitempty"`
	PromptCacheKey     string            `json:"prompt_cache_key"`
	PreviousResponseID *string           `json:"previous_response_id"`
	Store              *bool             `json:"store"`
	Truncation         *string           `json:"truncation"`
}

type unsupportedControlError string

func (e unsupportedControlError) Error() string { return string(e) }

// Leave reasoning out until the retained-body proof can carry the effort.
var responsesKnownBodyKeys = map[string]bool{
	"model": true, "stream": true, "background": true, "input": true, "instructions": true,
	"tools": true, "tool_choice": true, "parallel_tool_calls": true,
	"temperature": true, "top_p": true, "max_output_tokens": true, "metadata": true,
	"text":                 true,
	"previous_response_id": true, "store": true, "truncation": true,
	"prompt_cache_key": true,
}

// The raw field map keeps only the last value for each key.
func rejectDuplicateBackground(body []byte) error {
	decoder := jsoncodec.NewDecoder(bytes.NewReader(body))
	if _, err := decoder.Token(); err != nil {
		return fmt.Errorf("openairesponses: invalid json: %w", err)
	}
	var value jsoncodec.RawMessage
	seen := false
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return fmt.Errorf("openairesponses: invalid json: %w", err)
		}
		if key == "background" {
			if seen {
				return unsupportedControlError("duplicate background control")
			}
			seen = true
		}
		if err := decoder.Decode(&value); err != nil {
			return fmt.Errorf("openairesponses: invalid json: %w", err)
		}
	}
	return nil
}

// DecodeCreateRequest maps an OpenAI Responses create JSON body into a canonical call.
func DecodeCreateRequest(body []byte, opts DecodeOptions) (*DecodedCreate, error) {
	decoded, _, err := decodeCreateRequest(body, opts, nil, func() bool { return toolprovenance.ValidCarrier(body) })
	return decoded, err
}

func decodeCreateRequest(body []byte, opts DecodeOptions, prefix *prefixreuse.VerifiedPrefix, validCarrier func() bool) (*DecodedCreate, []prefixreuse.DecodedItem, error) {
	sel := strings.TrimSpace(opts.RouteSelector)
	if sel == "" {
		return nil, nil, errors.New("openairesponses: route selector is required: send a model with a route prefix (for example \"backend:model\")")
	}
	envelope, captured := spannedResponsesEnvelope(body, opts)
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
		return nil, nil, fmt.Errorf("openairesponses: invalid json: %w", err)
	}
	var rawBody map[string]jsoncodec.RawMessage
	rawUnmarshal := unmarshal
	if captured {
		rawUnmarshal = jsoncodec.UnmarshalValidated
	}
	if err := rawUnmarshal(envelope, &rawBody); err != nil {
		if !captured {
			return nil, nil, fmt.Errorf("openairesponses: invalid json: %w", err)
		}
		// The stripped envelope splice must never change error ownership:
		// re-decode the original body exactly as the unspanned path does.
		captured, w = false, wireCreate{}
		if err := jsoncodec.Unmarshal(body, &w); err != nil {
			return nil, nil, fmt.Errorf("openairesponses: invalid json: %w", err)
		}
		if err := jsoncodec.Unmarshal(body, &rawBody); err != nil {
			return nil, nil, fmt.Errorf("openairesponses: invalid json: %w", err)
		}
	}
	if captured && !envelopeInputKeyOK(envelope) {
		// A folded or duplicate input member changes which array the plain
		// decode selects; replay the original body exactly.
		envelope, captured, w = body, false, wireCreate{}
		if err := jsoncodec.Unmarshal(body, &w); err != nil {
			return nil, nil, fmt.Errorf("openairesponses: invalid json: %w", err)
		}
		if err := jsoncodec.Unmarshal(body, &rawBody); err != nil {
			return nil, nil, fmt.Errorf("openairesponses: invalid json: %w", err)
		}
	}
	if raw, present := rawBody["background"]; present {
		var background bool
		if err := jsoncodec.UnmarshalValidated(raw, &background); err != nil {
			return nil, nil, fmt.Errorf("openairesponses: invalid json: background: %w", err)
		}
		if background {
			return nil, nil, unsupportedControlError("background execution mode is unsupported")
		}
		dupTarget := body
		if captured {
			dupTarget = envelope
		}
		if err := rejectDuplicateBackground(dupTarget); err != nil {
			if captured {
				// The envelope retains every top-level key, so the verdict
				// is identical; replay against the original body anyway so
				// the returned error is always the unspanned one.
				if bodyErr := rejectDuplicateBackground(body); bodyErr != nil {
					err = bodyErr
				}
			}
			return nil, nil, err
		}
	}
	truncation := ""
	if w.Truncation != nil {
		truncation = *w.Truncation
	}
	autoTruncation := truncation == "auto"
	switch {
	case w.PreviousResponseID != nil && (!opts.AllowContinuation):
		return nil, nil, unsupportedControlError("previous_response_id is not supported by openai-responses; send the full conversation in input or use a client configured for the openresponses frontend")
	case w.PreviousResponseID != nil && strings.TrimSpace(*w.PreviousResponseID) == "":
		return nil, nil, unsupportedControlError("previous_response_id must be non-empty")
	case w.Store != nil && *w.Store && !opts.AllowContinuation:
		return nil, nil, unsupportedControlError("store=true is not supported by openai-responses; omit store to use the backend default")
	case w.Truncation != nil && truncation != "disabled" && !autoTruncation:
		return nil, nil, unsupportedControlError("truncation must be auto or disabled")
	}
	model, err := routeselect.ModelFromFields(rawBody)
	if err != nil {
		return nil, nil, fmt.Errorf("openairesponses: invalid json: %w", err)
	}
	if model == "" {
		return nil, nil, errors.New("openairesponses: model is required")
	}
	if len(w.Input) == 0 {
		return nil, nil, errors.New("openairesponses: input is required")
	}
	namespacePolicy, err := normalizeNamespaceToolPolicy(opts.NamespaceTools)
	if err != nil {
		return nil, nil, err
	}
	if err := frontendlimits.Count("metadata", len(w.Metadata), frontendlimits.MaxMetadata); err != nil {
		return nil, nil, fmt.Errorf("openairesponses: %w", err)
	}

	instructions, err := parseInstructions(w.Instructions)
	if err != nil {
		return nil, nil, fmt.Errorf("openairesponses: instructions: %w", err)
	}
	parsedToolSet, err := parseTools(w.Tools, namespacePolicy)
	if err != nil {
		return nil, nil, fmt.Errorf("openairesponses: tools: %w", err)
	}
	if len(parsedToolSet.Tools) > 0 && !validCarrier() {
		toolprovenance.InvalidateCarrier(parsedToolSet.Tools)
	}
	canResume := prefix != nil && w.PreviousResponseID == nil
	var items []aipapi.Item
	var recorded []prefixreuse.DecodedItem
	var sourceComplete bool
	if captured {
		items, recorded, sourceComplete, err = parseInputArrayItems(spannedRawItems(body, opts.historyItems), parsedToolSet.Namespace, namespacePolicy, prefix, canResume)
	} else {
		items, recorded, sourceComplete, err = parseInputRecorded(w.Input, parsedToolSet.Namespace, namespacePolicy, prefix, canResume)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("openairesponses: input: %w", err)
	}
	toolChoice, err := parseToolChoice(w.ToolChoice, parsedToolSet.Namespace)
	if err != nil {
		return nil, nil, fmt.Errorf("openairesponses: tool_choice: %w", err)
	}
	verbosity, remainingText, err := parseTextConfig(w.Text)
	if err != nil {
		return nil, nil, fmt.Errorf("openairesponses: text: %w", err)
	}

	modelRaw, err := jsoncodec.Marshal(model)
	if err != nil {
		return nil, nil, fmt.Errorf("openairesponses: marshal model extension: %w", err)
	}
	ext := map[string]jsoncodec.RawMessage{extModelJSONKey: modelRaw}
	if w.Store != nil && !*w.Store {
		ext[responsesStoreFalseKey(opts.StrictStore)] = jsoncodec.RawMessage("false")
	}
	if w.Truncation != nil {
		key := openaicontrols.ResponsesTruncation
		if opts.StrictTruncation && autoTruncation {
			key = openaicontrols.RequiredResponsesTruncation
		}
		ext[key] = jsoncodec.RawMessage(strconv.Quote(truncation))
	}
	if b, err := jsoncodec.Marshal(openrouterwire.FlavorResponses); err == nil {
		ext[openrouterwire.ExtUpstreamFlavor] = b
	}
	if len(remainingText) > 0 {
		ext[openrouterwire.ExtraBodyExtPrefix+"text"] = remainingText
	}
	if len(parsedToolSet.WebSearchDeclarations) > 0 {
		carrier, err := jsoncodec.Marshal(parsedToolSet.WebSearchDeclarations)
		if err != nil {
			return nil, nil, fmt.Errorf("openairesponses: marshal web-search declarations: %w", err)
		}
		ext[extWebSearchDeclarationsKey] = carrier
	}

	var degradations []diag.ProtocolDegradation
	previousResponse := w.PreviousResponseID != nil && *w.PreviousResponseID != ""
	synthesizedStoreFalse := (opts.storeFalseByDefault && w.Store == nil && !previousResponse) ||
		(opts.storeTrueWithoutPrincipal && w.Store != nil && *w.Store)
	statelessCodex := opts.StatelessCodex && ((w.Store != nil && !*w.Store) || synthesizedStoreFalse)
	if statelessCodex {
		degradations, err = projectStatelessCodexControls(rawBody, &w)
		if err != nil {
			return nil, nil, err
		}
	}
	openrouterwire.CaptureBodyFields(rawBody, ext)
	openaicontrols.CaptureLogprobs(rawBody, ext, false)
	openrouterwire.CaptureExtraBodyFields(rawBody, ext, responsesKnownBodyKeys)
	if opts.Headers != nil {
		openrouterwire.CaptureHeaders(opts.Headers, ext)
	}

	call := &aipapi.Call{
		Route:          aipapi.RouteIntent{Selector: sel},
		Instructions:   instructions,
		Items:          items,
		Tools:          parsedToolSet.Tools,
		ToolChoice:     toolChoice,
		Extensions:     ext,
		PromptCacheKey: strings.TrimSpace(w.PromptCacheKey),
		Invocation: aipapi.Invocation{
			Operation:    aipapi.OperationOpenAIResponses,
			DeliveryMode: aipapi.DeliveryModeFromClientStream(w.Stream),
		},
		Options: aipapi.GenerationOptions{
			Temperature:       w.Temperature,
			TopP:              w.TopP,
			MaxOutputTokens:   w.MaxOut,
			ParallelToolCalls: w.ParallelTools,
			ReasoningEffort:   parseReasoningEffort(ext[openrouterwire.ExtReasoning]),
			Verbosity:         verbosity,
		},
	}
	appmetadata.Capture(ext, appmetadata.Responses, w.Metadata)
	if err := sessionwire.ApplyRequestSession(&call.Session, opts.Headers, opts.HTTPHeaders, w.Metadata, opts.AllowBodySessionMetadata); err != nil {
		return nil, nil, fmt.Errorf("openairesponses: %w", err)
	}
	if opts.Headers != nil {
		identitywire.CaptureClientUserAgent(&call.Invocation, opts.Headers)
	}
	if err := sessionwire.ApplyWorkspaceHint(call, opts.Headers, opts.HTTPHeaders); err != nil {
		return nil, nil, fmt.Errorf("openairesponses: %w", err)
	}
	decoded := &DecodedCreate{DirectiveSourceMappingComplete: sourceComplete, Call: call, Stream: w.Stream, Model: model, namespaceTools: parsedToolSet.Namespace, store: w.Store, degradations: degradations, statelessCodex: statelessCodex}
	if w.PreviousResponseID != nil {
		decoded.previousResponseID = *w.PreviousResponseID
		call.PreviousResponseID = *w.PreviousResponseID
	}
	return decoded, recorded, nil
}

func parseReasoningEffort(raw jsoncodec.RawMessage) string {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return ""
	}
	var fields map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(raw, &fields); err != nil {
		return ""
	}
	var effort string
	if err := jsoncodec.UnmarshalValidated(fields["effort"], &effort); err != nil {
		return ""
	}
	switch effort {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return effort
	default:
		return ""
	}
}

// parseTextConfig extracts the canonical Responses text verbosity while
// returning any other text configuration for provider-specific passthrough.
func parseTextConfig(raw jsoncodec.RawMessage) (aipapi.VerbosityLevel, jsoncodec.RawMessage, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return "", nil, nil
	}
	var fields map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(raw, &fields); err != nil || fields == nil {
		if err == nil {
			err = errors.New("must be a JSON object")
		}
		return "", nil, err
	}
	var verbosity aipapi.VerbosityLevel
	if rawVerbosity, ok := fields["verbosity"]; ok {
		if jsonpresence.IsPresentNonNullJSON(rawVerbosity) {
			var value string
			if err := jsoncodec.UnmarshalValidated(rawVerbosity, &value); err != nil {
				return "", nil, fmt.Errorf("verbosity must be a string: %w", err)
			}
			parsed, err := aipapi.ParseVerbosityLevel(value)
			if err != nil {
				return "", nil, err
			}
			verbosity = parsed
		}
		delete(fields, "verbosity")
	}
	if len(fields) == 0 {
		return verbosity, nil, nil
	}
	remaining, err := jsoncodec.Marshal(fields)
	if err != nil {
		return "", nil, fmt.Errorf("preserve fields: %w", err)
	}
	return verbosity, remaining, nil
}

func parseInstructions(raw jsoncodec.RawMessage) ([]aipapi.Message, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return []aipapi.Message{}, nil
	}
	// String instructions -> single system message.
	if raw[0] == '"' {
		var s string
		if err := jsoncodec.UnmarshalValidated(raw, &s); err != nil {
			return nil, fmt.Errorf("openairesponses: instructions: %w", err)
		}
		if strings.TrimSpace(s) == "" {
			return []aipapi.Message{}, nil
		}
		return []aipapi.Message{{
			Role:  aipapi.RoleSystem,
			Parts: []aipapi.Part{aipapi.TextPart(s)},
		}}, nil
	}
	return nil, errors.New("openairesponses: instructions must be a JSON string in this adapter")
}

func parseOrderedInputItem(raw jsoncodec.RawMessage, namespaceTools *namespaceToolMapping, policy string) ([]aipapi.Item, prefixreuse.NamespaceReplay, error) {
	var probe struct {
		Type string `json:"type"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &probe); err != nil {
		return nil, prefixreuse.NamespaceReplay{}, err
	}
	if strings.TrimSpace(probe.Type) == "function_call" {
		item, replay, err := parseFunctionCallInputItem(raw, namespaceTools, policy)
		if err != nil {
			return nil, replay, err
		}
		return []aipapi.Item{item}, replay, nil
	}
	message, replay, err := parseInputItem(raw, namespaceTools, policy)
	if err != nil {
		return nil, replay, err
	}
	items, err := inputMessageItems(message)
	return items, replay, err
}

func parseInputItem(raw jsoncodec.RawMessage, namespaceTools *namespaceToolMapping, policy string) (aipapi.Message, prefixreuse.NamespaceReplay, error) {
	var probe struct {
		Type string `json:"type"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &probe); err != nil {
		return aipapi.Message{}, prefixreuse.NamespaceReplay{}, fmt.Errorf("openairesponses: input item json: %w", err)
	}
	switch strings.TrimSpace(probe.Type) {
	case "custom_tool_call", "custom_tool_call_output":
		message, err := parseCustomToolInputItem(raw, strings.TrimSpace(probe.Type))
		return message, prefixreuse.NamespaceReplay{}, err
	case "function_call_output":
		return parseFunctionCallOutputItem(raw, policy)
	case "reasoning":
		message, err := parseReasoningInputItem(raw)
		return message, prefixreuse.NamespaceReplay{}, err
	case "", "message":
		message, err := parseMessageInputItem(raw)
		return message, prefixreuse.NamespaceReplay{}, err
	default:
		return aipapi.Message{}, prefixreuse.NamespaceReplay{}, fmt.Errorf("openairesponses: unsupported input item type %q", probe.Type)
	}
}

func parseReasoningInputItem(raw jsoncodec.RawMessage) (aipapi.Message, error) {
	if err := frontendlimits.Bytes("reasoning", len(raw), aipapi.MaxReasoningOpaqueBytes); err != nil {
		return aipapi.Message{}, err
	}
	canon, carriers, err := openairesponsesitem.CanonizeReasoningItemOpaqueWithCarriers(raw)
	if err != nil {
		return aipapi.Message{}, err
	}
	// Populate the canonical exact fields alongside the opaque envelope:
	// outbound codecs consume the canonical fields and identity, while
	// the envelope remains for exact-replay readers that canonize it.
	part := &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Text:    reasoningSummaryText(carriers.Summary),
		Opaque:  canon,
	}
	carriers.ApplyTo(part)
	return aipapi.Message{
		Role: aipapi.RoleAssistant,
		Parts: []aipapi.Part{{
			Kind:      aipapi.PartReasoning,
			Reasoning: part,
		}},
	}, nil
}

func reasoningSummaryText(summary jsoncodec.RawMessage) string {
	if !jsonpresence.IsPresentNonNullJSON(summary) {
		return ""
	}
	var items []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := jsoncodec.UnmarshalValidated(summary, &items); err != nil {
		return ""
	}
	var b strings.Builder
	for _, it := range items {
		if strings.TrimSpace(it.Type) != "" && it.Type != "summary_text" {
			continue
		}
		if t := strings.TrimSpace(it.Text); t != "" {
			b.WriteString(t)
		}
	}
	return b.String()
}

func parseMessageInputItem(raw jsoncodec.RawMessage) (aipapi.Message, error) {
	var m struct {
		Role    string               `json:"role"`
		Content jsoncodec.RawMessage `json:"content"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &m); err != nil {
		return aipapi.Message{}, fmt.Errorf("openairesponses: message input json: %w", err)
	}
	role, err := mapRole(m.Role)
	if err != nil {
		return aipapi.Message{}, fmt.Errorf("openairesponses: message input role: %w", err)
	}
	parts, err := parseContent(m.Content, role)
	if err != nil {
		return aipapi.Message{}, fmt.Errorf("openairesponses: message input content: %w", err)
	}
	return aipapi.Message{Role: role, Parts: parts}, nil
}

func parseFunctionCallInputItem(raw jsoncodec.RawMessage, namespaceTools *namespaceToolMapping, policy string) (aipapi.Item, prefixreuse.NamespaceReplay, error) {
	var replay prefixreuse.NamespaceReplay
	var v struct {
		CallID    string               `json:"call_id"`
		Name      string               `json:"name"`
		Namespace string               `json:"namespace"`
		Arguments jsoncodec.RawMessage `json:"arguments"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &v); err != nil {
		return aipapi.Item{}, replay, fmt.Errorf("openairesponses: function_call json: %w", err)
	}
	callID := strings.TrimSpace(v.CallID)
	if callID == "" {
		return aipapi.Item{}, replay, errors.New("openairesponses: function_call requires call_id")
	}
	name := strings.TrimSpace(v.Name)
	namespace := strings.TrimSpace(v.Namespace)
	if namespace != "" {
		if policy == namespaceToolPolicyReject {
			return aipapi.Item{}, replay, fmt.Errorf("openairesponses: namespaced function_call is refused by namespace_tools=%s", namespaceToolPolicyReject)
		}
		if name == "" {
			return aipapi.Item{}, replay, errors.New("openairesponses: namespaced function_call requires a name")
		}
		projected, err := namespaceTools.mapHistory(namespace, name)
		if err != nil {
			return aipapi.Item{}, replay, fmt.Errorf("openairesponses: namespaced function_call: %w", err)
		}
		replay = prefixreuse.NamespaceReplay{Kind: prefixreuse.NamespaceReplayProjected, Namespace: namespace, Name: name}
		name = projected
	} else if name != "" {
		// An ordinary flat history name is not projected, but it must still
		// register its wire identity so a later namespaced history pair cannot
		// collapse onto it (and vice versa).
		if err := namespaceTools.mapFlatHistory(name); err != nil {
			return aipapi.Item{}, replay, fmt.Errorf("openairesponses: function_call: %w", err)
		}
		replay = prefixreuse.NamespaceReplay{Kind: prefixreuse.NamespaceReplayFlat, Name: name}
	}
	if name == "" {
		return aipapi.Item{}, replay, errSkipMalformedHistory
	}
	if !utf8.Valid(v.Arguments) {
		return aipapi.Item{}, replay, &aipapi.ValidationError{Field: "input.function_call.arguments", Message: "arguments must be valid UTF-8"}
	}
	arguments := ""
	if !jsonpresence.IsAbsentOrJSONNull(v.Arguments) {
		arguments = string(v.Arguments)
		if v.Arguments[0] == '"' {
			if err := jsoncodec.UnmarshalValidated(v.Arguments, &arguments); err != nil {
				return aipapi.Item{}, replay, fmt.Errorf("openairesponses: function_call arguments: %w", err)
			}
		}
	}
	if len(arguments) > aipapi.MaxToolParametersBytes {
		return aipapi.Item{}, replay, &aipapi.ValidationError{Field: "input.function_call.arguments", Message: fmt.Sprintf("exceeds %d bytes", aipapi.MaxToolParametersBytes)}
	}
	return aipapi.Item{
		Kind: aipapi.ItemKindToolCall, Status: aipapi.ItemStatusCompleted,
		ToolCall: &aipapi.ToolCallItem{CallID: callID, Name: name, Arguments: arguments},
	}, replay, nil
}

func parseFunctionCallOutputItem(raw jsoncodec.RawMessage, policy string) (aipapi.Message, prefixreuse.NamespaceReplay, error) {
	var replay prefixreuse.NamespaceReplay
	var v struct {
		CallID    string               `json:"call_id"`
		Namespace string               `json:"namespace"`
		Output    jsoncodec.RawMessage `json:"output"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &v); err != nil {
		return aipapi.Message{}, replay, fmt.Errorf("openairesponses: function_call_output json: %w", err)
	}
	if strings.TrimSpace(v.CallID) == "" {
		return aipapi.Message{}, replay, errSkipMalformedHistory
	}
	if namespace := strings.TrimSpace(v.Namespace); namespace != "" {
		if policy == namespaceToolPolicyReject {
			return aipapi.Message{}, replay, fmt.Errorf("openairesponses: namespaced function_call_output is refused by namespace_tools=%s", namespaceToolPolicyReject)
		}
		replay = prefixreuse.NamespaceReplay{Kind: prefixreuse.NamespaceReplayResult, Namespace: namespace}
	}
	out := v.Output
	if jsonpresence.IsAbsentOrJSONNull(out) {
		return aipapi.Message{}, replay, errors.New("openairesponses: function_call_output requires output")
	}
	if err := frontendlimits.Bytes("function_call_output.output", len(out), frontendlimits.MaxRawJSONPayload); err != nil {
		return aipapi.Message{}, replay, err
	}
	if out[0] == '"' {
		// A Responses string output is text, not a raw JSON document: carry
		// the decoded string so ordered projection yields plain Output
		// instead of RawOutput holding the quoted wire bytes.
		var s string
		if err := jsoncodec.UnmarshalValidated(out, &s); err != nil {
			return aipapi.Message{}, replay, fmt.Errorf("openairesponses: function_call_output string: %w", err)
		}
		return aipapi.Message{
			Role: aipapi.RoleTool,
			Parts: []aipapi.Part{{
				Kind:       aipapi.PartToolResult,
				ToolCallID: strings.TrimSpace(v.CallID),
				Text:       s,
			}},
		}, replay, nil
	}
	if !jsoncodec.Valid(out) {
		return aipapi.Message{}, replay, errors.New("openairesponses: function_call_output output must be JSON")
	}
	// Non-string JSON output keeps its exact bytes as raw content; ordered
	// projection marks it RawOutput, preserving type and presence (#2749).
	return aipapi.Message{
		Role: aipapi.RoleTool,
		Parts: []aipapi.Part{{
			Kind:       aipapi.PartToolResult,
			ToolCallID: strings.TrimSpace(v.CallID),
			Content:    append(jsoncodec.RawMessage(nil), out...),
		}},
	}, replay, nil
}

func mapRole(r string) (aipapi.Role, error) {
	switch strings.TrimSpace(strings.ToLower(r)) {
	case "user":
		return aipapi.RoleUser, nil
	case "assistant":
		return aipapi.RoleAssistant, nil
	case "system", "developer":
		return aipapi.RoleSystem, nil
	case "tool":
		return aipapi.RoleTool, nil
	case "":
		return aipapi.RoleUser, nil
	default:
		return "", fmt.Errorf("openairesponses: unsupported role %q", r)
	}
}

func parseContent(raw jsoncodec.RawMessage, role aipapi.Role) ([]aipapi.Part, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return nil, errors.New("message content is required")
	}
	if raw[0] == '"' {
		text, ok := sharedjson.PlainJSONString(raw)
		if !ok {
			var s string
			if err := jsoncodec.UnmarshalValidated(raw, &s); err != nil {
				return nil, fmt.Errorf("openairesponses: message content string: %w", err)
			}
			text = s
		}
		if strings.TrimSpace(text) == "" {
			return nil, errors.New("message content string is empty")
		}
		return []aipapi.Part{aipapi.TextPart(text)}, nil
	}
	if raw[0] != '[' {
		return nil, errors.New("message content must be a string or array")
	}
	var blocks []map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(raw, &blocks); err != nil {
		return nil, fmt.Errorf("openairesponses: message content array: %w", err)
	}
	if err := frontendlimits.Count("content", len(blocks), frontendlimits.MaxParts); err != nil {
		return nil, err
	}
	parts := make([]aipapi.Part, 0, len(blocks))
	for i, blk := range blocks {
		p, err := parseContentBlock(blk, role)
		if err != nil {
			return nil, fmt.Errorf("openairesponses: content[%d]: %w", i, err)
		}
		parts = append(parts, p)
	}
	return parts, nil
}

func parseContentBlock(blk map[string]jsoncodec.RawMessage, role aipapi.Role) (aipapi.Part, error) {
	tRaw, ok := blk["type"]
	if !ok {
		return aipapi.Part{}, errors.New("content block missing type")
	}
	var typ string
	if err := jsoncodec.UnmarshalValidated(tRaw, &typ); err != nil {
		return aipapi.Part{}, fmt.Errorf("openairesponses: content block type: %w", err)
	}
	typ = strings.TrimSpace(typ)
	switch typ {
	case "input_text", "output_text":
		if typ == "output_text" && role != aipapi.RoleAssistant {
			return aipapi.Part{}, errors.New("unsupported content block type output_text for non-assistant role")
		}
		var s struct {
			Text string `json:"text"`
		}
		raw, err := openaiwire.MarshalBlock(blk)
		if err != nil {
			return aipapi.Part{}, fmt.Errorf("openairesponses: input_text wire: %w", err)
		}
		if err := jsoncodec.UnmarshalValidated(raw, &s); err != nil {
			return aipapi.Part{}, fmt.Errorf("openairesponses: input_text json: %w", err)
		}
		if strings.TrimSpace(s.Text) == "" {
			return aipapi.Part{}, errors.New("input_text requires text")
		}
		return aipapi.TextPart(s.Text), nil
	case "input_image":
		var s struct {
			ImageURL string `json:"image_url"`
		}
		raw, err := openaiwire.MarshalBlock(blk)
		if err != nil {
			return aipapi.Part{}, fmt.Errorf("openairesponses: input_image wire: %w", err)
		}
		if err := jsoncodec.UnmarshalValidated(raw, &s); err != nil {
			return aipapi.Part{}, fmt.Errorf("openairesponses: input_image json: %w", err)
		}
		if strings.TrimSpace(s.ImageURL) == "" {
			return aipapi.Part{}, errors.New("input_image requires image_url")
		}
		return openaiwire.ImagePartFromURL(s.ImageURL)
	case "input_file":
		var s struct {
			FileData string `json:"file_data"`
			Filename string `json:"filename"`
		}
		raw, err := openaiwire.MarshalBlock(blk)
		if err != nil {
			return aipapi.Part{}, fmt.Errorf("openairesponses: input_file wire: %w", err)
		}
		if err := jsoncodec.UnmarshalValidated(raw, &s); err != nil {
			return aipapi.Part{}, fmt.Errorf("openairesponses: input_file json: %w", err)
		}
		if strings.TrimSpace(s.FileData) == "" {
			return aipapi.Part{}, errors.New("input_file requires file_data")
		}
		if err := frontendlimits.StringBytes("input_file.file_data", s.FileData, frontendlimits.MaxBase64Data); err != nil {
			return aipapi.Part{}, err
		}
		return openaiwire.FilePartFromBase64(s.Filename, s.FileData), nil
	default:
		return aipapi.Part{}, fmt.Errorf("openairesponses: unsupported content block type %q", typ)
	}
}

// parsedTools is the result of one top-level tools parse: canonical function
// tools, the preserved hosted web-search declaration types, and the per-request
// reversible namespace projection (always non-nil, possibly empty).
type parsedTools struct {
	Tools                 []aipapi.ToolDef
	WebSearchDeclarations []string
	Namespace             *namespaceToolMapping
}

func parseTools(raw jsoncodec.RawMessage, policy string) (parsedTools, error) {
	mapping := newNamespaceToolMapping()
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return parsedTools{Tools: []aipapi.ToolDef{}, Namespace: mapping}, nil
	}
	var items []jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(raw, &items); err != nil {
		return parsedTools{}, fmt.Errorf("openairesponses: tools: %w", err)
	}
	if err := frontendlimits.Count("tools", len(items), frontendlimits.MaxTools); err != nil {
		return parsedTools{}, err
	}
	out := parsedTools{Tools: make([]aipapi.ToolDef, 0, len(items)), Namespace: mapping}
	for i, it := range items {
		original := toolprovenance.Capture(it)
		var probe struct {
			Type string `json:"type"`
		}
		if err := jsoncodec.UnmarshalValidated(it, &probe); err != nil {
			return parsedTools{}, fmt.Errorf("openairesponses: tools[%d]: %w", i, err)
		}
		typ := strings.TrimSpace(probe.Type)
		switch {
		case typ == "" || typ == "function":
			name, desc, params, err := parseFunctionToolWire(it)
			if err != nil {
				return parsedTools{}, fmt.Errorf("openairesponses: tools[%d]: %w", i, err)
			}
			if name == "" {
				return parsedTools{}, fmt.Errorf("openairesponses: tools[%d]: function name is required", i)
			}
			if len(params) == 0 {
				params = jsoncodec.RawMessage(`{}`)
			}
			if err := frontendlimits.Bytes("tool parameters", len(params), frontendlimits.MaxToolSchema); err != nil {
				return parsedTools{}, fmt.Errorf("openairesponses: tools[%d]: %w", i, err)
			}
			if err := mapping.addTopLevel(name); err != nil {
				return parsedTools{}, fmt.Errorf("openairesponses: tools[%d]: %w", i, err)
			}
			out.Tools = append(out.Tools, aipapi.ToolDef{
				Name:                name,
				Description:         desc,
				Parameters:          params,
				OriginalDeclaration: original.Function(true, true, "parameters"),
			})
		case typ == "custom":
			tool, err := parseCustomToolDeclaration(it)
			if err != nil {
				return parsedTools{}, fmt.Errorf("openairesponses: tools[%d]: %w", i, err)
			}
			if err := mapping.addTopLevel(tool.Name); err != nil {
				return parsedTools{}, fmt.Errorf("openairesponses: tools[%d]: %w", i, err)
			}
			out.Tools = append(out.Tools, tool)
		case typ == "namespace":
			if policy == namespaceToolPolicyReject {
				return parsedTools{}, fmt.Errorf("openairesponses: tools[%d]: namespace tool declarations are refused by namespace_tools=%s", i, namespaceToolPolicyReject)
			}
			if err := expandNamespaceTool(it, i, mapping, &out.Tools); err != nil {
				return parsedTools{}, err
			}
		case isSupportedWebSearchDeclarationType(typ):
			// Type strings only: every other declaration attribute is
			// deliberately discarded and never reaches the carrier.
			out.WebSearchDeclarations = append(out.WebSearchDeclarations, typ)
		default:
			return parsedTools{}, fmt.Errorf("openairesponses: tools[%d]: unsupported type %q", i, probe.Type)
		}
	}
	if len(out.WebSearchDeclarations) > 0 {
		carrier, err := jsoncodec.Marshal(out.WebSearchDeclarations)
		if err != nil {
			return parsedTools{}, fmt.Errorf("openairesponses: marshal web-search declarations: %w", err)
		}
		if err := frontendlimits.Bytes("tools web search declarations", len(carrier), maxWebSearchDeclarationsBytes); err != nil {
			return parsedTools{}, err
		}
	}
	return out, nil
}

func parseToolChoice(raw jsoncodec.RawMessage, namespaceTools *namespaceToolMapping) (aipapi.ToolChoice, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return aipapi.ToolChoice{Mode: aipapi.ToolChoiceAuto}, nil
	}
	if raw[0] == '"' {
		var s string
		if err := jsoncodec.UnmarshalValidated(raw, &s); err != nil {
			return aipapi.ToolChoice{}, fmt.Errorf("openairesponses: tool_choice string json: %w", err)
		}
		switch strings.TrimSpace(strings.ToLower(s)) {
		case "auto", "":
			return aipapi.ToolChoice{Mode: aipapi.ToolChoiceAuto}, nil
		case "none":
			return aipapi.ToolChoice{Mode: aipapi.ToolChoiceNone}, nil
		case "required":
			return aipapi.ToolChoice{Mode: aipapi.ToolChoiceAny}, nil
		default:
			return aipapi.ToolChoice{}, fmt.Errorf("openairesponses: unsupported tool_choice string %q", s)
		}
	}
	var obj struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &obj); err != nil {
		return aipapi.ToolChoice{}, fmt.Errorf("openairesponses: tool_choice: %w", err)
	}
	switch strings.TrimSpace(obj.Type) {
	case "custom":
		if strings.TrimSpace(obj.Name) == "" {
			return aipapi.ToolChoice{}, errors.New("openairesponses: tool_choice custom name is required")
		}
		return aipapi.ToolChoice{Mode: aipapi.ToolChoiceRequired, Name: obj.Name, Custom: true}, nil
	case "function":
		name := strings.TrimSpace(obj.Function.Name)
		if name == "" {
			return aipapi.ToolChoice{}, errors.New("openairesponses: tool_choice function name is required")
		}
		resolved, err := namespaceTools.resolveToolChoiceName(name)
		if err != nil {
			return aipapi.ToolChoice{}, fmt.Errorf("openairesponses: tool_choice: %w", err)
		}
		return aipapi.ToolChoice{Mode: aipapi.ToolChoiceRequired, Name: resolved}, nil
	default:
		return aipapi.ToolChoice{}, fmt.Errorf("openairesponses: unsupported tool_choice type %q", obj.Type)
	}
}

// ModelFromCall returns the wire model string stored during decode.
func ModelFromCall(c *aipapi.Call) string {
	return openaiwire.ModelFromExtensions(c, extModelJSONKey)
}
