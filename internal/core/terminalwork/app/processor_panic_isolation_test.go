package app_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/terminalwork"
	"github.com/aiproxer/aiproxer/internal/core/terminalwork/app"
	"github.com/aiproxer/aiproxer/internal/infra/terminalwork/workstore"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

const processorPanicSecret = "TERMINALWORK_PRIVATE_PANIC_PAYLOAD"

// CS12: a claim or worker panic cannot kill the process, strand independent
// work, or turn an unconfirmed outcome into a terminal notification.
func TestProcessor_PanicIsolation(t *testing.T) {
	// Serialize subprocess I/O with the package-wide goroutine leak check.
	for _, mode := range []string{"claim", "resolve", "invoke", "renew", "renew_ticker", "renew_stop", "complete", "committed", "committed_lookup", "retry", "quarantine", "quarantine_committed", "cleanup", "metrics", "tick", "run", "poll"} {
		t.Run(mode, func(t *testing.T) {
			const child = "AIP_TEST_CS12_CHILD"
			if os.Getenv(child) == mode {
				testProcessorPanicIsolation(t, mode)
				return
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProcessor_PanicIsolation$/^"+mode+"$", "-test.v")
			cmd.Env = append(os.Environ(), child+"="+mode)
			out, err := cmd.CombinedOutput()
			if err != nil || strings.Contains(string(out), processorPanicSecret) {
				t.Fatalf("worker subprocess: %v\n%s", err, strings.ReplaceAll(string(out), processorPanicSecret, "[REDACTED]"))
			}
		})
	}
}

type processorFaultStore struct {
	*workstore.MemoryStore
	mode         string
	armed        atomic.Bool
	lookupFault  atomic.Bool
	claimFault   chan struct{}
	beforeLookup func(string)
}

func (s *processorFaultStore) fault(op string) {
	if s.mode == op && s.armed.Swap(false) {
		if op == "claim" && s.claimFault != nil {
			close(s.claimFault)
		}
		panic(processorPanicSecret)
	}
}

func (s *processorFaultStore) ClaimDue(ctx context.Context, cmd terminalwork.ClaimDueCommand) ([]terminalwork.WorkRecord, error) {
	s.fault("claim")
	rows, err := s.MemoryStore.ClaimDue(ctx, cmd)
	if err == nil {
		s.fault("claim_committed")
	}
	return rows, err
}

func (s *processorFaultStore) RenewClaim(ctx context.Context, cmd terminalwork.RenewClaimCommand) error {
	s.fault("renew")
	return s.MemoryStore.RenewClaim(ctx, cmd)
}

func (s *processorFaultStore) Complete(ctx context.Context, cmd terminalwork.CompleteCommand) error {
	s.fault("complete_any")
	if cmd.WorkID != "fault" {
		return s.MemoryStore.Complete(ctx, cmd)
	}
	s.fault("complete")
	if err := s.MemoryStore.Complete(ctx, cmd); err != nil {
		return err
	}
	s.fault("committed")
	s.fault("committed_lookup")
	return nil
}

func (s *processorFaultStore) LookupIntent(ctx context.Context, id string) (terminalwork.WorkRecord, bool, error) {
	if s.beforeLookup != nil {
		s.beforeLookup(id)
	}
	if id == "fault" && s.mode == "committed_lookup" && s.lookupFault.Swap(false) {
		panic(processorPanicSecret)
	}
	return s.MemoryStore.LookupIntent(ctx, id)
}

func (s *processorFaultStore) ScheduleRetry(ctx context.Context, cmd terminalwork.ScheduleRetryCommand) error {
	s.fault("retry")
	if err := s.MemoryStore.ScheduleRetry(ctx, cmd); err != nil {
		return err
	}
	s.fault("retry_committed")
	return nil
}

func (s *processorFaultStore) Quarantine(ctx context.Context, cmd terminalwork.QuarantineCommand) error {
	s.fault("quarantine")
	if err := s.MemoryStore.Quarantine(ctx, cmd); err != nil {
		return err
	}
	s.fault("quarantine_committed")
	return nil
}

type faultTicker struct {
	stops atomic.Int32
	ch    <-chan time.Time
}

func (t *faultTicker) C() <-chan time.Time {
	if t.ch == nil {
		panic(processorPanicSecret)
	}
	return t.ch
}

func (t *faultTicker) Stop() {
	t.stops.Add(1)
	if t.ch != nil {
		panic(processorPanicSecret)
	}
}

type faultProcessMetrics struct{ transitions, refreshes atomic.Int32 }

func (m *faultProcessMetrics) ObserveTransition(string, string, string) {
	m.transitions.Add(1)
	panic(processorPanicSecret)
}

func (m *faultProcessMetrics) RefreshAfterBatch(context.Context) {
	m.refreshes.Add(1)
	panic(processorPanicSecret)
}

type faultResolver func() (app.EffectProvider, error)

func (f faultResolver) Resolve(string, string, string, sdk.WorkKind) (app.EffectProvider, error) {
	return f()
}

func mustProcessorPanic(t *testing.T, err error) {
	t.Helper()
	var pe *safety.PanicError
	if !errors.As(err, &pe) || pe.Boundary() != safety.BoundaryWorker || pe.Operation() == "" || strings.Contains(err.Error(), processorPanicSecret) {
		t.Fatalf("want a typed, sanitized worker panic, got %v", err)
	}
}

func testProcessorPanicIsolation(t *testing.T, mode string) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	base := openStore(t, clock)
	store := &processorFaultStore{MemoryStore: base, mode: mode}
	store.armed.Store(true)
	store.lookupFault.Store(true)
	const kind = sdk.WorkKindSettleRequestProvider
	const id = "fault"
	entered := make(chan struct{})
	pulse := make(chan struct{})
	effects := make(map[string]struct{})
	fault := &fakeProvider{id: "fault-provider", kinds: []sdk.WorkKind{kind}, ver: "1", fn: func(ctx context.Context, _ terminalwork.WorkRecord, key string) error {
		switch mode {
		case "invoke":
			if _, applied := effects[key]; !applied {
				effects[key] = struct{}{}
				panic(processorPanicSecret)
			}
			return nil
		case "retry":
			return app.ErrProviderTimeout
		case "quarantine", "quarantine_committed":
			return app.ErrInvalidPayload
		case "renew":
			close(entered)
			<-ctx.Done()
			// Even a provider that reports success must not be completed after lost renewal.
			return nil
		default:
			return nil
		}
	}}
	healthy := &fakeProvider{id: "healthy-provider", kinds: []sdk.WorkKind{kind}, ver: "1"}
	reg := app.NewRegistry()
	for _, prov := range []*fakeProvider{fault, healthy} {
		if err := reg.Register(prov); err != nil {
			t.Fatal(err)
		}
	}
	pins := app.NewGenerationPinTracker()
	var releases, clears, callbacks atomic.Int32
	if !pins.Hold(id, panicPin{releases: &releases, boom: mode == "cleanup"}, func() { clears.Add(1) }) {
		t.Fatal("could not seed generation ownership")
	}
	cfg := app.Config{ClaimLimit: 2, GlobalMax: 1, PerProviderMax: 1, GenerationPins: pins, OnTerminalDone: func(rec terminalwork.WorkRecord) {
		if mode == "cleanup" && rec.WorkID == id {
			panic(processorPanicSecret)
		}
	}}
	row := sampleRec(id, "source-fault", fault.id, kind)
	ticker := &faultTicker{}
	metrics := &faultProcessMetrics{}
	if mode == "resolve" {
		row.Versions.RuntimeInstanceID, row.Versions.RuntimeGenerationID = "test-instance", "test-generation"
		cfg.GenerationResolver = faultResolver(func() (app.EffectProvider, error) { panic(processorPanicSecret) })
	}
	switch mode {
	case "renew":
		cfg.RenewPulse = pulse
	case "renew_ticker", "renew_stop":
		cfg.RenewInterval = time.Second
		if mode == "renew_stop" {
			ticker.ch = make(chan time.Time)
		}
		var made atomic.Bool
		cfg.NewTicker = func(time.Duration) app.Ticker {
			if !made.Swap(true) {
				return ticker
			}
			return &manualTicker{ch: make(chan time.Time), stopped: make(chan struct{})}
		}
		// Only the fault row is due for the first ticker; a later pass proves it released its slot.
		cfg.ClaimLimit = 1
	case "metrics":
		cfg.Metrics = metrics
	case "tick":
		cfg.TickInterval = time.Second
		cfg.NewTicker = func(time.Duration) app.Ticker { return ticker }
	case "run":
		cfg.TickInterval = time.Second
		cfg.NewTicker = func(time.Duration) app.Ticker { panic(processorPanicSecret) }
	case "poll":
		store.mode = "claim"
		store.claimFault = make(chan struct{})
		cfg.TickC = pulse
	}
	seedPending(t, base, clock, row)
	tickerFault := mode == "renew_ticker" || mode == "renew_stop"
	if !tickerFault {
		seedPending(t, base, clock, sampleRec("healthy", "source-healthy", healthy.id, kind))
	}
	p := newProc(t, store, reg, clock, cfg)
	finished := make(chan struct{}, 1)
	p.AddOnTerminalDone(func(rec terminalwork.WorkRecord) {
		if rec.WorkID == id {
			callbacks.Add(1)
		}
		if rec.WorkID == "healthy" {
			finished <- struct{}{}
		}
	})

	switch mode {
	case "tick", "run":
		if err := p.Start(ctx); err != nil {
			t.Fatal(err)
		}
		// Let the worker exit on its own, not on Shutdown cancellation.
		for p.Running() {
			select {
			case <-ctx.Done():
				t.Fatal("Run did not stop after its ticker failed")
			default:
				runtime.Gosched()
			}
		}
		mustProcessorPanic(t, p.Shutdown(ctx))
		if mode == "tick" && ticker.stops.Load() != 1 {
			t.Fatalf("ticker stops=%d, want 1", ticker.stops.Load())
		}
		return
	case "poll":
		if err := p.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := p.Shutdown(ctx); err != nil {
				t.Error(err)
			}
		}()
		sendProcessorPulse(ctx, t, pulse)
		awaitProcessorSignal(ctx, t, store.claimFault)
		sendProcessorPulse(ctx, t, pulse)
		awaitProcessorSignal(ctx, t, finished)
		assertProcessorRow(t, base, "healthy", sdk.WorkStateCompleted, "")
		return
	}

	var err error
	if mode == "renew" {
		result := make(chan error, 1)
		go func() { result <- p.ProcessDue(ctx) }()
		awaitProcessorSignal(ctx, t, entered)
		// With one global slot, only the fault row can be renewing here.
		sendProcessorPulse(ctx, t, pulse)
		select {
		case err = <-result:
		case <-ctx.Done():
			t.Fatal("claim owner did not join after renew panic")
		}
	} else {
		err = p.ProcessDue(ctx)
	}
	if mode == "metrics" {
		if err != nil || metrics.transitions.Load() != 2 || metrics.refreshes.Load() != 1 {
			t.Fatalf("metrics panics did not stay optional: %v", err)
		}
	} else {
		mustProcessorPanic(t, err)
	}

	want, code, called := sdk.WorkStateClaimed, "", 1
	switch mode {
	case "claim":
		want, called = sdk.WorkStatePending, 0
	case "resolve":
		want, code, called = sdk.WorkStateRetry, "outage", 0
	case "renew_ticker":
		want, called = sdk.WorkStateClaimed, 0
	case "renew_stop":
		want = sdk.WorkStateCompleted
	case "quarantine_committed":
		want, code = sdk.WorkStateQuarantined, "invalid_payload"
	case "invoke":
		want, code = sdk.WorkStateRetry, "ambiguous_commit"
	case "committed", "committed_lookup", "cleanup", "metrics":
		want = sdk.WorkStateCompleted
	}
	assertProcessorRow(t, base, id, want, code)
	if fault.callCount() != called {
		t.Fatalf("effect calls=%d, want %d", fault.callCount(), called)
	}
	if tickerFault {
		if ticker.stops.Load() != 1 {
			t.Fatalf("renew ticker stops=%d, want 1", ticker.stops.Load())
		}
		seedPending(t, base, clock, sampleRec("healthy", "source-healthy", healthy.id, kind))
	} else if mode != "claim" {
		assertProcessorRow(t, base, "healthy", sdk.WorkStateCompleted, "")
	}
	if mode == "committed_lookup" && (pins.Len() != 1 || callbacks.Load() != 0) {
		t.Fatal("unconfirmed terminal commit released ownership")
	}
	if mode == "committed_lookup" || mode == "claim" || mode == "complete" || mode == "invoke" || tickerFault {
		switch mode {
		case "committed_lookup":
			clock.set(clock.Now().Add(time.Second))
		case "complete":
			clock.set(clock.Now().Add(time.Minute))
		case "invoke":
			row, err := base.GetByWorkID(ctx, id)
			if err != nil || !row.NextRetryAt.After(clock.Now()) {
				t.Fatalf("ambiguous effect did not enter scheduled backoff: %v, err=%v", row.NextRetryAt, err)
			}
			clock.set(row.NextRetryAt)
		}
		if err := p.ProcessDue(ctx); err != nil {
			t.Fatalf("next batch: %v", err)
		}
		if mode != "renew_ticker" {
			assertProcessorRow(t, base, id, sdk.WorkStateCompleted, "")
		}
		assertProcessorRow(t, base, "healthy", sdk.WorkStateCompleted, "")
	}
	if mode == "complete" {
		if err := p.ProcessDue(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if mode == "committed_lookup" && fault.callCount() != 1 {
		t.Fatal("effect was replayed after terminal commit")
	}
	if mode == "complete" || mode == "invoke" {
		keys := fault.callKeys()
		if len(keys) != 2 || keys[0] != "v1:source-fault" || keys[0] != keys[1] {
			t.Fatalf("replay changed identity: %v", keys)
		}
	}
	if mode == "invoke" && len(effects) != 1 {
		t.Fatalf("ambiguous invocation applied %d effects, want 1", len(effects))
	}
	wantRelease := int32(0)
	switch mode {
	case "committed", "committed_lookup", "cleanup", "metrics", "claim", "complete", "invoke", "renew_stop", "quarantine_committed":
		wantRelease = 1
	}
	if releases.Load() != wantRelease || clears.Load() != wantRelease || callbacks.Load() != wantRelease || pins.Len() != int(1-wantRelease) {
		t.Fatalf("ownership released %d times, clears=%d, callbacks=%d, remaining pins=%d; want %d releases", releases.Load(), clears.Load(), callbacks.Load(), pins.Len(), wantRelease)
	}
}

func awaitProcessorSignal(ctx context.Context, t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-ctx.Done():
		t.Fatal("processor signal timed out")
	}
}

func sendProcessorPulse(ctx context.Context, t *testing.T, ch chan<- struct{}) {
	t.Helper()
	select {
	case ch <- struct{}{}:
	case <-ctx.Done():
		t.Fatal("processor did not receive pulse")
	}
}

func assertProcessorRow(t *testing.T, store *workstore.MemoryStore, id string, state sdk.WorkState, code string) {
	t.Helper()
	rec, err := store.GetByWorkID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != state || rec.Error.Code != code || strings.Contains(rec.Error.Message, processorPanicSecret) {
		t.Fatalf("row %s: state=%s code=%q; want state=%s code=%q with sanitized message", id, rec.State, rec.Error.Code, state, code)
	}
}

func TestProcessor_PeerCompletionAfterAbandonedClaim(t *testing.T) {
	for _, mode := range []string{"claim_committed", "retry_committed", "renew_ticker"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
			base := openStore(t, clock)
			store := &processorFaultStore{MemoryStore: base, mode: mode}
			store.armed.Store(true)
			const kind = sdk.WorkKindSettleRequestProvider
			seedPending(t, base, clock, sampleRec("fault", "source-fault", "provider", kind))
			reg := app.NewRegistry()
			provider := &fakeProvider{id: "provider", kinds: []sdk.WorkKind{kind}, ver: "1", fn: func(context.Context, terminalwork.WorkRecord, string) error {
				return app.ErrProviderTimeout
			}}
			if err := reg.Register(provider); err != nil {
				t.Fatal(err)
			}
			pins := app.NewGenerationPinTracker()
			var clears, callbacks int
			if !pins.Hold("fault", nil, func() { clears++ }) {
				t.Fatal("could not seed generation ownership")
			}
			cfg := app.Config{GenerationPins: pins, OnTerminalDone: func(terminalwork.WorkRecord) { callbacks++ }}
			if mode == "renew_ticker" {
				cfg.RenewInterval = time.Second
				cfg.NewTicker = func(time.Duration) app.Ticker { return &faultTicker{} }
			}
			p := newProc(t, store, reg, clock, cfg)
			mustProcessorPanic(t, p.ProcessDue(ctx))
			due := clock.Now().Add(time.Minute)
			if mode == "retry_committed" {
				assertProcessorRow(t, base, "fault", sdk.WorkStateRetry, "timeout")
				due = clock.Now().Add(time.Second)
			} else {
				assertProcessorRow(t, base, "fault", sdk.WorkStateClaimed, "")
			}
			if pins.Len() != 1 || clears != 0 || callbacks != 0 {
				t.Fatal("nonterminal row lost generation ownership")
			}
			clock.set(due)
			rows, err := base.ClaimDue(ctx, terminalwork.ClaimDueCommand{OwnerID: "peer", TTL: time.Minute, Now: due, Limit: 1})
			if err != nil || len(rows) != 1 {
				t.Fatalf("peer claim count=%d, err=%v", len(rows), err)
			}
			if err := base.Complete(ctx, terminalwork.CompleteCommand{WorkID: rows[0].WorkID, ExpectedOwnerID: "peer", Now: due}); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := p.ProcessDue(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if pins.Len() != 0 || clears != 1 || callbacks != 1 {
				t.Fatalf("peer completion left pins=%d, clears=%d, callbacks=%d; want 0, 1, 1", pins.Len(), clears, callbacks)
			}
		})
	}
}

func TestProcessor_ClaimPanicReadbacksAreBoundedAndSpaced(t *testing.T) {
	ctx := t.Context()
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	base := openStore(t, clock)
	lookups := 0
	lookupsByID := make(map[string]int)
	store := &processorFaultStore{MemoryStore: base, mode: "claim", beforeLookup: func(id string) {
		lookups++
		lookupsByID[id]++
	}}
	store.armed.Store(true)
	pins := app.NewGenerationPinTracker()
	const kind = sdk.WorkKindSettleRequestProvider
	const providerID = "provider"
	for i := range 20 {
		id := fmt.Sprintf("backlog-%d", i)
		if err := base.AppendIntent(ctx, sampleRec(id, "source-"+id, providerID, kind)); err != nil {
			t.Fatal(err)
		}
		if !pins.Hold(id, nil, func() {}) {
			t.Fatalf("could not hold pin for %s", id)
		}
	}
	reg := app.NewRegistry()
	if err := reg.Register(&fakeProvider{id: providerID, kinds: []sdk.WorkKind{kind}, ver: "1"}); err != nil {
		t.Fatal(err)
	}
	p := newProc(t, store, reg, clock, app.Config{GenerationPins: pins})
	mustProcessorPanic(t, p.ProcessDue(ctx))
	if lookups == 0 || lookups >= 20 {
		t.Errorf("first poll read %d of 20 queued IDs, want a bounded batch", lookups)
	}

	seedPending(t, base, clock, sampleRec("healthy", "source-healthy", providerID, kind))
	for range 3 {
		if err := p.ProcessDue(ctx); err != nil {
			t.Fatal(err)
		}
	}
	assertProcessorRow(t, base, "healthy", sdk.WorkStateCompleted, "")
	if lookups != 20 || len(lookupsByID) != 20 || pins.Len() != 20 {
		t.Errorf("immediate polls performed %d lookups and left %d pins, want one check per nonterminal ID", lookups, pins.Len())
	}

	clock.set(clock.Now().Add(time.Second))
	if err := p.ProcessDue(ctx); err != nil {
		t.Fatal(err)
	}
	if lookups <= 20 {
		t.Error("nonterminal IDs were not checked again after the interval")
	}
}

func TestProcessor_OneShotShutdownClassifiesJoinedFailures(t *testing.T) {
	for _, mode := range []string{"cancellation_only", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			var log bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			synctest.Test(t, func(t *testing.T) {
				clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
				base := openStore(t, clock)
				store := &processorFaultStore{MemoryStore: base, mode: "complete_any"}
				store.armed.Store(mode == "mixed")
				const kind = sdk.WorkKindSettleRequestProvider
				const providerID = "provider"
				reg := app.NewRegistry()
				started := make(chan struct{})
				prov := &fakeProvider{id: providerID, kinds: []sdk.WorkKind{kind}, ver: "1", fn: func(ctx context.Context, _ terminalwork.WorkRecord, _ string) error {
					close(started)
					<-ctx.Done()
					return nil
				}}
				if err := reg.Register(prov); err != nil {
					t.Fatal(err)
				}
				for _, id := range []string{"fault", "sibling-1", "sibling-2"} {
					seedPending(t, base, clock, sampleRec(id, "source-"+id, providerID, kind))
				}
				p := newProc(t, store, reg, clock, app.Config{GlobalMax: 1, PerProviderMax: 1})
				if err := p.Start(t.Context()); err != nil {
					t.Fatal(err)
				}
				<-started
				synctest.Wait()
				err := p.Shutdown(t.Context())
				if mode == "mixed" {
					mustProcessorPanic(t, err)
					output := log.String()
					if !errors.Is(err, context.Canceled) || !strings.Contains(output, "operation=terminal_work_complete") {
						t.Errorf("mixed batch lost cancellation or the write failure log: %v", err)
					}
					if !strings.Contains(output, "work_id_hash=") {
						t.Error("the write failure lacked a digest of the legacy WorkID")
					}
				} else if err != nil || log.Len() != 0 {
					t.Errorf("normal shutdown returned %v and logged %q", err, log.String())
				}
			})
		})
	}
}

func TestProcessor_TerminalReadbackWaitsForClaimedSiblings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
		base := openStore(t, clock)
		lookupStarted, allowLookup := make(chan struct{}), make(chan struct{})
		store := &processorFaultStore{MemoryStore: base, mode: "committed", beforeLookup: func(string) {
			close(lookupStarted)
			<-allowLookup
		}}
		store.armed.Store(true)
		healthyStarted, allowHealthy := make(chan struct{}), make(chan struct{})
		const kind = sdk.WorkKindSettleRequestProvider
		reg := app.NewRegistry()
		provider := &fakeProvider{id: "provider", kinds: []sdk.WorkKind{kind}, ver: "1", fn: func(_ context.Context, rec terminalwork.WorkRecord, _ string) error {
			if rec.WorkID == "healthy" {
				close(healthyStarted)
				<-allowHealthy
			}
			return nil
		}}
		if err := reg.Register(provider); err != nil {
			t.Fatal(err)
		}
		seedPending(t, base, clock, sampleRec("fault", "source-fault", provider.id, kind))
		seedPending(t, base, clock, sampleRec("healthy", "source-healthy", provider.id, kind))
		p := newProc(t, store, reg, clock, app.Config{GlobalMax: 2, PerProviderMax: 2})
		done := make(chan error, 1)
		go func() { done <- p.ProcessDue(t.Context()) }()
		<-healthyStarted
		synctest.Wait()
		select {
		case <-lookupStarted:
			t.Error("readback started while sibling still held claim worker permits")
		default:
		}
		close(allowHealthy)
		<-lookupStarted
		row, err := base.GetByWorkID(t.Context(), "healthy")
		close(allowLookup)
		mustProcessorPanic(t, <-done)
		if err != nil || row.State != sdk.WorkStateCompleted {
			t.Fatalf("sibling state when readback began = %s, err=%v; want completed", row.State, err)
		}
	})
}

func TestProcessor_PollLogsEveryCleanupPanic(t *testing.T) {
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	clock := &manualClock{t: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)}
	store := openStore(t, clock)
	const kind = sdk.WorkKindSettleRequestProvider
	reg := app.NewRegistry()
	if err := reg.Register(&fakeProvider{id: "provider", kinds: []sdk.WorkKind{kind}, ver: "1"}); err != nil {
		t.Fatal(err)
	}
	const id = "tw_62a03e77564de3aa07a12939ee4ed1f0"
	seedPending(t, store, clock, sampleRec(id, "source-work", "provider", kind))
	pins := app.NewGenerationPinTracker()
	var releases atomic.Int32
	if !pins.Hold(id, panicPin{releases: &releases, boom: true}, nil) {
		t.Fatal("could not seed generation ownership")
	}
	ticks := make(chan struct{}, 1)
	ticks <- struct{}{}
	close(ticks)
	p := newProc(t, store, reg, clock, app.Config{TickC: ticks, GenerationPins: pins, OnTerminalDone: func(terminalwork.WorkRecord) {
		panic(processorPanicSecret)
	}})
	if err := p.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	output := log.String()
	for _, op := range []string{"terminal_work_pin_release", "terminal_work_terminal_callback"} {
		if strings.Count(output, "operation="+op) != 1 {
			t.Errorf("expected one sanitized panic record for %s", op)
		}
	}
	if strings.Count(output, "work_id="+id) != 2 {
		t.Error("expected both panic records to identify the work item")
	}
	if strings.Contains(output, processorPanicSecret) || strings.Contains(output, "panic_stack") {
		t.Error("panic log contained a raw payload or stack")
	}
}
