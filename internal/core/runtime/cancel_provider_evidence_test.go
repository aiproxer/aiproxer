package runtime

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

// cancelUsageStream is a provider stream that already delivered the events in
// hand and then keeps the generation open until the terminal closes it. It
// models the served cancel: the provider reported usage on the wire before the
// client went away, so the runtime must still bill that usage.
type cancelUsageStream struct {
	mu      sync.Mutex
	pending []aipapi.Event
	// usageDelay postpones delivery of the first usage event after it is
	// requested, modelling a frame that is on the wire but whose read lands
	// late under load. The content event is served immediately.
	usageDelay time.Duration
	closed     chan struct{}
	closeOne   sync.Once
}

func newCancelUsageStream(events ...aipapi.Event) *cancelUsageStream {
	return &cancelUsageStream{pending: events, closed: make(chan struct{})}
}

func (s *cancelUsageStream) Recv(ctx context.Context) (aipapi.Event, error) {
	s.mu.Lock()
	if len(s.pending) != 0 {
		event := s.pending[0]
		s.pending = s.pending[1:]
		wait := time.Duration(0)
		if event.Kind == aipapi.EventUsageDelta {
			wait = s.usageDelay
			s.usageDelay = 0
		}
		s.mu.Unlock()
		if wait > 0 {
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				return aipapi.Event{}, ctx.Err()
			}
		}
		return event, nil
	}
	s.mu.Unlock()
	select {
	case <-s.closed:
		return aipapi.Event{}, io.EOF
	case <-ctx.Done():
		return aipapi.Event{}, ctx.Err()
	}
}

func (s *cancelUsageStream) Close() error {
	s.closeOne.Do(func() { close(s.closed) })
	return nil
}

func (s *cancelUsageStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	_ = s.Close()
	return aipapi.CancelResult{Mode: aipapi.CancelModeTransport}
}

// cancelProviderUsageEvent is the provider-reported usage of one served attempt.
func cancelProviderUsageEvent() aipapi.Event {
	return aipapi.Event{
		Kind:          aipapi.EventUsageDelta,
		InputTokens:   1_000_000,
		OutputTokens:  1_000_000,
		TotalTokens:   2_000_000,
		CostNanoUnits: 125,
		CostPresent:   true,
		Currency:      "USD",
		UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true, TotalTokens: true},
		Accounting: aipapi.UsageAccountingMetadata{
			Plane:     aipapi.UsagePlaneProviderBillable,
			Source:    aipapi.UsageSourceProviderReported,
			Authority: aipapi.UsageAuthorityAuthoritative,
			DedupeKey: "test.cancel.usage:stream",
		},
	}
}

// TestClosedResponseBillsServedProviderUsage is the owner regression for the
// served client close: the provider already reported 1M/1M tokens and 125 nano on the
// wire, the client closed the response, and the canceled leg must carry that
// evidence so the served turn is rated instead of silently charged zero.
func TestClosedResponseBillsServedProviderUsage(t *testing.T) {
	t.Parallel()
	callID, err := usageevidence.NewBillingCallID()
	if err != nil {
		t.Fatal(err)
	}
	harness := r5cNewTerminalHarness(t, callID)
	attempt := harness.attempt()
	attempt.storeInner(newCancelUsageStream(
		aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "ok"},
		cancelProviderUsageEvent(),
	))

	result := testTerminalizeAttempt(context.Background(), harness.stream, sdkterminal.CommandClose, nil)
	if result.Err != nil {
		t.Fatalf("close terminalize: %v", result.Err)
	}
	if len(harness.legs) != 1 {
		t.Fatalf("terminal legs = %d, want exactly one canceled leg", len(harness.legs))
	}
	leg := harness.legs[0]
	if leg.Outcome != usageevidence.LegOutcomeCanceled {
		t.Fatalf("leg outcome = %q, want canceled", leg.Outcome)
	}
	if !leg.Evidence.InputTokens.Present || leg.Evidence.InputTokens.Value != 1_000_000 {
		t.Fatalf("canceled leg input = %+v, want present 1M provider tokens", leg.Evidence.InputTokens)
	}
	if !leg.Evidence.OutputTokens.Present || leg.Evidence.OutputTokens.Value != 1_000_000 {
		t.Fatalf("canceled leg output = %+v, want present 1M provider tokens", leg.Evidence.OutputTokens)
	}
	if !leg.Evidence.Cost.Present || leg.Evidence.Cost.NanoUnits != 125 {
		t.Fatalf("canceled leg provider cost = %+v, want present 125 nano", leg.Evidence.Cost)
	}
}

// TestClosedResponseWithoutProviderUsageInventsNothing is the negative owner
// regression: a provider that reported nothing before the close yields no
// evidence, the bounded read returns without holding the close, and the
// leg stays a truthful zero-evidence canceled attempt (BF104 pending evidence,
// never invented usage).
func TestClosedResponseWithoutProviderUsageInventsNothing(t *testing.T) {
	t.Parallel()
	callID, err := usageevidence.NewBillingCallID()
	if err != nil {
		t.Fatal(err)
	}
	harness := r5cNewTerminalHarness(t, callID)
	attempt := harness.attempt()
	stream := newCancelUsageStream(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "ok"})
	attempt.storeInner(stream)

	started := time.Now()
	result := testTerminalizeAttempt(context.Background(), harness.stream, sdkterminal.CommandClose, nil)
	elapsed := time.Since(started)
	if result.Err != nil {
		t.Fatalf("close terminalize: %v", result.Err)
	}
	if elapsed > 5*cancelProviderEvidenceBudget {
		t.Fatalf("close terminalize took %s, want the bounded provider read to finish within %s", elapsed, 5*cancelProviderEvidenceBudget)
	}
	if !stream.closedDone() {
		t.Fatal("the provider stream stayed open after the close terminal")
	}
	if len(harness.legs) != 1 {
		t.Fatalf("terminal legs = %d, want exactly one canceled leg", len(harness.legs))
	}
	leg := harness.legs[0]
	if leg.Evidence.InputTokens.Present || leg.Evidence.OutputTokens.Present || leg.Evidence.Cost.Present {
		t.Fatalf("canceled leg invented provider economics: %+v", leg.Evidence)
	}
	for _, observation := range leg.Observations {
		if observation.Origin != metering.OriginLocal {
			t.Fatalf("canceled leg carries provider-origin observation: %+v", observation)
		}
	}
}

func (s *cancelUsageStream) closedDone() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

// lateUsageDeliveryDelay is deliberately longer than the 200 ms bound the
// client-close drain was first written with and far inside the current bound,
// so the test fails if the read is ever tightened back below a realistic
// scheduling delay.
const lateUsageDeliveryDelay = 300 * time.Millisecond

// newLateUsageStream delivers the events in hand, but only hands the usage
// frame over after delay: the provider already wrote it, while the runtime's
// read lands late, as observed under CPU saturation.
func newLateUsageStream(delay time.Duration, events ...aipapi.Event) *cancelUsageStream {
	stream := newCancelUsageStream(events...)
	stream.usageDelay = delay
	return stream
}

// TestClosedResponseBillsProviderUsageDeliveredAfterTheFormerBound is the
// load regression: the usage frame was observed arriving after the former
// 200 ms read bound when the whole package ran under CPU saturation, which left
// a served cancel pending instead of settled at the provider's exact usage. The
// frame is already on the wire here; only its delivery to the runtime is late.
func TestClosedResponseBillsProviderUsageDeliveredAfterTheFormerBound(t *testing.T) {
	t.Parallel()
	callID, err := usageevidence.NewBillingCallID()
	if err != nil {
		t.Fatal(err)
	}
	harness := r5cNewTerminalHarness(t, callID)
	attempt := harness.attempt()
	attempt.storeInner(newLateUsageStream(lateUsageDeliveryDelay,
		aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "ok"},
		cancelProviderUsageEvent(),
	))

	result := testTerminalizeAttempt(context.Background(), harness.stream, sdkterminal.CommandClose, nil)
	if result.Err != nil {
		t.Fatalf("close terminalize: %v", result.Err)
	}
	if len(harness.legs) != 1 {
		t.Fatalf("terminal legs = %d, want exactly one canceled leg", len(harness.legs))
	}
	leg := harness.legs[0]
	if leg.Outcome != usageevidence.LegOutcomeCanceled {
		t.Fatalf("leg outcome = %q, want canceled", leg.Outcome)
	}
	if !leg.Evidence.InputTokens.Present || leg.Evidence.InputTokens.Value != 1_000_000 {
		t.Fatalf("canceled leg input = %+v, want present 1M provider tokens", leg.Evidence.InputTokens)
	}
	if !leg.Evidence.OutputTokens.Present || leg.Evidence.OutputTokens.Value != 1_000_000 {
		t.Fatalf("canceled leg output = %+v, want present 1M provider tokens", leg.Evidence.OutputTokens)
	}
	if !leg.Evidence.Cost.Present || leg.Evidence.Cost.NanoUnits != 125 {
		t.Fatalf("canceled leg provider cost = %+v, want present 125 nano", leg.Evidence.Cost)
	}
}

type gatedEOFStream struct {
	aipapi.ManagedEventStream
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *gatedEOFStream) Recv(ctx context.Context) (aipapi.Event, error) {
	s.once.Do(func() { close(s.entered) })
	select {
	case <-s.release:
		return aipapi.Event{}, io.EOF
	case <-ctx.Done():
		return aipapi.Event{}, ctx.Err()
	}
}

// TestAttemptEndedReplacementDoesNotEndReplacementStream pins stream-scoped
// terminal ownership: an EOF observed on the stream a receive started on must
// not end the stream storeInner installed while that receive was in flight.
// The mutant is a session-wide ended flag: the old stream's EOF store would
// make the next receive on the replacement stream return io.EOF unread.
func TestAttemptEndedStreamReplacementDoesNotEndReplacementStream(t *testing.T) {
	t.Parallel()
	old := &gatedEOFStream{
		ManagedEventStream: aipapi.NewFixedEventStream(nil),
		entered:            make(chan struct{}),
		release:            make(chan struct{}),
	}
	sess := newAttemptSession(attemptSessionInput{})
	sess.storeInner(old)
	recvErr := make(chan error, 1)
	go func() {
		_, err := sess.receive(context.Background(), false)
		recvErr <- err
	}()
	<-old.entered
	replacement := &eofCountingStream{ManagedEventStream: aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "ok"}})}
	sess.storeInner(replacement)
	close(old.release)
	if err := <-recvErr; !errors.Is(err, io.EOF) {
		t.Fatalf("in-flight receive err = %v, want io.EOF from the old stream", err)
	}
	ev, err := sess.receive(context.Background(), false)
	if err != nil || ev.Kind != aipapi.EventTextDelta {
		t.Fatalf("replacement receive = %+v, %v; want its event, not the old stream's EOF", ev, err)
	}
	if got := replacement.recvs.Load(); got != 1 {
		t.Fatalf("replacement receives = %d, want 1", got)
	}
}

type eofCountingStream struct {
	aipapi.ManagedEventStream
	recvs atomic.Int64
}

func (s *eofCountingStream) Recv(ctx context.Context) (aipapi.Event, error) {
	s.recvs.Add(1)
	return s.ManagedEventStream.Recv(ctx)
}

// TestAttemptEndedStreamIsNeverReadAgain pins the single-consumer owner rule
// for an ended backend: once the inner stream returns io.EOF, neither the
// receive loop nor the provider-evidence drain issues another Recv on it.
func TestAttemptEndedStreamIsNeverReadAgain(t *testing.T) {
	t.Parallel()
	newCounted := func() *eofCountingStream {
		return &eofCountingStream{ManagedEventStream: aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "ok"}})}
	}

	inner := newCounted()
	sess := newAttemptSession(attemptSessionInput{})
	sess.storeInner(inner)
	if _, err := sess.receive(context.Background(), false); err != nil {
		t.Fatalf("first receive: %v", err)
	}
	if _, err := sess.receive(context.Background(), false); !errors.Is(err, io.EOF) {
		t.Fatalf("second receive err = %v, want io.EOF", err)
	}
	if _, err := sess.receive(context.Background(), false); !errors.Is(err, io.EOF) {
		t.Fatalf("third receive err = %v, want io.EOF", err)
	}
	if err := sess.drainClosedTurnProviderUsage(context.Background(), sdkterminal.CommandClose, sess.innerSnapshot()); err != nil {
		t.Fatalf("evidence drain after EOF: %v", err)
	}
	if got := inner.recvs.Load(); got != 2 {
		t.Fatalf("inner receives = %d, want 2 (one event + the EOF read)", got)
	}

	drained := newCounted()
	drainSess := newAttemptSession(attemptSessionInput{})
	drainSess.storeInner(drained)
	drainedSlot := drainSess.innerSnapshot()
	if err := drainSess.drainClosedTurnProviderUsage(context.Background(), sdkterminal.CommandClose, drainedSlot); err != nil {
		t.Fatalf("evidence drain: %v", err)
	}
	if err := drainSess.drainClosedTurnProviderUsage(context.Background(), sdkterminal.CommandClose, drainedSlot); err != nil {
		t.Fatalf("second evidence drain after EOF: %v", err)
	}
	if _, err := drainSess.receive(context.Background(), false); !errors.Is(err, io.EOF) {
		t.Fatalf("receive after drain EOF err = %v, want io.EOF", err)
	}
	if got := drained.recvs.Load(); got != 2 {
		t.Fatalf("drained inner receives = %d, want 2 (one event + the EOF read)", got)
	}
}

// noncomparableStream is a legal ManagedEventStream whose dynamic type is
// noncomparable (it carries a slice); comparing two such interface values
// with == panics. Value receivers keep the installed stream the plain
// value, and DrainUsageEvidence marks the optional capability a slot must
// not hide behind a wrapper.
type noncomparableStream struct {
	events []aipapi.Event
	pos    *int
	recvs  *atomic.Int64
}

func (s noncomparableStream) Recv(ctx context.Context) (aipapi.Event, error) {
	s.recvs.Add(1)
	if *s.pos >= len(s.events) {
		return aipapi.Event{}, io.EOF
	}
	ev := s.events[*s.pos]
	*s.pos++
	return ev, nil
}

func (s noncomparableStream) Close() error { return nil }

func (s noncomparableStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{Mode: aipapi.CancelModeProvider}
}

func (s noncomparableStream) DrainUsageEvidence() []aipapi.Event { return nil }

// TestAttemptEndedNoncomparableStreamStaysEndedThroughDetach pins the two
// slot-ownership rules the interface-equality implementation violated:
// marking EOF for a noncomparable stream must not panic, and the EOF fact
// must survive takeInnerSlot so detached cleanup (drain of the handed-off
// slot) never reads the ended stream again, while a replacement installed
// afterwards reads normally. Mutants: == on the stream (panic) and
// clearing ended at detach (extra Recv in the cleanup drain).
func TestAttemptEndedNoncomparableStreamStaysEndedThroughDetach(t *testing.T) {
	t.Parallel()
	recvs := &atomic.Int64{}
	pos := 0
	stream := noncomparableStream{
		events: []aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "ok"}},
		pos:    &pos,
		recvs:  recvs,
	}
	sess := newAttemptSession(attemptSessionInput{})
	sess.storeInner(stream)
	if _, ok := sess.loadInner().(aipapi.UsageEvidenceSource); !ok {
		t.Fatal("loadInner hid the stream's UsageEvidenceSource capability")
	}
	if _, err := sess.receive(context.Background(), false); err != nil {
		t.Fatalf("first receive: %v", err)
	}
	if _, err := sess.receive(context.Background(), false); !errors.Is(err, io.EOF) {
		t.Fatalf("second receive err = %v, want io.EOF", err)
	}
	if got := recvs.Load(); got != 2 {
		t.Fatalf("receives = %d, want 2 (one event + the EOF read)", got)
	}

	detached, slot := sess.takeInnerSlot()
	if detached == nil || slot == nil {
		t.Fatalf("takeInnerSlot = %v, %v; want detached stream and its slot", detached != nil, slot != nil)
	}
	if _, ok := detached.(aipapi.UsageEvidenceSource); !ok {
		t.Fatal("detached stream lost its UsageEvidenceSource capability")
	}
	if err := sess.drainClosedTurnProviderUsage(context.Background(), sdkterminal.CommandClose, slot); err != nil {
		t.Fatalf("detached cleanup drain: %v", err)
	}
	if got := recvs.Load(); got != 2 {
		t.Fatalf("receives after detached cleanup = %d, want 2 (ended stream never read again)", got)
	}

	replacement := &eofCountingStream{ManagedEventStream: aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "fresh"}})}
	sess.storeInner(replacement)
	ev, err := sess.receive(context.Background(), false)
	if err != nil || ev.Delta != "fresh" {
		t.Fatalf("replacement receive = %+v, %v; want its event", ev, err)
	}
	if got := replacement.recvs.Load(); got != 1 {
		t.Fatalf("replacement receives = %d, want 1", got)
	}
}
