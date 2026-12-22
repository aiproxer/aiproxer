package bedrock

import (
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// ModelReplaySupport declares the historical-reasoning dialects a Bedrock
// candidate can replay to one call. Only Anthropic-family models
// (anthropic.claude-* ids, including region-prefixed inference profiles and
// foundation-model ARNs) declare Anthropic thinking replay; every other
// family keeps empty support so admission strips reasoning explicitly.
//
// Per-call narrowing: Anthropic verifies thinking signatures upstream, so a
// call carrying any unsigned anthropic.thinking.v1 part withholds that
// dialect claim (admission then degrades/strips it explicitly instead of
// admitting losslessly). A part is unsigned when its signature is empty
// after TrimSpace (the slice-3b Anthropic semantics); a whitespace-padded
// non-empty signature stays signed and is preserved byte-exact at emit.
// The redacted claim is independent, but it is withheld when any redacted
// part carries a present opaque envelope that is malformed JSON or whose
// type is not redacted_thinking, so admission degrades it explicitly
// instead of relabelling or failing later at emit. An absent opaque and an
// empty data under the correct type keep the claim and emit an empty blob,
// mirroring the Anthropic backend.
func ModelReplaySupport(modelID string, call aipapi.Call) aipapi.ReasoningReplaySupport {
	if !isAnthropicBedrockModel(modelID) {
		return aipapi.ReasoningReplaySupport{}
	}
	unsignedThinking, invalidRedacted := callReasoningNarrowing(call)
	var dialects []aipapi.ReasoningDialect
	if !unsignedThinking {
		dialects = append(dialects, aipapi.ReasoningDialectAnthropicThinkingV1)
	}
	if !invalidRedacted {
		dialects = append(dialects, aipapi.ReasoningDialectAnthropicRedactedThinkingV1)
	}
	return aipapi.ReasoningReplaySupport{Dialects: dialects}
}

// isAnthropicBedrockModel reports whether a Bedrock model id belongs to the
// Anthropic Claude family, using the same substring evidence as caps.go
// (ids may carry a profile prefix such as us.anthropic. or an ARN).
// Legacy Claude 2 generation ids and pre-thinking Claude 3 / 3.5 ids
// predate extended thinking and Converse reasoningContent, so they never
// declare replay.
func isAnthropicBedrockModel(modelID string) bool {
	low := strings.ToLower(strings.TrimSpace(modelID))
	if !strings.Contains(low, "anthropic.") || !strings.Contains(low, "claude-") {
		return false
	}
	return !isLegacyAnthropicBedrockModel(low) && !isPreThinkingAnthropicBedrockModel(low)
}

func isLegacyAnthropicBedrockModel(low string) bool {
	return strings.Contains(low, "claude-2") || strings.Contains(low, "claude-v2") || strings.Contains(low, "claude-instant")
}

// isPreThinkingAnthropicBedrockModel reports Claude 3 / 3.5 ids. Extended
// thinking arrived with Claude 3.7 Sonnet, so earlier Claude 3 ids cannot
// honor reasoningContent replay. Unlike the legacy predicate this only
// withholds the replay declaration; caps narrowing stays with
// isLegacyAnthropicBedrockModel (Claude 3 / 3.5 keep parallel tool calls).
func isPreThinkingAnthropicBedrockModel(low string) bool {
	return strings.Contains(low, "claude-3-sonnet") ||
		strings.Contains(low, "claude-3-opus") ||
		strings.Contains(low, "claude-3-haiku") ||
		strings.Contains(low, "claude-3-5")
}

const redactedThinkingEnvelopeType = "redacted_thinking"

// parseRedactedOpaque is the single definition of a valid redacted opaque
// envelope, shared by narrowing (ModelReplaySupport) and emit
// (reasoningPartToBedrockBlock). An absent opaque yields empty data,
// mirroring the Anthropic backend; a present envelope must be well-formed
// JSON with type redacted_thinking (data may be empty or absent).
func parseRedactedOpaque(opaque []byte) (string, error) {
	if len(opaque) == 0 {
		return "", nil
	}
	var envelope struct {
		Type string `json:"type"`
		Data string `json:"data"`
	}
	if err := jsoncodec.Unmarshal(opaque, &envelope); err != nil {
		return "", err
	}
	if envelope.Type != redactedThinkingEnvelopeType {
		return "", fmt.Errorf("unexpected type %q", envelope.Type)
	}
	return envelope.Data, nil
}

func callReasoningNarrowing(call aipapi.Call) (unsignedThinking, invalidRedacted bool) {
	check := func(rp *aipapi.ReasoningPart) {
		if rp == nil {
			return
		}
		switch aipapi.NormalizeReasoningDialect(rp.Dialect) {
		case aipapi.ReasoningDialectAnthropicThinkingV1:
			if strings.TrimSpace(rp.Signature) == "" {
				unsignedThinking = true
			}
		case aipapi.ReasoningDialectAnthropicRedactedThinkingV1:
			if _, err := parseRedactedOpaque(rp.Opaque); err != nil {
				invalidRedacted = true
			}
		}
	}
	// NormalizedItems projects Instructions first (reasoning parts
	// preserved), then Items, so one walk covers every carrier.
	for _, item := range aipapi.NormalizedItems(call) {
		for _, cp := range item.Content {
			if cp.Kind == aipapi.ContentPartReasoning {
				check(cp.Reasoning)
			}
		}
		if item.Reasoning != nil {
			check(item.Reasoning.Reasoning)
		}
		if item.ToolResult != nil {
			for _, cp := range item.ToolResult.Parts {
				if cp.Kind == aipapi.ContentPartReasoning {
					check(cp.Reasoning)
				}
			}
		}
	}
	return unsignedThinking, invalidRedacted
}

// reasoningPartToBedrockBlock maps one historical reasoning part to a
// Converse reasoningContent block. Dialect admission is owned by legacy
// projection (legacyViewForCall rejects dialects outside the per-call
// support before any upstream I/O, and admission withholds unsigned
// thinking or an invalid redacted envelope); emit still fails closed on
// an unsigned thinking part or a malformed/wrong-type redacted envelope
// rather than sending a block upstream rejects.
//
// Redacted byte contract (pinned bedrockruntime v1.65.0): the SDK blob
// serializer base64-encodes Value on the wire, and LiteLLM's
// converse_redacted_content(data) is base64(data.encode()) as the wire
// string. Value must therefore be the raw canonical data bytes
// []byte(data); the SDK supplies the single wire base64 layer. Pre-encoding
// here would double-encode. Symmetrically, captured blob bytes are already
// the canonical data after the SDK's single decode and must never be
// decoded again.
func reasoningPartToBedrockBlock(p aipapi.Part) (types.ContentBlock, error) {
	if p.Reasoning == nil {
		return nil, fmt.Errorf("bedrock: reasoning part missing payload")
	}
	dialect := aipapi.NormalizeReasoningDialect(p.Reasoning.Dialect)
	switch dialect {
	case aipapi.ReasoningDialectAnthropicThinkingV1:
		if strings.TrimSpace(p.Reasoning.Signature) == "" {
			return nil, fmt.Errorf("bedrock: anthropic thinking part requires a signature for bedrock replay")
		}
		text := p.Reasoning.Text
		signature := p.Reasoning.Signature
		return &types.ContentBlockMemberReasoningContent{Value: &types.ReasoningContentBlockMemberReasoningText{
			Value: types.ReasoningTextBlock{Text: &text, Signature: &signature},
		}}, nil
	case aipapi.ReasoningDialectAnthropicRedactedThinkingV1:
		data, err := parseRedactedOpaque(p.Reasoning.Opaque)
		if err != nil {
			return nil, fmt.Errorf("bedrock: redacted_thinking opaque: %w", err)
		}
		return &types.ContentBlockMemberReasoningContent{Value: &types.ReasoningContentBlockMemberRedactedContent{
			Value: []byte(data),
		}}, nil
	default:
		return nil, fmt.Errorf("bedrock: reasoning dialect %q not supported for bedrock replay", dialect)
	}
}

// canonicalRedactedOpaque builds the canonical redacted_thinking opaque
// envelope exactly as the Anthropic backend/frontend do. data is the
// canonical Anthropic data string: SDK blob bytes interpreted as its raw
// bytes, with no additional base64 decode (see reasoningPartToBedrockBlock).
func canonicalRedactedOpaque(data string) ([]byte, error) {
	return jsoncodec.Marshal(map[string]string{
		"type": redactedThinkingEnvelopeType,
		"data": data,
	})
}
