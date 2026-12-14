package gemini

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/core/jsonpresence"
	"github.com/aiproxer/aiproxer/internal/core/jsonshape"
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

	items, err := contentItems(msgs)
	if err != nil {
		return nil, fmt.Errorf("gemini: contents: %w", err)
	}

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
	if _, partsSpan, partsSeen, ok := scanWireContent(raw); ok {
		if !partsSeen {
			return nil, errors.New("gemini: systemInstruction requires parts")
		}
		if count, okCount := countJSONArrayElems(partsSpan); okCount {
			if count == 0 {
				return nil, errors.New("gemini: systemInstruction requires parts")
			}
			if err := frontendlimits.Count("systemInstruction.parts", count, frontendlimits.MaxParts); err != nil {
				return nil, err
			}
			parts, err := parsePartsArray(partsSpan, count)
			if err != nil {
				return nil, fmt.Errorf("gemini: systemInstruction: %w", err)
			}
			instructions := []aipapi.Message{{Role: aipapi.RoleSystem, Parts: parts}}
			_, err = resolveFunctionIDs(instructions)
			return instructions, err
		}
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
		if msg, handled, err := parseContentMessageFast(raw, i); handled {
			if err != nil {
				return nil, err
			}
			out = append(out, msg)
			continue
		}
		msg, err := parseContentMessage(raw, i)
		if err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	return out, nil
}

func parseContentMessage(raw jsoncodec.RawMessage, i int) (aipapi.Message, error) {
	var wc wireContent
	if err := jsoncodec.UnmarshalValidated(raw, &wc); err != nil {
		return aipapi.Message{}, fmt.Errorf("gemini: contents[%d]: %w", i, err)
	}
	role, err := mapGeminiRole(wc.Role)
	if err != nil {
		return aipapi.Message{}, fmt.Errorf("gemini: contents[%d]: %w", i, err)
	}
	if len(wc.Parts) == 0 {
		return aipapi.Message{}, fmt.Errorf("gemini: contents[%d]: parts is required", i)
	}
	if err := frontendlimits.Count("parts", len(wc.Parts), frontendlimits.MaxParts); err != nil {
		return aipapi.Message{}, fmt.Errorf("gemini: contents[%d]: %w", i, err)
	}
	parts, err := parseParts(wc.Parts)
	if err != nil {
		return aipapi.Message{}, fmt.Errorf("gemini: contents[%d]: %w", i, err)
	}
	return aipapi.Message{Role: role, Parts: parts}, nil
}

// parseContentMessageFast extracts the role string and parts element
// spans from one contents element by byte scan, declining (handled
// false) to parseContentMessage on any irregularity so error text and
// validation order stay identical. Spans borrow raw synchronously;
// parsePart copies everything it retains into the resulting Message.
func parseContentMessageFast(raw []byte, i int) (aipapi.Message, bool, error) {
	roleStr, partsSpan, partsSeen, ok := scanWireContent(raw)
	if !ok {
		return aipapi.Message{}, false, nil
	}
	role, err := mapGeminiRole(roleStr)
	if err != nil {
		return aipapi.Message{}, true, fmt.Errorf("gemini: contents[%d]: %w", i, err)
	}
	if !partsSeen {
		return aipapi.Message{}, true, fmt.Errorf("gemini: contents[%d]: parts is required", i)
	}
	count, ok := countJSONArrayElems(partsSpan)
	if !ok {
		return aipapi.Message{}, false, nil
	}
	if count == 0 {
		return aipapi.Message{}, true, fmt.Errorf("gemini: contents[%d]: parts is required", i)
	}
	if err := frontendlimits.Count("parts", count, frontendlimits.MaxParts); err != nil {
		return aipapi.Message{}, true, fmt.Errorf("gemini: contents[%d]: %w", i, err)
	}
	parts, err := parsePartsArray(partsSpan, count)
	if err != nil {
		return aipapi.Message{}, true, fmt.Errorf("gemini: contents[%d]: %w", i, err)
	}
	return aipapi.Message{Role: role, Parts: parts}, true, nil
}

// scanWireContent extracts the role value and parts array span of a
// wireContent object by byte scan. It declines on escaped or
// non-ASCII keys, folded spellings of role/parts, duplicate
// role/parts keys, more members than the caller's buffer, a
// non-string or escaped role value, or a non-array parts value, so
// the caller keeps the authoritative unmarshal for every spelling
// the scan cannot decide exactly.
func scanWireContent(raw []byte) (string, []byte, bool, bool) {
	var members [8]partMemberSpan
	n, ok := scanObjectMemberSpans(raw, members[:])
	if !ok {
		return "", nil, false, false
	}
	var roleVal []byte
	roleSeen := false
	var partsSpan []byte
	partsSeen := false
	for _, m := range members[:n] {
		key := raw[m.keyLo:m.keyHi]
		switch {
		case equalBytesString(key, "role"):
			if roleSeen {
				return "", nil, false, false
			}
			roleSeen = true
			roleVal = raw[m.valLo:m.valHi]
		case equalBytesString(key, "parts"):
			if partsSeen {
				return "", nil, false, false
			}
			partsSeen = true
			partsSpan = raw[m.valLo:m.valHi]
		default:
			if isFoldedVariantOf(key, "role") || isFoldedVariantOf(key, "parts") {
				return "", nil, false, false
			}
			if !jsoncodec.Valid(raw[m.valLo:m.valHi]) {
				return "", nil, false, false
			}
		}
	}
	role := ""
	if roleSeen {
		s, fast := fastRawJSONString(roleVal)
		if !fast {
			return "", nil, false, false
		}
		role = s
	}
	if partsSeen && (len(partsSpan) == 0 || partsSpan[0] != '[') {
		return "", nil, false, false
	}
	return role, partsSpan, partsSeen, true
}

func equalBytesString(b []byte, s string) bool {
	if len(b) != len(s) {
		return false
	}
	for i := range b {
		if b[i] != s[i] {
			return false
		}
	}
	return true
}

func isFoldedVariantOf(key []byte, target string) bool {
	return len(key) == len(target) && !equalBytesString(key, target) && equalFoldASCIIBytes(key, target)
}

type jsonArrayElems struct {
	raw   []byte
	i     int
	count int
	done  bool
	bad   bool
}

func newJSONArrayElems(raw []byte) jsonArrayElems {
	return jsonArrayElems{raw: raw, i: 1}
}

func (it *jsonArrayElems) next() ([]byte, bool) {
	if it.done || it.bad {
		return nil, false
	}
	it.i = skipPartJSONWS(it.raw, it.i)
	if it.i >= len(it.raw) {
		it.bad = true
		return nil, false
	}
	if it.raw[it.i] == ']' {
		it.i++
		it.done = true
		return nil, false
	}
	if it.count > 0 {
		if it.raw[it.i] != ',' {
			it.bad = true
			return nil, false
		}
		it.i = skipPartJSONWS(it.raw, it.i+1)
		if it.i >= len(it.raw) || it.raw[it.i] == ']' || it.raw[it.i] == ',' {
			it.bad = true
			return nil, false
		}
	}
	start := it.i
	end, ok := skipPartJSONValue(it.raw, start)
	if !ok || end == start {
		it.bad = true
		return nil, false
	}
	it.i = end
	it.count++
	return it.raw[start:end], true
}

func (it *jsonArrayElems) finish() bool {
	if it.bad {
		return false
	}
	for !it.done && !it.bad {
		it.next()
	}
	if it.bad || !it.done {
		return false
	}
	return skipPartJSONWS(it.raw, it.i) == len(it.raw)
}

func countJSONArrayElems(raw []byte) (int, bool) {
	it := newJSONArrayElems(raw)
	for {
		if _, more := it.next(); !more {
			break
		}
	}
	if !it.finish() {
		return 0, false
	}
	return it.count, true
}

func parsePartsArray(raw []byte, count int) ([]aipapi.Part, error) {
	it := newJSONArrayElems(raw)
	out := make([]aipapi.Part, 0, count)
	for {
		span, more := it.next()
		if !more {
			break
		}
		part, err := parsePart(jsoncodec.RawMessage(span))
		if err != nil {
			return nil, fmt.Errorf("parts[%d]: %w", it.count-1, err)
		}
		out = append(out, part)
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

// wirePart is the plain decode shape for one Gemini part. All fields stay
// raw so presence (including explicit null) and error behavior match the
// historical map decode exactly; parsePart guards folded-key acceptance
// with a scanned key list and falls back to parsePartMap when needed.
type wirePart struct {
	Text               jsoncodec.RawMessage `json:"text,omitempty"`
	FunctionResponse   jsoncodec.RawMessage `json:"functionResponse,omitempty"`
	FunctionResponseSn jsoncodec.RawMessage `json:"function_response,omitempty"`
	FunctionCall       jsoncodec.RawMessage `json:"functionCall,omitempty"`
	FunctionCallSn     jsoncodec.RawMessage `json:"function_call,omitempty"`
	InlineData         jsoncodec.RawMessage `json:"inlineData,omitempty"`
	InlineDataSn       jsoncodec.RawMessage `json:"inline_data,omitempty"`
}

func parsePart(raw jsoncodec.RawMessage) (aipapi.Part, error) {
	var members [8]partMemberSpan
	if n, ok := scanObjectMemberSpans(raw, members[:]); ok {
		var keys [8]partKeySpan
		for i := 0; i < n; i++ {
			keys[i] = partKeySpan{members[i].keyLo, members[i].keyHi}
		}
		if hasFoldedPartKeyVariantSpans(raw, keys[:n]) {
			return parsePartMap(raw)
		}
		if part, handled, err := decodePartMembers(raw, members[:n]); handled {
			return part, err
		}
	}
	if keys, n, ok := scanPartTopLevelKeys(raw); ok {
		if hasFoldedPartKeyVariantSpans(raw, keys[:n]) {
			return parsePartMap(raw)
		}
		var w wirePart
		if err := jsoncodec.UnmarshalValidated(raw, &w); err == nil {
			return decodeWirePart(w)
		}
		return parsePartMap(raw)
	}
	if keys, ok := partTopLevelKeys(raw); ok && !hasFoldedPartKeyVariant(keys) {
		var w wirePart
		if err := jsoncodec.UnmarshalValidated(raw, &w); err == nil {
			return decodeWirePart(w)
		}
	}
	return parsePartMap(raw)
}

// fastRawJSONString returns the decoded string for an escape-free JSON
// string token without re-unmarshaling it. The token comes from an
// already-validated parent decode; any escape, quote, control byte, or
// invalid UTF-8 declines so the caller keeps the authoritative unmarshal
// (including invalid-UTF-8 replacement semantics).
func fastRawJSONString(raw []byte) (string, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", false
	}
	inner := raw[1 : len(raw)-1]
	hasHigh := false
	for _, c := range inner {
		if c == '\\' || c == '"' || c < 0x20 {
			return "", false
		}
		if c >= 0x80 {
			hasHigh = true
		}
	}
	if hasHigh && !utf8.Valid(inner) {
		return "", false
	}
	return string(inner), true
}

func decodeWirePart(w wirePart) (aipapi.Part, error) {
	if len(w.Text) > 0 {
		s, ok := fastRawJSONString(w.Text)
		if !ok {
			if err := jsoncodec.UnmarshalValidated(w.Text, &s); err != nil {
				return aipapi.Part{}, err
			}
		}
		if strings.TrimSpace(s) == "" {
			return aipapi.Part{}, errors.New("text part requires non-empty text")
		}
		return aipapi.TextPart(s), nil
	}
	if len(w.FunctionResponse) > 0 {
		return parseFunctionResponsePart(w.FunctionResponse)
	}
	if len(w.FunctionResponseSn) > 0 {
		return parseFunctionResponsePart(w.FunctionResponseSn)
	}
	if len(w.FunctionCall) > 0 {
		return parseFunctionCallPart(w.FunctionCall)
	}
	if len(w.FunctionCallSn) > 0 {
		return parseFunctionCallPart(w.FunctionCallSn)
	}
	if len(w.InlineData) > 0 {
		return parseInlineDataPart(w.InlineData)
	}
	if len(w.InlineDataSn) > 0 {
		return parseInlineDataPart(w.InlineDataSn)
	}
	return aipapi.Part{}, errors.New("unsupported part (need text or inlineData)")
}

// decodePartMembers resolves a part from scanned member spans in
// decodeWirePart priority order. Value spans borrow raw synchronously:
// text is copied by fastRawJSONString or unmarshal, and the
// function/inline sub-parsers copy every RawMessage they retain.
// Duplicate recognized keys decline (handled false) so the struct
// decode below keeps its last-wins semantics.
func decodePartMembers(raw []byte, members []partMemberSpan) (aipapi.Part, bool, error) {
	for _, m := range members {
		known := false
		for _, target := range partKeyTargets {
			if equalBytesString(raw[m.keyLo:m.keyHi], target) {
				known = true
				break
			}
		}
		if !known && !jsoncodec.Valid(raw[m.valLo:m.valHi]) {
			return aipapi.Part{}, false, nil
		}
	}
	for _, target := range partKeyTargets {
		count := 0
		for _, m := range members {
			if equalBytesString(raw[m.keyLo:m.keyHi], target) {
				count++
			}
		}
		if count > 1 {
			return aipapi.Part{}, false, nil
		}
	}
	for _, target := range partKeyTargets {
		for _, m := range members {
			if !equalBytesString(raw[m.keyLo:m.keyHi], target) {
				continue
			}
			value := raw[m.valLo:m.valHi]
			switch target {
			case "text":
				s, fast := fastRawJSONString(value)
				if !fast {
					if err := jsoncodec.UnmarshalValidated(value, &s); err != nil {
						return aipapi.Part{}, true, err
					}
				}
				if strings.TrimSpace(s) == "" {
					return aipapi.Part{}, true, errors.New("text part requires non-empty text")
				}
				return aipapi.TextPart(s), true, nil
			case "functionResponse", "function_response":
				part, err := parseFunctionResponsePart(jsoncodec.RawMessage(value))
				return part, true, err
			case "functionCall", "function_call":
				part, err := parseFunctionCallPart(jsoncodec.RawMessage(value))
				return part, true, err
			default:
				part, err := parseInlineDataPart(jsoncodec.RawMessage(value))
				return part, true, err
			}
		}
	}
	return aipapi.Part{}, true, errors.New("unsupported part (need text or inlineData)")
}

var partKeyTargets = [...]string{"text", "functionResponse", "function_response", "functionCall", "function_call", "inlineData", "inline_data"}

// hasFoldedPartKeyVariant reports whether keys contain a case-folded
// spelling of a recognized part key. The historical map decode matched
// keys exactly; folded spellings must take that path, not the struct
// decode's folded matching.
func hasFoldedPartKeyVariant(keys []string) bool {
	for _, key := range keys {
		for _, target := range partKeyTargets {
			if key != target && strings.EqualFold(key, target) {
				return true
			}
		}
	}
	return false
}

type partKeySpan struct{ lo, hi int }

func skipPartJSONWS(raw []byte, i int) int {
	for i < len(raw) {
		switch raw[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

func skipPartJSONString(raw []byte, i int) (int, bool) {
	for j := i + 1; j < len(raw); {
		switch raw[j] {
		case '"':
			return j + 1, true
		case '\\':
			j += 2
			continue
		}
		j++
	}
	return 0, false
}

func skipPartJSONValue(raw []byte, i int) (int, bool) {
	switch raw[i] {
	case '"':
		return skipPartJSONString(raw, i)
	case '{', '[':
		depth := 0
		for j := i; j < len(raw); {
			switch raw[j] {
			case '"':
				end, ok := skipPartJSONString(raw, j)
				if !ok {
					return 0, false
				}
				j = end
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return j + 1, true
				}
				if depth < 0 {
					return 0, false
				}
			}
			j++
		}
		return 0, false
	default:
		j := i
		for j < len(raw) {
			switch raw[j] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return j, true
			}
			j++
		}
		return j, true
	}
}

// scanPartTopLevelKeys collects escape-free ASCII top-level key spans with
// a depth-tracking byte scan into a stack array. It declines (ok=false)
// when a key contains a backslash or a byte >= 0x80, when there are more
// than eight keys, or when the shape is not a clean object, so the caller
// falls back to the scanner pass below, preserving folded-variant
// semantics for every spelling the byte scan cannot decide exactly.
func scanPartTopLevelKeys(raw []byte) ([8]partKeySpan, int, bool) {
	var members [8]partMemberSpan
	n, ok := scanObjectMemberSpans(raw, members[:])
	var keys [8]partKeySpan
	for i := 0; i < n; i++ {
		keys[i] = partKeySpan{members[i].keyLo, members[i].keyHi}
	}
	return keys, n, ok
}

type partMemberSpan struct {
	keyLo, keyHi int
	valLo, valHi int
}

// scanObjectMemberSpans collects top-level member key and value spans
// into members with the same decline discipline as
// scanPartTopLevelKeys: escaped, non-ASCII, or control bytes in keys,
// more members than members holds, or any irregular shape declines.
func scanObjectMemberSpans(raw []byte, members []partMemberSpan) (int, bool) {
	n := 0
	i := skipPartJSONWS(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return 0, false
	}
	i = skipPartJSONWS(raw, i+1)
	if i < len(raw) && raw[i] == '}' {
		if skipPartJSONWS(raw, i+1) != len(raw) {
			return 0, false
		}
		return 0, true
	}
	afterComma := false
	for {
		i = skipPartJSONWS(raw, i)
		if i >= len(raw) {
			return 0, false
		}
		if raw[i] == '}' {
			if afterComma {
				return 0, false
			}
			i++
			break
		}
		if raw[i] != '"' || n >= len(members) {
			return 0, false
		}
		keyStart := i
		j := i + 1
		for j < len(raw) {
			c := raw[j]
			if c == '"' {
				break
			}
			if c == '\\' || c >= 0x80 || c < 0x20 {
				return 0, false
			}
			j++
		}
		if j >= len(raw) {
			return 0, false
		}
		keyLo, keyHi := keyStart+1, j
		i = skipPartJSONWS(raw, j+1)
		if i >= len(raw) || raw[i] != ':' {
			return 0, false
		}
		i = skipPartJSONWS(raw, i+1)
		if i >= len(raw) {
			return 0, false
		}
		end, ok := skipPartJSONValue(raw, i)
		if !ok {
			return 0, false
		}
		members[n] = partMemberSpan{keyLo: keyLo, keyHi: keyHi, valLo: i, valHi: end}
		n++
		i = skipPartJSONWS(raw, end)
		if i >= len(raw) {
			return 0, false
		}
		if raw[i] == ',' {
			i++
			afterComma = true
			continue
		}
		if raw[i] == '}' {
			i++
			break
		}
		return 0, false
	}
	if skipPartJSONWS(raw, i) != len(raw) {
		return 0, false
	}
	return n, true
}

func hasFoldedPartKeyVariantSpans(raw []byte, keys []partKeySpan) bool {
	for _, span := range keys {
		key := raw[span.lo:span.hi]
		for _, target := range partKeyTargets {
			if len(key) == len(target) && string(key) != target && equalFoldASCIIBytes(key, target) {
				return true
			}
		}
	}
	return false
}

func equalFoldASCIIBytes(a []byte, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// partTopLevelKeys lists the decoded top-level member names of a part
// object via one scanner pass. ok is false for non-objects and
// unscannable bodies, which take the historical map decode. It is the
// fallback for keys the byte scan declines (escaped, non-ASCII, or more
// than eight keys).
func partTopLevelKeys(raw jsoncodec.RawMessage) ([]string, bool) {
	var keys []string
	depth := 0
	rootObj := false
	handler := jsonshape.EventHandlerFunc(func(e jsonshape.Event) error {
		switch e.Type {
		case jsonshape.EventObjectStart, jsonshape.EventArrayStart:
			if depth == 0 {
				rootObj = e.Type == jsonshape.EventObjectStart
			}
			depth++
		case jsonshape.EventObjectEnd, jsonshape.EventArrayEnd:
			depth--
		case jsonshape.EventKey:
			if depth == 1 {
				keys = append(keys, e.Key)
			}
		}
		return nil
	})
	limits := jsonshape.Limits{MaxBytes: int64(len(raw)), MaxDepth: 10000}.Normalized(jsonshape.RequestEnvelopeLimits())
	scanner := jsonshape.NewScanner(context.Background(), limits, jsonshape.WithKeyEvents(), jsonshape.WithEventHandler(handler))
	if err := scanner.Feed(raw); err != nil {
		return nil, false
	}
	if _, err := scanner.Finish(); err != nil {
		return nil, false
	}
	if !rootObj {
		return nil, false
	}
	return keys, true
}

func parsePartMap(raw jsoncodec.RawMessage) (aipapi.Part, error) {
	var keys map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(raw, &keys); err != nil {
		return aipapi.Part{}, err
	}
	if t, ok := keys["text"]; ok {
		s, ok := fastRawJSONString(t)
		if !ok {
			if err := jsoncodec.UnmarshalValidated(t, &s); err != nil {
				return aipapi.Part{}, err
			}
		}
		if strings.TrimSpace(s) == "" {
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
		// The stock Python SDK serializes this field with its proto
		// snake_case name; proto3 JSON parsers accept both spellings.
		ParametersJSONSchemaSnake jsoncodec.RawMessage `json:"parameters_json_schema"`
	}
	if err := jsoncodec.UnmarshalValidated(raw, &fn); err != nil {
		return aipapi.ToolDef{}, err
	}
	if strings.TrimSpace(fn.Name) == "" {
		return aipapi.ToolDef{}, errors.New("name is required")
	}
	params := fn.Parameters
	jsonSchemaForms := 0
	if jsonpresence.IsPresentNonNullJSON(fn.ParametersJSONSchema) {
		jsonSchemaForms++
		params = fn.ParametersJSONSchema
	}
	if jsonpresence.IsPresentNonNullJSON(fn.ParametersJSONSchemaSnake) {
		jsonSchemaForms++
		params = fn.ParametersJSONSchemaSnake
	}
	switch {
	case jsonSchemaForms > 1 || (jsonSchemaForms == 1 && jsonpresence.IsPresentNonNullJSON(fn.Parameters)):
		return aipapi.ToolDef{}, errors.New("parameters and parametersJsonSchema are mutually exclusive")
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
