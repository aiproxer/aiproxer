package usagelimit

import (
	"context"
	"net/netip"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// IngressOperation distinguishes a logical inference call/turn from an open
// authenticated transport. The latter does not occupy an inference slot.
type IngressOperation uint8

const (
	IngressInference IngressOperation = iota + 1
	IngressWebSocket
)

// IngressAdmissionInput borrows immutable, completed transport authentication
// and resolved client-address facts. An invalid Source denotes unknown.
type IngressAdmissionInput struct {
	Scope     scope.PrincipalScopeView
	Source    netip.Addr
	AuthLevel auth.RequiredLevel
	Operation IngressOperation
}

type IngressAcceptance uint8

const (
	IngressAcceptanceCanonical IngressAcceptance = iota + 1
	IngressAcceptanceDurableSubmission
)

// IngressReceipt transfers lexical release to the original operation. Accept
// optionally records positive use; it requires Release and is absent on socket
// admission. Both callbacks must be bounded, idempotent and safe concurrently
// and after release. Canonical acceptance uses the original operation's
// cancellation, durable submission requires confirmed irreversible acceptance.
type IngressReceipt struct {
	Accept  func(IngressAcceptance)
	Release func()
}

// IngressAdmission is optional and memory-local. Denial returns an empty receipt.
type IngressAdmission func(context.Context, IngressAdmissionInput) (IngressReceipt, error)
