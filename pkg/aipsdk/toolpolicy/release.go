package toolpolicy

import (
	"context"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
)

// Approval is a read-only projection of core's private completed-call receipt.
// It is not a bearer token. Supplying this value, a call ID or a matching name
// cannot authorize an event: core checks its own queued receipt independently.
type Approval struct {
	FinalizerID   string
	ToolCallID    string
	ToolName      string
	ArgsDigest    [32]byte
	FragmentIndex int
	FragmentCount int
}

// ReleaseResult is accepted and published by runtime, never by the participant.
// Evidence is optional bounded evidence; runtime overwrites attribution and the
// accepted stage/outcome/effect. It must not contain arguments.
type ReleaseResult struct {
	Decision Decision
	Evidence *toolcall.ValidationEvidence
}

// ReleasePolicy is an optional binding capability on Policy. It runs only when
// complete-call validation enrolled this turn. Exactly one Policy may implement
// this capability in the bound composition; runtime rejects multiple authorities
// before invoking any of them. Compose rules within that single authority so an
// accepted state effect cannot precede another participant's denial.
// ValidateRelease is read-only and
// may run during completion preflight; it MUST NOT reserve source/release effects
// or publish evidence. AcceptRelease runs once at actual canonical release,
// after preservation and required recording, before any delivery-tail effects.
// It may atomically check/reserve accepted state and deny. Both methods are
// synchronous, bounded, cancellation-aware and safe for concurrent invocation.
// Unlike early tool policies, failure always denies, including after commitment.
type ReleasePolicy interface {
	ValidateRelease(context.Context, aipapi.Event, Meta) (ReleaseResult, error)
	AcceptRelease(context.Context, aipapi.Event, Meta) (ReleaseResult, error)
}
