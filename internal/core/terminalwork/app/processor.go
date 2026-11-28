package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/terminalwork"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

type Config struct {
	OwnerID        string
	ClaimTTL       time.Duration
	ClaimLimit     int
	GlobalMax      int
	PerProviderMax int
	RetrySchedule  terminalwork.RetrySchedule
	Clock          Clock
	TickInterval   time.Duration
	RenewInterval  time.Duration
	TickC          <-chan struct{}
	RenewPulse     <-chan struct{}
	NewTicker      func(time.Duration) Ticker
	Metrics        ProcessMetrics
	// OnTerminalDone is invoked after completion or quarantine is confirmed so
	// generation pending-provider refs can be cleared (requirement 9.8).
	// Prefer composing callbacks before Processor.Start; post-start registration
	// uses AddOnTerminalDone (synchronized, multi-subscriber).
	OnTerminalDone func(rec terminalwork.WorkRecord)
	// GenerationPins releases runtime-generation pins on terminal completion.
	GenerationPins *GenerationPinTracker
	// GenerationResolver resolves providers for rows with exact runtime
	// instance+generation identity. Nil falls back to process registry only for
	// legacy rows; exact/malformed rows fail closed when resolver is missing.
	GenerationResolver GenerationBoundResolver
}

// Processor claims due work, invokes providers once per claim, and completes/retries/quarantines.
type Processor struct {
	store    WorkStore
	registry *Registry
	cfg      Config

	globalSem    chan struct{}
	providerSems sync.Map // string -> chan struct{}
	processMu    sync.Mutex

	unresolvedMu sync.Mutex
	unresolved   map[string]struct{}

	terminalChecks terminalCheckQueue

	mu      sync.Mutex
	active  *processorRun
	started bool

	terminalDoneMu sync.RWMutex
	terminalDone   []func(rec terminalwork.WorkRecord)
}

// NewProcessor validates config and returns a ready processor.
func NewProcessor(store WorkStore, registry *Registry, cfg Config) (*Processor, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: nil work store", ErrNilProvider)
	}
	if registry == nil {
		return nil, fmt.Errorf("%w: nil registry", ErrNilProvider)
	}
	if strings.TrimSpace(cfg.OwnerID) == "" {
		return nil, fmt.Errorf("%w: empty owner id", ErrNilProvider)
	}
	if cfg.ClaimTTL <= 0 {
		return nil, fmt.Errorf("%w: non-positive claim ttl", ErrNilProvider)
	}
	if cfg.ClaimLimit < 0 {
		return nil, fmt.Errorf("%w: negative claim limit", ErrNilProvider)
	}
	if cfg.ClaimLimit == 0 {
		cfg.ClaimLimit = 1
	}
	if cfg.GlobalMax <= 0 {
		cfg.GlobalMax = 1
	}
	if cfg.PerProviderMax <= 0 {
		cfg.PerProviderMax = 1
	}
	if cfg.Clock == nil {
		cfg.Clock = systemClock{}
	}
	if cfg.NewTicker == nil {
		cfg.NewTicker = defaultNewTicker
	}
	if cfg.RetrySchedule.Initial <= 0 {
		cfg.RetrySchedule.Initial = time.Second
	}
	if cfg.RetrySchedule.Multiplier < 1 {
		cfg.RetrySchedule.Multiplier = 2
	}
	if cfg.RetrySchedule.Max <= 0 {
		cfg.RetrySchedule.Max = 30 * time.Second
	}
	p := &Processor{
		store:      store,
		registry:   registry,
		cfg:        cfg,
		globalSem:  make(chan struct{}, cfg.GlobalMax),
		unresolved: make(map[string]struct{}),
	}
	if cfg.OnTerminalDone != nil {
		p.terminalDone = []func(terminalwork.WorkRecord){cfg.OnTerminalDone}
	}
	return p, nil
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now().UTC() }

func (p *Processor) ProcessDue(ctx context.Context) error {
	if p == nil {
		return ErrNotRunning
	}
	p.processMu.Lock()
	defer p.processMu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	defer p.refreshMetrics(ctx)
	var now time.Time
	claimed, err := safety.CallValue(safety.BoundaryWorker, "terminal_work_claim", func() ([]terminalwork.WorkRecord, error) {
		now = p.cfg.Clock.Now().UTC()
		return p.store.ClaimDue(ctx, terminalwork.ClaimDueCommand{
			OwnerID: p.cfg.OwnerID,
			TTL:     p.cfg.ClaimTTL,
			Limit:   p.cfg.ClaimLimit,
			Now:     now,
		})
	})
	if err != nil {
		p.observeTransition(ctx, TransitionClaimFailed, "unknown", "")
		if processorPanic(err) != nil {
			// The claim may have committed without returning its WorkIDs.
			for _, id := range p.cfg.GenerationPins.ownedWorkIDs() {
				p.trackTerminalCheck(id)
			}
		}
	} else {
		err = p.processClaimed(ctx, claimed)
	}
	return joinProcessorErrors(err, p.reconcileTerminalChecks(ctx, now))
}

func (p *Processor) processClaimed(ctx context.Context, claimed []terminalwork.WorkRecord) error {
	if len(claimed) == 0 {
		return nil
	}

	var wg sync.WaitGroup
	errCh := make(chan error, len(claimed))
	for _, rec := range claimed {
		wg.Go(func() {
			err := safety.Call(safety.BoundaryWorker, "terminal_work_item", func() error {
				return p.processOne(ctx, rec)
			})
			if err != nil {
				errCh <- &workItemError{error: err, workID: rec.WorkID}
			}
		})
	}
	wg.Wait()
	close(errCh)
	var joined error
	for err := range errCh {
		joined = joinProcessorErrors(joined, err)
	}
	return joined
}

func (p *Processor) observeTransition(ctx context.Context, state, kind, providerID string) {
	if p.cfg.Metrics == nil {
		return
	}
	err := safety.Call(safety.BoundaryWorker, "terminal_work_transition_metric", func() error {
		p.cfg.Metrics.ObserveTransition(state, kind, providerID)
		return nil
	})
	reportProcessorFailure(ctx, "terminal work transition metric failed", err)
}

func (p *Processor) refreshMetrics(ctx context.Context) {
	if p.cfg.Metrics == nil {
		return
	}
	err := safety.Call(safety.BoundaryWorker, "terminal_work_batch_metrics", func() error {
		p.cfg.Metrics.RefreshAfterBatch(ctx)
		return nil
	})
	reportProcessorFailure(ctx, "terminal work batch metrics failed", err)
}

func (p *Processor) processOne(ctx context.Context, rec terminalwork.WorkRecord) (result error) {
	kind := string(rec.Kind)
	providerID := strings.TrimSpace(rec.ProviderID)
	release, err := p.acquire(ctx, rec.ProviderID)
	if err != nil {
		p.observeTransition(ctx, TransitionAcquireFailed, kind, providerID)
		return err
	}
	defer release()

	ticks, err := p.openTicks(p.cfg.RenewPulse, p.cfg.RenewInterval, "terminal_work_renew_ticker")
	if err != nil {
		// The provider never ran. Keep the claim for TTL-based recovery.
		p.trackTerminalCheck(rec.WorkID)
		return err
	}
	renewal, invokeErr := p.invokeWithRenewal(ctx, rec, ticks)
	defer func() { result = joinProcessorErrors(result, renewal.stopErr) }()
	panicErr := joinProcessorErrors(processorPanic(invokeErr), processorPanic(renewal.err))
	if renewal.err != nil {
		// A peer may already hold a newer claim with the same owner ID.
		p.trackTerminalCheck(rec.WorkID)
		return joinProcessorErrors(ErrClaimRenewFailed, panicErr)
	}

	storeCtx := context.WithoutCancel(ctx)
	now := p.cfg.Clock.Now().UTC()
	switch {
	case invokeErr == nil:
		err := safety.Call(safety.BoundaryWorker, "terminal_work_complete", func() error {
			return p.store.Complete(storeCtx, terminalwork.CompleteCommand{
				WorkID:          rec.WorkID,
				ExpectedOwnerID: p.cfg.OwnerID,
				Now:             now,
			})
		})
		return p.finishTerminal(storeCtx, rec, sdk.WorkStateCompleted, err)
	case IsPermanent(invokeErr):
		err := safety.Call(safety.BoundaryWorker, "terminal_work_quarantine", func() error {
			return p.store.Quarantine(storeCtx, terminalwork.QuarantineCommand{
				WorkID:          rec.WorkID,
				ExpectedOwnerID: p.cfg.OwnerID,
				Err:             boundedInvokeError(invokeErr, true),
				Now:             now,
			})
		})
		return p.finishTerminal(storeCtx, rec, sdk.WorkStateQuarantined, err)
	default:
		err := safety.Call(safety.BoundaryWorker, "terminal_work_retry", func() error {
			return p.store.ScheduleRetry(storeCtx, terminalwork.ScheduleRetryCommand{
				WorkID:          rec.WorkID,
				ExpectedOwnerID: p.cfg.OwnerID,
				Schedule:        p.cfg.RetrySchedule,
				Err:             boundedInvokeError(invokeErr, false),
				Now:             now,
			})
		})
		if err != nil {
			p.observeTransition(ctx, TransitionValidationFailed, kind, providerID)
			if processorPanic(err) != nil {
				p.trackTerminalCheck(rec.WorkID)
			}
			return joinProcessorErrors(err, panicErr)
		}
		p.observeTransition(ctx, string(sdk.WorkStateRetry), kind, providerID)
		return panicErr
	}
}

func boundedInvokeError(err error, permanent bool) terminalwork.BoundedError {
	return terminalwork.BoundedError{Code: errorCode(err), Permanent: permanent, Message: safeErrorMessage(err)}
}

type renewalOutcome struct {
	err     error
	stopErr error
}

func (p *Processor) invokeWithRenewal(ctx context.Context, rec terminalwork.WorkRecord, ticks processorTicks) (outcome renewalOutcome, invokeErr error) {
	if !ticks.enabled() {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		return renewalOutcome{}, p.invoke(ctx, rec)
	}
	ctx, cancel := context.WithCancel(ctx)
	var renewWG sync.WaitGroup
	var renewal renewalOutcome
	defer func() {
		cancel()
		renewWG.Wait()
		outcome = renewal
	}()
	renewWG.Go(func() {
		renewal.err = safety.Call(safety.BoundaryWorker, "terminal_work_renew", func() error {
			return p.renewLoop(ctx, rec.WorkID, ticks)
		})
		if renewal.err != nil {
			cancel()
		}
		renewal.stopErr = ticks.stop()
	})
	return renewalOutcome{}, p.invoke(ctx, rec)
}

func (p *Processor) invoke(ctx context.Context, rec terminalwork.WorkRecord) error {
	prov, err := safety.CallValue(safety.BoundaryWorker, "terminal_work_resolve", func() (EffectProvider, error) {
		return p.providerFor(rec)
	})
	if err != nil {
		if processorPanic(err) != nil {
			return fmt.Errorf("%w: %w", ErrProviderOutage, err)
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	key := rec.SourceKey.String()
	err = safety.Call(safety.BoundaryWorker, "terminal_work_invoke", func() error {
		return prov.Invoke(ctx, rec, key)
	})
	if processorPanic(err) != nil {
		return fmt.Errorf("%w: %w", ErrAmbiguousCommit, err)
	}
	return err
}

func (p *Processor) providerFor(rec terminalwork.WorkRecord) (EffectProvider, error) {
	providerID := strings.TrimSpace(rec.ProviderID)
	if providerID == "" {
		if rec.Kind.RequiresProvider() {
			p.noteUnresolved("")
			return nil, fmt.Errorf("%w: empty provider", ErrMissingProvider)
		}
		providerID = string(rec.Kind)
	}
	prov, err := p.resolveProvider(rec, providerID)
	if err != nil {
		if errors.Is(err, ErrMissingProvider) {
			p.noteUnresolved(providerID)
		}
		return nil, err
	}
	p.clearUnresolved(providerID)
	return prov, nil
}

func (p *Processor) resolveProvider(rec terminalwork.WorkRecord, providerID string) (EffectProvider, error) {
	switch rec.Versions.RuntimeIdentity() {
	case terminalwork.RuntimeIdentityLegacy:
		return p.registry.Resolve(providerID, rec.Kind)
	case terminalwork.RuntimeIdentityMalformed:
		p.noteUnresolved(providerID)
		return nil, fmt.Errorf("%w: malformed runtime identity", ErrMissingProvider)
	case terminalwork.RuntimeIdentityExact:
		runtimeInst := strings.TrimSpace(rec.Versions.RuntimeInstanceID)
		runtimeGenID := strings.TrimSpace(rec.Versions.RuntimeGenerationID)
		if p.cfg.GenerationResolver == nil {
			p.noteUnresolved(providerID)
			return nil, fmt.Errorf("%w: runtime generation %s unbound", ErrMissingProvider, runtimeGenID)
		}
		prov, err := p.cfg.GenerationResolver.Resolve(runtimeInst, runtimeGenID, providerID, rec.Kind)
		if err != nil {
			return nil, err
		}
		return prov, nil
	default:
		p.noteUnresolved(providerID)
		return nil, fmt.Errorf("%w: unknown runtime identity", ErrMissingProvider)
	}
}

func (p *Processor) renewLoop(ctx context.Context, workID string, ticks processorTicks) error {
	for ticks.next(ctx) {
		if ctx.Err() != nil {
			return nil
		}
		if err := p.store.RenewClaim(ctx, terminalwork.RenewClaimCommand{
			WorkID:  workID,
			OwnerID: p.cfg.OwnerID,
			TTL:     p.cfg.ClaimTTL,
			Now:     p.cfg.Clock.Now().UTC(),
		}); err != nil {
			if canceled := ctx.Err(); canceled != nil && errors.Is(err, canceled) {
				return nil
			}
			return err
		}
	}
	return nil
}

func (p *Processor) acquire(ctx context.Context, providerID string) (func(), error) {
	sem := p.providerSemaphore(providerID)
	done := ctx.Done()
	select {
	case <-done:
		return nil, ctx.Err()
	case p.globalSem <- struct{}{}:
	}
	transferred := false
	defer func() {
		if !transferred {
			<-p.globalSem
		}
	}()
	select {
	case <-done:
		return nil, ctx.Err()
	case sem <- struct{}{}:
	}
	defer func() {
		if !transferred {
			<-sem
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	transferred = true
	return func() {
		<-sem
		<-p.globalSem
	}, nil
}

func (p *Processor) providerSemaphore(providerID string) chan struct{} {
	key := strings.TrimSpace(providerID)
	if key == "" {
		key = "_"
	}
	if v, ok := p.providerSems.Load(key); ok {
		sem, ok := v.(chan struct{})
		if ok {
			return sem
		}
	}
	ch := make(chan struct{}, p.cfg.PerProviderMax)
	actual, _ := p.providerSems.LoadOrStore(key, ch)
	sem, ok := actual.(chan struct{})
	if !ok {
		return ch
	}
	return sem
}

// Run processes ticks until ctx is cancelled.
// Without TickC/TickInterval, runs ProcessDue once.
func (p *Processor) Run(ctx context.Context) error {
	if p == nil {
		return ErrNotRunning
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return safety.Call(safety.BoundaryWorker, "terminal_work_run", func() (err error) {
		ticks, err := p.openTicks(p.cfg.TickC, p.cfg.TickInterval, "terminal_work_poll_ticker")
		if err != nil {
			return err
		}
		defer func() { err = joinProcessorErrors(err, ticks.stop()) }()
		if !ticks.enabled() {
			return p.ProcessDue(ctx)
		}
		for ticks.next(ctx) {
			if ctx.Err() != nil {
				break
			}
			err := p.ProcessDue(ctx)
			if err != nil && !cancellationOnly(err, ctx.Err()) {
				reportProcessorFailure(ctx, "terminal work batch failed", err)
			}
		}
		return ctx.Err()
	})
}

type processorRun struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error // published by closing done
}

// Start owns one Run goroutine until Shutdown. Waits out a prior run that is still exiting.
func (p *Processor) Start(parent context.Context) error {
	if p == nil {
		return ErrNotRunning
	}
	if parent == nil {
		parent = context.Background()
	}
	for {
		p.mu.Lock()
		if !p.started {
			ctx, cancel := context.WithCancel(parent)
			run := &processorRun{cancel: cancel, done: make(chan struct{})}
			p.active = run
			p.started = true
			p.mu.Unlock()
			go p.runOwned(ctx, run)
			return nil
		}
		done := p.active.done
		p.mu.Unlock()
		select {
		case <-done:
		case <-parent.Done():
			return parent.Err()
		}
	}
}

func (p *Processor) runOwned(ctx context.Context, run *processorRun) {
	defer func() {
		p.mu.Lock()
		p.started = false
		close(run.done)
		p.mu.Unlock()
	}()
	defer run.cancel()
	err := p.Run(ctx)
	if err != nil && !cancellationOnly(err, ctx.Err()) {
		run.err = err
		reportProcessorFailure(ctx, "terminal work processor stopped", err)
	}
}

// Shutdown cancels Run and waits for the owned goroutine, returning any run failure.
// On wait timeout, cancel remains in effect; started resets when Run exits.
func (p *Processor) Shutdown(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	run := p.active
	p.mu.Unlock()
	if run == nil {
		return nil
	}
	run.cancel()
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-run.done:
		return run.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Processor) notifyTerminalDone(rec terminalwork.WorkRecord) error {
	p.terminalChecks.remove(rec.WorkID)
	p.terminalDoneMu.RLock()
	cbs := append([]func(terminalwork.WorkRecord){}, p.terminalDone...)
	p.terminalDoneMu.RUnlock()

	err := safety.Call(safety.BoundaryWorker, "terminal_work_pin_cleanup", func() error {
		return p.cfg.GenerationPins.markTerminal(rec.WorkID)
	})
	for _, fn := range cbs {
		callbackErr := safety.Call(safety.BoundaryWorker, "terminal_work_terminal_callback", func() error {
			fn(rec)
			return nil
		})
		err = joinProcessorErrors(err, callbackErr)
	}
	return err
}

// AddOnTerminalDone registers an additional terminal-done subscriber.
// Safe under concurrent registration and invocation; does not overwrite
// existing callbacks (task 3.6). Prefer composing OnTerminalDone before Start.
func (p *Processor) AddOnTerminalDone(fn func(rec terminalwork.WorkRecord)) {
	if p == nil || fn == nil {
		return
	}
	p.terminalDoneMu.Lock()
	defer p.terminalDoneMu.Unlock()
	p.terminalDone = append(p.terminalDone, fn)
}

// SetOnTerminalDone appends a terminal-done callback (compat). Prefer
// AddOnTerminalDone or immutable Config.OnTerminalDone before Start.
func (p *Processor) SetOnTerminalDone(fn func(rec terminalwork.WorkRecord)) {
	p.AddOnTerminalDone(fn)
}

func (p *Processor) noteUnresolved(providerID string) {
	id := strings.TrimSpace(providerID)
	if id == "" {
		id = "_"
	}
	p.unresolvedMu.Lock()
	p.unresolved[id] = struct{}{}
	p.unresolvedMu.Unlock()
}

func (p *Processor) clearUnresolved(providerID string) {
	id := strings.TrimSpace(providerID)
	if id == "" {
		return
	}
	p.unresolvedMu.Lock()
	delete(p.unresolved, id)
	p.unresolvedMu.Unlock()
}

// UnresolvedProviderIDs returns provider IDs that failed resolution (pending drain).
func (p *Processor) UnresolvedProviderIDs() []string {
	if p == nil {
		return nil
	}
	p.unresolvedMu.Lock()
	defer p.unresolvedMu.Unlock()
	out := make([]string, 0, len(p.unresolved))
	for id := range p.unresolved {
		out = append(out, id)
	}
	return out
}

// Running reports whether Start owns an active Run goroutine.
func (p *Processor) Running() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.started
}

// Readiness is a content-safe processor status snapshot for composition/readiness (task 4.5).
type Readiness struct {
	Running               bool
	UnresolvedProviderIDs []string
}

// Readiness reports processor running state and unresolved provider IDs.
func (p *Processor) Readiness() Readiness {
	if p == nil {
		return Readiness{}
	}
	return Readiness{
		Running:               p.Running(),
		UnresolvedProviderIDs: p.UnresolvedProviderIDs(),
	}
}
