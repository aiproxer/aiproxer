package aipapi

// OutputCommitted reports whether ev is the first class of canonical stream item
// that commits the active attempt for failover purposes (no silent retry afterward).
//
// Aligned with streaming-first execution: lifecycle frames alone do not commit;
// user-visible deltas and tool argument streaming do.
//
// EventReasoningSignatureDelta is intentionally excluded: it is Anthropic
// integrity metadata that arrives after reasoning text (which already commits),
// not user-visible output content.
//
// EventReasoningOpaqueDelta commits: redacted_thinking is a first-class content
// block that can arrive without a preceding reasoning_delta.
//
// EventReasoningPart commits: a complete dialect-tagged reasoning part is
// first-class content (exact historical reasoning) and must block retry/failover.
// A complete EventItem carrying reasoning, compaction, message content, or a
// tool call is the same released content in item form and commits for the
// same reason: the client already received it, so a silent replacement
// attempt would append another provider's output after it. Response
// extension items can also carry client-visible output on their own.
func OutputCommitted(ev Event) bool {
	switch ev.Kind {
	case EventDecisionResult, EventTextDelta, EventReasoningDelta, EventReasoningOpaqueDelta, EventReasoningPart,
		EventToolCallStarted, EventToolCallArgsDelta,
		EventAssistantImageRef, EventAssistantFileRef:
		return true
	case EventItem:
		if ev.Item == nil {
			return false
		}
		switch ev.Item.Kind {
		case ItemKindExtension:
			return ev.Item.Extension != nil && ev.Item.Extension.Direction == "response" &&
				len(ev.Item.Extension.Data) != 0
		case ItemKindReasoning:
			return ev.Item.Reasoning != nil && ev.Item.Reasoning.Reasoning != nil
		case ItemKindCompaction:
			return ev.Item.Compaction != nil
		case ItemKindMessage:
			return len(ev.Item.Content) > 0
		case ItemKindToolCall:
			return ev.Item.ToolCall != nil
		default:
			return false
		}
	default:
		return false
	}
}
