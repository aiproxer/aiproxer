package app_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/terminalwork"
	"github.com/aiproxer/aiproxer/internal/core/terminalwork/app"
	"github.com/aiproxer/aiproxer/internal/infra/db"
	"github.com/aiproxer/aiproxer/internal/infra/terminalwork/workstore"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
	"github.com/uptrace/bun"
)

const (
	commitCrashEnv = "AIP_TEST_CS12_COMMIT_CRASH"
	commitDBEnv    = "AIP_TEST_CS12_COMMIT_DB"
	commitExit     = 71
	commitWorkID   = "commit-crash"
	commitKey      = "source-commit-crash"
)

func TestProcessor_DurableRecoveryAcrossProcessExit(t *testing.T) {
	// Serialize subprocess I/O with the package-wide goroutine leak check.
	for _, phase := range []string{"before", "after"} {
		t.Run(phase, func(t *testing.T) {
			clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
			if os.Getenv(commitCrashEnv) == phase {
				crashDuringCompletion(t, phase, clock)
				return
			}
			// One budget covers child re-exec, DB reopen, and replay: on a
			// loaded windows-latest runner that exceeds 20s before the
			// fault point is reached.
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			path := filepath.Join(t.TempDir(), "terminal.db")
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProcessor_DurableRecoveryAcrossProcessExit$/^"+phase+"$", "-test.v")
			cmd.Env = append(os.Environ(), commitCrashEnv+"="+phase, commitDBEnv+"="+path)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != commitExit {
				t.Fatalf("child missed the commit fault point: %v\n%s", err, out)
			}

			store, sql := openProcessorCrashDB(t, path, clock)
			row, err := store.GetByWorkID(ctx, commitWorkID)
			if err != nil {
				t.Fatal(err)
			}
			want := sdk.WorkStateCompleted
			if phase == "before" {
				want = sdk.WorkStateClaimed
				if row.Lease.OwnerID != "worker-1" || row.Lease.ExpiresAt != clock.Now().Add(time.Minute) {
					t.Fatalf("precommit crash lost the lease fence: %+v", row.Lease)
				}
			}
			if row.State != want {
				t.Fatalf("reopened durable state=%s, want %s", row.State, want)
			}
			reg, provider := processorCrashProvider(t, sql)
			p, err := app.NewProcessor(store, reg, app.Config{OwnerID: "worker-after-restart", ClaimTTL: time.Minute, Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			if err := p.ProcessDue(ctx); err != nil || provider.callCount() != 0 {
				t.Fatalf("work was sent before a reclaim was due: calls=%d, err=%v", provider.callCount(), err)
			}
			clock.set(clock.Now().Add(time.Minute))
			if err := p.ProcessDue(ctx); err != nil {
				t.Fatal(err)
			}
			calls := provider.callKeys()
			if (phase == "before" && (len(calls) != 1 || calls[0] != "v1:"+commitKey)) || (phase == "after" && len(calls) != 0) {
				t.Fatalf("unexpected replay after %s commit fault: %v", phase, calls)
			}
			row, err = store.GetByWorkID(ctx, commitWorkID)
			if err != nil || row.State != sdk.WorkStateCompleted || row.Error.Code != "" {
				t.Fatalf("recovery did not converge to completed: state=%s code=%q err=%v", row.State, row.Error.Code, err)
			}
			var count int
			if err := sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM test_effects`).Scan(&count); err != nil || count != 1 {
				t.Fatalf("provider effect count=%d, want 1; err=%v", count, err)
			}
		})
	}
}

type commitCrashStore struct {
	*workstore.DurableStore
	phase string
}

func (s commitCrashStore) Complete(ctx context.Context, cmd terminalwork.CompleteCommand) error {
	if s.phase == "after" {
		if err := s.DurableStore.Complete(ctx, cmd); err != nil {
			return err
		}
	}
	os.Exit(commitExit)
	return nil
}

func crashDuringCompletion(t *testing.T, phase string, clock *manualClock) {
	t.Helper()
	ctx := t.Context()
	store, sql := openProcessorCrashDB(t, os.Getenv(commitDBEnv), clock)
	if _, err := sql.ExecContext(ctx, `CREATE TABLE test_effects (source_key TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	reg, _ := processorCrashProvider(t, sql)
	seedProcessorCrashIntent(ctx, t, store, clock)
	p := newProc(t, commitCrashStore{store, phase}, reg, clock, app.Config{})
	t.Fatalf("expected abrupt exit at %s commit, ProcessDue returned %v", phase, p.ProcessDue(ctx))
}

func openProcessorCrashDB(t *testing.T, path string, clock *manualClock) (*workstore.DurableStore, *bun.DB) {
	t.Helper()
	sql, err := db.OpenSQLiteBun(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sql.Close() })
	store, err := workstore.NewDurableStore(t.Context(), sql, workstore.DurableConfig{StoreID: commitWorkID, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	return store, sql
}

func processorCrashProvider(t *testing.T, sql *bun.DB) (*app.Registry, *fakeProvider) {
	t.Helper()
	provider := &fakeProvider{id: "crash-provider", ver: "1", kinds: []sdk.WorkKind{sdk.WorkKindSettleRequestProvider}, fn: func(ctx context.Context, _ terminalwork.WorkRecord, key string) error {
		_, err := sql.ExecContext(ctx, `INSERT OR IGNORE INTO test_effects (source_key) VALUES (?)`, key)
		return err
	}}
	reg := app.NewRegistry()
	if err := reg.Register(provider); err != nil {
		t.Fatal(err)
	}
	return reg, provider
}

type processorLeaseFaultStore struct {
	*workstore.DurableStore
	panicComplete bool
	panicRenew    bool
}

func (s *processorLeaseFaultStore) Complete(ctx context.Context, cmd terminalwork.CompleteCommand) error {
	if s.panicComplete {
		s.panicComplete = false
		panic("pre-commit failure")
	}
	return s.DurableStore.Complete(ctx, cmd)
}

func (s *processorLeaseFaultStore) RenewClaim(ctx context.Context, cmd terminalwork.RenewClaimCommand) error {
	if s.panicRenew {
		panic("renewal failure")
	}
	return s.DurableStore.RenewClaim(ctx, cmd)
}

func processorPhaseContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(t.Context(), 5*time.Second)
}

func TestProcessor_AmbiguousWriteTracksPeerCompletionAfterReclaim(t *testing.T) {
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	base, sql := openProcessorCrashDB(t, filepath.Join(t.TempDir(), "terminal.db"), clock)
	if _, err := sql.ExecContext(t.Context(), "CREATE TABLE test_effects (source_key TEXT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	reg, provider := processorCrashProvider(t, sql)
	seedProcessorCrashIntent(t.Context(), t, base, clock)
	store := &processorLeaseFaultStore{DurableStore: base, panicComplete: true}
	pins := app.NewGenerationPinTracker()
	clears, callbacks := 0, 0
	if !pins.Hold(commitWorkID, nil, func() { clears++ }) {
		t.Fatal("seed pin")
	}
	p := newProc(t, store, reg, clock, app.Config{GenerationPins: pins, OnTerminalDone: func(terminalwork.WorkRecord) { callbacks++ }})
	ctx, cancel := processorPhaseContext(t)
	mustProcessorPanic(t, p.ProcessDue(ctx))
	cancel()
	clock.set(clock.Now().Add(time.Minute))
	provider.fn = func(ctx context.Context, rec terminalwork.WorkRecord, _ string) error {
		clock.set(clock.Now().Add(time.Minute))
		peer, err := base.ClaimDue(ctx, terminalwork.ClaimDueCommand{OwnerID: "peer", TTL: time.Minute, Now: clock.Now(), Limit: 1})
		if err != nil {
			return err
		}
		if len(peer) != 1 || peer[0].WorkID != rec.WorkID {
			return errors.New("peer failed to reclaim")
		}
		return base.Complete(ctx, terminalwork.CompleteCommand{WorkID: rec.WorkID, ExpectedOwnerID: "peer", Now: clock.Now()})
	}
	ctx, cancel = processorPhaseContext(t)
	err := p.ProcessDue(ctx)
	cancel()
	if !errors.Is(err, workstore.ErrConflict) {
		t.Fatalf("wanted stale complete conflict, got %v", err)
	}
	for range 2 {
		ctx, cancel := processorPhaseContext(t)
		err := p.ProcessDue(ctx)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
	row, err := base.GetByWorkID(t.Context(), commitWorkID)
	if err != nil || row.State != sdk.WorkStateCompleted {
		t.Fatalf("state=%s err=%v", row.State, err)
	}
	if pins.Len() != 0 || clears != 1 || callbacks != 1 {
		t.Fatalf("completed SQLite row stranded original ownership: pins=%d clears=%d callbacks=%d", pins.Len(), clears, callbacks)
	}
}

func TestProcessor_RenewPanicPreservesPeerClaimWithSameOwnerID(t *testing.T) {
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	base, sql := openProcessorCrashDB(t, filepath.Join(t.TempDir(), "terminal.db"), clock)
	reg, provider := processorCrashProvider(t, sql)
	seedProcessorCrashIntent(t.Context(), t, base, clock)
	store := &processorLeaseFaultStore{DurableStore: base, panicRenew: true}
	pulse, entered := make(chan struct{}), make(chan struct{})
	provider.fn = func(ctx context.Context, _ terminalwork.WorkRecord, _ string) error {
		close(entered)
		<-ctx.Done()
		return nil
	}
	pins := app.NewGenerationPinTracker()
	clears := 0
	if !pins.Hold(commitWorkID, nil, func() { clears++ }) {
		t.Fatal("seed pin")
	}
	p := newProc(t, store, reg, clock, app.Config{RenewPulse: pulse, GenerationPins: pins})
	ctx, cancel := processorPhaseContext(t)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.ProcessDue(ctx) }()
	awaitProcessorSignal(ctx, t, entered)
	clock.set(clock.Now().Add(time.Minute))
	peerCtx, peerCancel := processorPhaseContext(t)
	peer, err := base.ClaimDue(peerCtx, terminalwork.ClaimDueCommand{OwnerID: "worker-1", TTL: time.Minute, Now: clock.Now(), Limit: 1})
	peerCancel()
	if err != nil || len(peer) != 1 {
		t.Fatalf("peer claim count=%d err=%v", len(peer), err)
	}
	sendProcessorPulse(ctx, t, pulse)
	select {
	case err := <-done:
		mustProcessorPanic(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	row, err := base.GetByWorkID(t.Context(), commitWorkID)
	if err != nil {
		t.Fatal(err)
	}
	if row.State != sdk.WorkStateClaimed || row.Lease != peer[0].Lease {
		t.Fatalf("stale worker rewrote live peer claim: state=%s code=%s", row.State, row.Error.Code)
	}
	if pins.Len() != 1 || clears != 0 {
		t.Fatal("renewal failure released ownership before terminal state")
	}
	completeCtx, completeCancel := processorPhaseContext(t)
	err = base.Complete(completeCtx, terminalwork.CompleteCommand{WorkID: commitWorkID, ExpectedOwnerID: peer[0].Lease.OwnerID, Now: clock.Now()})
	completeCancel()
	if err != nil {
		t.Fatal(err)
	}
	clock.set(clock.Now().Add(time.Second))
	for range 2 {
		phaseCtx, phaseCancel := processorPhaseContext(t)
		err := p.ProcessDue(phaseCtx)
		phaseCancel()
		if err != nil {
			t.Fatal(err)
		}
	}
	if pins.Len() != 0 || clears != 1 {
		t.Fatalf("peer completion did not release original ownership exactly once: pins=%d clears=%d", pins.Len(), clears)
	}
}

func seedProcessorCrashIntent(ctx context.Context, t *testing.T, base *workstore.DurableStore, clock *manualClock) {
	t.Helper()
	rec := sampleRec(commitWorkID, commitKey, "crash-provider", sdk.WorkKindSettleRequestProvider)
	if err := base.AppendIntent(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if err := base.PromotePending(ctx, terminalwork.PromotePendingCommand{WorkID: commitWorkID, Now: clock.Now()}); err != nil {
		t.Fatal(err)
	}
}
