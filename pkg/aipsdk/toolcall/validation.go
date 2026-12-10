package toolcall

import "context"

// OutputPreserver is an optional generation-time declaration on an output
// participant or the selected frontend egress. True certifies exact preservation
// of existing client-executable tool fragments AND inability to synthesize them
// from non-tool events. NativeRequestNoop does not imply this capability.
// Declarations must be deterministic, bounded, side-effect free, and backed by
// conformance tests for every supported output path.
type OutputPreserver interface {
	PreservesToolOutput() bool
}

// ValidationEvidence contains content-free policy evidence. Runtime supplies
// attribution and the accepted stage/outcome/effect; participants never publish it.
type ValidationEvidence struct {
	ReasonCode  string
	RuleID      string
	Property    string
	Annotations map[string]string
}

// TurnValidator optionally enrolls a finalizer from the admitted turn binding.
// Selection runs before provider effects, on the request's pinned generation.
// False removes this finalizer AND its buffering requirement for this turn.
// Errors (including missing required binding) fail closed. Selection must be
// synchronous, bounded, read-only and safe for concurrent calls.
//
// An enrolled validator must declare mandatory completeness with OverflowReject,
// cover every call, and be last in execution order. Only ActionPass on a complete
// JSON function lifecycle earns core-owned release provenance; rewrite, steer,
// errors and unusable results cannot certify a call.
type TurnValidator interface {
	ToolCallValidation(context.Context) (bool, error)
}
