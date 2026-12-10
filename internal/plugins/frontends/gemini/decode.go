package gemini

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/jsonpresence"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/identitywire"
	frontendlimits "github.com/aiproxer/aiproxer/internal/plugins/frontends/limits"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openaiwire"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const extModelJSONKey = "gemini.model"

// DecodeOptions configures decoding of a generateContent request body.
type DecodeOptions struct {
	// RouteSelector is required (e.g. "stub:gemini-2.0-flash"); usually from X-AIP-Route header.
	RouteSelector string
	// Model is taken from the URL path (…/models/{model}:generateContent); must be non-empty.
	Model string
	// Stream is true when the request targets :streamGenerateContent.
	Stream  bool
	Headers http.Header
	// HTTPHeaders carries configured header aliases; zero value uses defaults.
	HTTPHeaders aipsdk.HTTPHeaders
	// syntaxValidated marks body as the unchanged bytes of a completed ingress
	// scan, so decode can skip validating them again.
	syntaxValidated bool
}

// DecodedGenerate is the result of decoding a generateContent JSON body.
type DecodedGenerate struct {
	Call   *aipapi.Call
	Stream bool
	Model  string
}

type wireGenerate struct {
	Contents          []jsoncodec.RawMessage `json:"contents"`
	SystemInstruction jsoncodec.RawMessage   `json:"systemInstruction"`
	GenerationConfig  jsoncodec.RawMessage   `json:"generationConfig"`
	Tools             jsoncodec.RawMessage   `json:"tools"`
	ToolConfig        jsoncodec.RawMessage   `json:"toolConfig"`
}

type wireContent struct {
	Role  string                 `json:"role"`
	Parts []jsoncodec.RawMessage `json:"parts"`
}

type wireBlob struct {
	MIMEType      string `json:"mimeType"`
	MIMETypeSnake string `json:"mime_type"`
	Data          string `json:"data"`
}

// DecodeGenerateContentRequest maps a Gemini generateContent JSON body into a canonical call.
func DecodeGenerateContentRequest(body []byte, opts DecodeOptions) (*DecodedGenerate, error) {
	sel := strings.TrimSpace(opts.RouteSelector)
	if sel == "" {
		return nil, errors.New("gemini: route selector is required: send a model with a route prefix (for example \"backend:model\")")
	}
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		return nil, errors.New("gemini: model is required")
	}

	var w wireGenerate
	unmarshal := jsoncodec.Unmarshal
	if opts.syntaxValidated {
		unmarshal = jsoncodec.UnmarshalValidated
	}
	if err := unmarshal(body, &w); err != nil {
		return nil, fmt.Errorf("gemini: invalid json: %w", err)
	}
	if len(w.Contents) == 0 {
		return nil, errors.New("gemini: contents is required")
	}
	if err := frontendlimits.Count("contents", len(w.Contents), frontendlimits.MaxMessages); err != nil {
		return nil, fmt.Errorf("gemini: %w", err)
	}

	instructions, err := parseSystemInstruction(w.SystemInstruction)
	if err != nil {
		return nil, fmt.Errorf("gemini: system instruction: %w", err)
	}
	msgs, err := parseContents(w.Contents)
	if err != nil {
		return nil, fmt.Errorf("gemini: contents: %w", err)
	}
	idPrefix, err := resolveFunctionIDs(msgs)
	if err != nil {
		return nil, fmt.Errorf("gemini: contents: %w", err)
	}
	genOpts, err := parseGenerationConfig(w.GenerationConfig)
	if err != nil {
		return nil, fmt.Errorf("gemini: generation config: %w", err)
	}
	tools, err := parseTools(w.Tools)
	if err != nil {
		return nil, fmt.Errorf("gemini: tools: %w", err)
	}
	toolChoice, err := parseToolConfig(w.ToolConfig, len(tools))
	if err != nil {
		return nil, fmt.Errorf("gemini: tool config: %w", err)
	}

	modelRaw, err := jsoncodec.Marshal(model)
	if err != nil {
		return nil, fmt.Errorf("gemini: marshal model extension: %w", err)
	}
	ext := map[string]jsoncodec.RawMessage{
		extModelJSONKey: modelRaw,
		aipapi.GeminiSyntheticToolIDPrefixExtension: jsoncodec.RawMessage(strconv.Quote(idPrefix)),
	}

	// Convert once at decode through candidate adaptation so split items
	// retain their original message envelopes (grouping, role, name) for
	// identity/anchor consumers. The strict public projector folds
	// Instructions into its items, so convert the messages alone and
	// retain Instructions on the call exactly as decoded, avoiding a
	// duplicated instruction.
	orderedTarget := aipapi.DefaultLegacyProjectionTarget(
		aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), aipapi.ReasoningReplaySupport{})
	adapted, err := aipapi.AdaptCallForCandidate(aipapi.Call{Messages: msgs}, orderedTarget)
	if err != nil {
		return nil, fmt.Errorf("gemini: contents: %w", err)
	}
	items := adapted.Items

	call := &aipapi.Call{
		Route:        aipapi.RouteIntent{Selector: sel},
		Instructions: instructions,
		Items:        items,
		Tools:        tools,
		ToolChoice:   toolChoice,
		Options:      genOpts,
		Extensions:   ext,
		Invocation: aipapi.Invocation{
			Operation:    aipapi.OperationGeminiGenerateContent,
			DeliveryMode: aipapi.DeliveryModeFromClientStream(opts.Stream),
		},
	}
	if opts.Headers != nil {
		sessionwire.ApplyAuthoritativeHeaders(&call.Session, opts.Headers)
		identitywire.CaptureClientUserAgent(&call.Invocation, opts.Headers)
	}
	if err := sessionwire.ApplyWorkspaceHint(call, opts.Headers, opts.HTTPHeaders); err != nil {
		return nil, fmt.Errorf("gemini: %w", err)
	}
	return &DecodedGenerate{Call: call, Stream: opts.Stream, Model: model}, nil
}

func parseSystemInstruction(raw jsoncodec.RawMessage) ([]aipapi.Message, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return nil, nil
	}
	var wc wireContent
	if err := jsoncodec.UnmarshalValidated(raw, &wc); err != nil {
		return nil, fmt.Errorf("gemini: systemInstruction: %w", err)
	}
	if len(wc.Parts) == 0 {
		return nil, errors.New("gemini: systemInstruction requires parts")
	}
	if err := frontendlimits.Count("systemInstruction.parts", len(wc.Parts), frontendlimits.MaxParts); err != nil {
		return nil, err
	}
	parts, err := parseParts(wc.Parts)
	if err != nil {
		return nil, fmt.Errorf("gemini: systemInstruction: %w", err)
	}
	instructions := []aipapi.Message{{Role: aipapi.RoleSystem, Parts: parts}}
	_, err = resolveFunctionIDs(instructions)
	return instructions, err
}

func parseContents(items []jsoncodec.RawMessage) ([]aipapi.Message, error) {
	out := make([]aipapi.Message, 0, len(items))
	for i, raw := range items {
		var wc wireContent
		if err := jsoncodec.UnmarshalValidated(raw, &wc); err != nil {
			return nil, fmt.Errorf("gemini: contents[%d]: %w", i, err)
		}
		role, err := mapGeminiRole(wc.Role)
		if err != nil {
			return nil, fmt.Errorf("gemini: contents[%d]: %w", i, err)
		}
		if len(wc.Parts) == 0 {
			return nil, fmt.Errorf("gemini: contents[%d]: parts is required", i)
		}
		if err := frontendlimits.Count("parts", len(wc.Parts), frontendlimits.MaxParts); err != nil {
			return nil, fmt.Errorf("gemini: contents[%d]: %w", i, err)
		}
		parts, err := parseParts(wc.Parts)
		if err != nil {
			return nil, fmt.Errorf("gemini: contents[%d]: %w", i, err)
		}
		out = append(out, aipapi.Message{Role: role, Parts: parts})
	}
	return out, nil
}

func resolveFunctionIDs(messages []aipapi.Message) (string, error) {
	usedIDs := make(map[string]struct{})
	explicitMatches, err := matchExplicitFunctionIDs(messages, usedIDs)
	if err != nil {
		return "", err
	}
	idPrefix := availableSyntheticToolIDPrefix(messages)
	nextID := 0
	freshID := func(preferred string) string {
		id := preferred
		for {
			if _, used := usedIDs[id]; id != "" && !used {
				usedIDs[id] = struct{}{}
				return id
			}
			nextID++
			id = idPrefix + strconv.Itoa(nextID)
		}
	}
	pending := make(map[string][]string)
	for _, message := range messages {
		for i := range message.Parts {
			part := &message.Parts[i]
			switch {
			case part.Kind == aipapi.PartJSON && part.ToolName != "":
				if part.ToolCallID == "" {
					part.ToolCallID = freshID("")
				}
				if message.Role == aipapi.RoleAssistant && !explicitMatches[part] {
					pending[part.ToolName] = append(pending[part.ToolName], part.ToolCallID)
				}
			case part.Kind == aipapi.PartToolResult && part.ToolCallID == "":
				ids := pending[part.ToolName]
				if len(ids) == 0 {
					part.ToolCallID = freshID(part.ToolName)
					continue
				}
				part.ToolCallID = ids[0]
				pending[part.ToolName] = ids[1:]
			}
		}
	}
	return idPrefix, nil
}

// A single bounded namespace identifies synthesized IDs across the connector
// boundary. Reserve explicit IDs and names used by standalone result parts.
func availableSyntheticToolIDPrefix(messages []aipapi.Message) string {
	const base = "gemini-call-"
	var occupied map[string]bool
	reserve := func(value string) {
		suffix, ok := strings.CutPrefix(strings.TrimSpace(value), base)
		if !ok {
			return
		}
		if occupied == nil {
			occupied = make(map[string]bool)
		}
		if token, _, ok := strings.Cut(suffix, "-"); ok {
			occupied[token] = true
		}
	}
	for _, message := range messages {
		for _, part := range message.Parts {
			reserve(part.ToolCallID)
			reserve(part.ToolName)
		}
	}
	if occupied == nil {
		return base
	}
	for i := 1; ; i++ {
		token := strconv.Itoa(i)
		if !occupied[token] {
			return base + token + "-"
		}
	}
}

// Match explicit results first so an earlier ID-less result cannot consume their calls.
func matchExplicitFunctionIDs(messages []aipapi.Message, usedIDs map[string]struct{}) (map[*aipapi.Part]bool, error) {
	calls := make(map[string]*aipapi.Part)
	matched := make(map[*aipapi.Part]bool)
	for i, message := range messages {
		for j := range message.Parts {
			part := &message.Parts[j]
			if part.ToolCallID == "" {
				continue
			}
			usedIDs[part.ToolCallID] = struct{}{}
			switch {
			case message.Role == aipapi.RoleAssistant && part.Kind == aipapi.PartJSON:
				calls[part.ToolCallID] = part
			case part.Kind == aipapi.PartToolResult:
				if call := calls[part.ToolCallID]; call != nil {
					if call.ToolName != part.ToolName {
						return nil, &aipapi.RejectError{Reason: fmt.Sprintf("gemini: contents[%d]: function call and response names must match for the same ID", i)}
					}
					matched[call] = true
				}
			}
		}
	}
	return matched, nil
}

func mapGeminiRole(r string) (aipapi.Role, error) {
	switch strings.TrimSpace(strings.ToLower(r)) {
	case "user":
		return aipapi.RoleUser, nil
	case "model":
		return aipapi.RoleAssistant, nil
	case "":
		return aipapi.RoleUser, nil
	default:
		return "", fmt.Errorf("unsupported role %q", r)
	}
}

func parseParts(raw []jsoncodec.RawMessage) ([]aipapi.Part, error) {
	out := make([]aipapi.Part, 0, len(raw))
	for i, p := range raw {
		part, err := parsePart(p)
		if err != nil {
			return nil, fmt.Errorf("parts[%d]: %w", i, err)
		}
		out = append(out, part)
	}
	return out, nil
}

func parsePart(raw jsoncodec.RawMessage) (aipapi.Part, error) {
	var keys map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(raw, &keys); err != nil {
		return aipapi.Part{}, err
	}
	if t, ok := keys["text"]; ok {
		var s string
		if err := jsoncodec.UnmarshalValidated(t, &s); err != nil {
			return aipapi.Part{}, err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return aipapi.Part{}, errors.New("text part requires non-empty text")
		}
		return aipapi.TextPart(s), nil
	}
	// functionResponse: tool result sent back by the client in a "user" turn.
	if fr, ok := keys["functionResponse"]; ok {
		return parseFunctionResponsePart(fr)
	}
	if fr, ok := keys["function_response"]; ok {
		return parseFunctionResponsePart(fr)
	}
	// functionCall: model-generated tool call in an "model" turn (multi-turn history).
	if fc, ok := keys["functionCall"]; ok {
		return parseFunctionCallPart(fc)
	}
	if fc, ok := keys["function_call"]; ok {
		return parseFunctionCallPart(fc)
	}
	var inlineRaw jsoncodec.RawMessage
	if v, ok := keys["inlineData"]; ok {
		inlineRaw = v
	} else if v, ok := keys["inline_data"]; ok {
		inlineRaw = v
	}
	if len(inlineRaw) > 0 {
		return parseInlineDataPart(inlineRaw)
	}
	return aipapi.Part{}, errors.New("unsupported part (need text or inlineData)")
}

func parseFunctionCallPart(raw jsoncodec.RawMessage) (aipapi.Part, error) {
	var w struct {
		ID   string               `json:"id"`
		Name string               `json:"name"`
		Args jsoncodec.RawMessage `json:"args"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &w); err != nil {
		return aipapi.Part{}, err
	}
	if strings.TrimSpace(w.Name) == "" {
		return aipapi.Part{}, errors.New("functionCall requires name")
	}
	args := w.Args
	if len(args) == 0 {
		args = jsoncodec.RawMessage(`{}`)
	}
	if err := frontendlimits.Bytes("functionCall.args", len(args), frontendlimits.MaxRawJSONPayload); err != nil {
		return aipapi.Part{}, err
	}
	return aipapi.Part{
		Kind:       aipapi.PartJSON,
		ToolCallID: w.ID,
		ToolName:   w.Name,
		Content:    args,
	}, nil
}

func parseFunctionResponsePart(raw jsoncodec.RawMessage) (aipapi.Part, error) {
	var w struct {
		ID       string               `json:"id"`
		Name     string               `json:"name"`
		Response jsoncodec.RawMessage `json:"response"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &w); err != nil {
		return aipapi.Part{}, err
	}
	if strings.TrimSpace(w.Name) == "" {
		return aipapi.Part{}, errors.New("functionResponse requires name")
	}
	resp := w.Response
	if len(resp) == 0 {
		resp = jsoncodec.RawMessage(`{}`)
	}
	if err := frontendlimits.Bytes("functionResponse.response", len(resp), frontendlimits.MaxRawJSONPayload); err != nil {
		return aipapi.Part{}, err
	}
	// Flatten response to text for canonical PartToolResult.
	// Store the raw JSON as text so downstream can use it.
	return aipapi.Part{
		Kind:       aipapi.PartToolResult,
		ToolCallID: w.ID,
		ToolName:   w.Name,
		Text:       string(resp),
	}, nil
}

func parseInlineDataPart(raw jsoncodec.RawMessage) (aipapi.Part, error) {
	var b wireBlob
	if err := jsoncodec.UnmarshalValidated(raw, &b); err != nil {
		return aipapi.Part{}, err
	}
	mime := strings.TrimSpace(b.MIMEType)
	if mime == "" {
		mime = strings.TrimSpace(b.MIMETypeSnake)
	}
	data := strings.TrimSpace(b.Data)
	if data == "" {
		return aipapi.Part{}, errors.New("inlineData requires data")
	}
	if err := frontendlimits.StringBytes("inlineData.data", data, frontendlimits.MaxBase64Data); err != nil {
		return aipapi.Part{}, err
	}
	if mime == "" {
		mime = "application/octet-stream"
	}
	ref := "data:" + mime + ";base64," + data
	if strings.HasPrefix(mime, "image/") {
		return aipapi.Part{Kind: aipapi.PartImageRef, ImageRef: ref, ImageMIME: mime}, nil
	}
	name := "attachment"
	if mime == "application/pdf" {
		name = "document.pdf"
	}
	return aipapi.FilePart(ref, mime, name), nil
}

func parseGenerationConfig(raw jsoncodec.RawMessage) (aipapi.GenerationOptions, error) {
	var o aipapi.GenerationOptions
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return o, nil
	}
	var w struct {
		Temperature     *float64  `json:"temperature"`
		TopP            *float64  `json:"topP"`
		MaxOutputTokens *int      `json:"maxOutputTokens"`
		StopSequences   []*string `json:"stopSequences"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &w); err != nil {
		return o, fmt.Errorf("generationConfig: %w", err)
	}
	o.Temperature = w.Temperature
	o.TopP = w.TopP
	o.MaxOutputTokens = w.MaxOutputTokens
	if err := frontendlimits.Count("stopSequences", len(w.StopSequences), 5); err != nil {
		return o, err
	}
	if w.StopSequences != nil {
		o.StopSequences = make([]string, len(w.StopSequences))
		for i, stop := range w.StopSequences {
			if stop == nil {
				return o, fmt.Errorf("stopSequences[%d] must be a string", i)
			}
			o.StopSequences[i] = *stop
		}
	}
	return o, nil
}

func parseTools(raw jsoncodec.RawMessage) ([]aipapi.ToolDef, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		return nil, nil
	}
	var items []jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(raw, &items); err != nil {
		return nil, fmt.Errorf("tools: %w", err)
	}
	if err := frontendlimits.Count("tools", len(items), frontendlimits.MaxTools); err != nil {
		return nil, err
	}
	out := make([]aipapi.ToolDef, 0, len(items))
	declarations := 0
	for i, it := range items {
		var w struct {
			FunctionDeclarations []jsoncodec.RawMessage `json:"functionDeclarations"`
		}
		if err := jsoncodec.UnmarshalValidated(it, &w); err != nil {
			return nil, fmt.Errorf("tools[%d]: %w", i, err)
		}
		declarations += len(w.FunctionDeclarations)
		if err := frontendlimits.Count("functionDeclarations", declarations, frontendlimits.MaxTools); err != nil {
			return nil, err
		}
		for j, fd := range w.FunctionDeclarations {
			tool, err := parseFunctionDeclaration(fd)
			if err != nil {
				return nil, fmt.Errorf("tools[%d].functionDeclarations[%d]: %w", i, j, err)
			}
			out = append(out, tool)
		}
	}
	return out, nil
}

func parseFunctionDeclaration(raw jsoncodec.RawMessage) (aipapi.ToolDef, error) {
	var fn struct {
		Name                 string               `json:"name"`
		Description          string               `json:"description"`
		Parameters           jsoncodec.RawMessage `json:"parameters"`
		ParametersJSONSchema jsoncodec.RawMessage `json:"parametersJsonSchema"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &fn); err != nil {
		return aipapi.ToolDef{}, err
	}
	if strings.TrimSpace(fn.Name) == "" {
		return aipapi.ToolDef{}, errors.New("name is required")
	}
	params := fn.Parameters
	switch {
	case jsonpresence.IsPresentNonNullJSON(fn.ParametersJSONSchema) && jsonpresence.IsPresentNonNullJSON(params):
		return aipapi.ToolDef{}, errors.New("parameters and parametersJsonSchema are mutually exclusive")
	case jsonpresence.IsPresentNonNullJSON(fn.ParametersJSONSchema):
		params = fn.ParametersJSONSchema
	case len(params) == 0:
		params = jsoncodec.RawMessage(`{}`)
	}
	if err := frontendlimits.Bytes("functionDeclaration.parameters", len(params), frontendlimits.MaxToolSchema); err != nil {
		return aipapi.ToolDef{}, err
	}
	return aipapi.ToolDef{
		Name:        fn.Name,
		Description: fn.Description,
		Parameters:  params,
	}, nil
}

func parseToolConfig(raw jsoncodec.RawMessage, toolCount int) (aipapi.ToolChoice, error) {
	if jsonpresence.IsAbsentOrJSONNull(raw) {
		if toolCount == 0 {
			return aipapi.ToolChoice{Mode: aipapi.ToolChoiceAuto}, nil
		}
		return aipapi.ToolChoice{Mode: aipapi.ToolChoiceAuto}, nil
	}
	var w struct {
		FunctionCallingConfig *struct {
			Mode                 string   `json:"mode"`
			AllowedFunctionNames []string `json:"allowedFunctionNames"`
		} `json:"functionCallingConfig"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &w); err != nil {
		return aipapi.ToolChoice{}, fmt.Errorf("toolConfig: %w", err)
	}
	if w.FunctionCallingConfig == nil {
		return aipapi.ToolChoice{Mode: aipapi.ToolChoiceAuto}, nil
	}
	switch strings.TrimSpace(w.FunctionCallingConfig.Mode) {
	case "", "MODE_UNSPECIFIED", "AUTO":
		return aipapi.ToolChoice{Mode: aipapi.ToolChoiceAuto}, nil
	case "ANY":
		return aipapi.ToolChoice{Mode: aipapi.ToolChoiceAny}, nil
	case "NONE":
		return aipapi.ToolChoice{Mode: aipapi.ToolChoiceNone}, nil
	default:
		return aipapi.ToolChoice{}, fmt.Errorf("unsupported toolConfig.functionCallingConfig.mode %q", w.FunctionCallingConfig.Mode)
	}
}

// ModelFromCall returns the wire model string stored during decode.
func ModelFromCall(c *aipapi.Call) string {
	return openaiwire.ModelFromExtensions(c, extModelJSONKey)
}
