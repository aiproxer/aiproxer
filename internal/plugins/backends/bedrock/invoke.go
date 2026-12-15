package bedrock

import (
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	bedrockdoc "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/mediaurl"
	"github.com/aiproxer/aiproxer/internal/safecast"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Extension key for wire model id stored by a frontend decoder.
const extModelJSONKey = "bedrock.modelId"

func newRuntimeClient(ctx context.Context, cfg Config) (*bedrockruntime.Client, error) {
	if err := validateBedrockEndpointInput(cfg); err != nil {
		return nil, fmt.Errorf("bedrock: validate endpoint: %w", err)
	}
	if ctx == nil {
		return nil, fmt.Errorf("bedrock: %w", aipapi.ErrNilContext)
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "us-east-1"
	}
	loadOpts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(region),
	}
	if cfg.AccessKeyID != "" && cfg.SecretAccessKey != "" {
		loadOpts = append(loadOpts, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, cfg.SessionToken),
		))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return nil, fmt.Errorf("bedrock: aws config: %w", err)
	}
	opts := []func(*bedrockruntime.Options){}
	if u := strings.TrimSpace(cfg.BaseEndpoint); u != "" {
		opts = append(opts, func(o *bedrockruntime.Options) {
			o.BaseEndpoint = aws.String(u)
			if cfg.DisableHTTPS {
				o.EndpointOptions.DisableHTTPS = true
				slog.Default().Warn("bedrock: TLS verification disabled for custom base endpoint", "base_endpoint", u)
			}
		})
	}
	if cfg.HTTPClient != nil {
		opts = append(opts, func(o *bedrockruntime.Options) {
			o.HTTPClient = cfg.HTTPClient
		})
	}
	return bedrockruntime.NewFromConfig(awsCfg, opts...), nil
}

// converseStreamHTTPOptions returns the per-operation options that swap in a
// streaming clone of httpClient for ConverseStream only. The SDK applies
// functional options to a copy of the client options per operation and
// builds its HTTP handler from the copy's HTTPClient, so the runtime client
// (and the separately built inventory client) keep the shared timed client
// while the stream body is read without http.Client.Timeout. A nil client
// returns nil options, retaining the SDK default HTTP client.
func converseStreamHTTPOptions(httpClient *http.Client) []func(*bedrockruntime.Options) {
	streaming := httpclient.StreamingClient(httpClient)
	if streaming == nil {
		return nil
	}
	return []func(*bedrockruntime.Options){
		func(o *bedrockruntime.Options) {
			o.HTTPClient = streaming
		},
	}
}

// validateBedrockEndpointInput is plain input validation for the adapter: a plaintext
// endpoint override is meaningless without a base_endpoint, so reject it explicitly
// instead of silently ignoring DisableHTTPS. The standard distribution's endpoint
// security policy (loopback-only plaintext) is enforced at registration by
// internal/standardplugins; the adapter itself accepts any syntactically valid
// endpoint so embedders can apply their own policy.
func validateBedrockEndpointInput(cfg Config) error {
	if !cfg.DisableHTTPS {
		return nil
	}
	if strings.TrimSpace(cfg.BaseEndpoint) == "" {
		return fmt.Errorf("bedrock: disable_https requires a non-empty base_endpoint")
	}
	return nil
}

func resolveModelID(cand routing.AttemptCandidate, call aipapi.Call) string {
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

// ConverseStreamInputForCall maps a canonical call to Bedrock ConverseStream input.
// It runs [aipapi.Call.Validate] so numeric bounds (e.g. max_output_tokens for int32 fields) hold even when callers bypass the executor.
func ConverseStreamInputForCall(call *aipapi.Call, cand routing.AttemptCandidate) (*bedrockruntime.ConverseStreamInput, error) {
	in, _, err := converseStreamInputForCall(call, cand)
	return in, err
}

// converseStreamInputForCall also returns the adapter-local legacy view the
// wire was built from, so cache enrollment in the plugin Open path reads
// the same per-call view instead of re-deriving it from the call.
func converseStreamInputForCall(call *aipapi.Call, cand routing.AttemptCandidate) (*bedrockruntime.ConverseStreamInput, aipapi.LegacyProjectionResult, error) {
	if call == nil {
		return nil, aipapi.LegacyProjectionResult{}, fmt.Errorf("bedrock: nil call")
	}
	if err := call.Validate(); err != nil {
		return nil, aipapi.LegacyProjectionResult{}, fmt.Errorf("bedrock: validate call: %w", err)
	}
	modelID := resolveModelID(cand, *call)
	if modelID == "" {
		return nil, aipapi.LegacyProjectionResult{}, fmt.Errorf("bedrock: model id is required (route candidate or %s extension)", extModelJSONKey)
	}

	view, err := legacyViewForCall(*call, modelID)
	if err != nil {
		return nil, aipapi.LegacyProjectionResult{}, err
	}

	messages, leadingInstructions, err := protocols.SplitLeadingSystemInstructions(view.Messages)
	if err != nil {
		return nil, aipapi.LegacyProjectionResult{}, fmt.Errorf("bedrock: build system: %w", err)
	}
	msgs, err := buildMessages(messages)
	if err != nil {
		return nil, aipapi.LegacyProjectionResult{}, fmt.Errorf("bedrock: build messages: %w", err)
	}

	in := &bedrockruntime.ConverseStreamInput{
		ModelId:  aws.String(modelID),
		Messages: msgs,
	}
	if text := aipapi.JoinInstructionText(view.Instructions); text != "" {
		in.System = append(in.System, &types.SystemContentBlockMemberText{Value: text})
	}
	for _, text := range leadingInstructions {
		in.System = append(in.System, &types.SystemContentBlockMemberText{Value: text})
	}

	if o := call.Options; o.Temperature != nil || o.TopP != nil || o.MaxOutputTokens != nil || o.StopSequences != nil {
		ic := &types.InferenceConfiguration{StopSequences: o.StopSequences}
		if o.MaxOutputTokens != nil {
			ic.MaxTokens = aws.Int32(safecast.Int32FromIntClamp(*o.MaxOutputTokens))
		}
		if o.Temperature != nil {
			ic.Temperature = aws.Float32(float32(*o.Temperature))
		}
		if o.TopP != nil {
			ic.TopP = aws.Float32(float32(*o.TopP))
		}
		in.InferenceConfig = ic
	}

	if len(call.Tools) > 0 {
		tc, err := buildToolConfig(call)
		if err != nil {
			return nil, aipapi.LegacyProjectionResult{}, fmt.Errorf("bedrock: build tool config: %w", err)
		}
		in.ToolConfig = tc
	}

	return in, view, nil
}

// legacyViewForCall derives the adapter-local legacy view for one wire
// build. The call is normalized to item authority on a local copy and
// blob-materialized, then goes through checked projection with this
// adapter's caps, so unrepresentable items fail before any upstream I/O.
// The view is never retained on adapter state.
func legacyViewForCall(call aipapi.Call, modelID string) (aipapi.LegacyProjectionResult, error) {
	caps := ModelCapabilities(modelID)
	delete(caps, aipapi.CapabilityOrderedItems)
	target := aipapi.LegacyProjectionTargetFromCaps(caps, aipapi.ReasoningReplaySupport{})
	target.SupportedExtensions = []aipapi.ExtensionRequirement{aipapi.AutomaticCacheControlRequirement(), aipapi.OrderedCacheBreakpointRequirement()}
	normalized := call
	if !normalized.HasItemAuthority() && normalized.Decision == nil && len(aipapi.NormalizedItems(normalized)) > len(normalized.Instructions) {
		adapted, err := aipapi.AdaptCallForCandidate(normalized, aipapi.LegacyProjectionTarget{
			Caps:                     aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems, aipapi.CapabilityOpaqueExtensions),
			SupportedExtensions:      target.SupportedExtensions,
			SupportsOpaqueExtensions: true,
		})
		if err != nil {
			return aipapi.LegacyProjectionResult{}, fmt.Errorf("bedrock: project ordered call: %w", err)
		}
		normalized = adapted
		if !normalized.HasItemAuthority() {
			return aipapi.LegacyProjectionResult{}, fmt.Errorf("bedrock: project ordered call: %w", &aipapi.ValidationError{Field: "Messages", Message: "at least one message is required"})
		}
	}
	if !normalized.HasItemAuthority() {
		inline, err := aipapi.MaterializeBlobs(aipapi.Call{Instructions: normalized.Instructions})
		if err != nil {
			return aipapi.LegacyProjectionResult{}, fmt.Errorf("bedrock: materialize request: %w", err)
		}
		return aipapi.LegacyProjectionResult{Instructions: inline.Instructions}, nil
	}
	inline, err := aipapi.MaterializeBlobs(normalized)
	if err != nil {
		return aipapi.LegacyProjectionResult{}, fmt.Errorf("bedrock: materialize request: %w", err)
	}
	if len(inline.SemanticExtensions) > 0 {
		if err := aipapi.CheckProjectionFeasibility(inline, target); err != nil {
			return aipapi.LegacyProjectionResult{}, fmt.Errorf("bedrock: project ordered call: %w", err)
		}
		inline.SemanticExtensions = nil
	}
	view, err := aipapi.ProjectItemsToLegacyView(inline, target)
	if err != nil {
		return aipapi.LegacyProjectionResult{}, fmt.Errorf("bedrock: project ordered call: %w", err)
	}
	return view, nil
}

func buildMessages(messages []aipapi.Message) ([]types.Message, error) {
	out := make([]types.Message, 0, len(messages))
	for _, message := range messages {
		msg, err := aipMessageToBedrock(message)
		if err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	return out, nil
}

func aipMessageToBedrock(m aipapi.Message) (types.Message, error) {
	switch m.Role {
	case aipapi.RoleSystem:
		return bedrockSystemMessage(m.Parts)
	case aipapi.RoleUser:
		blocks, err := userPartsToContentBlocks(m.Parts)
		if err != nil {
			return types.Message{}, err
		}
		return types.Message{
			Role:    types.ConversationRoleUser,
			Content: blocks,
		}, nil
	case aipapi.RoleAssistant:
		blocks, err := assistantPartsToContentBlocks(m.Parts)
		if err != nil {
			return types.Message{}, err
		}
		return types.Message{
			Role:    types.ConversationRoleAssistant,
			Content: blocks,
		}, nil
	case aipapi.RoleTool:
		if len(m.Parts) != 1 || m.Parts[0].Kind != aipapi.PartToolResult {
			return types.Message{}, fmt.Errorf("bedrock: tool message must have one tool_result part")
		}
		p := m.Parts[0]
		content := string(p.Content)
		if len(p.Content) == 0 {
			content = p.Text
		}
		tb := types.ToolResultBlock{
			ToolUseId: aws.String(p.ToolCallID),
			Content: []types.ToolResultContentBlock{
				&types.ToolResultContentBlockMemberText{Value: content},
			},
			Status: types.ToolResultStatusSuccess,
		}
		return types.Message{
			Role: types.ConversationRoleUser,
			Content: []types.ContentBlock{
				&types.ContentBlockMemberToolResult{Value: tb},
			},
		}, nil
	default:
		return types.Message{}, fmt.Errorf("bedrock: unsupported message role %q", m.Role)
	}
}

func bedrockSystemMessage(parts []aipapi.Part) (types.Message, error) {
	blocks := make([]types.ContentBlock, 0, len(parts))
	for _, part := range parts {
		if part.Kind != aipapi.PartText {
			return types.Message{}, &aipapi.RejectError{Reason: "bedrock: inline system messages support text only"}
		}
		blocks = append(blocks, &types.ContentBlockMemberText{Value: part.Text})
	}
	return types.Message{Role: types.ConversationRoleSystem, Content: blocks}, nil
}

// toolUseBlockFromPart maps one assistant tool-call part. Canonical parts
// carry identity in ToolCallID/ToolName with the argument document in
// Content (the form the checked projection produces); the legacy envelope
// form keeps the tool_use_id/name/input document in Content. Both forms
// build the same ToolUseBlock.
func toolUseBlockFromPart(p aipapi.Part) (types.ContentBlock, error) {
	if id := strings.TrimSpace(p.ToolCallID); id != "" || strings.TrimSpace(p.ToolName) != "" {
		name := strings.TrimSpace(p.ToolName)
		if id == "" || name == "" {
			return nil, fmt.Errorf("bedrock: assistant json part requires tool_use_id and name")
		}
		var input any
		if len(p.Content) > 0 {
			if err := jsoncodec.Unmarshal(p.Content, &input); err != nil {
				return nil, fmt.Errorf("bedrock: assistant json part: %w", err)
			}
		}
		if input == nil {
			input = map[string]any{}
		}
		return &types.ContentBlockMemberToolUse{Value: types.ToolUseBlock{
			ToolUseId: aws.String(id),
			Name:      aws.String(name),
			Input:     bedrockdoc.NewLazyDocument(input),
		}}, nil
	}
	var payload map[string]any
	if err := jsoncodec.Unmarshal(p.Content, &payload); err != nil {
		return nil, fmt.Errorf("bedrock: assistant json part: %w", err)
	}
	toolUseID, okID := payload["tool_use_id"].(string)
	toolName, okName := payload["name"].(string)
	if !okID || !okName || toolUseID == "" || toolName == "" {
		return nil, fmt.Errorf("bedrock: assistant json part requires tool_use_id and name")
	}
	input := payload["input"]
	if input == nil {
		input = map[string]any{}
	}
	return &types.ContentBlockMemberToolUse{Value: types.ToolUseBlock{
		ToolUseId: aws.String(toolUseID),
		Name:      aws.String(toolName),
		Input:     bedrockdoc.NewLazyDocument(input),
	}}, nil
}

func assistantPartsToContentBlocks(parts []aipapi.Part) ([]types.ContentBlock, error) {
	out := make([]types.ContentBlock, 0, len(parts))
	for _, p := range parts {
		switch p.Kind {
		case aipapi.PartText:
			if strings.TrimSpace(p.Text) == "" {
				continue
			}
			out = append(out, &types.ContentBlockMemberText{Value: p.Text})
		case aipapi.PartJSON:
			block, err := toolUseBlockFromPart(p)
			if err != nil {
				return nil, err
			}
			out = append(out, block)
		default:
			return nil, fmt.Errorf("bedrock: unsupported assistant part kind %q", p.Kind)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("bedrock: assistant message is empty after mapping")
	}
	return out, nil
}

func userPartsToContentBlocks(parts []aipapi.Part) ([]types.ContentBlock, error) {
	out := make([]types.ContentBlock, 0, len(parts))
	for _, p := range parts {
		switch p.Kind {
		case aipapi.PartText:
			if strings.TrimSpace(p.Text) == "" {
				continue
			}
			out = append(out, &types.ContentBlockMemberText{Value: p.Text})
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
			return nil, fmt.Errorf("bedrock: unsupported part kind %q in user message", p.Kind)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("bedrock: user message has no mappable content blocks")
	}
	return out, nil
}

func imageBlockFromPart(p aipapi.Part) (types.ContentBlock, error) {
	ref := p.ImageRef
	if strings.HasPrefix(ref, "data:") {
		mime, b64, ok := aipapi.StripDataURLBase64(ref)
		if !ok {
			return nil, fmt.Errorf("bedrock: invalid data URL in image part")
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("bedrock: image base64: %w", err)
		}
		fmt := imageFormatFromMIME(pickImageMediaType(mime, p.ImageMIME))
		return &types.ContentBlockMemberImage{
			Value: types.ImageBlock{
				Format: fmt,
				Source: &types.ImageSourceMemberBytes{Value: raw},
			},
		}, nil
	}
	if mediaurl.IsHTTP(ref) {
		return nil, aipapi.RecoverablePreOutputError(&aipapi.RejectError{Reason: "bedrock: image_url is not supported; use an inline image"})
	}
	return nil, fmt.Errorf("bedrock: imageRef must be a data URL, got %q", ref)
}

func documentBlockFromPart(p aipapi.Part) (types.ContentBlock, error) {
	ref := p.FileRef
	if mediaurl.IsHTTP(ref) {
		return nil, aipapi.RecoverablePreOutputError(&aipapi.RejectError{Reason: "bedrock: document_url is not supported; use an inline document"})
	}
	if !strings.HasPrefix(ref, "data:") {
		return nil, fmt.Errorf("bedrock: file part requires a data URL, got %q", ref)
	}
	mime, b64, ok := aipapi.StripDataURLBase64(ref)
	if !ok {
		return nil, fmt.Errorf("bedrock: invalid data URL in file part")
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("bedrock: document base64: %w", err)
	}
	_ = mime
	name := strings.TrimSpace(p.FileName)
	if name == "" {
		name = "document.pdf"
	}
	return &types.ContentBlockMemberDocument{
		Value: types.DocumentBlock{
			Name:   aws.String(name),
			Format: types.DocumentFormatPdf,
			Source: &types.DocumentSourceMemberBytes{Value: raw},
		},
	}, nil
}

func pickImageMediaType(fromDataURL, fromPart string) string {
	if s := strings.TrimSpace(fromPart); s != "" {
		return s
	}
	return fromDataURL
}

func imageFormatFromMIME(mime string) types.ImageFormat {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "image/jpeg", "image/jpg":
		return types.ImageFormatJpeg
	case "image/webp":
		return types.ImageFormatWebp
	case "image/gif":
		return types.ImageFormatGif
	default:
		return types.ImageFormatPng
	}
}

func buildToolConfig(call *aipapi.Call) (*types.ToolConfiguration, error) {
	tools := make([]types.Tool, 0, len(call.Tools))
	for _, t := range call.Tools {
		var schema any
		if len(t.Parameters) > 0 {
			if err := jsoncodec.Unmarshal(t.Parameters, &schema); err != nil {
				return nil, fmt.Errorf("bedrock: tool %q parameters: %w", t.Name, err)
			}
		} else {
			schema = map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			}
		}
		spec := types.ToolSpecification{
			Name: aws.String(t.Name),
			InputSchema: &types.ToolInputSchemaMemberJson{
				Value: bedrockdoc.NewLazyDocument(schema),
			},
		}
		if strings.TrimSpace(t.Description) != "" {
			spec.Description = aws.String(t.Description)
		}
		tools = append(tools, &types.ToolMemberToolSpec{Value: spec})
	}
	cfg := &types.ToolConfiguration{Tools: tools}
	mode := call.ToolChoice.Mode
	if mode == "" {
		mode = aipapi.ToolChoiceAuto
	}
	switch mode {
	case aipapi.ToolChoiceAuto:
		cfg.ToolChoice = &types.ToolChoiceMemberAuto{Value: types.AutoToolChoice{}}
	case aipapi.ToolChoiceAny:
		cfg.ToolChoice = &types.ToolChoiceMemberAny{Value: types.AnyToolChoice{}}
	case aipapi.ToolChoiceRequired:
		cfg.ToolChoice = &types.ToolChoiceMemberTool{
			Value: types.SpecificToolChoice{Name: aws.String(call.ToolChoice.Name)},
		}
	case aipapi.ToolChoiceNone:
		// Call.Validate rejects tools+none; if we ever get here, omit tool config.
		return nil, fmt.Errorf("bedrock: ToolChoiceNone with tools is invalid")
	default:
		cfg.ToolChoice = &types.ToolChoiceMemberAuto{Value: types.AutoToolChoice{}}
	}
	return cfg, nil
}

// Config configures the Bedrock Runtime ConverseStream connector (AWS SDK v2).
type Config struct {
	Region string
	// CacheSystemPrefixTTL is empty (disabled), 5m, or 1h. Enrollment is
	// limited to the documented US Claude Sonnet 4.6 profile in us-east-1.
	CacheSystemPrefixTTL string
	AccessKeyID          string
	SecretAccessKey      string
	SessionToken         string
	// BaseEndpoint is optional (e.g. httptest server URL for integration tests).
	BaseEndpoint string
	// DisableHTTPS must be true when BaseEndpoint is http:// (emulator).
	DisableHTTPS bool
	HTTPClient   *http.Client
}
