package app_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/snapshotgen"
	"github.com/aiproxer/aiproxer/internal/core/terminalwork"
	"github.com/aiproxer/aiproxer/internal/core/terminalwork/app"
	"github.com/aiproxer/aiproxer/internal/infra/terminalwork/workstore"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/genpin"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

const ambiguousPanicPayload = "cs16 private panic payload"

func TestAmbiguousAppend_PanicIsolation(t *testing.T) {
	const child = "AIP_TEST_CS16_AMBIGUOUS_CHILD"
	for _, tc := range []struct {
		name       string
		run        func(*testing.T)
		operations []string
	}{
		{"wait", testAmbiguousAppendWaitPanic, []string{"terminal_intent_retry_wait"}},
		{"promotion_and_resolution", testAmbiguousAppendPromotionAndResolutionPanics, []string{"terminal_intent_promote", "terminal_intent_executable_resolved"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if os.Getenv(child) == tc.name {
				synctest.Test(t, tc.run)
				return
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAmbiguousAppend_PanicIsolation$/^"+tc.name+"$", "-test.v")
			cmd.Env = append(os.Environ(), child+"="+tc.name)
			out, err := cmd.CombinedOutput()
			if err != nil || strings.Contains(string(out), ambiguousPanicPayload) {
				t.Fatalf("worker subprocess: %v\n%s", err, strings.ReplaceAll(string(out), ambiguousPanicPayload, "[REDACTED]"))
			}
			for _, op := range tc.operations {
				if !strings.Contains(string(out), "operation="+op) {
					t.Errorf("missing panic diagnostic for %s\n%s", op, out)
				}
			}
		})
	}
}

func testAmbiguousAppendWaitPanic(t *testing.T) {
	store := &controllableAmbiguousStore{}
	unknown, healthy := sampleRecord("unknown"), sampleRecord("healthy")
	unknown.State, healthy.State = sdk.WorkStateCompleted, sdk.WorkStateCompleted
	store.setLookup(func(_ context.Context, id string) (terminalwork.WorkRecord, bool, error) {
		return healthy, id == healthy.WorkID, nil
	})
	r := newTestReconciler(t, store, app.NewGenerationPinTracker(), app.AmbiguousAppendReconcilerConfig{
		RetryMin: time.Second, RetryMax: time.Second,
		After: func(context.Context, time.Duration) error { panic(ambiguousPanicPayload) },
	})

	take := func(rec terminalwork.WorkRecord) *countingPin {
		t.Helper()
		rec.State = sdk.WorkStateIntent
		pin := &countingPin{}
		if err := r.Take(t.Context(), app.AmbiguousAppend{Record: rec, Pin: pin}); err != nil {
			t.Fatal(err)
		}
		return pin
	}
	owner := take(unknown)
	synctest.Wait()
	duplicate, unrelated := take(unknown), take(healthy)
	synctest.Wait()
	if duplicate.releases.Load() != 1 || unrelated.releases.Load() != 1 {
		t.Fatal("duplicate pin or unrelated terminal work did not drain")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := r.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown with unknown work: %v", err)
	}
	if r.Pending() != 1 || owner.releases.Load() != 0 || store.appendCalls.Load() != 2 {
		t.Fatalf("wait lost ownership or skipped backoff: pending=%d releases=%d appends=%d",
			r.Pending(), owner.releases.Load(), store.appendCalls.Load())
	}

	store.setLookup(func(context.Context, string) (terminalwork.WorkRecord, bool, error) {
		return unknown, true, nil
	})
	ctx, finish := context.WithTimeout(t.Context(), 2*time.Second)
	defer finish()
	if err := r.Shutdown(ctx); err != nil {
		t.Fatalf("join after positive lookup: %v", err)
	}
	if r.Pending() != 0 || owner.releases.Load() != 1 || duplicate.releases.Load() != 1 {
		t.Fatal("terminal readback did not release each candidate exactly once")
	}
}

func testAmbiguousAppendPromotionAndResolutionPanics(t *testing.T) {
	backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "promote-panic"})
	if err != nil {
		t.Fatal(err)
	}
	store := &controllableAmbiguousStore{inner: backing}
	store.setPromote(func(ctx context.Context, cmd terminalwork.PromotePendingCommand) error {
		if store.promoteCalls.Load() > 1 {
			if err := backing.PromotePending(ctx, cmd); err != nil {
				return err
			}
		}
		panic(ambiguousPanicPayload)
	})
	pins := app.NewGenerationPinTracker()
	gen := &snapshotgen.ExecutableGeneration{ID: 11, Version: "v1"}
	var binds atomic.Int32
	r := newTestReconciler(t, store, pins, app.AmbiguousAppendReconcilerConfig{
		RetryMin: time.Second, RetryMax: time.Second,
		ExecutablePending: countingExecutableBinder{inner: executableBinder{gen: gen}, calls: &binds},
	})
	unavailable := &controllableAmbiguousStore{}
	svc := app.NewIntentService(intentStoreAdapter{unavailable}, app.IntentServiceConfig{Pins: pins, AmbiguousHandoff: r})
	var first, second int
	take := func(resolve func()) *countingPin {
		t.Helper()
		pin := &countingPin{}
		ctx := genpin.WithRetainer(t.Context(), &staticRetainer{inst: "i", id: "11", pin: pin})
		ctx = app.WithExecutableResolution(ctx, func() func() { return resolve })
		if err := svc.AcceptSettleFailure(ctx, settleInput("req-promote-panic", "a")); !errors.Is(err, app.ErrDurablePending) {
			t.Fatalf("durable handoff: %v", err)
		}
		return pin
	}
	owner := take(func() {
		first++
		panic(ambiguousPanicPayload)
	})
	synctest.Wait()
	duplicate := take(func() { second++ })
	if r.Pending() != 1 || pins.Len() != 1 || owner.releases.Load() != 0 || first != 0 || second != 0 {
		t.Fatal("unconfirmed promotion lost ownership or ran resolution callbacks")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := r.Shutdown(ctx); err != nil {
		t.Fatalf("join after promotion readback: %v", err)
	}
	if r.Pending() != 0 || store.promoteCalls.Load() != 2 || binds.Load() != 1 || first != 1 || second != 1 {
		t.Fatalf("promotion did not resolve once: pending=%d promotes=%d binds=%d callbacks=%d,%d",
			r.Pending(), store.promoteCalls.Load(), binds.Load(), first, second)
	}
	pins.MarkTerminal(listOneWorkID(t, backing))
	if owner.releases.Load() != 1 || duplicate.releases.Load() != 1 || gen.PendingWorkCount() != 0 {
		t.Fatal("terminal ownership did not release each candidate and the executable hold exactly once")
	}
}

type pendingBinderFunc func(string, terminalwork.BoundVersions) (func(), bool)

func (f pendingBinderFunc) Bind(id string, versions terminalwork.BoundVersions) (func(), bool) {
	return f(id, versions)
}

func TestAmbiguousAppend_BindPanicRetainsCandidateUntilRetry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "bind-panic"})
		if err != nil {
			t.Fatal(err)
		}
		store := &controllableAmbiguousStore{inner: backing}
		pins := app.NewGenerationPinTracker()
		var calls, releases int
		r := newTestReconciler(t, store, pins, app.AmbiguousAppendReconcilerConfig{
			RetryMin: time.Second, RetryMax: time.Second,
			ExecutablePending: pendingBinderFunc(func(string, terminalwork.BoundVersions) (func(), bool) {
				calls++
				if calls == 1 {
					panic(ambiguousPanicPayload)
				}
				return func() { releases++ }, true
			}),
		})
		rec, pin := sampleRecord("bind-panic"), &countingPin{}
		if err := r.Take(t.Context(), app.AmbiguousAppend{Record: rec, Pin: pin}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if pin.releases.Load() != 0 || store.promoteCalls.Load() != 0 || r.Pending() != 1 {
			t.Fatal("failed binding released the candidate or attempted to promote it")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if err := r.Shutdown(ctx); err != nil {
			t.Fatalf("healthy retry did not join: %v", err)
		}
		if calls != 2 || store.promoteCalls.Load() != 1 || r.Pending() != 0 {
			t.Fatalf("retry: %d binds, %d promotions, %d pending", calls, store.promoteCalls.Load(), r.Pending())
		}
		pins.MarkTerminal(rec.WorkID)
		if releases != 1 || pin.releases.Load() != 1 {
			t.Fatal("terminal transition did not release both resources exactly once")
		}
	})
}
