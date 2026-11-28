package app_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/terminalwork"
	"github.com/aiproxer/aiproxer/internal/core/terminalwork/app"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

func TestProcessor_TerminalConflictReconcilesPeerCompletion(t *testing.T) {
	for _, tc := range []struct {
		name      string
		invokeErr error
	}{
		{name: "complete"},
		{name: "quarantine", invokeErr: app.ErrInvalidPayload},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
			store := openStore(t, clock)
			const id, peer = "work", "peer"
			const kind = sdk.WorkKindSettleRequestProvider
			seedPending(t, store, clock, sampleRec(id, "source-work", "provider", kind))
			reg := app.NewRegistry()
			if err := reg.Register(&fakeProvider{
				id: "provider", kinds: []sdk.WorkKind{kind}, ver: "1",
				fn: func(ctx context.Context, _ terminalwork.WorkRecord, _ string) error {
					clock.set(clock.Now().Add(time.Minute))
					rows, err := store.ClaimDue(ctx, terminalwork.ClaimDueCommand{
						OwnerID: peer, TTL: time.Minute, Now: clock.Now(), Limit: 1,
					})
					if err != nil {
						return err
					}
					if len(rows) != 1 || rows[0].WorkID != id {
						return errors.New("peer failed to reclaim work")
					}
					return tc.invokeErr
				},
			}); err != nil {
				t.Fatal(err)
			}
			pins := app.NewGenerationPinTracker()
			pin := &countingPin{}
			if !pins.Hold(id, pin, nil) {
				t.Fatal("could not seed generation pin")
			}
			var notifications []sdk.WorkState
			p := newProc(t, store, reg, clock, app.Config{GenerationPins: pins, OnTerminalDone: func(rec terminalwork.WorkRecord) {
				notifications = append(notifications, rec.State)
			}})
			ctx := t.Context()
			if err := p.ProcessDue(ctx); !errors.Is(err, sdk.ErrConflict) {
				t.Fatalf("stale terminal write returned %v, want conflict", err)
			}
			assertProcessorRow(t, store, id, sdk.WorkStateClaimed, "")
			if pins.Len() != 1 || pin.releases.Load() != 0 || len(notifications) != 0 {
				t.Fatal("peer claim lost generation ownership before completion")
			}
			if err := store.Complete(ctx, terminalwork.CompleteCommand{
				WorkID: id, ExpectedOwnerID: peer, Now: clock.Now(),
			}); err != nil {
				t.Fatal(err)
			}
			clock.set(clock.Now().Add(time.Second))
			for range 2 {
				if err := p.ProcessDue(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if pins.Len() != 0 || pin.releases.Load() != 1 || len(notifications) != 1 || notifications[0] != sdk.WorkStateCompleted {
				t.Fatalf("peer completion left pins=%d releases=%d notifications=%v", pins.Len(), pin.releases.Load(), notifications)
			}
		})
	}
}

func TestProcessor_PollLogsRenewFailureWithSafeWorkID(t *testing.T) {
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	base := openStore(t, clock)
	store := &renewFailStore{WorkStore: base}
	store.failRenew.Store(true)
	const id = "noncanonical-work-id"
	const kind = sdk.WorkKindSettleRequestProvider
	seedPending(t, base, clock, sampleRec(id, "source-work", "provider", kind))
	reg := app.NewRegistry()
	if err := reg.Register(&fakeProvider{
		id: "provider", kinds: []sdk.WorkKind{kind}, ver: "1",
		fn: func(ctx context.Context, _ terminalwork.WorkRecord, _ string) error {
			<-ctx.Done()
			return ctx.Err()
		},
	}); err != nil {
		t.Fatal(err)
	}
	ticks, pulse := make(chan struct{}, 1), make(chan struct{}, 1)
	ticks <- struct{}{}
	close(ticks)
	pulse <- struct{}{}
	p := newProc(t, store, reg, clock, app.Config{TickC: ticks, RenewPulse: pulse})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := p.Run(ctx); err != nil {
		t.Fatal(err)
	}
	assertProcessorRow(t, base, id, sdk.WorkStateClaimed, "")
	output := log.String()
	if !strings.Contains(output, "code=claim_renew_failed") ||
		!strings.Contains(output, "work_id_hash=1a7f68dbab2eb137641ae2d4e35883b5") {
		t.Errorf("expected a classified renewal log with hashed work ID, got %s", output)
	}
	if strings.Contains(output, id) || strings.Contains(output, "lease lost") {
		t.Error("renewal diagnostics exposed a raw work ID or store error")
	}
}

func TestProcessor_InvocationContextCanceledWithoutRenewal(t *testing.T) {
	t.Parallel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	store := openStore(t, clock)
	const kind = sdk.WorkKindSettleRequestProvider
	seedPending(t, store, clock, sampleRec("work", "source-work", "provider", kind))
	reg := app.NewRegistry()
	var invokeCtx context.Context
	if err := reg.Register(&fakeProvider{
		id: "provider", kinds: []sdk.WorkKind{kind}, ver: "1",
		fn: func(ctx context.Context, _ terminalwork.WorkRecord, _ string) error {
			invokeCtx = ctx
			return ctx.Err()
		},
	}); err != nil {
		t.Fatal(err)
	}
	p := newProc(t, store, reg, clock, app.Config{})
	ctx := t.Context()
	if err := p.ProcessDue(ctx); err != nil {
		t.Fatal(err)
	}
	assertProcessorRow(t, store, "work", sdk.WorkStateCompleted, "")
	if invokeCtx == nil || invokeCtx.Err() != context.Canceled {
		t.Error("provider invocation context remained live after claim completion")
	}
	if err := ctx.Err(); err != nil {
		t.Fatalf("batch context was canceled: %v", err)
	}
}
