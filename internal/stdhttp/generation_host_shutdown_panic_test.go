package stdhttp

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
)

func TestGenerationHostWorker_ShutdownPublishesCallbackPanic(t *testing.T) {
	t.Parallel()
	const child = "AIP_TEST_GENERATION_HOST_SHUTDOWN_PANIC"
	if os.Getenv(child) != "1" {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.timeout=5s")
		cmd.Env = append(os.Environ(), child+"=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("shutdown subprocess: %v\n%s", err, output)
		}
		return
	}

	for _, tc := range []struct {
		name       string
		hostClosed bool
		wantRetry  string
	}{
		{name: "management", hostClosed: true, wantRetry: "management-shutdown"},
		{name: "host", wantRetry: "host-close"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testShutdownCallbackPanic(t, tc.name, tc.hostClosed, tc.wantRetry)
			})
		})
	}
}

func testShutdownCallbackPanic(t *testing.T, component string, hostClosed bool, wantRetry string) {
	t.Helper()
	const payload = "private generation host shutdown value"
	order := &serveOrderLog{}
	release := make(chan struct{})
	var once sync.Once
	panicFirst := func() {
		once.Do(func() {
			<-release
			panic(payload)
		})
	}
	host := shutdownPanicHost{serveHostStub: newServeHostStub(order)}
	management := &serveManagementStub{log: order}
	host.close = func(ctx context.Context) error {
		err := host.serveHostStub.Close(ctx)
		if component == "host" {
			panicFirst()
		}
		return err
	}
	worker := &GenerationHostWorker{
		in: GenerationHostInput{
			Host: host,
			Management: shutdownPanicManagement(func(ctx context.Context) error {
				err := management.Shutdown(ctx)
				if component == "management" {
					panicFirst()
				}
				return err
			}),
		},
		timeout: time.Second,
	}

	callerCtx, cancel := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() { first <- worker.Shutdown(callerCtx) }()
	synctest.Wait()
	cancel()
	firstErr := <-first

	joined := make(chan error, 2)
	go func() { joined <- worker.Shutdown(t.Context()) }()
	go func() { joined <- worker.Shutdown(t.Context()) }()
	synctest.Wait()
	close(release)

	err := <-joined
	other := <-joined
	if !errors.Is(firstErr, context.Canceled) {
		t.Errorf("initiating caller received %v, want cancellation", firstErr)
	}
	var failure *safety.PanicError
	if !errors.As(err, &failure) || failure.Boundary() != safety.BoundaryWorker {
		t.Fatalf("joined Shutdown returned %v, want classified worker panic", err)
	}
	if other != err {
		t.Errorf("joined Shutdown results differ: %v and %v", err, other)
	}
	if strings.Contains(err.Error(), payload) {
		t.Error("Shutdown exposed the panic payload")
	}
	if got := worker.HostClosed(); got != hostClosed {
		t.Errorf("HostClosed = %v after %s panic, want %v", got, component, hostClosed)
	}
	assertServeOrder(t, order, "begin-shutdown", "management-shutdown", "host-close")

	for range 2 {
		if err := worker.Shutdown(t.Context()); err != nil {
			t.Fatalf("Shutdown after panic: %v", err)
		}
	}
	assertServeOrder(t, order, "begin-shutdown", "management-shutdown", "host-close", "begin-shutdown", wantRetry)
}

type shutdownPanicHost struct {
	*serveHostStub
	close func(context.Context) error
}

func (h shutdownPanicHost) Close(ctx context.Context) error { return h.close(ctx) }

type shutdownPanicManagement func(context.Context) error

func (f shutdownPanicManagement) Shutdown(ctx context.Context) error { return f(ctx) }
