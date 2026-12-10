package geminigenerate

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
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
	if blobread.HasLegacyBlobs(call) {
		var err error
		inline, err = blobread.MaterializeLegacyCall(call)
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
	return generateInputs{Contents: contents, SystemInstruction: buildSystemInstruction(inline.Instructions, leadingInstructions)}, nil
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

func buildSystemInstruction(instructions []aipapi.Message, leadingInstructions []string) *genai.Content {
	var parts []*genai.Part
	if text := aipapi.JoinInstructionText(instructions); text != "" {
		parts = append(parts, genai.NewPartFromText(text))
	}
	for _, text := range leadingInstructions {
		parts = append(parts, genai.NewPartFromText(text))
	}
	if len(parts) == 0 {
		return nil
	}
	return &genai.Content{Parts: parts}
}

func buildContents(messages []aipapi.Message) ([]*genai.Content, error) {
	out := make([]*genai.Content, 0, len(messages))
	toolNames := make(map[string]string)
	for _, m := range messages {
		c, err := messageToContent(m, toolNames)
		if err != nil {
			return nil, fmt.Errorf("gemini: message content: %w", err)
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("gemini: no contents")
	}
	return mergeConsecutiveSameRoleContents(out), nil
}

// mergeConsecutiveSameRoleContents folds adjacent contents with the same wire
// role into one, preserving part order. Gemini requires strict user/model
// alternation and rejects consecutive same-role turns, which reverse
// projection of split items (one message per parallel call or result) would
// otherwise produce. This mirrors mergeConsecutiveAnthropicMessages.
func mergeConsecutiveSameRoleContents(contents []*genai.Content) []*genai.Content {
	merged := make([]*genai.Content, 0, len(contents))
	for _, c := range contents {
		if len(merged) > 0 && merged[len(merged)-1].Role == c.Role {
			prev := merged[len(merged)-1]
			prev.Parts = append(prev.Parts, c.Parts...)
			continue
		}
		merged = append(merged, c)
	}
	return merged
}

func messageToContent(m aipapi.Message, toolNames map[string]string) (*genai.Content, error) {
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
		parts, err := userPartsToGenaiParts(m.Parts, toolNames)
		if err != nil {
			return nil, fmt.Errorf("gemini: user parts: %w", err)
		}
		return genai.NewContentFromParts(parts, genai.RoleUser), nil
	case aipapi.RoleAssistant:
		parts, err := assistantPartsToGenaiParts(m.Parts, toolNames)
		if err != nil {
			return nil, fmt.Errorf("gemini: assistant parts: %w", err)
		}
		return genai.NewContentFromParts(parts, genai.RoleModel), nil
	case aipapi.RoleTool:
		if len(m.Parts) != 1 || m.Parts[0].Kind != aipapi.PartToolResult {
			return nil, fmt.Errorf("gemini: tool message must have one tool_result part")
		}
		part, err := toolResponsePart(m.Parts[0], toolNames)
		if err != nil {
			return nil, err
		}
		return genai.NewContentFromParts([]*genai.Part{part}, genai.RoleUser), nil
	case aipapi.RoleSystem:
		return nil, &aipapi.RejectError{Reason: `gemini: unsupported message role "system"`}
	default:
		return nil, fmt.Errorf("gemini: unsupported message role %q", m.Role)
	}
}

func userPartsToGenaiParts(parts []aipapi.Part, toolNames map[string]string) ([]*genai.Part, error) {
	out := make([]*genai.Part, 0, len(parts))
	for _, p := range parts {
		switch p.Kind {
		case aipapi.PartText:
			if strings.TrimSpace(p.Text) == "" {
				continue
			}
			out = append(out, genai.NewPartFromText(p.Text))
		case aipapi.PartImageRef:
			pt, err := imagePartFromCanonical(p)
			if err != nil {
				return nil, fmt.Errorf("gemini: image part: %w", err)
			}
			out = append(out, pt)
		case aipapi.PartFileRef:
			pt, err := filePartFromCanonical(p)
			if err != nil {
				return nil, fmt.Errorf("gemini: file part: %w", err)
			}
			out = append(out, pt)
		case aipapi.PartToolResult:
			part, err := toolResponsePart(p, toolNames)
			if err != nil {
				return nil, err
			}
			out = append(out, part)
		default:
			return nil, fmt.Errorf("gemini: unsupported part kind %q in user message", p.Kind)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("gemini: user message has no mappable parts")
	}
	return out, nil
}

func assistantPartsToGenaiParts(parts []aipapi.Part, toolNames map[string]string) ([]*genai.Part, error) {
	out := make([]*genai.Part, 0, len(parts))
	for _, p := range parts {
		switch p.Kind {
		case aipapi.PartText:
			if strings.TrimSpace(p.Text) != "" {
				out = append(out, genai.NewPartFromText(p.Text))
			}
		case aipapi.PartJSON:
			part, err := toolCallPart(p, toolNames)
			if err != nil {
				return nil, err
			}
			out = append(out, part)
		case aipapi.PartReasoning:
			return nil, fmt.Errorf("gemini: reasoning replay unsupported (capability reasoning_replay)")
		default:
			return nil, fmt.Errorf("gemini: unsupported part kind %q in assistant message", p.Kind)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("gemini: assistant message is empty after trimming")
	}
	return out, nil
}

func imagePartFromCanonical(p aipapi.Part) (*genai.Part, error) {
	ref := p.ImageRef
	if strings.HasPrefix(ref, "data:") {
		mime, b64, ok := aipapi.StripDataURLBase64(ref)
		if !ok {
			return nil, fmt.Errorf("gemini: invalid data URL in image part")
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("gemini: image base64: %w", err)
		}
		mt := pickImageMediaType(mime, p.ImageMIME)
		return genai.NewPartFromBytes(raw, mt), nil
	}
	if mediaurl.IsHTTP(ref) {
		return genai.NewPartFromURI(ref, pickImageMediaType("", p.ImageMIME)), nil
	}
	return nil, &aipapi.RejectError{Reason: "gemini: imageRef must be a data URL or an HTTP or HTTPS URL"}
}

func filePartFromCanonical(p aipapi.Part) (*genai.Part, error) {
	ref := p.FileRef
	if mediaurl.IsHTTP(ref) {
		return genai.NewPartFromURI(ref, p.FileMIME), nil
	}
	if !strings.HasPrefix(ref, "data:") {
		return nil, fmt.Errorf("gemini: file part requires a data URL, got %q", ref)
	}
	mime, b64, ok := aipapi.StripDataURLBase64(ref)
	if !ok {
		return nil, fmt.Errorf("gemini: invalid data URL in file part")
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("gemini: file base64: %w", err)
	}
	if mime == "" {
		mime = p.FileMIME
	}
	if mime == "" {
		mime = "application/octet-stream"
	}
	return genai.NewPartFromBytes(raw, mime), nil
}

func pickImageMediaType(fromDataURL, fromPart string) string {
	if s := strings.TrimSpace(fromPart); s != "" {
		return s
	}
	return fromDataURL
}

func buildTools(tools []aipapi.ToolDef) ([]*genai.Tool, error) {
	decls := make([]*genai.FunctionDeclaration, 0, len(tools))
	for _, t := range tools {
		fd := &genai.FunctionDeclaration{Name: t.Name}
		if strings.TrimSpace(t.Description) != "" {
			fd.Description = t.Description
		}
		if len(t.Parameters) > 0 {
			var raw any
			if err := jsoncodec.Unmarshal(t.Parameters, &raw); err != nil {
				return nil, fmt.Errorf("gemini: tool %q parameters: %w", t.Name, err)
			}
			fd.ParametersJsonSchema = raw
		}
		decls = append(decls, fd)
	}
	return []*genai.Tool{{FunctionDeclarations: decls}}, nil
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
