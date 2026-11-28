package holdalive

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/genpin"
)

type producerPin struct {
	retained       atomic.Int32
	releases       atomic.Int32
	released       chan struct{}
	panicOnRelease bool
}

func (p *producerPin) RuntimeInstanceID() string   { return "instance" }
func (p *producerPin) RuntimeGenerationID() string { return "generation" }
func (p *producerPin) Retain(kind genpin.Kind) (genpin.Pin, bool) {
	p.retained.Add(1)
	return p, kind == genpin.KindAsync
}
func (p *producerPin) Kind() genpin.Kind { return genpin.KindAsync }
func (p *producerPin) Release() {
	if p.releases.Add(1) == 1 {
		close(p.released)
	}
	if p.panicOnRelease {
		panic("private-pin-panic")
	}
}

type reentrantDiscardPanic struct{}

func (reentrantDiscardPanic) Error() string { return "private-discard-panic" }
func (reentrantDiscardPanic) Is(error) bool { panic("must not call methods on panic payload") }

type panickingProducerLogHandler struct {
	slog.Handler
	calls *atomic.Int32
}

func (h panickingProducerLogHandler) Handle(context.Context, slog.Record) error {
	h.calls.Add(1)
	panic("private-logger-panic")
}

//nolint:paralleltest // child changes package-level cancelDrainGrace and default logger
func TestAbandonedProducerReleasesPin(t *testing.T) {
	const child = "AIP_TEST_ABANDONED_PRODUCER"
	for _, mode := range []string{"producer-panic", "discard-panic", "producer-log-panic", "discard-log-panic", "pin-release-panic"} {
		t.Run(mode, func(t *testing.T) {
			if os.Getenv(child) == mode {
				synctest.Test(t, func(t *testing.T) { testAbandonedProducerReleasesPin(t, mode) })
				return
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAbandonedProducerReleasesPin$/^"+mode+"$", "-test.count=1")
			cmd.Env = append(os.Environ(), child+"="+mode)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("abandoned producer child failed: %v\n%s", err, out)
			}
		})
	}
}

func testAbandonedProducerReleasesPin(t *testing.T, mode string) {
	old := cancelDrainGrace
	cancelDrainGrace = 0
	t.Cleanup(func() { cancelDrainGrace = old })

	panicProducer := mode == "producer-panic" || mode == "producer-log-panic"
	panicLog := mode == "producer-log-panic" || mode == "discard-log-panic"
	var logged atomic.Int32
	if panicLog {
		prev := slog.Default()
		slog.SetDefault(slog.New(panickingProducerLogHandler{Handler: prev.Handler(), calls: &logged}))
		t.Cleanup(func() { slog.SetDefault(prev) })
	}
	pin := &producerPin{released: make(chan struct{}), panicOnRelease: mode == "pin-release-panic"}
	ctx, cancel := context.WithCancel(genpin.WithRetainer(t.Context(), pin))
	defer cancel()
	proceed := make(chan struct{})
	started := make(chan struct{})
	returned := make(chan error, 1)
	var discarded atomic.Int32
	go func() {
		_, err := Wait(ctx, &recordingWriter{}, Config{Enabled: true, Interval: time.Hour},
			func(context.Context) (string, error) {
				close(started)
				<-proceed
				if panicProducer {
					panic("private-producer-panic")
				}
				return "owned", nil
			}, func(string) {
				discarded.Add(1)
				if mode != "pin-release-panic" {
					panic(reentrantDiscardPanic{})
				}
			})
		returned <- err
	}()
	<-started
	cancel()
	if err := <-returned; !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait error=%v, want cancellation", err)
	}
	if pin.retained.Load() != 1 || pin.releases.Load() != 0 {
		t.Fatal("producer must retain generation past waiter return")
	}
	close(proceed)
	<-pin.released
	synctest.Wait()
	if panicLog && logged.Load() == 0 {
		t.Error("panicking log handler was not called")
	}
	wantDiscard := int32(1)
	if panicProducer {
		wantDiscard = 0
	}
	if got := discarded.Load(); got != wantDiscard {
		t.Errorf("discard calls = %d, want %d", got, wantDiscard)
	}
	if got := pin.releases.Load(); got != 1 {
		t.Errorf("pin releases = %d, want 1", got)
	}
}
