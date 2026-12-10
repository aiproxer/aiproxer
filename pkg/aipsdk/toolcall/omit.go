package toolcall

// ActionOmit discards one completed call without releasing any part of its
// lifecycle. It is terminal for that call only, not for the attempt.
//
// An omission is mutually exclusive with every other disposition payload: it
// must not carry a [Result.Steer], a rewritten [Result.ToolName], or rewritten
// [Result.ArgsJSON]. It may carry only the existing safe evidence metadata,
// [Result.ReasonCode] and [Result.Decision].
//
// The assembler treats a malformed or unsupported explicit omission as a
// typed policy refusal, fail-closed and before any generic unusable-result
// fallback.
const ActionOmit Action = ActionSteer + 1
