package largebody

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// WireSupportReason classifies the compatibility or decline reason for a backend
// wire resolution (design section 9, Requirement 8).
type WireSupportReason uint8

const (
	WireSupportReasonNone WireSupportReason = iota
	WireSupportReasonUnsupported
	WireSupportReasonProfileUnsupported
	WireSupportReasonOperationUnsupported
	WireSupportReasonDeliveryUnsupported
	WireSupportReasonBodyModeUnsupported
	WireSupportReasonModelUnsupported
	WireSupportReasonRewriteUnsupported
	WireSupportReasonClampUnsupported
	WireSupportReasonCapabilityUnsupported
)

func (r WireSupportReason) String() string {
	switch r {
	case WireSupportReasonNone:
		return "none"
	case WireSupportReasonUnsupported:
		return "unsupported"
	case WireSupportReasonProfileUnsupported:
		return "profile_unsupported"
	case WireSupportReasonOperationUnsupported:
		return "operation_unsupported"
	case WireSupportReasonDeliveryUnsupported:
		return "delivery_unsupported"
	case WireSupportReasonBodyModeUnsupported:
		return "body_mode_unsupported"
	case WireSupportReasonModelUnsupported:
		return "model_unsupported"
	case WireSupportReasonRewriteUnsupported:
		return "rewrite_unsupported"
	case WireSupportReasonClampUnsupported:
		return "clamp_unsupported"
	case WireSupportReasonCapabilityUnsupported:
		return "capability_unsupported"
	default:
		return "unknown"
	}
}

// WireRequestSupport represents the pure exact wire compatibility outcome
// for one candidate (design section 9, Requirements 8, 9).
type WireRequestSupport struct {
	Compatible        bool
	NeedsModelRewrite bool
	Reason            WireSupportReason
}

// Validate checks internal consistency of the support outcome.
func (s WireRequestSupport) Validate() error {
	if s.Reason.String() == "unknown" {
		return fmt.Errorf("largebody: unknown wire support reason %d", uint8(s.Reason))
	}
	if s.Compatible && s.Reason != WireSupportReasonNone {
		return fmt.Errorf("largebody: compatible wire request support must have reason none")
	}
	if !s.Compatible && s.Reason == WireSupportReasonNone {
		return fmt.Errorf("largebody: incompatible wire request support must have a non-none reason")
	}
	return nil
}

// WireDomainSupport represents the pure late-route domain wire compatibility
// outcome (design section 9, Requirement 7).
type WireDomainSupport struct {
	Compatible       bool
	AnyAcceptedModel bool
	Reason           WireSupportReason
}

// Validate checks internal consistency of the domain support outcome.
func (s WireDomainSupport) Validate() error {
	if s.Reason.String() == "unknown" {
		return fmt.Errorf("largebody: unknown wire support reason %d", uint8(s.Reason))
	}
	if s.Compatible && s.Reason != WireSupportReasonNone {
		return fmt.Errorf("largebody: compatible wire domain support must have reason none")
	}
	if !s.Compatible && s.Reason == WireSupportReasonNone {
		return fmt.Errorf("largebody: incompatible wire domain support must have a non-none reason")
	}
	return nil
}

// WireBackend is the optional internal interface implemented by backends
// capable of evaluating direct wire compatibility (Task 8.1, Requirements 7, 8, 9).
type WireBackend interface {
	ResolveWireRequest(ctx context.Context, facts WireRequestFacts, cand routing.AttemptCandidate) WireRequestSupport
	ResolveWireDomain(ctx context.Context, facts WireDomainFacts) WireDomainSupport
}

// WireBackendProvider is an optional interface for types that adapt into a WireBackend.
type WireBackendProvider interface {
	AsWireBackend() WireBackend
}

// AsWireBackend probes a value for the internal WireBackend capability.
func AsWireBackend(v any) (WireBackend, bool) {
	if v == nil {
		return nil, false
	}
	if wb, ok := v.(WireBackend); ok && wb != nil {
		return wb, true
	}
	if p, ok := v.(WireBackendProvider); ok && p != nil {
		wb := p.AsWireBackend()
		if wb != nil {
			return wb, true
		}
	}
	return nil, false
}

// WirePreparedSendAccountingVersionV1 is the neutral wire prepared-send
// contract version (P04). A wire capability that publishes it obtains one
// funded permission for its exact final serialized request immediately before
// each physical send. The declaration is independent of the canonical
// prepared-send version: opaque wire bytes do not imply a financial bound.
const WirePreparedSendAccountingVersionV1 uint32 = 1

// WirePreparedSendDeclarer is implemented by a wire capability that honors the
// funded prepared-send boundary over its exact serialized request. Absence or a
// version other than WirePreparedSendAccountingVersionV1 means the wire path
// cannot guarantee one funded permission per physical send.
type WirePreparedSendDeclarer interface {
	WirePreparedSendAccountingVersion() uint32
}

// WirePreparedSendVersion reports the wire prepared-send contract version a
// capability declares. Zero means the capability does not provide the funded
// boundary. A typed-nil declarer reports zero rather than panicking.
func WirePreparedSendVersion(capability any) uint32 {
	if capability == nil {
		return 0
	}
	declarer, ok := capability.(WirePreparedSendDeclarer)
	if !ok {
		return 0
	}
	value := reflect.ValueOf(declarer)
	switch value.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		if value.IsNil() {
			return 0
		}
	}
	return declarer.WirePreparedSendAccountingVersion()
}

// WirePreparedSendFacts carries the runtime-fixed trusted identity for the
// funded prepared-send callback. The wire adapter echoes these values into its
// billing.PreparedSendInput and supplies the exact final request digest,
// quantity/cap facts, economic profile and provider-account reference from the
// serialized request it is about to send. It cannot replace the trusted
// attempt identity or select another frozen offer.
type WirePreparedSendFacts struct {
	// Backend is the trusted attempt backend identity.
	Backend string
	// Model is the exact provider-facing model this wire attempt serializes.
	Model string
}

// WireOpenRequest carries bounded facts and a fresh offset-zero source reader
// required by a backend to open an attempt without constructing a aipapi.Call (Requirement 8, 9, 10, 12).
//
// Replay is an optional exact-bytes factory owned by the largebody wire
// boundary. When valid, the adapter may open one fresh reader per
// adapter-local credential attempt and rotate across keys pre-output through
// the shared credential coordinator. When invalid (zero value), the adapter
// must make a single provider attempt: update future credential state from
// the outcome and return the classified error without another HTTP attempt.
type WireOpenRequest struct {
	Candidate     routing.AttemptCandidate
	Body          io.ReadCloser
	ContentLength int64
	WireRequest   WireRequestFacts
	TraceID       string
	ALegID        string
	BLegID        string
	Header        http.Header
	Replay        WireReplayFactory
	// PreparedSend, when non-nil, declares that the runtime installed the
	// request-scoped funded owner for this attempt and fixed the trusted
	// identity below. The adapter must call billing.BeforePreparedSend with
	// its exact final facts before any provider I/O; a refusal or a missing
	// receipt means zero provider calls. Nil is the legacy/no-FS1 value.
	PreparedSend *WirePreparedSendFacts
}

// Validate checks internal consistency of the wire open request.
func (r WireOpenRequest) Validate() error {
	if r.Candidate.Primary.Backend == "" {
		return fmt.Errorf("largebody: candidate primary backend must not be empty")
	}
	if r.Body == nil {
		return fmt.Errorf("largebody: wire open body must not be nil")
	}
	if r.ContentLength < 0 {
		return fmt.Errorf("largebody: wire open content length must be >= 0, got %d", r.ContentLength)
	}
	if strings.TrimSpace(r.TraceID) == "" {
		return fmt.Errorf("largebody: wire open trace id must not be empty")
	}
	if strings.TrimSpace(r.ALegID) == "" {
		return fmt.Errorf("largebody: wire open a-leg id must not be empty")
	}
	if strings.TrimSpace(r.BLegID) == "" {
		return fmt.Errorf("largebody: wire open b-leg id must not be empty")
	}
	if r.PreparedSend != nil {
		if strings.TrimSpace(r.PreparedSend.Backend) == "" || strings.TrimSpace(r.PreparedSend.Model) == "" {
			return fmt.Errorf("largebody: wire prepared-send facts require trusted backend and model identity")
		}
	}
	return nil
}

// WireOpener is an optional internal interface implemented by backends
// capable of opening a wire attempt without constructing a aipapi.Call (Requirement 8, 12).
type WireOpener interface {
	OpenWire(ctx context.Context, req WireOpenRequest) (aipapi.ManagedEventStream, error)
}

// WireOpenerProvider is an optional interface for types that adapt into a WireOpener.
type WireOpenerProvider interface {
	AsWireOpener() WireOpener
}

// AsWireOpener probes a value for the internal WireOpener capability.
func AsWireOpener(v any) (WireOpener, bool) {
	if v == nil {
		return nil, false
	}
	if wo, ok := v.(WireOpener); ok && wo != nil {
		return wo, true
	}
	if p, ok := v.(WireOpenerProvider); ok && p != nil {
		wo := p.AsWireOpener()
		if wo != nil {
			return wo, true
		}
	}
	return nil, false
}
