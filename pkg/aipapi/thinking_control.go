package aipapi

// ThinkingMode identifies the requested generation-time reasoning behavior.
type ThinkingMode string

const (
	ThinkingEnabled      ThinkingMode = "enabled"
	ThinkingDisabled     ThinkingMode = "disabled"
	ThinkingAdaptive     ThinkingMode = "adaptive"
	ThinkingBetweenTools ThinkingMode = "between_tools"
)

// ThinkingDisplay controls whether a provider should return reasoning text.
type ThinkingDisplay string

const (
	ThinkingSummarized ThinkingDisplay = "summarized"
	ThinkingOmitted    ThinkingDisplay = "omitted"
)

// ThinkingControl requests reasoning behavior on the next generation.
// A budget applies only to enabled reasoning. Empty display leaves the
// provider default in place.
type ThinkingControl struct {
	Mode         ThinkingMode
	BudgetTokens int64
	Display      ThinkingDisplay
}

// Validate checks the combinations that have canonical meaning.
func (t ThinkingControl) Validate() error {
	switch t.Mode {
	case ThinkingEnabled:
		if t.BudgetTokens <= 0 {
			return &ValidationError{Field: "thinking.budget_tokens", Message: "must be positive when thinking is enabled"}
		}
	case ThinkingDisabled, ThinkingAdaptive, ThinkingBetweenTools:
		if t.BudgetTokens != 0 {
			return &ValidationError{Field: "thinking.budget_tokens", Message: "requires enabled thinking"}
		}
	default:
		return &ValidationError{Field: "thinking.type", Message: "unsupported thinking mode"}
	}
	switch t.Display {
	case "":
	case ThinkingSummarized, ThinkingOmitted:
		if t.Mode == ThinkingEnabled || t.Mode == ThinkingAdaptive {
			break
		}
		return &ValidationError{Field: "thinking.display", Message: "requires enabled or adaptive thinking"}
	default:
		return &ValidationError{Field: "thinking.display", Message: "unsupported thinking display"}
	}
	return nil
}
