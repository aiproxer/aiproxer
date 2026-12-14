package openresponses

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/jsonshape"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// UsageStats carries token count statistics for building ResponseResource / CompactResource.
type UsageStats struct {
	InputTokens     int
	CachedTokens    int
	OutputTokens    int
	ReasoningTokens int
	TotalTokens     int
}

// WireResponseParam represents the wire request body for OpenResponses POST /responses.
type WireResponseParam struct {
	DirectiveSourceMappingComplete bool                 `json:"-"`
	Model                          *string              `json:"model,omitempty"`
	Input                          jsoncodec.RawMessage `json:"input"`
	Instructions                   *string              `json:"instructions,omitempty"`
	Tools                          []WireTool           `json:"tools,omitempty"`
	// RawTools is the original top-level tools member bytes, when present.
	// It lets frontends certify original declarations without re-reading the
	// request body; it is never re-serialized.
	RawTools             jsoncodec.RawMessage `json:"-"`
	ToolChoice           jsoncodec.RawMessage `json:"tool_choice,omitempty"`
	ParallelToolCalls    *bool                `json:"parallel_tool_calls,omitempty"`
	Temperature          *float64             `json:"temperature,omitempty"`
	TopP                 *float64             `json:"top_p,omitempty"`
	MaxOutputTokens      *int                 `json:"max_output_tokens,omitempty"`
	MaxToolCalls         *int                 `json:"max_tool_calls,omitempty"`
	Truncation           *string              `json:"truncation,omitempty"`
	Text                 jsoncodec.RawMessage `json:"text,omitempty"`
	Reasoning            jsoncodec.RawMessage `json:"reasoning,omitempty"`
	Store                *bool                `json:"store,omitempty"`
	Background           *bool                `json:"background,omitempty"`
	PreviousResponseID   *string              `json:"previous_response_id,omitempty"`
	Metadata             jsoncodec.RawMessage `json:"metadata,omitempty"`
	ServiceTier          *string              `json:"service_tier,omitempty"`
	SafetyIdentifier     *string              `json:"safety_identifier,omitempty"`
	PromptCacheKey       *string              `json:"prompt_cache_key,omitempty"`
	PromptCacheRetention *string              `json:"prompt_cache_retention,omitempty"`
	// Include selects additional fields to include in the response resource.
	Include []string `json:"include,omitempty"`
	// PresencePenalty/FrequencyPenalty/TopLogprobs are pinned standard sampling
	// controls the canonical call cannot represent; non-null values are rejected
	// before network by frontend admission.
	PresencePenalty  *float64 `json:"presence_penalty,omitempty"`
	FrequencyPenalty *float64 `json:"frequency_penalty,omitempty"`
	TopLogprobs      *int     `json:"top_logprobs,omitempty"`
	// StreamOptions is the pinned standard SSE transport control. It is a typed
	// known field; non-null values are rejected before network because the
	// canonical call has no lossless carrier.
	StreamOptions jsoncodec.RawMessage            `json:"stream_options,omitempty"`
	ExtraFields   map[string]jsoncodec.RawMessage `json:"-"`
}

// WireItem represents a single item on the wire in OpenResponses.
type WireItem struct {
	ID        string               `json:"id,omitempty"`
	Type      string               `json:"type"`
	Status    string               `json:"status,omitempty"`
	Role      string               `json:"role,omitempty"`
	Phase     string               `json:"phase,omitempty"`
	Content   jsoncodec.RawMessage `json:"content,omitempty"`
	CallID    string               `json:"call_id,omitempty"`
	Name      string               `json:"name,omitempty"`
	Arguments jsoncodec.RawMessage `json:"arguments,omitempty"`
	Output    jsoncodec.RawMessage `json:"output,omitempty"`
	Reasoning jsoncodec.RawMessage `json:"reasoning,omitempty"`
	// Summary is the official reasoning-item summary array. Content is reused
	// for the official reasoning-item content array and for message content.
	Summary jsoncodec.RawMessage `json:"summary,omitempty"`
	// Signature preserves canonical reasoning integrity metadata that is not
	// represented by the legacy text-only reasoning field.
	Signature string `json:"signature,omitempty"`
	// ReasoningEncryptedContent carries exact reasoning-item encrypted_content
	// presence without changing the legacy string compaction field below.
	ReasoningEncryptedContent        jsoncodec.RawMessage `json:"-"`
	ReasoningEncryptedContentPresent bool                 `json:"-"`
	SummaryPresent                   bool                 `json:"-"`
	ContentPresent                   bool                 `json:"-"`

	EncapsulatedID string `json:"encapsulated_id,omitempty"`
	Dialect        string `json:"dialect,omitempty"`
	Implementor    string `json:"implementor,omitempty"`
	// EncryptedContent is the pinned-profile compaction blob carried on a
	// response.compaction output item.
	EncryptedContent string               `json:"encrypted_content,omitempty"`
	Opaque           jsoncodec.RawMessage `json:"opaque,omitempty"`
	Namespace        string               `json:"namespace,omitempty"`
	Direction        string               `json:"direction,omitempty"`
	Data             jsoncodec.RawMessage `json:"data,omitempty"`

	legacyPlainMessage bool
}

// UnmarshalJSON preserves reasoning encrypted_content, including explicit null,
// while retaining the legacy string field used by compaction items.
func (w *WireItem) UnmarshalJSON(data []byte) error {
	type alias WireItem
	var raw map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(data, &raw); err != nil {
		return err
	}
	plainMessage := isLegacyPlainMessage(raw)
	enc := raw["encrypted_content"]
	summary, summaryPresent := raw["summary"]
	content, contentPresent := raw["content"]
	delete(raw, "encrypted_content")
	base, err := jsoncodec.Marshal(raw)
	if err != nil {
		return err
	}
	var decoded alias
	if err := jsoncodec.UnmarshalValidated(base, &decoded); err != nil {
		return err
	}
	*w = WireItem(decoded)
	w.legacyPlainMessage = plainMessage
	if w.Type == "reasoning" {
		w.SummaryPresent = summaryPresent
		w.ContentPresent = contentPresent
		if summaryPresent {
			w.Summary = append(jsoncodec.RawMessage(nil), summary...)
		}
		if contentPresent {
			w.Content = append(jsoncodec.RawMessage(nil), content...)
		}
	}
	if len(enc) > 0 {
		if w.Type == "reasoning" {
			w.ReasoningEncryptedContentPresent = true
			w.ReasoningEncryptedContent = append(jsoncodec.RawMessage(nil), enc...)
		} else if err := jsoncodec.UnmarshalValidated(enc, &w.EncryptedContent); err != nil {
			return err
		}
	}
	return nil
}

// wireItemRaw is the plain, goccy-eligible decode shape for WireItem. It
// mirrors WireItem's wire fields except encrypted_content, which stays raw
// so conversion can reproduce UnmarshalJSON's reasoning/compaction split
// without a map decode, delete, re-marshal, and second decode per item.
type wireItemRaw struct {
	ID               string               `json:"id,omitempty"`
	Type             *string              `json:"type,omitempty"`
	Status           string               `json:"status,omitempty"`
	Role             string               `json:"role,omitempty"`
	Phase            string               `json:"phase,omitempty"`
	Content          jsoncodec.RawMessage `json:"content,omitempty"`
	CallID           string               `json:"call_id,omitempty"`
	Name             string               `json:"name,omitempty"`
	Arguments        jsoncodec.RawMessage `json:"arguments,omitempty"`
	Output           jsoncodec.RawMessage `json:"output,omitempty"`
	Reasoning        jsoncodec.RawMessage `json:"reasoning,omitempty"`
	Summary          jsoncodec.RawMessage `json:"summary,omitempty"`
	Signature        string               `json:"signature,omitempty"`
	EncapsulatedID   string               `json:"encapsulated_id,omitempty"`
	Dialect          string               `json:"dialect,omitempty"`
	Implementor      string               `json:"implementor,omitempty"`
	EncryptedContent jsoncodec.RawMessage `json:"encrypted_content,omitempty"`
	Opaque           jsoncodec.RawMessage `json:"opaque,omitempty"`
	Namespace        string               `json:"namespace,omitempty"`
	Direction        string               `json:"direction,omitempty"`
	Data             jsoncodec.RawMessage `json:"data,omitempty"`
}

// decodeWireItems decodes an input item array in one goccy pass into plain
// wireItemRaw values, converting each to WireItem without re-marshaling.
// Bodies whose per-item semantics the plain shape cannot reproduce exactly
// (non-object items, case-folded duplicate keys, unscannable layouts, or a
// plain-decode failure) fall back to the historical whole-array legacy
// decode, which also owns the returned error.
func decodeWireItems(data []byte, facts []*wireItemFacts) ([]WireItem, error) {
	var raws []wireItemRaw
	if err := jsoncodec.UnmarshalValidated(data, &raws); err != nil {
		return decodeWireItemsLegacy(data)
	}
	if facts == nil {
		f, scanOK := scanWireItemFacts(data)
		if !scanOK {
			return decodeWireItemsLegacy(data)
		}
		facts = f
	}
	if len(facts) != len(raws) {
		return decodeWireItemsLegacy(data)
	}
	items := make([]WireItem, len(raws))
	for i := range raws {
		if facts[i] == nil || foldCollides(facts[i].keys) || hasFoldedExactExtractedVariant(facts[i].keys) {
			return decodeWireItemsLegacy(data)
		}
		w, err := raws[i].wireItem(facts[i].keys)
		if err != nil {
			return nil, err
		}
		items[i] = w
	}
	return items, nil
}

func decodeWireItemsLegacy(data []byte) ([]WireItem, error) {
	var items []WireItem
	if err := jsoncodec.UnmarshalValidated(data, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// wireItem converts a plain decode result to WireItem, reproducing
// UnmarshalJSON's reasoning encrypted_content presence split and
// legacy-plain-message detection from the scanned top-level keys.
func (r wireItemRaw) wireItem(keys []string) (WireItem, error) {
	w := WireItem{
		ID: r.ID, Status: r.Status, Role: r.Role, Phase: r.Phase,
		Content: r.Content, CallID: r.CallID, Name: r.Name,
		Arguments: r.Arguments, Output: r.Output, Reasoning: r.Reasoning,
		Summary: r.Summary, Signature: r.Signature,
		EncapsulatedID: r.EncapsulatedID, Dialect: r.Dialect, Implementor: r.Implementor,
		Opaque: r.Opaque, Namespace: r.Namespace, Direction: r.Direction, Data: r.Data,
	}
	if r.Type != nil {
		w.Type = *r.Type
	}
	w.legacyPlainMessage = isLegacyPlainMessageKeys(keys, r.Role, r.Content)
	if w.Type == "reasoning" {
		w.SummaryPresent = len(r.Summary) > 0
		w.ContentPresent = len(r.Content) > 0
	}
	if len(r.EncryptedContent) > 0 {
		if w.Type == "reasoning" {
			w.ReasoningEncryptedContentPresent = true
			w.ReasoningEncryptedContent = append(jsoncodec.RawMessage(nil), r.EncryptedContent...)
		} else if err := jsoncodec.UnmarshalValidated(r.EncryptedContent, &w.EncryptedContent); err != nil {
			return WireItem{}, err
		}
	}
	return w, nil
}

// isLegacyPlainMessageKeys is isLegacyPlainMessage over decoded top-level
// key names plus the already-decoded role and content values.
func isLegacyPlainMessageKeys(keys []string, role string, content jsoncodec.RawMessage) bool {
	if slices.Contains(keys, "type") {
		return false
	}
	trimmed := bytes.TrimSpace(content)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return false
	}
	for _, key := range keys {
		switch key {
		case "role", "content", "id", "status":
		default:
			return false
		}
	}
	switch role {
	case "user", "assistant", "system":
		return true
	default:
		return false
	}
}

// hasFoldedExactExtractedVariant reports whether keys contain a
// case-folded spelling of a field the historical decode extracted by
// exact key (encrypted_content, summary, content presence). Plain struct
// decode folded-matches those fields, which would change presence
// semantics, so such items take the legacy decode path.
func hasFoldedExactExtractedVariant(keys []string) bool {
	for _, key := range keys {
		for _, target := range [...]string{"encrypted_content", "summary", "content"} {
			if key != target && strings.EqualFold(key, target) {
				return true
			}
		}
	}
	return false
}

// foldCollides reports whether two distinct decoded keys fold to the same
// name, where plain struct decode's last-wins order can differ from the
// historical map+marshal+alias decode.
func foldCollides(keys []string) bool {
	for i := range keys {
		for j := i + 1; j < len(keys); j++ {
			if keys[i] != keys[j] && strings.EqualFold(keys[i], keys[j]) {
				return true
			}
		}
	}
	return false
}

type wireItemFacts struct {
	keys []string
}

// scanWireItemFacts walks the input array once, collecting each object
// item's top-level decoded member names in order. facts[i] is nil for
// non-object items. ok is false when the scan cannot complete.
func scanWireItemFacts(data []byte) ([]*wireItemFacts, bool) {
	var items []*wireItemFacts
	var current *wireItemFacts
	depth := 0
	handler := jsonshape.EventHandlerFunc(func(e jsonshape.Event) error {
		switch e.Type {
		case jsonshape.EventObjectStart, jsonshape.EventArrayStart:
			if depth == 1 {
				current = &wireItemFacts{}
				items = append(items, current)
			}
			depth++
		case jsonshape.EventObjectEnd, jsonshape.EventArrayEnd:
			depth--
			if depth == 1 {
				current = nil
			}
		case jsonshape.EventKey:
			if depth == 2 && current != nil {
				current.keys = append(current.keys, e.Key)
			}
		default:
			if depth == 1 {
				items = append(items, nil)
			}
		}
		return nil
	})
	limits := jsonshape.Limits{MaxBytes: int64(len(data)), MaxDepth: 10000}.Normalized(jsonshape.RequestEnvelopeLimits())
	scanner := jsonshape.NewScanner(context.Background(), limits, jsonshape.WithKeyEvents(), jsonshape.WithEventHandler(handler))
	if err := scanner.Feed(data); err != nil {
		return nil, false
	}
	if _, err := scanner.Finish(); err != nil {
		return nil, false
	}
	return items, true
}

func isLegacyPlainMessage(raw map[string]jsoncodec.RawMessage) bool {
	if _, typed := raw["type"]; typed {
		return false
	}
	role, content := raw["role"], bytes.TrimSpace(raw["content"])
	if len(content) == 0 || content[0] != '"' {
		return false
	}
	for key := range raw {
		switch key {
		case "role", "content", "id", "status":
		default:
			return false
		}
	}
	var name string
	if jsoncodec.UnmarshalValidated(role, &name) != nil {
		return false
	}
	switch name {
	case "user", "assistant", "system":
		return true
	default:
		return false
	}
}

// MarshalJSON emits official reasoning encrypted_content presence without
// affecting compaction's legacy string field.
func (w WireItem) MarshalJSON() ([]byte, error) {
	type alias WireItem
	base, err := jsoncodec.Marshal(alias(w))
	if err != nil {
		return nil, err
	}
	if w.Type != "reasoning" || (!w.ReasoningEncryptedContentPresent && !w.SummaryPresent && !w.ContentPresent) {
		return base, nil
	}
	var raw map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(base, &raw); err != nil {
		return nil, err
	}
	if w.SummaryPresent {
		if len(w.Summary) == 0 {
			raw["summary"] = jsoncodec.RawMessage("null")
		} else {
			raw["summary"] = append(jsoncodec.RawMessage(nil), w.Summary...)
		}
	}
	if w.ContentPresent {
		if len(w.Content) == 0 {
			raw["content"] = jsoncodec.RawMessage("null")
		} else {
			raw["content"] = append(jsoncodec.RawMessage(nil), w.Content...)
		}
	}
	if w.ReasoningEncryptedContentPresent {
		if len(w.ReasoningEncryptedContent) == 0 {
			raw["encrypted_content"] = jsoncodec.RawMessage("null")
		} else {
			raw["encrypted_content"] = append(jsoncodec.RawMessage(nil), w.ReasoningEncryptedContent...)
		}
	}
	return jsoncodec.Marshal(raw)
}

// WireContentPart represents a content part inside a message or tool result on the wire.
type WireContentPart struct {
	Type     string               `json:"type"`
	Text     string               `json:"text"`
	ImageURL jsoncodec.RawMessage `json:"image_url,omitempty"`
	// FileID and VideoData capture wire fields that the pinned 2026-04-24
	// profile does not define. The decoder rejects non-null values before
	// canonical construction so an unpinned file/video carrier is never silently
	// dropped; the fields exist only to prove presence and are never emitted.
	FileID    jsoncodec.RawMessage `json:"file_id,omitempty"`
	FileURL   jsoncodec.RawMessage `json:"file_url,omitempty"`
	FileData  jsoncodec.RawMessage `json:"file_data,omitempty"`
	Filename  string               `json:"filename,omitempty"`
	VideoURL  jsoncodec.RawMessage `json:"video_url,omitempty"`
	VideoData jsoncodec.RawMessage `json:"video_data,omitempty"`
	Refusal   *string              `json:"refusal,omitempty"`

	Reasoning    jsoncodec.RawMessage `json:"reasoning,omitempty"`
	Summary      string               `json:"summary,omitempty"`
	Annotations  jsoncodec.RawMessage `json:"annotations,omitempty"`
	AssistantRef string               `json:"assistant_ref,omitempty"`
	Logprobs     jsoncodec.RawMessage `json:"logprobs,omitempty"`
	// rawExtension carries the verbatim wire object of a vendor-prefixed custom
	// content part so encoding preserves the structured payload losslessly
	// instead of re-flattening it through the typed struct.
	rawExtension jsoncodec.RawMessage `json:"-"`
}

// MarshalJSON emits a prefixed custom content part verbatim when the decoder
// preserved its raw structured payload; otherwise it renders the typed struct.
func (p WireContentPart) MarshalJSON() ([]byte, error) {
	if len(p.rawExtension) > 0 {
		return p.rawExtension, nil
	}
	type alias WireContentPart
	return jsoncodec.Marshal(alias(p))
}

// WireTool represents a tool definition on the wire.
type WireTool struct {
	Type        string               `json:"type"`
	Name        string               `json:"name,omitempty"`
	Description string               `json:"description,omitempty"`
	Parameters  jsoncodec.RawMessage `json:"parameters,omitempty"`
	Strict      *bool                `json:"strict,omitempty"`
}

// WireUsageInputDetails captures known input token detail counters.
type WireUsageInputDetails struct {
	CachedTokens        int  `json:"cached_tokens"`
	TextTokens          int  `json:"text_tokens,omitempty"`
	AudioTokens         int  `json:"audio_tokens,omitempty"`
	Images              int  `json:"images,omitempty"`
	CachedTokensPresent bool `json:"-"`
	TextTokensPresent   bool `json:"-"`
	AudioTokensPresent  bool `json:"-"`
	ImagesPresent       bool `json:"-"`
}

// WireUsageOutputDetails captures known output token detail counters.
type WireUsageOutputDetails struct {
	ReasoningTokens        int  `json:"reasoning_tokens"`
	TextTokens             int  `json:"text_tokens,omitempty"`
	AudioTokens            int  `json:"audio_tokens,omitempty"`
	Images                 int  `json:"images,omitempty"`
	ReasoningTokensPresent bool `json:"-"`
	TextTokensPresent      bool `json:"-"`
	AudioTokensPresent     bool `json:"-"`
	ImagesPresent          bool `json:"-"`
}

// WireUsage represents token usage statistics on the wire.
type WireUsage struct {
	InputTokens         int                    `json:"input_tokens"`
	InputTokensDetails  WireUsageInputDetails  `json:"input_tokens_details"`
	OutputTokens        int                    `json:"output_tokens"`
	OutputTokensDetails WireUsageOutputDetails `json:"output_tokens_details"`
	TotalTokens         int                    `json:"total_tokens"`
	InputTokensPresent  bool                   `json:"-"`
	OutputTokensPresent bool                   `json:"-"`
	TotalTokensPresent  bool                   `json:"-"`
	RawJSON             jsoncodec.RawMessage   `json:"-"`
}

func (d *WireUsageInputDetails) UnmarshalJSON(data []byte) error {
	type alias WireUsageInputDetails
	var decoded alias
	if err := jsoncodec.UnmarshalValidated(data, &decoded); err != nil {
		return err
	}
	*d = WireUsageInputDetails(decoded)
	var fields map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(data, &fields); err != nil {
		return err
	}
	_, d.CachedTokensPresent = fields["cached_tokens"]
	_, d.TextTokensPresent = fields["text_tokens"]
	_, d.AudioTokensPresent = fields["audio_tokens"]
	_, d.ImagesPresent = fields["images"]
	return nil
}

func (d *WireUsageOutputDetails) UnmarshalJSON(data []byte) error {
	type alias WireUsageOutputDetails
	var decoded alias
	if err := jsoncodec.UnmarshalValidated(data, &decoded); err != nil {
		return err
	}
	*d = WireUsageOutputDetails(decoded)
	var fields map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(data, &fields); err != nil {
		return err
	}
	_, d.ReasoningTokensPresent = fields["reasoning_tokens"]
	_, d.TextTokensPresent = fields["text_tokens"]
	_, d.AudioTokensPresent = fields["audio_tokens"]
	_, d.ImagesPresent = fields["images"]
	return nil
}

func (u *WireUsage) UnmarshalJSON(data []byte) error {
	type alias WireUsage
	var decoded alias
	if err := jsoncodec.UnmarshalValidated(data, &decoded); err != nil {
		return err
	}
	*u = WireUsage(decoded)
	var fields map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(data, &fields); err != nil {
		return err
	}
	_, u.InputTokensPresent = fields["input_tokens"]
	_, u.OutputTokensPresent = fields["output_tokens"]
	_, u.TotalTokensPresent = fields["total_tokens"]
	u.RawJSON = append(u.RawJSON[:0], data...)
	return nil
}

// WireToolChoiceFunction is the official direct object form of a required
// function tool choice: {"type":"function","name":"..."}.
type WireToolChoiceFunction struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

// WireToolChoiceFunctionName is retained as a decode-only compatibility shape
// for older nested function tool_choice payloads.
type WireToolChoiceFunctionName struct {
	Name string `json:"name"`
}

// WireToolChoiceAllowedTools is the object form of an allowed_tools tool choice:
// it restricts which tools the model may invoke to the named subset while the
// full Tools list stays visible (cache-preserving control surface). Mode is one
// of "auto", "none", or "required"; empty means auto.
type WireToolChoiceAllowedTools struct {
	Type  string                         `json:"type"`
	Tools []WireToolChoiceAllowedToolRef `json:"tools"`
	Mode  string                         `json:"mode,omitempty"`
}

// WireToolChoiceAllowedToolRef names one tool in an allowed_tools subset.
type WireToolChoiceAllowedToolRef struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

// WireResponseResource represents the complete OpenResponses response resource.
type WireResponseResource struct {
	ID                   string               `json:"id"`
	Object               string               `json:"object"`
	CreatedAt            int64                `json:"created_at"`
	Status               string               `json:"status"`
	CompletedAt          *int64               `json:"completed_at"`
	Model                string               `json:"model"`
	Output               []WireItem           `json:"output"`
	ParallelToolCalls    bool                 `json:"parallel_tool_calls"`
	Reasoning            jsoncodec.RawMessage `json:"reasoning"`
	Store                bool                 `json:"store"`
	Background           bool                 `json:"background"`
	Temperature          *float64             `json:"temperature"`
	Text                 map[string]any       `json:"text"`
	ToolChoice           jsoncodec.RawMessage `json:"tool_choice"`
	Tools                []WireTool           `json:"tools"`
	TopP                 *float64             `json:"top_p"`
	PresencePenalty      float64              `json:"presence_penalty"`
	FrequencyPenalty     float64              `json:"frequency_penalty"`
	TopLogprobs          int                  `json:"top_logprobs"`
	Truncation           string               `json:"truncation"`
	Usage                WireUsage            `json:"usage"`
	Metadata             map[string]any       `json:"metadata"`
	ServiceTier          string               `json:"service_tier"`
	MaxOutputTokens      *int                 `json:"max_output_tokens"`
	MaxToolCalls         *int                 `json:"max_tool_calls"`
	Instructions         *string              `json:"instructions"`
	PreviousResponseID   *string              `json:"previous_response_id"`
	Error                jsoncodec.RawMessage `json:"error"`
	IncompleteDetails    jsoncodec.RawMessage `json:"incomplete_details"`
	SafetyIdentifier     *string              `json:"safety_identifier"`
	PromptCacheKey       *string              `json:"prompt_cache_key"`
	PromptCacheRetention *string              `json:"prompt_cache_retention"`
	UsagePresent         bool                 `json:"-"`
	RawJSON              jsoncodec.RawMessage `json:"-"`
}

func (r *WireResponseResource) UnmarshalJSON(data []byte) error {
	type alias WireResponseResource
	var decoded alias
	if err := jsoncodec.UnmarshalValidated(data, &decoded); err != nil {
		return err
	}
	*r = WireResponseResource(decoded)
	var fields map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(data, &fields); err != nil {
		return err
	}
	if raw, ok := fields["usage"]; ok && string(raw) != "null" {
		// Preserve explicit zero counters. The nested decoder records field
		// presence independently from values, so an all-zero provider usage
		// object is evidence when its counters were actually surfaced.
		r.UsagePresent = usageHasValue(r.Usage) || usageHasPresence(r.Usage)
	}
	r.RawJSON = append(r.RawJSON[:0], data...)
	return nil
}

// WireCompactResource represents the OpenResponses response.compaction resource.
type WireCompactResource struct {
	ID           string               `json:"id"`
	Object       string               `json:"object"`
	CreatedAt    int64                `json:"created_at"`
	Status       string               `json:"status"`
	Model        string               `json:"model"`
	Output       []WireItem           `json:"output"`
	Usage        WireUsage            `json:"usage"`
	UsagePresent bool                 `json:"-"`
	RawJSON      jsoncodec.RawMessage `json:"-"`
}

func (r *WireCompactResource) UnmarshalJSON(data []byte) error {
	type alias WireCompactResource
	var decoded alias
	if err := jsoncodec.UnmarshalValidated(data, &decoded); err != nil {
		return err
	}
	*r = WireCompactResource(decoded)
	var fields map[string]jsoncodec.RawMessage
	if err := jsoncodec.UnmarshalValidated(data, &fields); err != nil {
		return err
	}
	if raw, ok := fields["usage"]; ok && string(raw) != "null" {
		r.UsagePresent = usageHasValue(r.Usage) || usageHasPresence(r.Usage)
	}
	r.RawJSON = append(r.RawJSON[:0], data...)
	return nil
}

func usageHasValue(u WireUsage) bool {
	return u.InputTokens != 0 || u.OutputTokens != 0 || u.TotalTokens != 0 ||
		u.InputTokensDetails.CachedTokens != 0 || u.InputTokensDetails.TextTokens != 0 ||
		u.InputTokensDetails.AudioTokens != 0 || u.InputTokensDetails.Images != 0 ||
		u.OutputTokensDetails.ReasoningTokens != 0 || u.OutputTokensDetails.TextTokens != 0 ||
		u.OutputTokensDetails.AudioTokens != 0 || u.OutputTokensDetails.Images != 0
}

func usageHasPresence(u WireUsage) bool {
	return u.InputTokensPresent || u.OutputTokensPresent || u.TotalTokensPresent ||
		u.InputTokensDetails.CachedTokensPresent || u.InputTokensDetails.TextTokensPresent ||
		u.InputTokensDetails.AudioTokensPresent || u.InputTokensDetails.ImagesPresent ||
		u.OutputTokensDetails.ReasoningTokensPresent || u.OutputTokensDetails.TextTokensPresent ||
		u.OutputTokensDetails.AudioTokensPresent || u.OutputTokensDetails.ImagesPresent
}

// EnvelopeMetadata carries proxy-owned response metadata for resource construction.
type EnvelopeMetadata struct {
	ResponseID         string
	PreviousResponseID string
	CreatedAt          time.Time
	CompletedAt        *time.Time
	Model              string
	Status             string
	Store              *bool
	// IncompleteReason carries a terminal refusal lexeme (content_filter)
	// recorded from the canonical ResponseFinished event. When set, the
	// resource surfaces incomplete_details with that reason while the
	// status contract stays untouched (a refusal is complete, never a
	// truncation). Empty means absent: incomplete_details stays null.
	IncompleteReason string
}
