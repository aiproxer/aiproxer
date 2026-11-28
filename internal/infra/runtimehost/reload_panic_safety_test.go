package runtimehost_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
)

type panicDuringErrorFormatting struct{}

func (panicDuringErrorFormatting) Error() string { panic("secondary diagnostic fault") }

func TestManagerRetire_PanicDiagnosticContainsNoPayload(t *testing.T) {
	t.Parallel()
	const marker = "private configuration value"
	for name, payload := range map[string]any{"error": panicDuringErrorFormatting{}, "string": marker} {
		t.Run(name, func(t *testing.T) {
			m := runtimehost.NewManager(3, nil)
			g := m.PrepareOwned("retire", &ledgerOwned{quiesceFn: func(context.Context) error { panic(payload) }})
			mustPublish(t, m, g)
			m.BeginShutdown()
			m.DetachActive()

			status, err := m.RetireGeneration(t.Context(), g)
			if _, ok := errors.AsType[*safety.PanicError](err); !ok || strings.Contains(err.Error(), marker) {
				t.Fatalf("want sanitized panic error, got %v", err)
			}
			if status.Outcome != runtimehost.LifecycleOutcomeQuiesceFailed || g.Lifecycle() != runtimehost.GenClosed {
				t.Fatalf("retirement did not finish cleanup: %v, %v", status.Outcome, g.Lifecycle())
			}
		})
	}
}

func TestGeneration_DiscardRetriesPanickingCloser(t *testing.T) {
	t.Parallel()
	m := runtimehost.NewManager(3, nil)
	var calls int
	g := m.PrepareOwned("discard", &ledgerOwned{closeFn: func() error {
		calls++
		if calls == 1 {
			panic(panicDuringErrorFormatting{})
		}
		return nil
	}})

	if _, ok := errors.AsType[*safety.PanicError](g.Discard()); !ok {
		t.Fatal("first discard should report an isolated panic")
	}
	if err := g.Discard(); err != nil || calls != 2 {
		t.Fatalf("retry must run the still-owned closer: err=%v calls=%d", err, calls)
	}
}

func TestManagerPublish_RejectedCandidateCleanupIsRetriedAtShutdown(t *testing.T) {
	t.Parallel()
	m := runtimehost.NewManager(0, nil)
	mustPublish(t, m, m.Prepare("current"))
	var calls int
	g := m.PrepareOwned("rejected", &ledgerOwned{closeFn: func() error {
		calls++
		if calls == 1 {
			panic(panicDuringErrorFormatting{})
		}
		return nil
	}})
	err := m.Publish(g)
	if _, ok := errors.AsType[*safety.PanicError](err); !ok || !errors.Is(err, runtimehost.ErrRetentionBlocked) {
		t.Fatalf("want both rejection and isolated cleanup failure, got %v", err)
	}
	if err := m.ShutdownDetached(t.Context()); err != nil || calls != 2 || m.HasOpenGenerations() {
		t.Fatalf("shutdown failed to finish retained discard: err=%v calls=%d open=%v", err, calls, m.HasOpenGenerations())
	}
}
