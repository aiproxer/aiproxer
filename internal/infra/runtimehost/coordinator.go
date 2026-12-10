package runtimehost

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/configreload"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/infra/configsource"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
)

// Coordinator serializes explicit reload attempts (design Reload Coordinator; req 1.4, 3.x, 11.x, 13.x).
// It orchestrates the gate, runner, state owner, and observer without
// directly implementing detailed source/load/classification/compile branches
// (req 6.4); source is kept only for FixedSourcePath (AbsolutePath), never
// for reload execution.
type Coordinator struct {
	source   StableConfigSource
	mgr      *Manager
	timeout  time.Duration
	observer *ReloadObserver
	gate     *attemptGate
	runner   *attemptRunner
	state    *ReloadState

	attempts atomic.Int64
}

func closeUnusedSourceOwner(slot *configsource.SourceOwnerSlot) {
	if slot != nil {
		_ = slot.Close(context.Background())
	}
}

// NewCoordinator constructs a production serialized reload coordinator.
func NewCoordinator(deps CoordinatorDeps) (*Coordinator, error) {
	if deps.Source == nil {
		return nil, fmt.Errorf("runtimehost: nil StableConfigSource")
	}
	if deps.Loader == nil {
		return nil, fmt.Errorf("runtimehost: nil EffectiveLoader")
	}
	if deps.Compile == nil {
		return nil, fmt.Errorf("runtimehost: nil CandidateCompiler")
	}
	if deps.Manager == nil {
		return nil, fmt.Errorf("runtimehost: nil Manager")
	}
	if deps.ActiveSourceOwner != nil && !deps.ActiveSourceOwner.ValidFor(deps.ActiveSource) {
		return nil, fmt.Errorf("runtimehost: mismatched active source owner")
	}
	timeout := deps.Timeout
	if timeout <= 0 {
		timeout = DefaultReloadTimeout
	}
	gate := newAttemptGate()
	c := &Coordinator{
		source:   deps.Source,
		mgr:      deps.Manager,
		timeout:  timeout,
		observer: deps.Observer,
		gate:     gate,
	}
	initial := reloadStateInitial{
		ActiveEffective: deps.ActiveEffective,
		ActiveSource:    deps.ActiveSource,
	}
	if active := deps.Manager.Active(); active != nil {
		initial.InitialResult = sdkreload.Result{
			Category:         sdkreload.ResultPublished,
			ActiveGeneration: active.ID(),
		}
		if meta := active.Status().Meta; meta.PublicFingerprint != "" {
			initial.ModelGeneration = meta.PublicFingerprint
		}
	}
	stateOwner := configsource.NewSourceOwnerSlot(nil)
	if deps.ActiveSourceOwner != nil {
		deps.ActiveSourceOwner.MoveTo(stateOwner)
	}
	initial.ActiveSourceOwner = stateOwner
	if deps.Observer != nil {
		stateOwner.SetCleanupObserver(func(error) {
			deps.Observer.ObserveLifecycle(context.Background(), "cleanup", string(LifecycleOutcomeCleanupFailed), 0)
		})
	}
	c.state = newReloadState(initial)
	c.runner = newAttemptRunner(attemptRunnerDeps{
		Source:        deps.Source,
		Loader:        deps.Loader,
		Classify:      deps.Classify,
		Compile:       deps.Compile,
		Manager:       deps.Manager,
		Observer:      deps.Observer,
		Gate:          gate,
		State:         c.state,
		PreparePolicy: deps.PreparePolicy,
	})
	gate.SetShutdownFinalizer(c.state.requestCloseActiveSource)
	gate.SetShutdownWaiter(c.state.waitForSourceClose)
	return c, nil
}

// BeginShutdown rejects new attempts, cancels the host-owned reload context
// (including coalesced follow-ups), signals manager shutdown, and prevents late
// publication (req 1.9, 11.9, 13.7). It does not wait for rollback; callers that
// must close process services afterward should use [Coordinator.WaitForIdle].
func (c *Coordinator) BeginShutdown() {
	if c == nil {
		return
	}
	if c.gate != nil {
		c.gate.BeginShutdown()
	}
	if c.mgr != nil {
		c.mgr.BeginShutdown()
	}
}

// WaitForIdle blocks until no reload attempt (including coalesced follow-up) is
// in flight, or until ctx is done. It is safe after [Coordinator.BeginShutdown]
// and does not take request-path locks (req 13.7, 15.1).
func (c *Coordinator) WaitForIdle(ctx context.Context) error {
	if c == nil || c.gate == nil {
		return nil
	}
	return c.gate.WaitForIdle(ctx)
}

// Status returns a bounded safe snapshot (req 13.1-13.2, 14.1, 14.8).
// The snapshot is secret-safe and must not include filesystem paths.
// Management adapters that need the fixed startup source should call
// FixedSourcePath and map it into transport DTOs only
// (canonical Status stays path-free).
func (c *Coordinator) Status() sdkreload.Status {
	if c == nil {
		return sdkreload.Status{}
	}
	// Gate snapshot first so gate and state locks are never held together.
	var gateSnap attemptGateSnapshot
	if c.gate != nil {
		gateSnap = c.gate.Snapshot()
	}
	var activeID int64
	retained := 0
	pressure := false
	if c.mgr != nil {
		if g := c.mgr.Active(); g != nil {
			activeID = g.ID()
		}
		snap := c.mgr.ObservabilitySnapshot()
		retained = snap.Retired
		pressure = snap.RetentionWouldBlock
	}
	return c.state.Snapshot(reloadStatusInput{
		ActiveGeneration:    activeID,
		Busy:                gateSnap.Busy,
		PendingSignal:       gateSnap.PendingSignal,
		CoalescedSignals:    gateSnap.CoalescedSignals,
		RetainedGenerations: retained,
		RetentionPressure:   pressure,
	})
}

// Reload runs one serialized attempt. API callers receive Busy when an attempt is
// active; SIGHUP coalesces into at most one pending follow-up (req 11.4-11.6).
// The attempt uses a host-owned timeout independent of API client cancel (req 12.9).
func (c *Coordinator) Reload(ctx context.Context, trigger sdkreload.Trigger) sdkreload.Result {
	return c.submit(ctx, trigger, nil)
}

// PolicyCommand shares the admitted attempt, publication and shutdown owners
// of Reload but never reads or adopts a file.
func (c *Coordinator) PolicyCommand(ctx context.Context, prepare func(context.Context) (func(), error)) (sdkreload.Result, error) {
	if c == nil || c.runner == nil || c.runner.preparePolicy == nil || prepare == nil {
		return sdkreload.Result{}, fmt.Errorf("runtimehost: process policy unavailable")
	}
	return c.submit(ctx, sdkreload.Trigger{Kind: sdkreload.TriggerAPI, AcceptedAt: time.Now().UTC(), SafeActor: "policy-command"}, prepare), nil
}

func (c *Coordinator) submit(ctx context.Context, trigger sdkreload.Trigger, prepare func(context.Context) (func(), error)) sdkreload.Result {
	if c == nil {
		return sdkreload.Result{Category: sdkreload.ResultInternalFailed, ReasonCategory: "nil-coordinator"}
	}
	if c.gate == nil {
		return sdkreload.Result{Category: sdkreload.ResultInternalFailed, ReasonCategory: "nil-attempt-gate"}
	}
	if c.shuttingDown() {
		return c.terminal(sdkreload.Result{
			Category:       sdkreload.ResultCanceled,
			ReasonCategory: configreload.StageShutdown,
		})
	}

	admission := c.gate.TryStart(ctx, trigger)
	switch admission.Kind {
	case admissionRejectedShutdown:
		return c.terminal(sdkreload.Result{
			Category:       sdkreload.ResultCanceled,
			ReasonCategory: configreload.StageShutdown,
		})
	case admissionBusyAPI:
		return sdkreload.Result{
			Category:         sdkreload.ResultBusy,
			ActiveGeneration: c.activeGenerationID(),
			ReasonCategory:   configreload.StageBusy,
		}
	case admissionPendingHUP, admissionCoalescedHUP:
		return sdkreload.Result{
			Category:         sdkreload.ResultBusy,
			ActiveGeneration: c.activeGenerationID(),
			ReasonCategory:   configreload.StageCoalesce,
			CoalescedSignals: admission.CoalescedSignals,
		}
	case admissionAdmitted:
		// proceed
	default:
		return c.terminal(sdkreload.Result{
			Category:       sdkreload.ResultInternalFailed,
			ReasonCategory: "unknown-admission",
		})
	}

	lease := admission.Lease
	if lease == nil {
		return c.terminal(sdkreload.Result{
			Category:       sdkreload.ResultInternalFailed,
			ReasonCategory: "nil-lease",
		})
	}
	return c.runAttempts(lease, trigger, 0, prepare)
}

func (c *Coordinator) runAttempts(lease *attemptLease, trigger sdkreload.Trigger, coalesced int64, prepare func(context.Context) (func(), error)) sdkreload.Result {
	defer func() { lease.Abandon() }()
	var first sdkreload.Result
	for {
		ctx, cancel := context.WithTimeout(lease.Context(), c.timeout)
		start := time.Now()
		in := c.state.ActiveInput(trigger, c.attempts.Add(1), c.activeGenerationID())
		in.lease, in.command = lease, prepare
		outcome := c.runner.Run(ctx, in)
		prepare = nil // A coalesced HUP always reads the fixed file.
		cancel()
		outcome.Result.CoalescedSignals = coalesced
		result := c.finishAttempt(outcome, trigger, start)
		if first.Category == "" {
			first = result
		}
		if outcome.Pending != nil {
			held := lease
			lease = nil
			outcome.Pending.handoff(func(terminal PublicationOutcome) {
				c.resumeAttempts(held, func() { c.finishAttempt(outcome.resolved(terminal), trigger, start) })
			})
			return first
		}
		fin := c.advanceAttempt(lease)
		if fin.FollowUpLease == nil {
			return first
		}
		lease, trigger, coalesced = fin.FollowUpLease, coalescedTrigger(), fin.CoalescedSignals
	}
}

func (c *Coordinator) resumeAttempts(lease *attemptLease, finish func()) {
	go func() {
		if err := safety.Call(safety.BoundaryWorker, "reload_resume", func() error {
			defer lease.Abandon()
			finish()
			fin := c.advanceAttempt(lease)
			if fin.FollowUpLease != nil {
				c.runAttempts(fin.FollowUpLease, coalescedTrigger(), fin.CoalescedSignals, nil)
			}
			return nil
		}); err != nil {
			c.BeginShutdown()
			slog.Error("resolved reload continuation failed; host quiesced")
		}
	}()
}

func (c *Coordinator) advanceAttempt(lease *attemptLease) attemptFinishOutcome {
	if c.mgr != nil && c.mgr.ShuttingDown() {
		c.gate.BeginShutdown()
	}
	return lease.Complete()
}

func coalescedTrigger() sdkreload.Trigger {
	return sdkreload.Trigger{Kind: sdkreload.TriggerSIGHUP, AcceptedAt: time.Now().UTC(), SafeActor: "coalesced-sighup"}
}

func (c *Coordinator) finishAttempt(outcome attemptOutcome, trigger sdkreload.Trigger, start time.Time) sdkreload.Result {
	result := c.state.Apply(outcome, reloadTerminalMeta{
		Trigger: trigger, Duration: time.Since(start), RecordedAt: time.Now().UTC(),
	})
	closeUnusedSourceOwner(outcome.SourceOwnerSlot)
	if outcome.Pending == nil && outcome.endAttempt != nil {
		outcome.endAttempt(result)
	}
	c.refreshGauges()
	return result
}

// refreshGauges invokes observer/Manager side effects strictly after the
// state lock has been released by Apply (req 6.4).
func (c *Coordinator) refreshGauges() {
	if c.observer != nil {
		c.observer.RefreshGauges(c.mgr)
	}
}

func (c *Coordinator) terminal(res sdkreload.Result) sdkreload.Result {
	if res.ActiveGeneration == 0 {
		res.ActiveGeneration = c.activeGenerationID()
	}
	return res
}

// shuttingDown reports gate-owned shutdown truth plus Manager shutdown where
// currently required for late-publication checks.
func (c *Coordinator) shuttingDown() bool {
	if c == nil {
		return true
	}
	if c.gate != nil && c.gate.shuttingDown() {
		return true
	}
	return c.mgr != nil && c.mgr.ShuttingDown()
}

// activeGenerationID reports the currently published generation ID, or 0 if
// none is published. Manager owns its own synchronization; Coordinator holds
// no lock of its own.
func (c *Coordinator) activeGenerationID() int64 {
	if c.mgr == nil {
		return 0
	}
	if g := c.mgr.Active(); g != nil {
		return g.ID()
	}
	return 0
}
