package runtimehost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

// ErrNoActiveExecutor is returned when Execute cannot acquire an active generation
// executor (host shutting down or empty publication).
var ErrNoActiveExecutor = errors.New("runtimehost: no active generation executor")

// ExecutorProvider is optionally implemented by PublishedRequestPlane values so
// the stable GenerationExecutor can dispatch without importing runtimebundle.
type ExecutorProvider interface {
	ExecutorView() aipsdk.ExecutorView
}

// GenerationExecutor is the stable, process-owned ExecutorView facade.
// Each Execute acquires the current generation, delegates to that generation's
// executor, and pins the returned stream until terminal/error/EOF/Close
// (req 16.12). CancelALeg reaches process-owned cross-generation A-leg state
// via the active generation executor's shared lifecycle (req 16.13).
type GenerationExecutor struct {
	manager *Manager
}

// NewGenerationExecutor returns a stable delegating ExecutorView backed by m.
func NewGenerationExecutor(m *Manager) *GenerationExecutor {
	return &GenerationExecutor{manager: m}
}

var _ aipsdk.ExecutorView = (*GenerationExecutor)(nil)

// Execute acquires the active generation, runs the generation executor, and
// transfers a provider pin onto the returned stream until completion/close.
func (e *GenerationExecutor) Execute(ctx context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	return e.execute(func(view aipsdk.ExecutorView) (aipapi.EventStream, error) {
		return view.Execute(ctx, call)
	})
}

// ExecuteWithDirectiveIngress selects and pins the generation before attaching
// source coverage, so demand and execution cannot come from different reloads.
func (e *GenerationExecutor) ExecuteWithDirectiveIngress(ctx context.Context, call *aipapi.Call, complete bool) (aipapi.EventStream, error) {
	return e.execute(func(view aipsdk.ExecutorView) (aipapi.EventStream, error) {
		return policydecision.ExecuteWithDirectiveIngress(ctx, view, call, complete)
	})
}

func (e *GenerationExecutor) execute(run func(aipsdk.ExecutorView) (aipapi.EventStream, error)) (aipapi.EventStream, error) {
	if e == nil || e.manager == nil {
		return nil, ErrNoActiveExecutor
	}
	lease, ok := e.manager.Acquire()
	if !ok {
		return nil, ErrNoActiveExecutor
	}
	defer lease.Release()
	provider, ok := lease.RequestPlane().(ExecutorProvider)
	if !ok || provider == nil {
		return nil, ErrNoActiveExecutor
	}
	view := provider.ExecutorView()
	if view == nil {
		return nil, ErrNoActiveExecutor
	}
	stream, execErr := run(view)
	if execErr != nil {
		return nil, execErr
	}
	if stream == nil {
		return nil, nil
	}
	pin, ok := lease.TransferPin(PinProvider)
	if !ok {
		_ = stream.Close()
		return nil, fmt.Errorf("%w: pin transfer failed", ErrNoActiveExecutor)
	}
	pinned := &pinnedEventStream{inner: stream}
	pinned.pin.Store(pin)
	return pinned, nil
}

// CancelALeg acquires the current generation and delegates cancellation so the
// process-owned A-leg lifecycle (shared across generations) is reached.
func (e *GenerationExecutor) CancelALeg(ctx context.Context, req aipapi.ALegCancelRequest) error {
	_, err := e.execute(func(view aipsdk.ExecutorView) (aipapi.EventStream, error) {
		return nil, view.CancelALeg(ctx, req)
	})
	return err
}

// WallClock returns nil: the generation facade installs no wall clock.
func (e *GenerationExecutor) WallClock() func() time.Time {
	return nil
}

// pinnedEventStream retains a generation pin until Recv hits EOF/error or Close.
type pinnedEventStream struct {
	inner aipapi.EventStream
	pin   atomic.Pointer[Pin]
}

func (s *pinnedEventStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if s == nil || s.inner == nil {
		s.release()
		return aipapi.Event{}, io.EOF
	}
	ev, err := s.inner.Recv(ctx)
	if err != nil {
		s.release()
	}
	return ev, err
}

// EventReady forwards the readiness peek without releasing the pin (a peek
// delivers nothing); hiding it here would disable executor coalescing in production.
func (s *pinnedEventStream) EventReady(ctx context.Context) bool {
	if s == nil || s.inner == nil || ctx == nil || ctx.Err() != nil {
		return false
	}
	peeker, ok := s.inner.(interface{ EventReady(context.Context) bool })
	return ok && peeker.EventReady(ctx)
}

func (s *pinnedEventStream) Close() error {
	defer s.release()
	if s != nil && s.inner != nil {
		return s.inner.Close()
	}
	return nil
}

func (s *pinnedEventStream) release() {
	if s == nil {
		return
	}
	// Detach atomically so a retained completed stream cannot keep its
	// generation reachable; Pin.Release is itself CAS-idempotent, so
	// concurrent Recv/Close releases stay safe without a once guard.
	if pin := s.pin.Swap(nil); pin != nil {
		pin.Release()
	}
}
