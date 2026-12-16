package prefixreuse

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
)

const expiryPanicPayload = "private-prefix-expiry-payload"

func expirySubprocess(t *testing.T) bool {
	t.Helper()
	const child = "AIP_TEST_PREFIX_EXPIRY_CHILD"
	if os.Getenv(child) == t.Name() {
		return false
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$")
	cmd.Env = append(os.Environ(), child+"="+t.Name())
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("expiry subprocess: %v\n%s", err, output)
	}
	if bytes.Contains(output, []byte(expiryPanicPayload)) {
		t.Fatal("expiry subprocess exposed panic payload")
	}
	return true
}

func TestStore_WorkerClockPanicRetiresAndDrains(t *testing.T) {
	skipIfRace(t)
	for _, faultRead := range []int{1, 2} {
		name := "sweep-start"
		if faultRead == 2 {
			name = "row-collection"
		}
		t.Run(name, func(t *testing.T) {
			if expirySubprocess(t) {
				return
			}
			synctest.Test(t, func(t *testing.T) {
				var diagnostics bytes.Buffer
				previous := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&diagnostics, nil)))
				t.Cleanup(func() { slog.SetDefault(previous) })
				f := setup(t, nil, 1<<20, 8, time.Hour)
				f.start(t)
				f.seed(t, 1, "history")
				lease := f.acquire(t, 2)
				staged := f.stage(t, 3, "pending")
				before := f.b.Stats()
				clock := f.clock
				reads := 0
				f.clock = func() time.Time {
					reads++
					if reads >= faultRead {
						panic(expiryPanicPayload)
					}
					return clock()
				}
				synctest.Wait()
				<-time.After(time.Second)
				synctest.Wait()
				assertExpiryCold(t, f)
				f.s.RetireALeg(f.scope.ALegID)
				f.s.Retire()
				if got := f.b.Stats(); got != before {
					t.Fatalf("fault invalidated live pins: %+v -> %+v", before, got)
				}
				if f.s.Publish(t.Context(), staged) {
					t.Fatal("faulted worker allowed pending publication")
				}
				f.s.Close()
				if got := lease.CopyHistory(t.Context(), input(2)); got != nil {
					t.Fatalf("fault/Close allowed a new retained read: %q", got)
				}
				lease.Release()
				if got := f.b.Stats(); got != (BudgetStats{}) {
					t.Fatalf("faulted generation leaked charge: %+v", got)
				}
				if reads != faultRead {
					t.Fatalf("terminal cleanup retried failed clock: %d reads, want %d", reads, faultRead)
				}
				log := diagnostics.String()
				if strings.Count(log, "\n") != 1 || !strings.Contains(log, "prefix_reuse_sweep") || strings.Contains(log, expiryPanicPayload) || strings.Contains(log, "panic_stack") || strings.Contains(log, f.scope.Key) || strings.Contains(log, "goroutine ") {
					t.Fatalf("expected one content-free failure record, got %q", log)
				}
			})
		})
	}
}

func TestStore_WorkerPanicUsesConfiguredLogger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var diagnostics bytes.Buffer
		f := setup(t, nil, 1<<20, 8, time.Hour)
		f.s.cfg.Logger = slog.New(slog.NewJSONHandler(&diagnostics, nil))
		f.start(t)
		f.seed(t, 1, "history")
		synctest.Wait()
		f.clock = func() time.Time { panic(expiryPanicPayload) }
		<-time.After(time.Second)
		synctest.Wait()
		f.s.Close()
		if log := diagnostics.String(); strings.Count(log, "\n") != 1 || !strings.Contains(log, "prefix_reuse_sweep") || strings.Contains(log, expiryPanicPayload) || strings.Contains(log, f.scope.Key) {
			t.Fatalf("configured logger did not receive one content-free failure: %q", log)
		}
	})
}

type panickingExpiryHandler struct {
	slog.Handler
	calls atomic.Int64
}

func (h *panickingExpiryHandler) Handle(context.Context, slog.Record) error {
	h.calls.Add(1)
	panic(expiryPanicPayload)
}

func TestStore_WorkerScopePanicReleasesExactPin(t *testing.T) {
	if expirySubprocess(t) {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		handler := &panickingExpiryHandler{Handler: slog.NewTextHandler(&bytes.Buffer{}, nil)}
		previous := slog.Default()
		slog.SetDefault(slog.New(handler))
		t.Cleanup(func() { slog.SetDefault(previous) })
		f := setup(t, nil, 1<<20, 8, time.Hour)
		entered, proceed := make(chan struct{}), make(chan struct{})
		f.alive = func(context.Context, Scope) bool {
			close(entered)
			<-proceed
			panic(expiryPanicPayload)
		}
		f.start(t)
		f.seed(t, 1, "old-reader")
		lease := f.acquire(t, 2)
		synctest.Wait()
		<-time.After(time.Second)
		<-entered
		f.seed(t, 3, "replacement")
		staged := f.stage(t, 4, "pending")
		f.s.RetireALeg(f.scope.ALegID)
		close(proceed)
		synctest.Wait()
		assertExpiryCold(t, f)
		staged.Discard()
		f.s.Close()
		if got := lease.CopyHistory(t.Context(), input(2)); got != nil {
			t.Fatalf("replacement/fault allowed a new retained read: %q", got)
		}
		want := storeBytes + entryBytes + segmentBytes + segmentPtrBytes + int64(len("old-reader")+len(f.scope.Key)+len(f.scope.ALegID)) + leaseBytes
		if got := f.b.Stats(); got != (BudgetStats{Bytes: want, Entries: 1}) {
			t.Fatalf("fault retained something besides live reader: %+v", got)
		}
		lease.Release()
		lease.Release()
		if got := f.b.Stats(); got != (BudgetStats{}) {
			t.Fatalf("callback pin stranded after reader release: %+v", got)
		}
		if got := handler.calls.Load(); got != 1 {
			t.Fatalf("panicking sink invoked %d times, want one", got)
		}
	})
}

func TestStore_ParentCancellationRetiresWithoutClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil, 1<<20, 8, time.Hour)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if !f.s.Start(ctx) {
			t.Fatal("publication refused")
		}
		f.seed(t, 1, "history")
		lease := f.acquire(t, 2)
		staged := f.stage(t, 3, "pending")
		synctest.Wait()
		cancel()
		synctest.Wait()
		assertExpiryCold(t, f)
		if f.s.Publish(t.Context(), staged) {
			t.Fatal("cancelled generation published pending candidate")
		}
		f.s.Close()
		if got := lease.CopyHistory(t.Context(), input(2)); got != nil {
			t.Fatalf("cancellation allowed a new retained read: %q", got)
		}
		lease.Release()
		if got := f.b.Stats(); got != (BudgetStats{}) {
			t.Fatalf("cancelled generation leaked charge: %+v", got)
		}
	})
}

func assertExpiryCold(t *testing.T, f *fixture) {
	t.Helper()
	_ = f.s.Stats()
	if f.s.Start(t.Context()) {
		t.Fatal("terminal generation restarted")
	}
	if lease, ok := f.s.Acquire(t.Context(), input(90)); ok {
		lease.Release()
		t.Fatal("dead worker left lookup eligible")
	}
	if candidate, ok := f.s.StageHistory(t.Context(), input(91), []byte("late")); ok {
		candidate.Discard()
		t.Fatal("dead worker left staging eligible")
	}
}

func TestStore_StageClockPanicDoesNotReserve(t *testing.T) {
	if expirySubprocess(t) {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil, 1<<20, 8, time.Hour)
		f.start(t)
		before := f.b.Stats()
		f.clock = func() time.Time { panic(expiryPanicPayload) }
		err := safety.Call(safety.BoundaryWorker, "prefix_stage_test", func() error {
			f.s.StageHistory(t.Context(), input(1), []byte("history"))
			return nil
		})
		if _, ok := err.(*safety.PanicError); !ok {
			t.Fatalf("clock fault not observed: %v", err)
		}
		if got := f.b.Stats(); got != before {
			t.Fatalf("clock fault stranded reservation: %+v -> %+v", before, got)
		}
		f.s.Retire()
		f.s.Close()
		if got := f.b.Stats(); got != (BudgetStats{}) {
			t.Fatalf("terminal cleanup leaked charge: %+v", got)
		}
	})
}
