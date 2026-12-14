package aipapi

import (
	"errors"
	"fmt"
	"math"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// PartKind classifies canonical content parts.
type PartKind string

const (
	PartText       PartKind = "text"
	PartRefusal    PartKind = "refusal"
	PartImageRef   PartKind = "image_ref"
	PartFileRef    PartKind = "file_ref"
	PartToolResult PartKind = "tool_result"
	PartJSON       PartKind = "json"
	PartReasoning  PartKind = "reasoning"
)

// ChatRefusalContent records the surrounding content of a top-level Chat
// assistant refusal. The zero value denotes a refusal content part instead.
type ChatRefusalContent string

const (
	ChatRefusalContentOmitted ChatRefusalContent = "omitted"
	ChatRefusalContentNull    ChatRefusalContent = "null"
	ChatRefusalContentText    ChatRefusalContent = "text"
	ChatRefusalContentArray   ChatRefusalContent = "array"
)

// TextPart constructs a canonical text part for tests and adapters.
func TextPart(s string) Part {
	return Part{Kind: PartText, Text: s}
}

// FilePart constructs a file reference part for documents, PDFs, and other binary attachments.
func FilePart(ref, mime, name string) Part {
	return Part{Kind: PartFileRef, FileRef: ref, FileMIME: mime, FileName: name}
}

// Part is one ordered content fragment inside a message.
type Part struct {
	Kind PartKind

	Text string
	// TextBlob replaces Text on text, refusal, and tool-result parts.
	TextBlob           *ContentBlob       `json:"-blob-text,omitempty"`
	ChatRefusalContent ChatRefusalContent `json:",omitempty"`

	ImageRef  string
	ImageMIME string

	FileRef  string
	FileMIME string
	FileName string

	ToolCallID string
	ToolName   string
	Content    jsoncodec.RawMessage
	// ContentBlob replaces Content on tool-result parts only.
	ContentBlob *ContentBlob `json:"-blob-content,omitempty"`

	// Reasoning carries historical assistant reasoning when Kind is PartReasoning.
	Reasoning *ReasoningPart

	// CustomTool distinguishes freeform calls and their results from function tools.
	CustomTool bool `json:",omitempty"`
	// ProviderToolItemID is distinct from the tool call correlation ID.
	ProviderToolItemID string `json:",omitempty"`
}

func (p *Part) validate() error {
	if field, err := p.checkBlobs(); err != nil {
		return fmt.Errorf("%s: %w", field[1:], err)
	}
	if p.ChatRefusalContent != "" && p.Kind != PartRefusal {
		return errors.New("refusal content form requires a refusal part")
	}
	if p.Reasoning != nil && p.Kind != PartReasoning {
		return errors.New("reasoning is only allowed when Kind is reasoning")
	}
	if err := validateCustomToolPart(*p); err != nil {
		return err
	}
	switch p.Kind {
	case PartText:
		if p.TextLen() == 0 {
			return errors.New("text part requires non-empty Text")
		}
	case PartRefusal:
		switch p.ChatRefusalContent {
		case "", ChatRefusalContentOmitted, ChatRefusalContentNull, ChatRefusalContentText, ChatRefusalContentArray:
		default:
			return errors.New("invalid assistant refusal content form")
		}
	case PartImageRef:
		if p.ImageRef == "" {
			return errors.New("image_ref part requires ImageRef")
		}
	case PartFileRef:
		if p.FileRef == "" {
			return errors.New("file_ref part requires FileRef")
		}
	case PartToolResult:
		if p.ToolCallID == "" {
			return errors.New("tool_result part requires ToolCallID")
		}
	case PartJSON:
		if len(p.Content) == 0 {
			return errors.New("json part requires Content")
		}
		if !utf8.Valid(p.Content) {
			return errors.New("json part Content must be valid UTF-8")
		}
		if !jsoncodec.Valid(p.Content) {
			return errors.New("json part Content must be valid JSON")
		}
	case PartReasoning:
		if p.Text != "" || p.ImageRef != "" || p.ImageMIME != "" ||
			p.FileRef != "" || p.FileMIME != "" || p.FileName != "" ||
			p.ToolCallID != "" || p.ToolName != "" || len(p.Content) > 0 {
			return errors.New("reasoning part must not set unrelated part fields")
		}
		return validateReasoningPart(p.Reasoning)
	case "":
		return errors.New("part kind is required")
	default:
		return fmt.Errorf("unknown part kind %q", p.Kind)
	}
	return nil
}

func validateReasoningPart(rp *ReasoningPart) error {
	if rp == nil {
		return errors.New("reasoning part requires Reasoning")
	}
	normalized := NormalizeReasoningDialect(rp.Dialect)
	if normalized == "" {
		return errors.New("reasoning dialect is required")
	}
	if len(normalized) > MaxReasoningDialectBytes {
		return fmt.Errorf("reasoning dialect exceeds %d bytes", MaxReasoningDialectBytes)
	}
	if rp.Dialect != normalized {
		return errors.New("reasoning dialect must be normalized")
	}
	if rp.Text == "" && rp.Signature == "" && len(rp.Opaque) == 0 &&
		len(rp.Summary) == 0 && len(rp.Content) == 0 && len(rp.EncryptedContent) == 0 && !rp.EncryptedContentPresent {
		return errors.New("reasoning payload requires at least one reasoning field")
	}
	for name, raw := range map[string]jsoncodec.RawMessage{
		"summary":           rp.Summary,
		"content":           rp.Content,
		"encrypted_content": rp.EncryptedContent,
	} {
		if len(raw) == 0 {
			continue
		}
		if !jsoncodec.Valid(raw) {
			return fmt.Errorf("reasoning %s must be valid JSON", name)
		}
	}
	if len(rp.Text) > MaxReasoningTextBytes {
		return fmt.Errorf("reasoning text exceeds %d bytes", MaxReasoningTextBytes)
	}
	if len(rp.Signature) > MaxReasoningSignatureBytes {
		return fmt.Errorf("reasoning signature exceeds %d bytes", MaxReasoningSignatureBytes)
	}
	if len(rp.Opaque) > MaxReasoningOpaqueBytes {
		return fmt.Errorf("reasoning opaque exceeds %d bytes", MaxReasoningOpaqueBytes)
	}
	if len(rp.Summary) > MaxPartJSONBytes || len(rp.Content) > MaxPartJSONBytes || len(rp.EncryptedContent) > MaxPartJSONBytes {
		return fmt.Errorf("reasoning exact metadata exceeds %d bytes", MaxPartJSONBytes)
	}
	if len(rp.Opaque) > 0 && !jsoncodec.Valid(rp.Opaque) {
		return errors.New("reasoning opaque must be valid JSON")
	}
	if len(rp.ID) > MaxRefStringBytes {
		return fmt.Errorf("reasoning id exceeds %d bytes", MaxRefStringBytes)
	}
	switch rp.Status {
	case "", ItemStatusInProgress, ItemStatusCompleted, ItemStatusIncomplete:
	default:
		return fmt.Errorf("invalid reasoning status %q", rp.Status)
	}
	return nil
}

// ToolDef is a canonical function/tool declaration (not a raw provider blob).
type ToolDef struct {
	Name        string
	Description string
	Parameters  jsoncodec.RawMessage
	// Custom selects freeform input instead of JSON-schema arguments.
	Custom *CustomToolFormat `json:",omitempty"`
	// OriginalDeclaration is optional producer-certified evidence captured before
	// lossy decoding. It describes the original, not the current effective schema,
	// survives in-process clones, and is never serialized or reconstructed.
	OriginalDeclaration ToolDeclarationProvenance `json:"-"`
}

// ToolDeclarationProvenance provides content-free RFC 8785 evidence for one
// original declaration. Producers must validate its original envelope, Unicode
// strings and parameters before conversion. Valid returns sha256:<lowercase hex>;
// invalid or unavailable returns no digest. Implementations must be immutable.
// A namespace producer certifies its reversible projected name and folded description.
// Missing original parameters cannot be certified from synthesized defaults;
// missing descriptions are unavailable in description-pinned mode only.
type ToolDeclarationProvenance interface {
	SchemaDigest(pinDescription bool) (digest, status string)
}

// OriginalSchemaDigest returns original evidence, never evidence of later mutations.
// A nil producer certificate is unavailable, including for deserialized declarations.
func (t ToolDef) OriginalSchemaDigest(pinDescription bool) (digest, status string) {
	if t.OriginalDeclaration == nil {
		return "", "unavailable"
	}
	return t.OriginalDeclaration.SchemaDigest(pinDescription)
}

// ToolChoiceMode selects how tool calls are admitted for this request.
type ToolChoiceMode string

const (
	ToolChoiceAuto     ToolChoiceMode = "auto"
	ToolChoiceNone     ToolChoiceMode = "none"
	ToolChoiceAny      ToolChoiceMode = "any"
	ToolChoiceRequired ToolChoiceMode = "required"
)

// ToolChoice constrains tool usage for the call.
type ToolChoice struct {
	Mode ToolChoiceMode
	// Name is used when Mode requires a specific tool.
	Name string
	// Custom selects the named freeform declaration.
	Custom bool `json:",omitempty"`
	// AllowedTools is the OpenResponses allowed_tools subset: when non-empty,
	// only tools named here may be invoked, while the full Tools list stays
	// visible to the model (cache-preserving control surface). Mode still
	// governs whether tools may/should/must be called (auto/none/any).
	// Empty means no subset restriction.
	AllowedTools []string
}

func (tc ToolChoice) validate(toolCount int, tools []ToolDef) error {
	switch tc.Mode {
	case "", ToolChoiceAuto, ToolChoiceAny, ToolChoiceNone, ToolChoiceRequired:
	default:
		return &ValidationError{Field: "ToolChoice.Mode", Message: fmt.Sprintf("unknown tool choice mode %q", tc.Mode)}
	}
	mode := tc.Mode
	if mode == "" {
		mode = ToolChoiceAuto
	}
	if tc.Custom {
		if mode != ToolChoiceRequired || tc.Name == "" || len(tc.AllowedTools) > 0 {
			return &ValidationError{Field: "ToolChoice.Custom", Message: "requires a single named custom tool"}
		}
		found := false
		for _, tool := range tools {
			if tool.Name == tc.Name && tool.Custom != nil {
				found = true
				break
			}
		}
		if !found {
			return &ValidationError{Field: "ToolChoice.Custom", Message: "requires a matching custom declaration"}
		}
	}
	if len(tc.AllowedTools) > 0 {
		return tc.validateAllowedTools(tools, mode)
	}
	if mode == ToolChoiceNone && toolCount > 0 {
		return &ValidationError{Field: "ToolChoice", Message: "ToolChoiceNone is incompatible with declared tools"}
	}
	if tc.Name != "" {
		if err := validateExactStringField("ToolChoice.Name", tc.Name, MaxToolNameBytes); err != nil {
			return err
		}
	}
	if tc.Name != "" && mode != ToolChoiceRequired {
		return &ValidationError{Field: "ToolChoice.Name", Message: "ToolChoice.Name is only allowed with ToolChoiceRequired mode"}
	}
	if mode == ToolChoiceRequired {
		if toolCount == 0 {
			return &ValidationError{Field: "Tools", Message: "ToolChoiceRequired requires at least one tool definition"}
		}
		if tc.Name == "" {
			return &ValidationError{Field: "ToolChoice.Name", Message: "ToolChoiceRequired requires ToolChoice.Name"}
		}
		found := false
		for _, t := range tools {
			if t.Name == tc.Name {
				found = true
				break
			}
		}
		if !found {
			return &ValidationError{Field: "ToolChoice.Name", Message: "ToolChoiceRequired name must match a declared tool"}
		}
	}
	return nil
}

// validateAllowedTools enforces the allowed_tools subset contract: every
// allowed name must be a non-empty, whitespace-free, duplicate-free reference
// to a declared tool, and the mode must be an auto/none/any combination (a
// forced single-function Mode Required or a Name is contradictory with a
// subset). Mode None is legal here (the subset is vacuous), so the plain
// "none with declared tools" incompatibility rule does not apply.
func (tc ToolChoice) validateAllowedTools(tools []ToolDef, mode ToolChoiceMode) error {
	if mode == ToolChoiceRequired {
		return &ValidationError{Field: "ToolChoice.Mode", Message: "ToolChoice.Mode required is incompatible with ToolChoice.AllowedTools"}
	}
	if tc.Name != "" {
		return &ValidationError{Field: "ToolChoice.Name", Message: "ToolChoice.Name is incompatible with ToolChoice.AllowedTools"}
	}
	declared := make(map[string]bool, len(tools))
	for _, t := range tools {
		declared[t.Name] = true
	}
	seen := make(map[string]bool, len(tc.AllowedTools))
	for _, name := range tc.AllowedTools {
		if err := validateExactStringField("ToolChoice.AllowedTools", name, MaxToolNameBytes); err != nil {
			return err
		}
		if name == "" {
			return &ValidationError{Field: "ToolChoice.AllowedTools", Message: "ToolChoice.AllowedTools entry cannot be empty"}
		}
		if seen[name] {
			return &ValidationError{Field: "ToolChoice.AllowedTools", Message: fmt.Sprintf("duplicate allowed tool %q", name)}
		}
		seen[name] = true
		if !declared[name] {
			return &ValidationError{Field: "ToolChoice.AllowedTools", Message: fmt.Sprintf("allowed tool %q must match a declared tool", name)}
		}
	}
	return nil
}

// ValidateToolChoice checks tool choice against declared tools.
func ValidateToolChoice(tc ToolChoice, tools []ToolDef) error {
	return tc.validate(len(tools), tools)
}

// GenerationOptions captures cross-protocol generation controls.
// Pointer fields mean "unset" (no override). Non-pointer strings use "" as unset;
// validation applies only when a field participates in an invariant (see validateOptionStrings).
type GenerationOptions struct {
	Temperature      *float64
	MaxOutputTokens  *int
	TopP             *float64
	TopK             *int64   `json:",omitzero"`
	StopSequences    []string `json:",omitzero"`
	Seed             *int64   `json:",omitempty"`
	PresencePenalty  *float64 `json:",omitempty"`
	FrequencyPenalty *float64 `json:",omitempty"`
	// LogitBias uses the target tokenizer's token IDs. A non-nil empty map
	// records an explicit empty object.
	LogitBias         *map[string]int64 `json:",omitempty"`
	Suffix            *string           `json:",omitempty"`
	Thinking          *ThinkingControl  `json:",omitzero"`
	ReasoningEffort   string
	Verbosity         VerbosityLevel
	ResponseMIMEType  string
	ParallelToolCalls *bool
}

func (o GenerationOptions) validate() error {
	if o.Temperature != nil {
		t := *o.Temperature
		// NaN fails both range comparisons, so reject it explicitly; int32 casts of
		// NaN downstream are implementation-defined and would corrupt wire options.
		if math.IsNaN(t) || t < 0 || t > 2 {
			return &ValidationError{Field: "Options.Temperature", Message: "temperature must be between 0 and 2"}
		}
	}
	if o.TopP != nil {
		p := *o.TopP
		if math.IsNaN(p) || p < 0 || p > 1 {
			return &ValidationError{Field: "Options.TopP", Message: "top_p must be between 0 and 1"}
		}
	}
	if o.MaxOutputTokens != nil {
		v := *o.MaxOutputTokens
		if v < 0 {
			return &ValidationError{Field: "Options.MaxOutputTokens", Message: "max_output_tokens must be non-negative"}
		}
		if v > math.MaxInt32 {
			return &ValidationError{Field: "Options.MaxOutputTokens", Message: fmt.Sprintf("max_output_tokens must be at most %d", math.MaxInt32)}
		}
	}
	if o.TopK != nil && *o.TopK < 0 {
		return &ValidationError{Field: "Options.TopK", Message: "top_k must be non-negative"}
	}
	if o.Thinking != nil {
		if err := o.Thinking.Validate(); err != nil {
			return err
		}
	}
	return validateOptionStrings(o)
}
