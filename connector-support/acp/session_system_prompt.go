package acp

import (
	"context"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// maxSessionSystemPromptBytes bounds canonical instructions delivered as
// session/new _meta.systemPrompt. Longer inputs fall back to prompt-text
// flattening with a warning rather than failing the turn.
const maxSessionSystemPromptBytes = 128 * 1024

// SessionSystemPromptSpec is the connector opt-in for authoritative
// system-instruction delivery. The returned text is installed as
// session/new _meta.systemPrompt (appended to the agent preset); ok is false
// when the turn carries no deliverable instructions.
type SessionSystemPromptSpec interface {
	SessionSystemPrompt(call *aipapi.Call) (appendText string, ok bool)
}

// SystemPromptSessionProtocol is the protocol-level opt-in consumed by the
// shared subprocess orchestrator. Only protocols whose spec implements
// SessionSystemPromptSpec expose it; other connectors keep legacy behavior.
type SystemPromptSessionProtocol interface {
	HandshakeWithSystemPrompt(ctx context.Context, transport Transport, model, workspace, sysPrompt string) (string, error)
	RotateSessionSystemPrompt(ctx context.Context, transport Transport, model, sysPrompt string) (string, error)
}

// CanonicalSystemPromptText renders deliverable canonical instructions for
// connectors implementing SessionSystemPromptSpec. Length bounding stays
// with the orchestrator so one policy governs all connectors.
func CanonicalSystemPromptText(call *aipapi.Call) (string, bool) {
	text := systemInstructionText(call)
	if strings.TrimSpace(text) == "" {
		return "", false
	}
	return text, true
}

// systemInstructionText renders the canonical instruction sources exactly as
// the prompt mapper consumes them: call Instructions plus system-role message
// text, blank and non-text parts skipped. It mirrors promptBlocksForCall so
// authoritative delivery and flattening never disagree on content.
func systemInstructionText(call *aipapi.Call) string {
	if call == nil {
		return ""
	}
	view, err := legacyViewForCall(call)
	if err != nil {
		return ""
	}
	parts := []string{}
	if t := aipapi.JoinInstructionText(view.Instructions); t != "" {
		parts = append(parts, t)
	}
	for _, m := range view.Messages {
		if m.Role != aipapi.RoleSystem {
			continue
		}
		for _, p := range m.Parts {
			if p.Kind != aipapi.PartText || strings.TrimSpace(p.Text) == "" {
				continue
			}
			parts = append(parts, p.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// validSessionSystemPrompt reports whether text is deliverable as session
// metadata: non-empty and within the session-new bound.
func validSessionSystemPrompt(text string) bool {
	return strings.TrimSpace(text) != "" && len(text) <= maxSessionSystemPromptBytes
}

// mergeSessionSystemPrompt installs the append text as _meta.systemPrompt,
// preserving the connector-owned base meta. The object form keeps the
// agent's preset while appending operator instructions; a corrupt base falls
// back to a minimal object rather than failing session creation.
func mergeSessionSystemPrompt(base jsoncodec.RawMessage, appendText string) jsoncodec.RawMessage {
	meta := map[string]any{}
	if len(base) > 0 {
		var decoded map[string]any
		// JSON null decodes without error into a nil map. Decoding through a
		// fresh variable keeps the initialized map as the decode target, so the
		// assignment below writes into an owned map instead of panicking on a
		// nil one. A corrupt object still falls back to the minimal object.
		if err := jsoncodec.Unmarshal(base, &decoded); err == nil && decoded != nil {
			meta = decoded
		}
	}
	meta["systemPrompt"] = map[string]any{"append": appendText}
	merged, err := jsoncodec.Marshal(meta)
	if err != nil {
		return jsoncodec.RawMessage(`{"systemPrompt":{"append":` + quoteJSONString(appendText) + `}}`)
	}
	return merged
}

// sessionSystemPromptForCall resolves deliverable instructions for one turn.
// It returns false for protocols whose spec does not opt in, for calls
// without instructions, and for over-bound text: all three keep legacy
// prompt-text behavior without warnings.
func sessionSystemPromptForCall(proto SubprocessProtocol, call *aipapi.Call) (string, bool) {
	p, ok := proto.(interface {
		SessionSystemPrompt(*aipapi.Call) (string, bool)
	})
	if !ok || call == nil {
		return "", false
	}
	text, ok := p.SessionSystemPrompt(call)
	if !ok || !validSessionSystemPrompt(text) {
		return "", false
	}
	return text, true
}

// deliveredPromptCall strips authoritatively delivered instructions from
// prompt text. An instructions-only turn would leave no prompt content, so
// it keeps flattened text with a warning instead of failing a servable turn.
func (b *subprocessBackend) deliveredPromptCall(call *aipapi.Call, userMessage string) *aipapi.Call {
	stripped := stripSystemInstructions(call)
	if _, err := promptBlocksForCall(prepareTranscriptCall(stripped, userMessage)); err != nil {
		b.log.Warn("acp: instructions-only turn keeps prompt-text instructions", "error", truncErrDetail(err, 256))
		return call
	}
	return stripped
}

// stripSystemInstructions returns a copy of the call without the instruction
// sources once they are delivered authoritatively: Instructions cleared and
// system-role messages removed. The original call is never mutated; history
// tracking upstream already consumed it. The copy is normalized to item
// authority first so one item filter serves both authorities; a call that
// cannot be normalized keeps its original authority and the prompt mapper
// surfaces the projection error before any prompt I/O.
func stripSystemInstructions(call *aipapi.Call) *aipapi.Call {
	if call == nil {
		return nil
	}
	stripped := *call
	normalized := *call
	if !normalized.HasItemAuthority() && normalized.Decision == nil && len(aipapi.NormalizedItems(normalized)) > len(normalized.Instructions) {
		proj := normalized
		proj.Instructions = nil
		adapted, err := aipapi.AdaptCallForCandidate(proj, aipapi.LegacyProjectionTarget{
			Caps:                     aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems, aipapi.CapabilityOpaqueExtensions),
			SupportsOpaqueExtensions: true,
		})
		if err != nil {
			return &stripped
		}
		normalized = adapted
		if !normalized.HasItemAuthority() {
			return &stripped
		}
	}
	// Base the result on the normalized copy: an adapted legacy call has
	// already had its legacy Messages carrier consumed by adaptation, and
	// an item-authority copy is the call itself, so no legacy shadow can
	// ride alongside the kept items.
	stripped = normalized
	stripped.Instructions = nil
	if !normalized.HasItemAuthority() {
		return &stripped
	}
	kept := make([]aipapi.Item, 0, len(normalized.Items))
	for _, item := range normalized.Items {
		if item.Kind == aipapi.ItemKindMessage && item.Role == aipapi.RoleSystem {
			continue
		}
		if envelope := item.MessageEnvelope; envelope != nil && envelope.Role == aipapi.RoleSystem {
			continue
		}
		kept = append(kept, item)
	}
	stripped.Items = kept
	return &stripped
}
