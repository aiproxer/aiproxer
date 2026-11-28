package refbackend

// ScenarioHeader selects a canned outcome on the reference backend only.
const ScenarioHeader = "X-Refbackend-Scenario"

const (
	ScenarioZeroUsage        = "usage-zero"
	ScenarioRecoverableError = "recoverable-error"
	ScenarioTerminalError    = "terminal-error"
	ScenarioCancellation     = "cancellation"
)
