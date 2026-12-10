package checkpoint

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// BindScope updates the journal-safe scope of the checkpoint.
func (s *Snapshot) BindScope(sc scope.PrincipalScopeView) {
	if s == nil {
		return
	}
	s.Public.Scope = sc.Clone()
}

// FrontendIngressInput captures a logical-request frontend-ingress checkpoint.
type FrontendIngressInput struct {
	Call         aipapi.Call
	Scope        scope.PrincipalScopeView
	FrontendID   string
	CheckpointID string
	StreamID     string
	TraceID      string // runtime trace; defaults to Call.ID when empty
	Perspective  metering.EconomicPerspective
	Now          time.Time
}

func buildFrontendIngressPublicCheckpoint(
	id string,
	streamID string,
	perspective metering.EconomicPerspective,
	corr metering.Correlation,
	sc scope.PrincipalScopeView,
	frontendID string,
	now time.Time,
) (metering.Checkpoint, error) {
	if id == "" {
		return metering.Checkpoint{}, fmt.Errorf("metering/checkpoint: checkpoint_id required")
	}
	if streamID == "" || streamID == "customer-request:" {
		return metering.Checkpoint{}, fmt.Errorf("metering/checkpoint: stream_id or call.id required")
	}
	if perspective == "" {
		perspective = metering.PerspectiveCustomer
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	pub := metering.Checkpoint{
		CheckpointID: id,
		StreamID:     streamID,
		Boundary:     metering.BoundaryFrontendIngress,
		Lifecycle:    metering.LifecycleLogicalRequest,
		Perspective:  perspective,
		Correlation:  corr,
		Scope:        sc.Clone(),
		FrontendID:   strings.TrimSpace(frontendID),
		Presence:     metering.PresenceUnknown,
		Source:       metering.SourceObserved,
		Authority:    metering.AuthorityEstimated,
		CapturedAt:   now,
	}
	if err := pub.Validate(); err != nil {
		return metering.Checkpoint{}, err
	}
	return pub, nil
}

// CaptureFrontendIngress captures the public customer-view quantities before
// submit mutation. It retains neither the call nor its credentials.
//
// The frontend snapshot has no content-comparison consumer. A legacy call's
// content blobs still need their read validation; a blob-backed ordered call
// also keeps its ordered shape validation. Neither computes a comparison
// fingerprint; blob validation can still require hashing unread content.
func CaptureFrontendIngress(in FrontendIngressInput) (Snapshot, error) {
	id := strings.TrimSpace(in.CheckpointID)
	if id == "" {
		return Snapshot{}, fmt.Errorf("metering/checkpoint: checkpoint_id required")
	}
	streamID := strings.TrimSpace(in.StreamID)
	if streamID == "" {
		streamID = "customer-request:" + strings.TrimSpace(in.Call.ID)
	}
	if streamID == "customer-request:" {
		return Snapshot{}, fmt.Errorf("metering/checkpoint: stream_id or call.id required")
	}
	traceID := strings.TrimSpace(in.TraceID)
	if traceID == "" {
		traceID = strings.TrimSpace(in.Call.ID)
	}
	corr := metering.Correlation{
		RequestID: strings.TrimSpace(in.Call.ID),
		ALegID:    strings.TrimSpace(in.Call.Session.ALegID),
		SessionID: in.Call.Session.CorrelationID(),
		TraceID:   traceID,
	}
	pub, err := buildFrontendIngressPublicCheckpoint(
		id,
		streamID,
		in.Perspective,
		corr,
		in.Scope,
		in.FrontendID,
		in.Now,
	)
	if err != nil {
		return Snapshot{}, err
	}
	// A blob-backed ordered call is the only frontend shape whose ordered
	// grammar and blob reads FreezeBillable used to validate. Pure inline
	// ordered content already passed public Call.Validate and has no read.
	validateOrdered := hasOrderedBillableContent(in.Call) && hasContentBlob(in.Call)
	return captureIngress(pub, in.Call, false, validateOrdered, nil)
}

// RequestHolder retains the single frontend-ingress snapshot for one logical request
// and per-attempt backend-ingress freezes. Methods are safe for concurrent use by
// parallel racing attempts that store distinct AttemptID keys.
type RequestHolder struct {
	mu                    sync.Mutex
	FrontendIngress       *Snapshot
	BackendIngress        map[string]*Snapshot // keyed by AttemptID
	frontendIngressFactID string
	backendIngressFactIDs map[string]string // AttemptID -> bound metering FactID
	nextSeq               int64
}

// IngressSequence is the deterministic stream sequence for the single ingress
// fact on a customer-request or operator-attempt stream (task 3.3 / D6).
const IngressSequence int64 = 1

// FrontendIngressIdentity returns restart-stable FactID, SourceID, and Sequence
// for one logical-request FE ingress (independent of retry count).
func FrontendIngressIdentity(requestID string) (factID, sourceID string, seq int64) {
	id := "fe-ingress:" + strings.TrimSpace(requestID)
	return id, id, IngressSequence
}

// BackendIngressIdentity returns restart-stable FactID, SourceID, and Sequence
// for one operator-attempt BE ingress (independent of retry count).
func BackendIngressIdentity(attemptID string) (factID, sourceID string, seq int64) {
	id := "be-ingress:" + strings.TrimSpace(attemptID)
	return id, id, IngressSequence
}

// NextSequence returns a monotonically increasing fact sequence for this request.
func (h *RequestHolder) NextSequence() int64 {
	if h == nil {
		return 1
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextSeq++
	return h.nextSeq
}

// ReserveSequenceFloor ensures later NextSequence values stay above reserved
// deterministic ingress sequences on this holder.
func (h *RequestHolder) ReserveSequenceFloor(seq int64) {
	if h == nil || seq < 1 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.nextSeq < seq {
		h.nextSeq = seq
	}
}

// CaptureOrReuseFrontendIngress returns the existing FE ingress snapshot when set,
// otherwise captures and stores a new one (requirement 2.8).
func (h *RequestHolder) CaptureOrReuseFrontendIngress(in FrontendIngressInput) (Snapshot, error) {
	if h == nil {
		return CaptureFrontendIngress(in)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.FrontendIngress != nil {
		return *h.FrontendIngress, nil
	}
	snap, err := CaptureFrontendIngress(in)
	if err != nil {
		return Snapshot{}, err
	}
	cp := snap
	h.FrontendIngress = &cp
	return snap, nil
}

// BackendIngressInput captures a backend-attempt freeze immediately before Open.
type BackendIngressInput struct {
	Call         aipapi.Call
	Scope        scope.PrincipalScopeView
	AttemptID    string
	BLegID       string
	ALegID       string
	BackendID    string
	Model        string
	CheckpointID string
	StreamID     string
	TraceID      string // runtime trace; defaults to Call.ID when empty (never FE stream id)
	Perspective  metering.EconomicPerspective
	Now          time.Time
	// SkipContentProof omits the private comparison fingerprint when the caller
	// established that no later phase can expose the call to a mutation-capable
	// callback. Legacy blob validation remains; ordered content keeps its shape
	// and read validation without a comparison fingerprint. A zero BillableFreeze fails closed.
	SkipContentProof bool
	// BillableMemo, when set, supplies exact per-leaf values to the exposed
	// freeze only. It is consulted solely on the SkipContentProof=false path
	// that computes the comparison fingerprint; the skip-proof validation
	// path never touches it.
	BillableMemo *BillableLeafMemo
}

func buildBackendIngressPublicCheckpoint(
	id string,
	streamID string,
	perspective metering.EconomicPerspective,
	corr metering.Correlation,
	sc scope.PrincipalScopeView,
	backendID string,
	model string,
	now time.Time,
) (metering.Checkpoint, error) {
	if id == "" {
		return metering.Checkpoint{}, fmt.Errorf("metering/checkpoint: checkpoint_id required")
	}
	if streamID == "" {
		return metering.Checkpoint{}, fmt.Errorf("metering/checkpoint: stream_id required")
	}
	if perspective == "" {
		perspective = metering.PerspectiveOperator
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	pub := metering.Checkpoint{
		CheckpointID: id,
		StreamID:     streamID,
		Boundary:     metering.BoundaryBackendIngress,
		Lifecycle:    metering.LifecycleBackendAttempt,
		Perspective:  perspective,
		Correlation:  corr,
		Scope:        sc.Clone(),
		BackendID:    strings.TrimSpace(backendID),
		Model:        strings.TrimSpace(model),
		Presence:     metering.PresenceUnknown,
		Source:       metering.SourceObserved,
		Authority:    metering.AuthorityEstimated,
		CapturedAt:   now,
	}
	if err := pub.Validate(); err != nil {
		return metering.Checkpoint{}, err
	}
	return pub, nil
}

// CaptureBackendIngress freezes the final provider-neutral attempt call
// (requirements 2.2, 5.1). Callers can check Billable before Open if the
// working call may still mutate.
func CaptureBackendIngress(in BackendIngressInput) (Snapshot, error) {
	id := strings.TrimSpace(in.CheckpointID)
	if id == "" {
		return Snapshot{}, fmt.Errorf("metering/checkpoint: checkpoint_id required")
	}
	attemptID := strings.TrimSpace(in.AttemptID)
	bLegID := strings.TrimSpace(in.BLegID)
	if attemptID == "" || bLegID == "" {
		return Snapshot{}, fmt.Errorf("metering/checkpoint: attempt_id and b_leg_id required")
	}
	streamID := strings.TrimSpace(in.StreamID)
	if streamID == "" {
		streamID = "operator-attempt:" + attemptID
	}
	perspective := in.Perspective
	if perspective == "" {
		perspective = metering.PerspectiveOperator
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	aLeg := strings.TrimSpace(in.ALegID)
	if aLeg == "" {
		aLeg = strings.TrimSpace(in.Call.Session.ALegID)
	}
	traceID := strings.TrimSpace(in.TraceID)
	if traceID == "" {
		traceID = strings.TrimSpace(in.Call.ID)
	}
	pub, err := buildBackendIngressPublicCheckpoint(
		id,
		streamID,
		perspective,
		metering.Correlation{
			RequestID: strings.TrimSpace(in.Call.ID),
			ALegID:    aLeg,
			BLegID:    bLegID,
			AttemptID: attemptID,
			SessionID: in.Call.Session.CorrelationID(),
			TraceID:   traceID,
		},
		in.Scope,
		in.BackendID,
		in.Model,
		now,
	)
	if err != nil {
		return Snapshot{}, err
	}
	// The backend boundary may receive content changed by request hooks, so an
	// ordered call keeps its shape and read validation. Only a comparison
	// consumer needs the private proof.
	freeze := !in.SkipContentProof
	validateOrdered := in.SkipContentProof && hasOrderedBillableContent(in.Call)
	return captureIngress(pub, in.Call, freeze, validateOrdered, in.BillableMemo)
}

// captureIngress retains public checkpoint identity and quantities. It computes
// the private content proof only when freeze reports a comparison consumer.
// Otherwise it performs the validation FreezeBillable would have performed,
// without a comparison fingerprint or outer framing.
func captureIngress(pub metering.Checkpoint, call aipapi.Call, freeze, validateOrdered bool, memo *BillableLeafMemo) (Snapshot, error) {
	snap := Snapshot{Public: pub}
	snap.ApplyQuantities(QuantitiesFromCall(call))
	if freeze {
		billable, err := FreezeBillableWithMemo(call, memo)
		if err != nil {
			return Snapshot{}, err
		}
		snap.Billable = billable
		return snap, nil
	}
	if err := validateIngressContent(call, validateOrdered); err != nil {
		return Snapshot{}, err
	}
	return snap, nil
}

// StoreBackendIngress captures and retains a backend-ingress snapshot for an attempt.
func (h *RequestHolder) StoreBackendIngress(in BackendIngressInput) (Snapshot, error) {
	snap, err := CaptureBackendIngress(in)
	if err != nil {
		return Snapshot{}, err
	}
	if h == nil {
		return snap, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.BackendIngress == nil {
		h.BackendIngress = make(map[string]*Snapshot)
	}
	cp := snap
	h.BackendIngress[strings.TrimSpace(in.AttemptID)] = &cp
	return snap, nil
}

// BackendIngressFor returns the frozen snapshot for an attempt, if any.
func (h *RequestHolder) BackendIngressFor(attemptID string) *Snapshot {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.BackendIngress == nil {
		return nil
	}
	return h.BackendIngress[strings.TrimSpace(attemptID)]
}

// MergeFrontendIngressQuantities merges deferred counts into the FE snapshot
// without changing CheckpointID or the billable fingerprint.
func (h *RequestHolder) MergeFrontendIngressQuantities(additions []metering.Quantity) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.FrontendIngress == nil {
		return
	}
	h.FrontendIngress.MergeQuantities(additions)
}

// MergeBackendIngressQuantities merges deferred counts into a stored BE snapshot.
func (h *RequestHolder) MergeBackendIngressQuantities(attemptID string, additions []metering.Quantity) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.BackendIngress == nil {
		return false
	}
	snap := h.BackendIngress[strings.TrimSpace(attemptID)]
	if snap == nil {
		return false
	}
	snap.MergeQuantities(additions)
	return true
}

// BindFrontendIngressFactID records the journal FactID for the FE ingress fact.
func (h *RequestHolder) BindFrontendIngressFactID(factID string) {
	if h == nil {
		return
	}
	factID = strings.TrimSpace(factID)
	if factID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.frontendIngressFactID = factID
}

// FrontendIngressFactID returns the bound FE ingress journal FactID, if any.
func (h *RequestHolder) FrontendIngressFactID() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.frontendIngressFactID
}

// BindBackendIngressFactID records the journal FactID for a frozen attempt.
func (h *RequestHolder) BindBackendIngressFactID(attemptID, factID string) {
	if h == nil {
		return
	}
	attemptID = strings.TrimSpace(attemptID)
	factID = strings.TrimSpace(factID)
	if attemptID == "" || factID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.backendIngressFactIDs == nil {
		h.backendIngressFactIDs = make(map[string]string)
	}
	h.backendIngressFactIDs[attemptID] = factID
}

// BackendIngressFactID returns the bound journal FactID for an attempt, if any.
func (h *RequestHolder) BackendIngressFactID(attemptID string) string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.backendIngressFactIDs == nil {
		return ""
	}
	return h.backendIngressFactIDs[strings.TrimSpace(attemptID)]
}
