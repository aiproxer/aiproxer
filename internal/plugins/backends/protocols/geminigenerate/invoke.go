package geminigenerate

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/mediaurl"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/streamjson"
	"github.com/aiproxer/aiproxer/internal/safecast"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"google.golang.org/genai"
)

// Extension key for wire model stored by the Gemini frontend decoder.
const extModelJSONKey = "gemini.model"

// StreamParams holds inputs for [genai.Models.GenerateContentStream].
type StreamParams struct {
	Model    string
	Contents []*genai.Content
	Config   *genai.GenerateContentConfig
}

func newGenaiClient(ctx context.Context, cfg Config, apiKey string) (*genai.Client, error) {
	// This backend serves the Gemini Developer API on v1beta. Pin both the
	// backend and the version: genai 1.79 changed the default to v1, and an
	// unspecified backend lets SDK env switches select Vertex paths.
	cc := genai.ClientConfig{
		APIKey:      apiKey,
		Backend:     genai.BackendGeminiAPI,
		HTTPOptions: genai.HTTPOptions{APIVersion: "v1beta"},
	}
	if cfg.HTTPClient != nil {
		cc.HTTPClient = cfg.HTTPClient
	}
	if u := strings.TrimSpace(cfg.BaseURL); u != "" {
		cc.HTTPOptions.BaseURL = u
	}
	return genai.NewClient(ctx, &cc)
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

// StreamParamsForCall builds model, contents, and generate config from a canonical call.
// It runs [aipapi.Call.Validate] so numeric bounds (e.g. max_output_tokens for int32 fields) hold even when callers bypass the executor.
func StreamParamsForCall(call *aipapi.Call, cand routing.AttemptCandidate) (StreamParams, error) {
	if call == nil {
		return StreamParams{}, fmt.Errorf("gemini: nil call")
	}
	if err := call.Validate(); err != nil {
		return StreamParams{}, fmt.Errorf("gemini: validate call: %w", err)
	}
	return streamParamsForCall(call, cand)
}

func streamParamsForCall(call *aipapi.Call, cand routing.AttemptCandidate) (StreamParams, error) {
	model := resolveModel(cand, *call)
	if model == "" {
		return StreamParams{}, fmt.Errorf("gemini: model is required (route candidate or %s extension)", extModelJSONKey)
	}

	inputs, err := generateInputsForCall(*call, model)
	if err != nil {
		return StreamParams{}, err
	}

	cfg := &genai.GenerateContentConfig{
		SystemInstruction: inputs.SystemInstruction,
	}

	o := call.Options
	cfg.StopSequences = o.StopSequences
	if o.StopSequences != nil && len(o.StopSequences) == 0 {
		// The SDK omits an empty stopSequences array from its generated payload.
		cfg.HTTPOptions = &genai.HTTPOptions{ExtraBody: map[string]any{
			"generationConfig": map[string]any{"stopSequences": o.StopSequences},
		}}
	}
	cfg.Seed = generationSeed(o.Seed)
	if o.PresencePenalty != nil {
		cfg.PresencePenalty = new(float32(*o.PresencePenalty))
	}
	if o.FrequencyPenalty != nil {
		cfg.FrequencyPenalty = new(float32(*o.FrequencyPenalty))
	}
	if budget, ok := thinkingBudget(model, o.Thinking); ok {
		cfg.ThinkingConfig = &genai.ThinkingConfig{ThinkingBudget: &budget, IncludeThoughts: o.Thinking.Mode != aipapi.ThinkingDisabled}
	}
	if o.Temperature != nil {
		t := float32(*o.Temperature)
		cfg.Temperature = &t
	}
	if o.TopP != nil {
		p := float32(*o.TopP)
		cfg.TopP = &p
	}
	if o.MaxOutputTokens != nil {
		cfg.MaxOutputTokens = safecast.Int32FromIntClamp(*o.MaxOutputTokens)
	}

	if len(call.Tools) > 0 {
		tools, err := buildTools(call.Tools)
		if err != nil {
			return StreamParams{}, fmt.Errorf("gemini: build tools: %w", err)
		}
		cfg.Tools = tools
		cfg.ToolConfig = toolConfigFromChoice(call.ToolChoice, len(call.Tools))
	}

	return StreamParams{Model: model, Contents: inputs.Contents, Config: cfg}, nil
}

type generateInputs struct {
	Contents          []*genai.Content
	SystemInstruction *genai.Content
}

// prepareStreamParams validates the canonical call before text blobs become
// markers, then projects spilled text for streaming splices. Tool-result
// payloads keep the adapter's FunctionResponse mapping and are materialized.
func prepareStreamParams(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (StreamParams, streamjson.Fragments, error) {
	if err := call.Validate(); err != nil {
		return StreamParams{}, streamjson.Fragments{}, fmt.Errorf("gemini: validate call: %w", err)
	}
	projected, fragments, err := streamjson.ProjectJoinedInstructions(ctx, call, streamjson.GeminiToolResult)
	if err != nil {
		return StreamParams{}, streamjson.Fragments{}, err
	}
	if aipapi.HasContentBlobs(projected) {
		projected, err = aipapi.MaterializeBlobs(projected)
		if err != nil {
			return StreamParams{}, streamjson.Fragments{}, fmt.Errorf("gemini: materialize request: %w", err)
		}
	}
	sp, err := streamParamsForCall(&projected, cand)
	return sp, fragments, err
}

func generateInputsForCall(call aipapi.Call, model string) (generateInputs, error) {
	inline := call
	if aipapi.HasContentBlobs(call) {
		var err error
		inline, err = blobread.MaterializeOrderedCall(call)
		if err != nil {
			return generateInputs{}, fmt.Errorf("gemini: materialize request: %w", err)
		}
	}
	messages, leadingInstructions, err := protocols.SplitOpenAILeadingInstructions(&inline)
	if err != nil {
		return generateInputs{}, err
	}
	if inline.Invocation.Operation == aipapi.OperationOpenAIChatCompletions {
		// Direct Chat decode keeps developer messages in-input with their
		// role (legacy decode mapped them to system at the edge, where
		// the split above could hoist them). Gemini has no developer wire
		// role, so hoist the contiguous leading developer/system prefix
		// into the system instruction exactly as the legacy split did.
		messages, leadingInstructions, err = hoistLeadingDeveloperMessages(messages, leadingInstructions)
		if err != nil {
			return generateInputs{}, err
		}
	}
	if err := checkExternalMediaForModel(model, messages); err != nil {
		return generateInputs{}, err
	}
	contents, err := buildContents(messages)
	if err != nil {
		return generateInputs{}, fmt.Errorf("gemini: build contents: %w", err)
	}
	systemInstruction, err := buildSystemInstruction(inline.Instructions, leadingInstructions)
	if err != nil {
		return generateInputs{}, err
	}
	return generateInputs{Contents: contents, SystemInstruction: systemInstruction}, nil
}

func checkExternalMediaForModel(model string, messages []aipapi.Message) error {
	if !strings.HasPrefix(strings.TrimPrefix(model, "models/"), "gemini-2.0-") {
		return nil
	}
	for _, message := range messages {
		for _, part := range message.Parts {
			var capability string
			switch {
			case part.Kind == aipapi.PartImageRef && isExternalMediaURL(part.ImageRef):
				capability = "image_url"
			case part.Kind == aipapi.PartFileRef && isExternalMediaURL(part.FileRef):
				capability = "document_url"
			default:
				continue
			}
			return aipapi.RecoverablePreOutputError(&aipapi.RejectError{
				Reason: "gemini: " + capability + " is not supported on Gemini 2.0; use inline media",
			})
		}
	}
	return nil
}

func isExternalMediaURL(ref string) bool {
	if !mediaurl.IsHTTP(ref) {
		return false
	}
	// Gemini owns uploaded File.uri values separately from external URL fetching.
	u, err := url.Parse(ref)
	if err != nil || u.Scheme != "https" ||
		!strings.EqualFold(u.Host, "generativelanguage.googleapis.com") || u.User != nil ||
		u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return true
	}
	id, ok := strings.CutPrefix(u.EscapedPath(), "/v1beta/files/")
	return !ok || id == "" || strings.ContainsFunc(id, func(r rune) bool {
		return r != '-' && (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
}

// hoistLeadingDeveloperMessages moves the contiguous leading
// developer/system prefix of messages into leadingInstructions as text
// parts, mirroring SplitLeadingSystemInstructions' text-only rule.
func hoistLeadingDeveloperMessages(messages []aipapi.Message, leadingInstructions []string) ([]aipapi.Message, []string, error) {
	for i, message := range messages {
		if message.Role != aipapi.RoleDeveloper && message.Role != aipapi.RoleSystem {
			return messages[i:], leadingInstructions, nil
		}
		for _, part := range message.Parts {
			if part.Kind != aipapi.PartText {
				return nil, nil, &aipapi.RejectError{Reason: "leading system message supports text parts only"}
			}
			if part.Text != "" {
				leadingInstructions = append(leadingInstructions, part.Text)
			}
		}
	}
	return nil, nil, &aipapi.RejectError{Reason: "conversation requires at least one non-system message"}
}

// buildSystemInstruction joins instruction text parts. Reasoning parts in
// instructions have no wire representation here: refuse them explicitly
// (admission strips/rejects upstream; direct callers bypassing admission
// fail closed) instead of silently dropping thought/signature content via
// JoinInstructionText's text-only join.
func buildSystemInstruction(instructions []aipapi.Message, leadingInstructions []string) (*genai.Content, error) {
	for _, m := range instructions {
		for _, p := range m.Parts {
			if p.Kind == aipapi.PartReasoning {
				return nil, &aipapi.RejectError{Reason: "gemini: reasoning in system instructions is not representable"}
			}
		}
	}
	text := aipapi.JoinInstructionText(instructions)
	if text == "" && len(leadingInstructions) == 0 {
		return nil, nil
	}
	b := contentBuilder{
		parts:    make([]genai.Part, len(leadingInstructions)+1),
		partPtrs: make([]*genai.Part, len(leadingInstructions)+1),
	}
	if text != "" {
		b.nextPart().Text = text
	}
	for _, line := range leadingInstructions {
		b.nextPart().Text = line
	}
	return &genai.Content{Parts: b.partPtrs[:b.nParts:b.nParts]}, nil
}

// contentBuilder arena-allocates every Part and Content of one request.
// Parts are filled sequentially with no gaps, so consecutive same-role
// messages occupy one contiguous segment of partPtrs and merge by extending
// the previous content's slice over the next segment. Gemini requires strict
// user/model alternation and rejects consecutive same-role turns, which
// reverse projection of split items (one message per parallel call or result)
// would otherwise produce. This mirrors mergeConsecutiveAnthropicMessages.
type contentBuilder struct {
	parts       []genai.Part
	partPtrs    []*genai.Part
	contents    []genai.Content
	contentPtrs []*genai.Content
	nParts      int
	nContents   int
	toolNames   map[string]string
}

func (b *contentBuilder) nextPart() *genai.Part {
	part := &b.parts[b.nParts]
	b.partPtrs[b.nParts] = part
	b.nParts++
	return part
}

func buildContents(messages []aipapi.Message) ([]*genai.Content, error) {
	totalParts := 0
	for _, m := range messages {
		totalParts += len(m.Parts)
	}
	b := contentBuilder{
		parts:       make([]genai.Part, totalParts),
		partPtrs:    make([]*genai.Part, totalParts),
		contents:    make([]genai.Content, len(messages)),
		contentPtrs: make([]*genai.Content, len(messages)),
	}
	for _, m := range messages {
		role, start, err := b.fillMessage(m)
		if err != nil {
			return nil, fmt.Errorf("gemini: message content: %w", err)
		}
		count := b.nParts - start
		if b.nContents > 0 && b.contents[b.nContents-1].Role == role {
			prev := &b.contents[b.nContents-1]
			prev.Parts = prev.Parts[:len(prev.Parts)+count]
			continue
		}
		content := &b.contents[b.nContents]
		content.Parts = b.partPtrs[start:b.nParts:len(b.partPtrs)]
		content.Role = role
		b.contentPtrs[b.nContents] = content
		b.nContents++
	}
	if b.nContents == 0 {
		return nil, fmt.Errorf("gemini: no contents")
	}
	for i := range b.nContents {
		c := &b.contents[i]
		c.Parts = attachStandaloneThoughtSignatures(c.Parts)
		// Defense in depth: user-turn thought emission is only legitimate
		// via attachment above (FE decode captures attachable user-turn
		// signature forms and rejects user thought text; canonical calls
		// from other frontends can still carry user reasoning, and
		// admission does not placement-check native-dialect reasoning).
		// Any thought part that survives attachment in a user content —
		// thought text, or a signature with no unsigned
		// functionResponse/functionCall/text/media part to attach to —
		// fails closed with a client error instead of emitting a
		// user-role thought part on the wire.
		if c.Role == string(genai.RoleUser) {
			for _, p := range c.Parts {
				if p != nil && p.Thought {
					return nil, &aipapi.RejectError{Reason: "gemini: thought part in user content (thought parts are model-role; only a signature attached to a following functionResponse, text, or media part may ride a user turn)"}
				}
			}
		}
	}
	for i := range b.nContents {
		c := &b.contents[i]
		c.Parts = slices.Clip(c.Parts)
	}
	return b.contentPtrs[:b.nContents:b.nContents], nil
}

func messageToContent(m aipapi.Message, toolNames map[string]string) (*genai.Content, error) {
	b := contentBuilder{
		parts:     make([]genai.Part, len(m.Parts)),
		partPtrs:  make([]*genai.Part, len(m.Parts)),
		toolNames: toolNames,
	}
	role, start, err := b.fillMessage(m)
	if err != nil {
		return nil, err
	}
	return &genai.Content{Parts: b.partPtrs[start:b.nParts:b.nParts], Role: role}, nil
}

func (b *contentBuilder) fillMessage(m aipapi.Message) (role string, start int, err error) {
	start = b.nParts
	switch m.Role {
	case aipapi.RoleUser, aipapi.RoleDeveloper:
		// aipapi.RoleDeveloper carries proxy-owned continuation steering text
		// (internal/core/runtime/terminal_decision_continuation.go places it at
		// AfterIngressTail) and Gemini's Content.role is a closed user|model enum
		// with no developer value, so it is deliberately coerced onto the user
		// wire role: the provider reads proxy-owned instruction text as a client
		// utterance, and the canonical role survives only in the proxy's own
		// record, never on the provider wire. This is the lossy-but-modeled
		// downgrade; it is not hoisted into systemInstruction, because that is
		// the top-level instruction slot and hoisting a mid-conversation message
		// there would destroy the trajectory ordering the generic runtime depends
		// on.
		if err := b.fillUserParts(m.Parts); err != nil {
			return "", start, fmt.Errorf("gemini: user parts: %w", err)
		}
		return string(genai.RoleUser), start, nil
	case aipapi.RoleAssistant:
		if err := b.fillAssistantParts(m.Parts); err != nil {
			return "", start, fmt.Errorf("gemini: assistant parts: %w", err)
		}
		return string(genai.RoleModel), start, nil
	case aipapi.RoleTool:
		if len(m.Parts) != 1 || m.Parts[0].Kind != aipapi.PartToolResult {
			return "", start, fmt.Errorf("gemini: tool message must have one tool_result part")
		}
		if err := b.fillToolResponsePart(m.Parts[0]); err != nil {
			return "", start, err
		}
		return string(genai.RoleUser), start, nil
	case aipapi.RoleSystem:
		return "", start, &aipapi.RejectError{Reason: `gemini: unsupported message role "system"`}
	default:
		return "", start, fmt.Errorf("gemini: unsupported message role %q", m.Role)
	}
}

func userPartsToGenaiParts(parts []aipapi.Part, toolNames map[string]string) ([]*genai.Part, error) {
	b := contentBuilder{
		parts:     make([]genai.Part, len(parts)),
		partPtrs:  make([]*genai.Part, len(parts)),
		toolNames: toolNames,
	}
	if err := b.fillUserParts(parts); err != nil {
		return nil, err
	}
	return b.partPtrs[:b.nParts:b.nParts], nil
}

func (b *contentBuilder) fillUserParts(parts []aipapi.Part) error {
	start := b.nParts
	for _, p := range parts {
		switch p.Kind {
		case aipapi.PartText:
			if strings.TrimSpace(p.Text) == "" {
				continue
			}
			b.nextPart().Text = p.Text
		case aipapi.PartImageRef:
			if err := b.fillImagePart(p); err != nil {
				return fmt.Errorf("gemini: image part: %w", err)
			}
		case aipapi.PartFileRef:
			if err := b.fillFilePart(p); err != nil {
				return fmt.Errorf("gemini: file part: %w", err)
			}
		case aipapi.PartToolResult:
			if err := b.fillToolResponsePart(p); err != nil {
				return err
			}
		case aipapi.PartReasoning:
			if err := b.fillReasoningPart(p); err != nil {
				return err
			}
		default:
			return fmt.Errorf("gemini: unsupported part kind %q in user message", p.Kind)
		}
	}
	if b.nParts == start {
		return fmt.Errorf("gemini: user message has no mappable parts")
	}
	return nil
}

func assistantPartsToGenaiParts(parts []aipapi.Part, toolNames map[string]string) ([]*genai.Part, error) {
	b := contentBuilder{
		parts:     make([]genai.Part, len(parts)),
		partPtrs:  make([]*genai.Part, len(parts)),
		toolNames: toolNames,
	}
	if err := b.fillAssistantParts(parts); err != nil {
		return nil, err
	}
	return b.partPtrs[:b.nParts:b.nParts], nil
}

// fillReasoningPart emits one gemini.thought.v1 reasoning part as a Gemini
// thought part. Foreign dialects fail closed: admission strips or rejects
// them upstream, so reaching the encoder with one is a defense error.
// Signature-only parts become standalone thought parts here and are
// attached to a following tool part by attachStandaloneThoughtSignatures.
func (b *contentBuilder) fillReasoningPart(p aipapi.Part) error {
	rp := p.Reasoning
	if rp == nil || aipapi.NormalizeReasoningDialect(rp.Dialect) != aipapi.ReasoningDialectGeminiThoughtV1 {
		return fmt.Errorf("gemini: reasoning replay unsupported (capability reasoning_replay)")
	}
	sig, err := geminiThoughtSignatureBytes(rp)
	if err != nil {
		return err
	}
	part := b.nextPart()
	part.Text = rp.Text
	part.Thought = true
	part.ThoughtSignature = sig
	return nil
}

// geminiThoughtSignatureBytes decodes the canonical Opaque carrier (a JSON
// string holding the wire base64 thoughtSignature), falling back to the
// Signature carrier. Malformed carriers fail closed with a static error.
//
// Dual-carrier rule (fail-closed): a present-but-malformed Opaque
// hard-errors even when Signature carries a valid base64 fallback. The
// encoder never silently falls back past a malformed Opaque: Opaque is
// the authoritative carrier, and a malformed one signals corruption
// rather than an absent signature. Admission narrowing
// (GeminiThoughtReplaySupportForCall) applies the same predicate, so such
// parts degrade explicitly at admission instead of failing mid-attempt;
// this error remains the defense for calls that bypass admission.
func geminiThoughtSignatureBytes(rp *aipapi.ReasoningPart) ([]byte, error) {
	carrier := ""
	if len(rp.Opaque) > 0 {
		if err := jsoncodec.Unmarshal(rp.Opaque, &carrier); err != nil {
			return nil, fmt.Errorf("gemini: reasoning replay unsupported (capability reasoning_replay)")
		}
	}
	if carrier == "" {
		carrier = rp.Signature
	}
	if carrier == "" {
		return nil, nil
	}
	b, err := base64.StdEncoding.DecodeString(carrier)
	if err != nil {
		return nil, fmt.Errorf("gemini: reasoning replay unsupported (capability reasoning_replay)")
	}
	return b, nil
}

// geminiThoughtSignatureCarrierValid is the single carrier-validation
// predicate shared by the encoder (via geminiThoughtSignatureBytes) and
// per-call admission narrowing: a part is valid exactly when the encoder
// would accept its carrier (non-JSON-string Opaque, non-base64 carrier,
// and the dual-carrier rule above all fail).
func geminiThoughtSignatureCarrierValid(rp *aipapi.ReasoningPart) bool {
	_, err := geminiThoughtSignatureBytes(rp)
	return err == nil
}

func isSignatureOnlyThoughtPart(p *genai.Part) bool {
	return p != nil && p.Thought && p.Text == "" && len(p.ThoughtSignature) > 0 &&
		p.FunctionCall == nil && p.FunctionResponse == nil && p.InlineData == nil && p.FileData == nil
}

// thoughtSignatureAttachTarget reports whether a signature-only part's
// signature may ride the immediately following part: a functionCall,
// functionResponse, or media part, or a visible text part (the vendor
// same-part {text|inlineData|fileData, thoughtSignature} shapes decode
// split apart). Thought-text parts and parts already carrying a signature
// are never targets.
func thoughtSignatureAttachTarget(next *genai.Part) bool {
	if next == nil || len(next.ThoughtSignature) > 0 {
		return false
	}
	if next.FunctionCall != nil || next.FunctionResponse != nil || next.InlineData != nil || next.FileData != nil {
		return true
	}
	return next.Text != "" && !next.Thought
}

// attachStandaloneThoughtSignatures moves a signature-only thought part's
// signature onto an immediately following attachable part (see
// thoughtSignatureAttachTarget) and drops the empty thought part.
// Signatures are never merged: a part that already carries one, or a
// thought part with text, is left untouched.
func attachStandaloneThoughtSignatures(parts []*genai.Part) []*genai.Part {
	needs := false
	for i, p := range parts {
		if isSignatureOnlyThoughtPart(p) && i+1 < len(parts) && thoughtSignatureAttachTarget(parts[i+1]) {
			needs = true
			break
		}
	}
	if !needs {
		return parts
	}
	out := make([]*genai.Part, 0, len(parts))
	for i, p := range parts {
		if isSignatureOnlyThoughtPart(p) && i+1 < len(parts) && thoughtSignatureAttachTarget(parts[i+1]) {
			parts[i+1].ThoughtSignature = p.ThoughtSignature
			continue
		}
		out = append(out, p)
	}
	return out
}

func (b *contentBuilder) fillAssistantParts(parts []aipapi.Part) error {
	start := b.nParts
	for _, p := range parts {
		switch p.Kind {
		case aipapi.PartText:
			if strings.TrimSpace(p.Text) != "" {
				b.nextPart().Text = p.Text
			}
		case aipapi.PartJSON:
			if err := b.fillToolCallPart(p); err != nil {
				return err
			}
		case aipapi.PartReasoning:
			if err := b.fillReasoningPart(p); err != nil {
				return err
			}
		default:
			return fmt.Errorf("gemini: unsupported part kind %q in assistant message", p.Kind)
		}
	}
	if b.nParts == start {
		return fmt.Errorf("gemini: assistant message is empty after trimming")
	}
	return nil
}

func (b *contentBuilder) fillImagePart(p aipapi.Part) error {
	ref := p.ImageRef
	if strings.HasPrefix(ref, "data:") {
		mime, b64, ok := aipapi.StripDataURLBase64(ref)
		if !ok {
			return fmt.Errorf("gemini: invalid data URL in image part")
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return fmt.Errorf("gemini: image base64: %w", err)
		}
		mt := pickImageMediaType(mime, p.ImageMIME)
		b.nextPart().InlineData = &genai.Blob{Data: raw, MIMEType: mt}
		return nil
	}
	if mediaurl.IsHTTP(ref) {
		b.nextPart().FileData = &genai.FileData{FileURI: ref, MIMEType: pickImageMediaType("", p.ImageMIME)}
		return nil
	}
	return &aipapi.RejectError{Reason: "gemini: imageRef must be a data URL or an HTTP or HTTPS URL"}
}

func (b *contentBuilder) fillFilePart(p aipapi.Part) error {
	ref := p.FileRef
	if mediaurl.IsHTTP(ref) {
		b.nextPart().FileData = &genai.FileData{FileURI: ref, MIMEType: p.FileMIME}
		return nil
	}
	if !strings.HasPrefix(ref, "data:") {
		return fmt.Errorf("gemini: file part requires a data URL, got %q", ref)
	}
	mime, b64, ok := aipapi.StripDataURLBase64(ref)
	if !ok {
		return fmt.Errorf("gemini: invalid data URL in file part")
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return fmt.Errorf("gemini: file base64: %w", err)
	}
	if mime == "" {
		mime = p.FileMIME
	}
	if mime == "" {
		mime = "application/octet-stream"
	}
	b.nextPart().InlineData = &genai.Blob{Data: raw, MIMEType: mime}
	return nil
}

func pickImageMediaType(fromDataURL, fromPart string) string {
	if s := strings.TrimSpace(fromPart); s != "" {
		return s
	}
	return fromDataURL
}

func buildTools(tools []aipapi.ToolDef) ([]*genai.Tool, error) {
	decls := make([]genai.FunctionDeclaration, len(tools))
	ptrs := make([]*genai.FunctionDeclaration, len(tools))
	var schemas []jsoncodec.RawMessage
	for i, t := range tools {
		fd := &decls[i]
		fd.Name = t.Name
		if strings.TrimSpace(t.Description) != "" {
			fd.Description = t.Description
		}
		if len(t.Parameters) > 0 && !isJSONNull(t.Parameters) {
			if !jsoncodec.Valid(t.Parameters) || !jsonNumbersFitFloat64(t.Parameters) {
				return nil, fmt.Errorf("gemini: tool %q parameters: invalid JSON", t.Name)
			}
			if schemas == nil {
				schemas = make([]jsoncodec.RawMessage, len(tools))
			}
			schemas[i] = t.Parameters
			// Pointer to the arena element: storing the RawMessage slice value
			// in the any field would box a slice header per tool.
			fd.ParametersJsonSchema = &schemas[i]
		}
		ptrs[i] = fd
	}
	return []*genai.Tool{{FunctionDeclarations: ptrs}}, nil
}

func isJSONNull(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 4 && trimmed[0] == 'n' && trimmed[1] == 'u' && trimmed[2] == 'l' && trimmed[3] == 'l'
}

func jsonNumbersFitFloat64(data []byte) bool {
	inString := false
	escaped := false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			continue
		}
		if c == '-' || ('0' <= c && c <= '9') {
			start := i
			for i++; i < len(data); i++ {
				d := data[i]
				if '0' <= d && d <= '9' || d == '.' || d == 'e' || d == 'E' || d == '+' || d == '-' {
					continue
				}
				break
			}
			if _, err := strconv.ParseFloat(string(data[start:i]), 64); err != nil {
				return false
			}
			i--
		}
	}
	return true
}

func toolConfigFromChoice(tc aipapi.ToolChoice, nTools int) *genai.ToolConfig {
	if nTools == 0 {
		return nil
	}
	mode := tc.Mode
	if mode == "" {
		mode = aipapi.ToolChoiceAuto
	}
	var m genai.FunctionCallingConfigMode
	switch mode {
	case aipapi.ToolChoiceNone:
		m = genai.FunctionCallingConfigModeNone
	case aipapi.ToolChoiceAny:
		m = genai.FunctionCallingConfigModeAny
	case aipapi.ToolChoiceRequired:
		m = genai.FunctionCallingConfigModeAny
		if tc.Name != "" {
			return &genai.ToolConfig{
				FunctionCallingConfig: &genai.FunctionCallingConfig{
					Mode:                 m,
					AllowedFunctionNames: []string{tc.Name},
				},
			}
		}
	case aipapi.ToolChoiceAuto:
		fallthrough
	default:
		m = genai.FunctionCallingConfigModeAuto
	}
	return &genai.ToolConfig{
		FunctionCallingConfig: &genai.FunctionCallingConfig{Mode: m},
	}
}
