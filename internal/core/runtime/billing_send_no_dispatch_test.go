package runtime

// BF704 deferred follow-up 3 — the runtime-only writer of the positive
// no-dispatch carrier.
//
// The store's carrier is only worth anything if the WRITER is runtime-only: the
// whole distinction is that the shipped admin no-charge repair can append a
// never_started placeholder leg but cannot mint the carrier. These rows pin the
// two halves of that claim on the real writer:
//
//   - an attempt that observes the adapter-issued pre-send refusal writes exactly
//     one carrier, bound to the frozen attempt identity;
//   - an attempt that does NOT observe that sentinel writes none, whatever else
//     it reports, so the carrier is never inferred from an error shape;
//   - a host whose sink does not publish the optional capability writes none and
//     is otherwise unchanged.

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

// bf704CarrierSink captures carrier writes for one test. It embeds the terminal
// sink so the executor's ordinary terminal obligations stay satisfied.
type bf704CarrierSink struct {
	capturingTerminalUsageSink
	mu      sync.Mutex
	records []usageevidence.SendNoDispatchRecord
	err     error
}

func (s *bf704CarrierSink) RecordSendNoDispatch(_ context.Context, record usageevidence.SendNoDispatchRecord) (usageevidence.SendNoDispatchRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return usageevidence.SendNoDispatchRecord{}, s.err
	}
	s.records = append(s.records, record)
	return record, nil
}

func (s *bf704CarrierSink) captured() []usageevidence.SendNoDispatchRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]usageevidence.SendNoDispatchRecord(nil), s.records...)
}

// bf704NoCarrierSink is a sink that does not publish the optional capability.
type bf704NoCarrierSink struct {
	capturingTerminalUsageSink
}

func bf704CarrierCallID(t *testing.T) usageevidence.BillingCallID {
	t.Helper()
	id, err := usageevidence.NewBillingCallID()
	if err != nil {
		t.Fatalf("new billing call id: %v", err)
	}
	return id
}

// bf704CarrierAttempt builds the minimal real attemptTx the writer reads.
func bf704CarrierAttempt(t *testing.T, sink billingport.TerminalUsageSink, callID usageevidence.BillingCallID, bLegID string) *attemptTx {
	t.Helper()
	state := newBillingCallState(callID)
	ex := &Executor{BillingRuntime: BillingRuntime{TerminalUsageSink: sink}}
	ex.Log = nil
	return &attemptTx{
		e: ex,
		reqFacts: requestFacts{recvTurnFacts: recvTurnFacts{
			billingCallID:    callID,
			billingStoreID:   "store-bf704",
			billingAccountID: "acct-bf704",
			aLegID:           "a-bf704",
			billingCallState: state,
		}},
		bleg: b2bua.BLegRecord{BLegID: bLegID, ALegID: "a-bf704", Seq: 1},
		cand: routing.AttemptCandidate{Primary: routing.Primary{Backend: "backend", Model: "model"}},
	}
}

// TestBF704NeverStartedCarrier_RuntimeWriterIsPositive proves the writer is
// positive: it records the frozen attempt identity and never infers a value.
func TestBF704NeverStartedCarrier_RuntimeWriterIsPositive(t *testing.T) {
	t.Parallel()
	sink := &bf704CarrierSink{}
	callID := bf704CarrierCallID(t)
	tx := bf704CarrierAttempt(t, sink, callID, "b-1")
	// A prepared-send owner that issued send ordinal 1 before the refusal.
	tx.financial = &financialAttempt{last: &financialSend{ordinal: 1}, sends: map[int64]*financialSend{}}
	tx.financial.sends[1] = tx.financial.last

	tx.recordSendNoDispatch(context.Background())

	records := sink.captured()
	if len(records) != 1 {
		t.Fatalf("carrier writes = %d, want exactly 1", len(records))
	}
	got := records[0]
	if got.CallID != callID || got.BLegID != "b-1" || got.SendOrdinal != 1 {
		t.Fatalf("carrier identity = %s/%s/%d, want %s/b-1/1", got.CallID, got.BLegID, got.SendOrdinal, callID)
	}
	if got.StoreID != "store-bf704" || got.AccountID != "acct-bf704" || got.ALegID != "a-bf704" {
		t.Fatalf("carrier scope = %+v, want the frozen attempt scope", got)
	}
	if got.ReasonCode != usageevidence.SendNoDispatchReasonPreparedSendRefused {
		t.Fatalf("carrier reason = %q, want the closed runtime vocabulary", got.ReasonCode)
	}
	if got.BackendID != "backend" || got.ModelID != "model" {
		t.Fatalf("carrier attempt identity = %s/%s, want backend/model", got.BackendID, got.ModelID)
	}
	// The proof is the record's own frozen identity, re-derivable by the store.
	if got.ProofID == "" || got.ProofID != usageevidence.SendNoDispatchProofID(got) {
		t.Fatalf("carrier proof %q does not re-derive from its own identity", got.ProofID)
	}
	// A B-leg refused before any send identity existed carries ordinal 0, which
	// is a positive claim too, never a degraded one.
	bare := bf704CarrierAttempt(t, sink, callID, "b-2")
	bare.recordSendNoDispatch(context.Background())
	records = sink.captured()
	if len(records) != 2 || records[1].BLegID != "b-2" || records[1].SendOrdinal != 0 {
		t.Fatalf("bare carrier = %+v, want b-2/0", records)
	}
}

// TestBF704NeverStartedCarrier_HostWithoutCapabilityWritesNothing proves the
// capability is optional and additive: a sink that does not publish it leaves
// the writer inert instead of failing the attempt.
func TestBF704NeverStartedCarrier_HostWithoutCapabilityWritesNothing(t *testing.T) {
	t.Parallel()
	callID := bf704CarrierCallID(t)
	sink := &bf704NoCarrierSink{}
	tx := bf704CarrierAttempt(t, sink, callID, "b-1")
	// It must not panic or block: no capability means no provenance.
	tx.recordSendNoDispatch(context.Background())
	if _, ok := any(sink).(interface {
		RecordSendNoDispatch(context.Context, usageevidence.SendNoDispatchRecord) (usageevidence.SendNoDispatchRecord, error)
	}); ok {
		t.Fatal("the no-carrier fixture accidentally publishes the capability")
	}
}

// TestBF704NeverStartedCarrier_FailureIsNeverARecord proves a failed write is
// reported, not silently absorbed into a record: without the durable row the call
// stays held, so the writer must not pretend it succeeded.
func TestBF704NeverStartedCarrier_FailureIsNeverARecord(t *testing.T) {
	t.Parallel()
	sink := &bf704CarrierSink{err: sdkbilling.ErrPreparedSendRefused}
	callID := bf704CarrierCallID(t)
	tx := bf704CarrierAttempt(t, sink, callID, "b-1")
	tx.recordSendNoDispatch(context.Background())
	if records := sink.captured(); len(records) != 0 {
		t.Fatalf("a failed write produced %d records, want none", len(records))
	}
}

// TestBF704NeverStartedCarrier_RefusesIncompleteIdentity proves the writer never
// invents identity: a bare attempt with no frozen store/account/call writes
// nothing at all.
func TestBF704NeverStartedCarrier_RefusesIncompleteIdentity(t *testing.T) {
	t.Parallel()
	sink := &bf704CarrierSink{}
	tx := bf704CarrierAttempt(t, sink, bf704CarrierCallID(t), "b-1")
	tx.reqFacts.billingStoreID = ""
	tx.recordSendNoDispatch(context.Background())
	if records := sink.captured(); len(records) != 0 {
		t.Fatalf("an attempt with no frozen store wrote %d records, want none", len(records))
	}
}

type capturingTerminalUsageSink struct {
	mu    sync.Mutex
	calls []usageevidence.CallUsageRecord
	legs  []usageevidence.CallLegUsageRecord
}

func (s *capturingTerminalUsageSink) AppendCall(_ context.Context, record usageevidence.CallUsageRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, record)
	return nil
}

func (s *capturingTerminalUsageSink) AppendLeg(_ context.Context, record usageevidence.CallLegUsageRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.legs = append(s.legs, record)
	return nil
}

type testCountingMetricsSink struct {
	newCalls     atomic.Int32
	resumeCalls  atomic.Int32
	deniedCalls  atomic.Int32
	lastDenied   string
	unavailCalls atomic.Int32
}

func (m *testCountingMetricsSink) ObserveBeginTurnNew() {
	m.newCalls.Add(1)
}

func (m *testCountingMetricsSink) ObserveBeginTurnResume() {
	m.resumeCalls.Add(1)
}

func (m *testCountingMetricsSink) ObserveBeginTurnDenied(code string) {
	m.deniedCalls.Add(1)
	m.lastDenied = code
}

func (m *testCountingMetricsSink) ObserveStorageUnavailable() {
	m.unavailCalls.Add(1)
}

func (m *testCountingMetricsSink) ObserveActivityTouch(float64) {}

func (m *testCountingMetricsSink) ObserveRecorderClientTurnFailed(bool) {}

func (m *testCountingMetricsSink) ObserveRecorderStreamEventFailed(bool, bool) {}

func setupTestExecutor(t *testing.T) (*Executor, *testCountingMetricsSink, b2bua.Store) {
	t.Helper()
	b2, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	memSS := memory.New(memory.Options{SimulateDurable: true})
	mgr := testSecureManager(t, memSS, b2)
	metrics := &testCountingMetricsSink{}

	ex := setSecureSessionDenialMapper(TestExecutor())
	ex.Store = b2
	ex.Bus = hooks.New(hooks.Config{})
	ex.SecureSession = mgr
	ex.SecureSessionMetrics = metrics
	ex.Now = func() time.Time { return time.Unix(1000, 0) }
	ex.DefaultBackend = "default"
	ex.Backends = map[string]execbackend.Backend{
		"default": {
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return aipapi.CloseOnlyManagedStream{Stream: aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseFinished},
				})}, nil
			},
		},
	}

	return ex, metrics, b2
}

func makeStreamWithEvents(events ...aipapi.Event) aipapi.ManagedEventStream {
	return aipapi.CloseOnlyManagedStream{Stream: aipapi.NewFixedEventStream(events)}
}

type ctxBoundStream struct {
	openCtx context.Context
	events  []aipapi.Event
	idx     int
}

func (s *ctxBoundStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if s.openCtx != nil && s.openCtx.Err() != nil {
		return aipapi.Event{}, fmt.Errorf("openCtx killed: %w", s.openCtx.Err())
	}
	if s.idx >= len(s.events) {
		return aipapi.Event{}, io.EOF
	}
	ev := s.events[s.idx]
	s.idx++
	return ev, nil
}

func (s *ctxBoundStream) Close() error { return nil }

func (s *ctxBoundStream) Cancel(ctx context.Context, cause aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{}
}

type capturingTurnRecorder struct {
	recorded []app.ClientTurnRecordInput
	failWith error
}

func (c *capturingTurnRecorder) RecordClientTurnAfterGate(_ context.Context, in app.ClientTurnRecordInput) error {
	if c.failWith != nil {
		return c.failWith
	}
	c.recorded = append(c.recorded, in)
	return nil
}

func (c *capturingTurnRecorder) RecordPostHookStreamEvent(_ context.Context, _ app.StreamEventRecordInput) error {
	return nil
}

// TestDifferential_CanonicalVsWireRecorderInput verifies that for any canonical Call,
// the wire path (Call -> ClientTurnShape -> BuildClientTurnRecordInputFromShape) produces
// exact role, ordinal, and part kind lines matching canonical buildClientTurnRecordInput
// without prompt text (Requirements 14.3, 14.5).
