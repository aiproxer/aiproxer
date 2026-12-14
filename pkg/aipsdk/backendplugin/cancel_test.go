// Forward-execute cancel handshake, outcome, and fallback-grace contracts.

package backendplugin_test

import (
	"context"
	"errors"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

type activeCancelTrackingManaged struct {
	recvEntered  atomic.Bool
	cancelCalled atomic.Bool
	cancelCause  aipapi.CancelCause
	unblocked    chan struct{}
	closeOnce    sync.Once
}

func (m *activeCancelTrackingManaged) Recv(ctx context.Context) (aipapi.Event, error) {
	m.recvEntered.Store(true)
	select {
	case <-m.unblocked:
		return aipapi.Event{}, context.Canceled
	case <-ctx.Done():
		return aipapi.Event{}, ctx.Err()
	}
}

func (m *activeCancelTrackingManaged) Close() error { return nil }

func (m *activeCancelTrackingManaged) Cancel(_ context.Context, cause aipapi.CancelCause) aipapi.CancelResult {
	m.cancelCause = cause
	m.cancelCalled.Store(true)
	m.closeOnce.Do(func() { close(m.unblocked) })
	return aipapi.CancelResult{Mode: aipapi.CancelModeProvider}
}

type channelExecuteStream struct {
	ctx       context.Context
	inFrames  chan backendplugin.ClientFrame
	done      chan struct{}
	mu        sync.Mutex
	sent      []backendplugin.ServerFrame
	closeOnce sync.Once
}

func newChannelExecuteStream(ctx context.Context) *channelExecuteStream {
	return &channelExecuteStream{
		ctx:      ctx,
		inFrames: make(chan backendplugin.ClientFrame, 8),
		done:     make(chan struct{}),
	}
}

func (c *channelExecuteStream) Context() context.Context { return c.ctx }

// Close signals termination without closing the frame channel: closing
// inFrames while the test goroutine sends and the control reader receives is
// a close-vs-send race (and risks "send on closed channel"). Receivers observe
// Close via done instead, mirroring the production bridgeExecuteStream
// pattern of a separate close channel that is never sent on.
func (c *channelExecuteStream) Close() error {
	c.closeOnce.Do(func() {
		close(c.done)
	})
	return nil
}

func (c *channelExecuteStream) Recv() (backendplugin.ClientFrame, error) {
	select {
	case fr, ok := <-c.inFrames:
		if !ok {
			return backendplugin.ClientFrame{}, context.Canceled
		}
		return fr, nil
	case <-c.done:
		return backendplugin.ClientFrame{}, context.Canceled
	case <-c.ctx.Done():
		return backendplugin.ClientFrame{}, c.ctx.Err()
	}
}

func (c *channelExecuteStream) Send(frame backendplugin.ServerFrame) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, frame)
	return nil
}

type negotiatedChannelWrapper struct {
	*channelExecuteStream
	neg backendplugin.Negotiation
}

func (n *negotiatedChannelWrapper) Negotiation() backendplugin.Negotiation { return n.neg }

func newNegotiatedChannelExecuteStream(ctx context.Context) *negotiatedChannelWrapper {
	return &negotiatedChannelWrapper{
		channelExecuteStream: newChannelExecuteStream(ctx),
		neg: backendplugin.Negotiation{
			Compatible:      true,
			NegotiatedMinor: backendplugin.ProtocolMinorCancellationHandshake,
			EnabledFeatures: []string{backendplugin.FeatureCancellationHandshake},
		},
	}
}

func TestForwardExecute_PostStartCancelFrameNotConsumed(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stream := newNegotiatedChannelExecuteStream(ctx)
	stream.inFrames <- validStartFrame(t)

	ms := &activeCancelTrackingManaged{
		unblocked: make(chan struct{}),
	}

	execDone := make(chan error, 1)
	go func() {
		execDone <- backendplugin.ForwardExecute(stream, func(ctx context.Context, inv backendplugin.Invocation, call aipapi.Call) (aipapi.ManagedEventStream, error) {
			return ms, nil
		})
	}()

	// Wait until Recv is entered (stream is active)
	waitUntil(t, time.Second, func() bool { return ms.recvEntered.Load() })

	// Send in-band CANCEL frame on active Execute stream
	stream.inFrames <- backendplugin.ClientFrame{
		Kind:         backendplugin.ClientFrameCancel,
		CancelReason: backendplugin.CancelReasonHost,
	}

	// Wait to see if ForwardExecute consumes the in-band CANCEL frame and cancels ms
	select {
	case <-ms.unblocked:
		// unblocked by Cancel
	case <-time.After(time.Second):
		t.Fatal("ForwardExecute failed to consume post-START in-band ClientFrameCancel while Execute was active")
	}

	if !ms.cancelCalled.Load() {
		t.Fatal("upstream ManagedEventStream.Cancel was not called upon receiving in-band cancel frame")
	}

	// Join the worker so no ForwardExecute goroutine outlives the test; an
	// unjoined worker racing test teardown is what the race detector flagged.
	select {
	case err := <-execDone:
		if err != nil {
			t.Fatalf("ForwardExecute returned unexpected error after in-band cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ForwardExecute did not return after in-band cancel")
	}
}

type cancelFailingManaged struct {
	recvEntered atomic.Bool
	unblocked   chan struct{}
	cancelRes   aipapi.CancelResult
	cancelCalls atomic.Int32
	cancelCause aipapi.CancelCause
}

func (m *cancelFailingManaged) Recv(ctx context.Context) (aipapi.Event, error) {
	m.recvEntered.Store(true)
	select {
	case <-ctx.Done():
		return aipapi.Event{}, ctx.Err()
	case <-m.unblocked:
		return aipapi.Event{}, context.Canceled
	}
}

func (m *cancelFailingManaged) Close() error { return nil }

func (m *cancelFailingManaged) Cancel(ctx context.Context, cause aipapi.CancelCause) aipapi.CancelResult {
	m.cancelCalls.Add(1)
	m.cancelCause = cause
	close(m.unblocked)
	return m.cancelRes
}

func TestForwardExecute_InBandCancel_FailureOutcome(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stream := newNegotiatedChannelExecuteStream(ctx)
	stream.inFrames <- validStartFrame(t)

	sentinelErr := errors.New("adapter-private-unique-cancel-error-7ab3\nwith newline")
	ms := &cancelFailingManaged{
		unblocked: make(chan struct{}),
		cancelRes: aipapi.CancelResult{
			Mode: aipapi.CancelModeProvider,
			Err:  sentinelErr,
		},
	}

	done := make(chan error, 1)
	go func() {
		done <- backendplugin.ForwardExecute(stream, func(context.Context, backendplugin.Invocation, aipapi.Call) (aipapi.ManagedEventStream, error) {
			return ms, nil
		})
	}()

	waitUntil(t, 2*time.Second, func() bool { return ms.recvEntered.Load() })

	cancelDeadline := time.Now().Add(500 * time.Millisecond)
	stream.inFrames <- backendplugin.ClientFrame{
		Kind:                 backendplugin.ClientFrameCancel,
		CancelReason:         backendplugin.CancelReasonHost,
		CancelDeadlineUnixMS: cancelDeadline.UnixMilli(),
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ForwardExecute returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ForwardExecute timed out after in-band cancel")
	}

	stream.mu.Lock()
	sent := stream.sent
	stream.mu.Unlock()

	var outcomeFrame *backendplugin.ServerFrame
	for i := range sent {
		if sent[i].Kind == backendplugin.ServerFrameCancelOutcome {
			outcomeFrame = &sent[i]
			break
		}
	}

	if outcomeFrame == nil || outcomeFrame.CancelOutcome == nil {
		t.Fatalf("expected ServerFrameCancelOutcome, got frames: %+v", sent)
	}

	outcome := outcomeFrame.CancelOutcome
	if outcome.Acknowledged != false {
		t.Fatalf("outcome.Acknowledged = %v, want false", outcome.Acknowledged)
	}
	if outcome.Mode != backendplugin.CancelModeProvider {
		t.Fatalf("outcome.Mode = %v, want CancelModeProvider", outcome.Mode)
	}
	if outcome.Detail != "cancel failed" {
		t.Fatalf("outcome.Detail = %q, want low-cardinality cancellation failure", outcome.Detail)
	}
	if strings.Contains(outcome.Detail, "adapter-private-unique-cancel-error-7ab3") {
		t.Fatalf("outcome.Detail leaked adapter error: %q", outcome.Detail)
	}
	if strings.Contains(outcome.Detail, "\n") || strings.Contains(outcome.Detail, "\r") {
		t.Fatalf("outcome.Detail contains newlines: %q, want single-line", outcome.Detail)
	}
}

type blockingCancelManaged struct {
	recvEntered      atomic.Bool
	cancelCalled     atomic.Bool
	cancelCtxExpired atomic.Bool
	cancelCause      aipapi.CancelCause
	unblockRecv      chan struct{}
}

func (m *blockingCancelManaged) Recv(ctx context.Context) (aipapi.Event, error) {
	m.recvEntered.Store(true)
	select {
	case <-ctx.Done():
		return aipapi.Event{}, ctx.Err()
	case <-m.unblockRecv:
		return aipapi.Event{}, io.EOF
	}
}

func (m *blockingCancelManaged) Close() error { return nil }

func (m *blockingCancelManaged) Cancel(ctx context.Context, cause aipapi.CancelCause) aipapi.CancelResult {
	m.cancelCalled.Store(true)
	m.cancelCause = cause
	select {
	case <-ctx.Done():
		m.cancelCtxExpired.Store(true)
	case <-time.After(10 * time.Second):
	}
	return aipapi.CancelResult{Mode: aipapi.CancelModeProvider}
}

//nolint:paralleltest // mutates package-level fallbackCancelGrace and inspects NumGoroutine
func TestForwardExecute_FallbackCancel_BoundedGraceAndNonBlocking(t *testing.T) {
	restore := backendplugin.SetFallbackCancelGraceForTest(200 * time.Millisecond)
	t.Cleanup(restore)

	runtime.GC()
	baselineGoroutines := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(context.Background())
	stream := newNegotiatedChannelExecuteStream(ctx)
	stream.inFrames <- validStartFrame(t)

	ms := &blockingCancelManaged{
		unblockRecv: make(chan struct{}),
	}

	start := time.Now()
	done := make(chan error, 1)
	go func() {
		done <- backendplugin.ForwardExecute(stream, func(ctx context.Context, inv backendplugin.Invocation, call aipapi.Call) (aipapi.ManagedEventStream, error) {
			return ms, nil
		})
	}()

	waitUntil(t, time.Second, func() bool { return ms.recvEntered.Load() })

	// Cancel external stream context
	cancel()

	select {
	case err := <-done:
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected ForwardExecute to return error on stream cancel, got nil")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ForwardExecute returned error %v, want context.Canceled", err)
		}
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("ForwardExecute took %v, exceeded grace + margin", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ForwardExecute hung or exceeded deadline after stream context cancel")
	}

	if !ms.cancelCalled.Load() {
		t.Fatal("upstream ManagedEventStream.Cancel was not called")
	}
	if !ms.cancelCtxExpired.Load() {
		t.Fatal("upstream ManagedEventStream.Cancel context did not expire (passed unbounded context)")
	}

	var leakSuccess bool
	for range 100 {
		runtime.GC()
		if n := runtime.NumGoroutine(); n <= baselineGoroutines+2 {
			leakSuccess = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !leakSuccess {
		t.Fatalf("goroutine leak suspected: baseline=%d now=%d", baselineGoroutines, runtime.NumGoroutine())
	}
}

//nolint:paralleltest // mutates package-level fallbackCancelGrace
func TestForwardExecute_Legacy_FallbackCancel_BoundedGrace(t *testing.T) {
	restore := backendplugin.SetFallbackCancelGraceForTest(200 * time.Millisecond)
	t.Cleanup(restore)

	ctx, cancel := context.WithCancel(context.Background())
	stream := newFakeExecuteStream(ctx, validStartFrame(t))

	ms := &blockingCancelManaged{
		unblockRecv: make(chan struct{}),
	}

	done := make(chan error, 1)
	go func() {
		done <- backendplugin.ForwardExecute(stream, func(ctx context.Context, inv backendplugin.Invocation, call aipapi.Call) (aipapi.ManagedEventStream, error) {
			return ms, nil
		})
	}()

	waitUntil(t, time.Second, func() bool { return ms.recvEntered.Load() })

	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected ForwardExecute to return error on stream cancel, got nil")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ForwardExecute returned %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ForwardExecute legacy hung after stream cancel")
	}

	// Wait for legacy watcher to execute Cancel and its bounded context to expire
	waitUntil(t, time.Second, func() bool { return ms.cancelCtxExpired.Load() })
}

//nolint:paralleltest // mutates package-level fallbackCancelGrace
func TestForwardExecute_FallbackCancel_ControlReaderDisconnect(t *testing.T) {
	restore := backendplugin.SetFallbackCancelGraceForTest(200 * time.Millisecond)
	t.Cleanup(restore)

	ctx, cancel := context.WithCancel(context.Background())
	stream := newNegotiatedChannelExecuteStream(ctx)
	stream.inFrames <- validStartFrame(t)

	ms := &blockingCancelManaged{
		unblockRecv: make(chan struct{}),
	}

	start := time.Now()
	done := make(chan error, 1)
	go func() {
		done <- backendplugin.ForwardExecute(stream, func(ctx context.Context, inv backendplugin.Invocation, call aipapi.Call) (aipapi.ManagedEventStream, error) {
			return ms, nil
		})
	}()

	waitUntil(t, time.Second, func() bool { return ms.recvEntered.Load() })

	// Cancel context and close stream to trigger control reader error
	cancel()
	_ = stream.Close()

	select {
	case err := <-done:
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected ForwardExecute to return error on disconnect, got nil")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ForwardExecute returned %v, want context.Canceled", err)
		}
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("ForwardExecute took %v, exceeded grace + margin", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ForwardExecute hung after control reader disconnect")
	}

	if !ms.cancelCalled.Load() {
		t.Fatal("upstream ManagedEventStream.Cancel was not called on disconnect")
	}
	if !ms.cancelCtxExpired.Load() {
		t.Fatal("upstream ManagedEventStream.Cancel context did not expire")
	}
}
