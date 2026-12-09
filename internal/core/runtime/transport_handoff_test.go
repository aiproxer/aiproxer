package runtime

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

func TestAttemptTransportPreHandoffCancelIsImmediate(t *testing.T) {
	t.Parallel()
	parent, cancel := context.WithCancel(context.Background())
	transport := newAttemptTransport(parent)
	cancel()

	select {
	case <-transport.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("pre-handoff cancellation did not reach the transport")
	}
	if err := transport.Context().Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("transport error = %v, want context.Canceled", err)
	}
	if transport.Handoff(context.Background()) {
		t.Fatal("handoff succeeded after the caller/permit cancellation won")
	}
	transport.release()
}

func TestAttemptTransportHandoffBoundsCallerCancellation(t *testing.T) {
	t.Parallel()
	parent, cancel := context.WithCancel(context.Background())
	transport := newAttemptTransport(parent)
	if !transport.Handoff(parent) {
		t.Fatal("handoff failed on a live parent")
	}
	cancel()

	select {
	case <-transport.Context().Done():
		t.Fatal("handoff transport was canceled immediately; it must keep the bounded evidence window")
	case <-time.After(50 * time.Millisecond):
	}
	select {
	case <-transport.Context().Done():
	case <-time.After(cancelProviderEvidenceBudget + time.Second):
		t.Fatal("handoff transport was not canceled at the evidence cap")
	}
	transport.release()
}

func TestAttemptTransportHandoffDeadlineCancelsImmediately(t *testing.T) {
	t.Parallel()
	parent, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	transport := newAttemptTransport(parent)
	if !transport.Handoff(parent) {
		t.Fatal("handoff failed on a live deadline context")
	}
	select {
	case <-transport.Context().Done():
	case <-time.After(500 * time.Millisecond):
		t.Fatal("request deadline was widened by the evidence lease")
	}
	if err := transport.Context().Err(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("transport error = %v, want context.DeadlineExceeded", err)
	}
	transport.release()
}

func TestAttemptTransportReleaseCancelsImmediately(t *testing.T) {
	t.Parallel()
	transport := newAttemptTransport(context.Background())
	if !transport.Handoff(context.Background()) {
		t.Fatal("handoff failed")
	}
	transport.release()

	select {
	case <-transport.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("release did not cancel the handoff transport")
	}
	if transport.Handoff(context.Background()) {
		t.Fatal("handoff succeeded after release")
	}
}

func TestAttemptTransportExplicitCancelBypassesHandoff(t *testing.T) {
	t.Parallel()
	transport := newAttemptTransport(context.Background())
	if !transport.Handoff(context.Background()) {
		t.Fatal("handoff failed")
	}
	freeze := errors.New("account frozen")
	transport.Cancel(freeze)

	select {
	case <-transport.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("explicit transport cancel did not stop the stream")
	}
	if err := transport.Context().Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("transport error = %v, want context.Canceled", err)
	}
	if cause := context.Cause(transport.Context()); !errors.Is(cause, freeze) {
		t.Fatalf("transport cause = %v, want the explicit cancel cause", cause)
	}
	transport.release()
}

// TestTTFTCancellationSurvivesHandoff is the handoff regression for the TTFT
// bound: a provider that stalls after the first frame but before the first
// client-visible output must still be stopped by the TTFT scope. The detach
// that keeps the caller-cancellation evidence window must not sever it.
func TestTTFTCancellationSurvivesHandoff(t *testing.T) {
	t.Parallel()
	base := t.Context()

	budget := &ttftBudget{start: time.Now(), global: 60 * time.Millisecond}
	ttftCtx, cancelTTFT, deadline := budget.scopedContext(base, time.Now(), "cand", nil)
	if deadline.scope == ttftTimeoutNone {
		t.Fatal("test setup: no TTFT scope")
	}
	defer cancelTTFT()

	openBase := budget.transportContext(base, ttftCtx, cancelTTFT)
	pre := newAttemptTransport(openBase)
	defer pre.release()
	post := newAttemptTransport(openBase)
	post.followTTFT(ttftCtx, budget)
	if !post.Handoff(base) {
		t.Fatal("handoff failed on a live caller")
	}
	defer post.release()

	select {
	case <-pre.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("control: pre-handoff transport did not observe the TTFT scope cancellation")
	}
	select {
	case <-post.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("handed-off transport never observed the TTFT scope cancellation")
	}
	if err := base.Err(); err != nil {
		t.Fatalf("caller context ended: %v; the TTFT bound must be the cause", err)
	}
}

// TestTTFTCancellationStopsAtCommit is the other half of the handoff contract:
// once the first client-visible output commits, the budget disarms the link and
// the handed-off transport must outlive the TTFT deadline.
func TestTTFTCancellationStopsAtCommit(t *testing.T) {
	t.Parallel()
	base := t.Context()

	budget := &ttftBudget{start: time.Now(), global: 40 * time.Millisecond}
	ttftCtx, cancelTTFT, deadline := budget.scopedContext(base, time.Now(), "cand", nil)
	if deadline.scope == ttftTimeoutNone {
		t.Fatal("test setup: no TTFT scope")
	}

	openBase := budget.transportContext(base, ttftCtx, cancelTTFT)
	transport := newAttemptTransport(openBase)
	transport.followTTFT(ttftCtx, budget)
	if !transport.Handoff(base) {
		t.Fatal("handoff failed on a live caller")
	}
	defer transport.release()

	budget.markCommitted()
	select {
	case <-transport.Context().Done():
		t.Fatalf("committed handed-off transport ended at the TTFT deadline: %v", transport.Context().Err())
	case <-time.After(150 * time.Millisecond):
	}
	if err := base.Err(); err != nil {
		t.Fatalf("caller context ended: %v", err)
	}
}

// transportLinkRaceParent parks the first armed Value call. The owned parent
// watcher consults the parent while deciding how to observe it, which widens
// the window where a cancellation can race transport construction.
type transportLinkRaceParent struct {
	context.Context
	inValue chan struct{}
	release chan struct{}
	count   atomic.Int32
	armed   atomic.Bool
}

func newTransportLinkRaceParent() (*transportLinkRaceParent, context.CancelCauseFunc) {
	base, cancel := context.WithCancelCause(context.Background())
	return &transportLinkRaceParent{Context: base, inValue: make(chan struct{}), release: make(chan struct{})}, cancel
}

func (p *transportLinkRaceParent) Value(any) any {
	if !p.armed.Load() {
		return nil
	}
	if p.count.Add(1) == 1 {
		close(p.inValue)
		<-p.release
	}
	return nil
}

// TestAttemptTransportLinkRaceDoesNotDeadlock converts the round-2 review
// probe. The removed link-side AfterFunc could run the stdlib child cancel
// inline while context.propagateCancel held the child mutex, deadlocking a
// cancellation that raced transport construction. The transport now derives no
// watcher from the link and owns the parent watcher after construction, so the
// same race must complete and still deliver the cancellation.
func TestAttemptTransportLinkRaceDoesNotDeadlock(t *testing.T) {
	t.Parallel()
	parent, cancelParent := newTransportLinkRaceParent()
	defer cancelParent(nil)
	parent.armed.Store(true)
	constructed := make(chan *attemptTransport, 1)
	go func() { constructed <- newAttemptTransport(parent) }()

	select {
	case <-parent.inValue:
	case <-time.After(2 * time.Second):
		t.Fatal("the parent watcher never consulted the parent")
	}
	cancelParent(errors.New("racing cancel"))
	close(parent.release)

	select {
	case transport := <-constructed:
		defer transport.release()
		select {
		case <-transport.Context().Done():
		case <-time.After(2 * time.Second):
			t.Fatal("transport survived a cancellation that raced construction")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("transport construction deadlocked with a racing cancellation")
	}
}

// manualTTFTScope controls the TTFT watcher so a test can expire the scope
// before its callback runs and then commit.
type manualTTFTScope struct {
	context.Context
	done chan struct{}
	mu   sync.Mutex
	f    func()
	stop bool
}

func newManualTTFTScope(ctx context.Context) *manualTTFTScope {
	return &manualTTFTScope{Context: ctx, done: make(chan struct{})}
}

func (m *manualTTFTScope) Done() <-chan struct{} { return m.done }
func (m *manualTTFTScope) AfterFunc(f func()) func() bool {
	m.mu.Lock()
	m.f = f
	m.mu.Unlock()
	return func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.stop || m.f == nil {
			return false
		}
		m.stop = true
		m.f = nil
		return true
	}
}

// TestTTFTScopeExpiredCausePredicate pins the cause selector shared by both
// pre-commit TTFT links. A deterministic behavioral probe of the wiring is not
// available: context.AfterFunc always dispatches the watcher in a goroutine,
// and in the real chain the transport context is a sibling child of the same
// parent, so a caller/deadline cancellation marks it synchronously with its
// own cause before any watcher can run. The predicate is therefore tested
// directly, and both fire closures gate on it by construction.
func TestTTFTScopeExpiredCausePredicate(t *testing.T) {
	t.Parallel()
	live, liveCancel := context.WithCancelCause(context.Background())
	defer liveCancel(nil)
	if ttftScopeExpired(live) {
		t.Fatal("a live scope reported a TTFT expiry")
	}
	callerBase, callerCancel := context.WithCancelCause(context.Background())
	callerCancel(errors.New("caller cancelled"))
	if ttftScopeExpired(callerBase) {
		t.Fatal("a caller cancellation reported a TTFT expiry")
	}
	expiryBase, expiryCancel := context.WithCancelCause(context.Background())
	expiryCancel(errTTFTScopeExpired)
	if !ttftScopeExpired(expiryBase) {
		t.Fatal("the scope's own expiry was not recognized")
	}
}

// TestTTFTCommitAfterExpiryStillCancels proves the commit cannot disarm an
// expiry that happened immediately before it. The scope expired, the pending
// callback was still unrun, and the commit ran first; the transport must still
// stop at the pre-commit bound.
func TestTTFTCommitAfterExpiryStillCancels(t *testing.T) {
	t.Parallel()
	scopeBase, scopeCancel := context.WithCancelCause(context.Background())
	defer scopeCancel(nil)
	scope := newManualTTFTScope(scopeBase)
	budget := &ttftBudget{start: time.Now(), global: time.Hour}
	transport := newAttemptTransport(context.Background())
	defer transport.release()
	transport.followTTFT(scope, budget)

	scopeCancel(errTTFTScopeExpired)
	close(scope.done)
	budget.markCommitted()

	select {
	case <-transport.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("commit after expiry disarmed the TTFT cancellation")
	}
	if cause := context.Cause(transport.Context()); !errors.Is(cause, errTTFTScopeExpired) {
		t.Fatalf("transport cause = %v, want the TTFT expiry", cause)
	}
}

// TestTTFTCommitAfterExpiryCancelsInheritedTransport is the same contract for
// the inherited transportContext link, which the detachable transport descends
// from before handoff.
func TestTTFTCommitAfterExpiryCancelsInheritedTransport(t *testing.T) {
	t.Parallel()
	scopeBase, scopeCancel := context.WithCancelCause(context.Background())
	defer scopeCancel(nil)
	scope := newManualTTFTScope(scopeBase)
	budget := &ttftBudget{start: time.Now(), global: time.Hour}
	openBase := budget.transportContext(context.Background(), scope, func() {})
	scopeCancel(errTTFTScopeExpired)
	close(scope.done)
	budget.markCommitted()

	select {
	case <-openBase.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("commit after expiry disarmed the inherited TTFT transport link")
	}
	if cause := context.Cause(openBase); !errors.Is(cause, errTTFTScopeExpired) {
		t.Fatalf("inherited transport cause = %v, want the TTFT expiry", cause)
	}
}

func TestAttemptSessionTerminalReleasesTransport(t *testing.T) {
	t.Parallel()
	transport := newAttemptTransport(context.Background())
	session := newAttemptSession(attemptSessionInput{
		inner: aipapi.CloseOnlyManagedStream{Stream: aipapi.NewFixedEventStream(nil)},
	})
	session.transport = transport
	transport.observeCallerGone(session.readCallerGoneProviderEvidence)
	if !transport.Handoff(context.Background()) {
		t.Fatal("handoff failed")
	}
	_ = session.TerminalizeAttempt(context.Background(), IntentCancellation, attemptEvidence{Command: sdkterminal.CommandCancel})

	select {
	case <-transport.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("attempt terminal did not release the provider transport")
	}
	_ = session.TerminalizeAttempt(context.Background(), IntentCancellation, attemptEvidence{Command: sdkterminal.CommandCancel})
}

// TestTransportHandoffHTTPBodySurvivesParentCancel proves the detach at the
// transport boundary: a standard HTTP body opened on the transport keeps being
// readable after the request context that parented it is canceled.
func TestTransportHandoffHTTPBodySurvivesParentCancel(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	transport := newAttemptTransport(parent)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-release
	}))
	defer server.Close()
	defer close(release)

	req, err := http.NewRequestWithContext(transport.Context(), http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if !transport.Handoff(parent) {
		t.Fatal("handoff failed")
	}
	cancel()

	body := make([]byte, 5)
	if _, err := io.ReadFull(resp.Body, body); err != nil {
		t.Fatalf("read body after parent cancel: %v", err)
	}
	if string(body) != "hello" {
		t.Fatalf("body = %q, want hello", body)
	}
	transport.release()
}

// TestCallerGoneObserverCapturesUsageWithoutReceive proves the cancellation
// observer, not a receive loop, starts the evidence read: no Recv is called by
// the test before the caller cancels, yet the usage the provider already
// delivered is retained on the attempt.
func TestCallerGoneObserverCapturesUsageWithoutReceive(t *testing.T) {
	t.Parallel()
	callID, err := usageevidence.NewBillingCallID()
	if err != nil {
		t.Fatal(err)
	}
	harness := r5cNewTerminalHarness(t, callID)
	attempt := harness.attempt()
	attempt.storeInner(newCancelUsageStream(
		cancelProviderUsageEvent(),
		aipapi.Event{Kind: aipapi.EventResponseFinished},
	))

	var logs bytes.Buffer
	attempt.finalStreamObs = &extensions.FinalStreamObservationSession{
		Log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}

	transport := newAttemptTransport(context.Background())
	attempt.transport = transport
	transport.observeCallerGone(attempt.readCallerGoneProviderEvidence)

	caller, cancelCaller := context.WithCancel(context.Background())
	defer cancelCaller()
	if !transport.Handoff(caller) {
		t.Fatal("handoff failed on a live caller")
	}
	defer transport.release()

	cancelCaller()
	// The observer cancels the transport once its bounded read finishes, so the
	// transport ending is the completion signal; no polling window is needed.
	select {
	case <-transport.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatalf("the caller-cancel observer never finished its read; logs:\n%s", logs.String())
	}
	evidence, _ := attempt.billingEvidenceDrain()
	if len(evidence) != 1 {
		t.Fatalf("observer drain evidence = %d, want exactly one provider usage frame; logs:\n%s", len(evidence), logs.String())
	}
	if evidence[0].event.CostNanoUnits != 125 || !evidence[0].event.CostPresent {
		t.Fatalf("observer drain cost = %d/%t, want 125 nano", evidence[0].event.CostNanoUnits, evidence[0].event.CostPresent)
	}
	if got := logs.String(); !strings.Contains(got, "event=billing_caller_gone_evidence") || !strings.Contains(got, "captured=1") {
		t.Fatalf("caller-gone read was not observable in the log:\n%s", got)
	}
}

// TestCallerGoneObserverSkipsWhileReceiveInFlight proves the observer never
// starts a second consumer: while a receive owns the stream, the read is left
// to that owner and the transport keeps the existing bounded window.
func TestCallerGoneObserverSkipsWhileReceiveInFlight(t *testing.T) {
	t.Parallel()
	callID, err := usageevidence.NewBillingCallID()
	if err != nil {
		t.Fatal(err)
	}
	harness := r5cNewTerminalHarness(t, callID)
	attempt := harness.attempt()
	stream := &observerCountingStream{
		events: []aipapi.Event{cancelProviderUsageEvent(), {Kind: aipapi.EventResponseFinished}},
	}
	attempt.storeInner(stream)

	// A live receive owns the single consumer slot.
	attempt.recvMu.Lock()
	owned, err := attempt.readCallerGoneProviderEvidence(context.Background(), time.Now().Add(cancelProviderEvidenceBudget))
	attempt.recvMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if owned {
		t.Fatal("observer claimed the read while a receive owned the stream")
	}
	if recvs := stream.recvCount(); recvs != 0 {
		t.Fatalf("observer read %d frames while a receive owned the stream", recvs)
	}

	evidence, _ := attempt.billingEvidenceDrain()
	if len(evidence) != 0 {
		t.Fatalf("observer produced evidence=%d without owning the receive", len(evidence))
	}
}

// observerCountingStream counts reads so a test can prove the cancellation
// observer did not start a second consumer.
type observerCountingStream struct {
	mu     sync.Mutex
	recvs  int
	events []aipapi.Event
}

func (s *observerCountingStream) Recv(ctx context.Context) (aipapi.Event, error) {
	s.mu.Lock()
	s.recvs++
	if len(s.events) == 0 {
		s.mu.Unlock()
		<-ctx.Done()
		return aipapi.Event{}, ctx.Err()
	}
	ev := s.events[0]
	s.events = s.events[1:]
	s.mu.Unlock()
	return ev, nil
}

func (s *observerCountingStream) recvCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recvs
}

func (s *observerCountingStream) Close() error { return nil }

func (s *observerCountingStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{Mode: aipapi.CancelModeCloseOnly}
}
