package processhost

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/trust"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

const activationPanicPayload = "private activation panic payload"

type activationPanicChannel struct {
	TestChannel
	closed atomic.Int32
}

func (c *activationPanicChannel) Listen(ctx context.Context, gen uint64) (Listener, []*os.File, error) {
	l, files, err := c.TestChannel.Listen(ctx, gen)
	if gen != 1 || err != nil {
		return l, files, err
	}
	return &activationPanicListener{Listener: l, closed: &c.closed}, files, nil
}

type activationPanicListener struct {
	Listener
	closed *atomic.Int32
}

func (l *activationPanicListener) Accept(context.Context) (net.Conn, PeerIdentity, error) {
	panic(activationPanicPayload)
}

func (l *activationPanicListener) Close() error {
	l.closed.Add(1)
	_ = l.Listener.Close()
	panic(activationPanicPayload)
}

func TestActivationLaunchPanicSettlesBeforeSameKeyRetry(t *testing.T) {
	var reaped atomic.Int32
	channel := &activationPanicChannel{TestChannel: TestChannel{PeerPID: 4242}}
	host := NewHost(Config{
		Launcher: &TestLauncher{OnReap: func() { reaped.Add(1) }},
		Channel:  channel,
	})
	defer func() { _ = host.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := panicActivationRequest()
	res, err := host.Activate(ctx, req)
	var panicErr *safety.PanicError
	if res.Cleanup != nil || !errors.As(err, &panicErr) || strings.Contains(err.Error(), activationPanicPayload) {
		t.Fatalf("activation cleanup present=%v err=%v, want only sanitized panic failure", res.Cleanup != nil, err)
	}
	if channel.closed.Load() != 1 || reaped.Load() != 1 {
		t.Fatalf("listener closes/process reaps = %d/%d, want 1/1", channel.closed.Load(), reaped.Load())
	}

	// The physical key is unchanged; a fresh host instance must not join the
	// failed launch or acquire its already released generation.
	req.InstanceID = "retry"
	res, err = host.Activate(ctx, req)
	if err != nil {
		t.Fatalf("retry activation: %v", err)
	}
	if res.Generation != 2 {
		t.Fatalf("retry generation=%d, want 2", res.Generation)
	}
	if err := res.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if reaped.Load() != 2 {
		t.Fatalf("process reaps after retry = %d, want 2", reaped.Load())
	}
}

type postConfigurePIDProcess struct {
	Process
	configured *atomic.Bool
}

func (p postConfigurePIDProcess) PID() int {
	if p.configured.Load() {
		panic(activationPanicPayload)
	}
	return p.Process.PID()
}

type postConfigurePIDLauncher struct {
	TestLauncher
	configured atomic.Bool
}

func (l *postConfigurePIDLauncher) Launch(ctx context.Context, spec LaunchSpec) (Process, error) {
	p, err := l.TestLauncher.Launch(ctx, spec)
	return postConfigurePIDProcess{Process: p, configured: &l.configured}, err
}

func TestActivationDoesNotQueryProcessAfterConfigure(t *testing.T) {
	var reaped atomic.Int32
	launcher := &postConfigurePIDLauncher{TestLauncher: TestLauncher{OnReap: func() { reaped.Add(1) }}}
	host := NewHost(Config{Launcher: launcher, Channel: &TestChannel{}})
	defer func() { _ = host.Close() }()
	req := panicActivationRequest()
	req.DialAndConfigure = func(context.Context, net.Conn, PeerIdentity, uint64, backendplugin.SecretBundle, []byte) error {
		launcher.configured.Store(true)
		return nil
	}
	res, err := host.Activate(t.Context(), req)
	if err != nil || res.PID != 4242 || res.Cleanup == nil {
		t.Fatalf("activation pid=%d cleanup present=%v err=%v", res.PID, res.Cleanup != nil, err)
	}
	if err := res.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if !launcher.configured.Load() || reaped.Load() != 1 {
		t.Fatalf("configured=%v reaped=%d", launcher.configured.Load(), reaped.Load())
	}
}

type drainPanicPipe struct {
	closed chan struct{}
	once   sync.Once
	panics bool
}

func (p *drainPanicPipe) Read([]byte) (int, error) {
	if p.panics {
		panic(activationPanicPayload)
	}
	<-p.closed
	return 0, io.EOF
}

func (p *drainPanicPipe) Close() error {
	p.once.Do(func() { close(p.closed) })
	if p.panics {
		panic(activationPanicPayload)
	}
	return nil
}

type drainPanicChannel struct{ TestChannel }

func (c *drainPanicChannel) Listen(ctx context.Context, gen uint64) (Listener, []*os.File, error) {
	l, files, err := c.TestChannel.Listen(ctx, gen)
	return drainPanicListener{l}, files, err
}

type drainPanicListener struct{ Listener }

func (drainPanicListener) Accept(ctx context.Context) (net.Conn, PeerIdentity, error) {
	<-ctx.Done()
	return nil, PeerIdentity{}, ctx.Err()
}

func TestActivationPipePanicFailsBeforeAuthentication(t *testing.T) {
	stdout := &drainPanicPipe{closed: make(chan struct{}), panics: true}
	stderr := &drainPanicPipe{closed: make(chan struct{})}
	var reaps atomic.Int32
	host := NewHost(Config{Channel: &drainPanicChannel{}, Launcher: &TestLauncher{
		StdoutReader: stdout, StderrReader: stderr, OnReap: func() { reaps.Add(1) },
	}})
	defer func() { _ = host.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := panicActivationRequest()
	var configured atomic.Bool
	req.DialAndConfigure = func(context.Context, net.Conn, PeerIdentity, uint64, backendplugin.SecretBundle, []byte) error {
		configured.Store(true)
		return nil
	}
	res, err := host.Activate(ctx, req)
	var panicErr *safety.PanicError
	if res.Cleanup != nil || !errors.As(err, &panicErr) || strings.Contains(err.Error(), activationPanicPayload) {
		t.Fatalf("activation cleanup present=%v err=%v, want sanitized drain panic", res.Cleanup != nil, err)
	}
	if configured.Load() {
		t.Fatal("configuration ran after a pre-authentication drain failure")
	}
	select {
	case <-stderr.closed:
	default:
		t.Fatal("stdout close panic skipped stderr cleanup")
	}
	if reaps.Load() != 1 {
		t.Fatalf("connector was reaped %d times, want 1", reaps.Load())
	}
}

type stuckClosePipe struct {
	released chan struct{}
	once     sync.Once
}

func (p *stuckClosePipe) Read([]byte) (int, error) {
	<-p.released
	return 0, io.EOF
}

func (*stuckClosePipe) Close() error { panic(activationPanicPayload) }
func (p *stuckClosePipe) release()   { p.once.Do(func() { close(p.released) }) }

type stuckCloseProcess struct {
	Process
	pipe *stuckClosePipe
}

func (p stuckCloseProcess) Stdout() io.ReadCloser { return p.pipe }
func (p stuckCloseProcess) Close() error {
	p.pipe.release()
	return p.Process.Close()
}

type stuckCloseLauncher struct {
	TestLauncher
	pipe *stuckClosePipe
}

func (l *stuckCloseLauncher) Launch(ctx context.Context, spec LaunchSpec) (Process, error) {
	p, err := l.TestLauncher.Launch(ctx, spec)
	return stuckCloseProcess{Process: p, pipe: l.pipe}, err
}

func TestActivationClosePanicReapsBeforeJoiningBlockedPipe(t *testing.T) {
	pipe := &stuckClosePipe{released: make(chan struct{})}
	var reaped atomic.Int32
	launcher := &stuckCloseLauncher{TestLauncher: TestLauncher{OnReap: func() { reaped.Add(1) }}, pipe: pipe}
	host := NewHost(Config{
		Launcher: launcher,
		Channel:  &activationPanicChannel{TestChannel: TestChannel{PeerPID: 4242}},
	})
	defer func() { _ = host.Close() }()
	defer pipe.release() // Let host shutdown finish on a regression, too.
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	res, err := host.Activate(ctx, panicActivationRequest())
	var panicErr *safety.PanicError
	if res.Cleanup != nil || !errors.As(err, &panicErr) || reaped.Load() != 1 {
		t.Fatalf("activation error=%v cleanup present=%v reaps=%d; want contained failure and completed reap", err, res.Cleanup != nil, reaped.Load())
	}
}

func panicActivationRequest() ActivateRequest {
	return ActivateRequest{
		InstanceID:  "panic-test",
		Artifact:    &trust.VerifiedArtifact{DigestHex: "activation-panic-artifact"},
		Model:       ProcessModelSharedArtifact,
		Sharing:     SharingOptions{IsolationDeclared: true, ConcurrencyDeclared: true},
		FactoryKind: "synthetic",
		DialAndConfigure: func(context.Context, net.Conn, PeerIdentity, uint64, backendplugin.SecretBundle, []byte) error {
			return nil
		},
	}
}
