package processhost

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/trust"
)

func TestHost_ContainsConnectorPipePanics(t *testing.T) {
	t.Parallel()
	const env = "AIP_TEST_PROCESS_PIPE_PANIC"
	if fault := os.Getenv(env); fault != "" {
		testConnectorPipePanic(t, fault)
		return
	}
	for _, fault := range []string{"read", "close", "close_before_unblock", "notify"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHost_ContainsConnectorPipePanics$")
			cmd.Env = append(os.Environ(), env+"="+fault)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("pipe fault %s: %v\n%s", fault, err, out)
			}
		})
	}
}

const pipePanicPayload = "test-private-pipe-panic-payload"

func testConnectorPipePanic(t *testing.T, fault string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	pipe := &faultyProcessPipe{fault: fault, ready: make(chan struct{}), closed: make(chan struct{}), reading: make(chan struct{})}
	defer pipe.releaseReader()
	reaped := make(chan struct{})
	otherRead, otherWrite := io.Pipe()
	defer func() { _ = otherWrite.Close() }()
	launcher := &TestLauncher{PID: 9803, StderrReader: pipe, StdoutReader: otherRead, OnReap: func() { close(reaped) }}
	h := NewHost(Config{Launcher: pipeFaultLauncher{faulty: launcher}, Channel: &TestChannel{}, OutputBudget: OutputBudget{BurstBytes: 1}})
	defer func() { _ = h.Close() }()
	if fault == "notify" {
		h.breachNote = func() { panic(pipePanicPayload) }
	}
	res, err := h.Activate(ctx, ActivateRequest{
		InstanceID: "pipe-fault", Artifact: &trust.VerifiedArtifact{DigestHex: "pipe-fault"},
		Model: ProcessModelPerInstance, DialAndConfigure: dialOKInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	<-pipe.reading
	switch fault {
	case "close", "close_before_unblock":
		err = h.InvalidateProcessGeneration(res.Generation)
	default:
		close(pipe.ready)
		select {
		case <-reaped:
		case <-ctx.Done():
			t.Fatal("pipe failure didn't reap its generation")
		}
		err = res.Cleanup()
	}
	if fault == "notify" {
		if !errors.Is(err, ReasonConnectorOutputLimitExceeded) {
			t.Fatalf("notification panic displaced budget reason: %v", err)
		}
	} else {
		var isolated *safety.PanicError
		if !errors.As(err, &isolated) || strings.Contains(err.Error(), pipePanicPayload) {
			t.Fatalf("expected safe pipe fault, got %v", err)
		}
	}
	if fault == "close_before_unblock" && !errors.Is(err, errPipeDrainIncomplete) {
		t.Fatalf("teardown did not report the outstanding drain: %v", err)
	}
	select {
	case <-reaped:
	default:
		t.Fatal("failed generation was left unreaped")
	}
	if _, err := otherWrite.Write([]byte("closed")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("other pipe wasn't closed: %v", err)
	}
	if fault == "close_before_unblock" {
		healthy, err := h.Activate(ctx, ActivateRequest{
			InstanceID: "unrelated", Artifact: &trust.VerifiedArtifact{DigestHex: "unrelated"},
			Model: ProcessModelPerInstance, DialAndConfigure: dialOKInternal,
		})
		if err != nil {
			t.Fatalf("unrelated activation while the faulty reader is still blocked: %v", err)
		}
		if err := healthy.Cleanup(); err != nil {
			t.Fatal(err)
		}
	}
}

type pipeFaultLauncher struct{ faulty *TestLauncher }

func (l pipeFaultLauncher) Launch(ctx context.Context, spec LaunchSpec) (Process, error) {
	if spec.Generation != 1 {
		return (&TestLauncher{}).Launch(ctx, spec)
	}
	proc, err := l.faulty.Launch(ctx, spec)
	if err != nil {
		return nil, err
	}
	return pipeFaultProcess{Process: proc}, nil
}

type pipeFaultProcess struct{ Process }

func (p pipeFaultProcess) Close() error { return p.Wait() }

type faultyProcessPipe struct {
	fault         string
	ready, closed chan struct{}
	reading       chan struct{}
	readOnce      sync.Once
	closeOnce     sync.Once
}

func (r *faultyProcessPipe) Read(buf []byte) (int, error) {
	r.readOnce.Do(func() { close(r.reading) })
	select {
	case <-r.ready:
		if r.fault == "read" {
			panic(pipePanicPayload)
		}
		return len(buf), nil
	case <-r.closed:
		return 0, io.EOF
	}
}

func (r *faultyProcessPipe) Close() error {
	if r.fault == "close_before_unblock" {
		panic(pipePanicPayload)
	}
	r.releaseReader()
	if r.fault == "close" {
		panic(pipePanicPayload)
	}
	return nil
}

func (r *faultyProcessPipe) releaseReader() {
	r.closeOnce.Do(func() { close(r.closed) })
}
