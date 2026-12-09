package hooks

// FailureMode selects how the hook bus treats a non-nil error from Handle.
type FailureMode int

const (
	FailureModeUnspecified FailureMode = iota
	// FailOpen continues the chain after recording the error (submit/part hooks).
	FailOpen
	// FailClosed stops the chain and returns the error.
	FailClosed
)

// StagePreparation separates the permitted effects of a scoped evaluation from
// its failure behavior. ReadOnly discards request mutations and binding outcomes.
// State is private to the participant and is installed for this invocation.
type StagePreparation struct {
	FailureMode FailureMode
	ReadOnly    bool
	State       any
}
