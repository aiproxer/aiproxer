package leglifecycle_test

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func selectedLaunch(t *testing.T, a *leglifecycle.ALeg, id string) (context.Context, *leglifecycle.LaunchPermit) {
	t.Helper()
	ctx, p, err := a.BeginBLegLaunch(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Abort)
	return ctx, p
}

func selectedCommit(t *testing.T, p *leglifecycle.LaunchPermit) *recordingBLeg {
	t.Helper()
	b := &recordingBLeg{}
	result, err := p.Commit(b)
	if err != nil || result.Canceled {
		t.Fatalf("commit = %+v, %v", result, err)
	}
	return b
}

func selectedAccept(t *testing.T, c *leglifecycle.Coordinator, aID, bID string, partial bool) {
	t.Helper()
	got, err := c.TerminateBLeg(t.Context(), aID, bID)
	want := leglifecycle.BLegTerminationResult{ALegID: aID, BLegID: bID, Accepted: true, Partial: partial}
	if err != nil || got != want {
		t.Fatalf("withdraw = %+v, %v; want %+v", got, err, want)
	}
}

func TestTerminateBLeg_SelectedLaunching(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	a := c.StartObservedALeg("a", false, leglifecycle.LiveFacts{Principal: "one"})
	sibling := c.StartObservedALeg("a", false, leglifecycle.LiveFacts{Principal: "two"})
	other := c.StartObservedALeg("other", true, leglifecycle.LiveFacts{})
	ctx, p := selectedLaunch(t, a, "target")
	siblingCtx, siblingPermit := selectedLaunch(t, sibling, "sibling")
	_, otherPermit := selectedLaunch(t, other, "other")
	selectedAccept(t, c, "a", "target", true)
	if ctx.Err() == nil || !errors.Is(p.Err(), leglifecycle.ErrBLegWithdrawn) {
		t.Fatalf("launch survived: ctx=%v permit=%v", ctx.Err(), p.Err())
	}
	if a.Err() != nil || sibling.Err() != nil || siblingCtx.Err() != nil || other.Err() != nil {
		t.Fatal("withdrawal canceled unrelated authority")
	}
	rows := c.Snapshot()
	if len(rows) != 3 {
		t.Fatalf("observations lost: %+v", rows)
	}
	for _, row := range rows {
		for _, b := range row.BLegs {
			if b.ID == "target" {
				t.Fatalf("withdrawn entry still visible: %+v", row)
			}
		}
	}
	selectedCommit(t, siblingPermit)
	selectedCommit(t, otherPermit)
	_, later := selectedLaunch(t, a, "later")
	selectedCommit(t, later)
}

func TestTerminateBLeg_SelectedMissAndReuse(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	a := c.StartObservedALeg("a", false, leglifecycle.LiveFacts{})
	_, p := selectedLaunch(t, a, "b")
	wrong := c.StartObservedALeg("wrong", false, leglifecycle.LiveFacts{})
	defer wrong.End()
	for _, ids := range [][2]string{{"wrong", "b"}, {"a", "missing"}, {"", "b"}, {"a", ""}} {
		got, err := c.TerminateBLeg(t.Context(), ids[0], ids[1])
		if err != nil || got != (leglifecycle.BLegTerminationResult{}) {
			t.Fatalf("miss echoed/reserved: %+v %v", got, err)
		}
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if result, err := c.TerminateBLeg(canceled, "a", "b"); result.Accepted || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled management request accepted: %+v %v", result, err)
	}
	selectedCommit(t, p)
	p.Release()
	got, err := c.TerminateBLeg(t.Context(), "a", "b")
	if err != nil || got.Accepted {
		t.Fatalf("released target accepted: %+v %v", got, err)
	}
	_, again := selectedLaunch(t, a, "b")
	selectedCommit(t, again)
	a.End()
	got, err = c.TerminateBLeg(t.Context(), "a", "b")
	if err != nil || got != (leglifecycle.BLegTerminationResult{}) {
		t.Fatalf("ended observation accepted: %+v %v", got, err)
	}
	later := c.StartObservedALeg("a", false, leglifecycle.LiveFacts{})
	_, fresh := selectedLaunch(t, later, "b")
	selectedCommit(t, fresh)
	selectedAccept(t, c, "a", "b", false)
}

func TestTerminateBLeg_SelectedLateCommit(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	a := c.StartObservedALeg("a", false, leglifecycle.LiveFacts{})
	_, stale := selectedLaunch(t, a, "b")
	openEntered := make(chan struct{})
	openRelease := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-openRelease:
		default:
			close(openRelease)
		}
	})
	late := &recordingBLeg{}
	type committed struct {
		result leglifecycle.LaunchCommitResult
		err    error
	}
	openDone := make(chan committed, 1)
	go func() {
		close(openEntered)
		<-openRelease // Open deliberately ignores its canceled context.
		result, err := stale.Commit(late)
		openDone <- committed{result: result, err: err}
	}()
	<-openEntered
	selectedAccept(t, c, "a", "b", true)
	_, successor := selectedLaunch(t, a, "b")
	live := selectedCommit(t, successor)
	close(openRelease)
	commit := <-openDone
	res, err := commit.result, commit.err
	if !res.Canceled || res.Cause != leglifecycle.OperatorCancelCause() || !errors.Is(err, leglifecycle.ErrBLegWithdrawn) {
		t.Fatalf("late commit = %+v %v", res, err)
	}
	if len(late.calls()) != 0 {
		t.Fatal("Commit stole opening owner's late cleanup")
	}
	stale.Abort()
	stale.Release()
	if !successor.TryMarkBridged() {
		t.Fatal("stale permit retired successor")
	}
	if a.Err() != nil {
		t.Fatalf("attempt rejection canceled lineage: %v", a.Err())
	}
	// The opening/handoff owner, not the coordinator, disposes the refused handle.
	late.Cancel(t.Context(), res.Cause)
	if err := late.Close(); err != nil {
		t.Fatal(err)
	}
	selectedAccept(t, c, "a", "b", false)
	if !reflect.DeepEqual(live.calls(), []string{"cancel:explicit", "close"}) || len(late.calls()) != 2 {
		t.Fatalf("cleanup live=%v late=%v", live.calls(), late.calls())
	}
}

func TestTerminateBLeg_SelectedBridgeOrders(t *testing.T) {
	for _, bridgeFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "withdraw-first", true: "bridge-first"}[bridgeFirst], func(t *testing.T) {
			c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
			a := c.StartObservedALeg("a", true, leglifecycle.LiveFacts{})
			_, p := selectedLaunch(t, a, "b")
			target := selectedCommit(t, p)
			_, survivor := selectedLaunch(t, a, "survivor")
			selectedCommit(t, survivor)
			bridgeGate := make(chan struct{})
			t.Cleanup(func() {
				select {
				case <-bridgeGate:
				default:
					close(bridgeGate)
				}
			})
			bridgeDone := make(chan bool, 1)
			go func() {
				<-bridgeGate
				bridgeDone <- p.TryMarkBridged()
			}()
			if bridgeFirst {
				close(bridgeGate)
				if !<-bridgeDone {
					t.Fatal("live bridge refused")
				}
			}
			selectedAccept(t, c, "a", "b", false)
			if !bridgeFirst {
				close(bridgeGate)
				if <-bridgeDone {
					t.Fatal("withdrawn contender won bridge race")
				}
			}
			want := leglifecycle.ErrBLegWithdrawn
			if bridgeFirst {
				want = leglifecycle.ErrOperatorTerminated
			}
			if !errors.Is(p.Err(), want) || a.Err() != nil {
				t.Fatalf("marker=%v lineage=%v", p.Err(), a.Err())
			}
			if p.TryMarkBridged() {
				t.Fatal("withdrawn attempt published as bridge")
			}
			if !bridgeFirst && !survivor.TryMarkBridged() {
				t.Fatal("surviving opened contender could not bridge")
			}
			if err := a.Cancel(t.Context(), leglifecycle.CancelCause{Kind: leglifecycle.CancelExplicit}); err != nil {
				t.Fatal(err)
			}
			if len(target.calls()) != 2 {
				t.Fatalf("detached target cleaned more than once: %v", target.calls())
			}
		})
	}
}

func TestTerminateBLeg_SelectedStalePermitPreservesSuccessor(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	a := c.StartObservedALeg("a", false, leglifecycle.LiveFacts{})
	_, stale := selectedLaunch(t, a, "b")
	_, current := selectedLaunch(t, a, "b")
	late := &recordingBLeg{}
	res, err := stale.Commit(late)
	if !res.Canceled || !errors.Is(err, leglifecycle.ErrBLegInactive) {
		t.Fatalf("superseded launch accepted: %+v %v", res, err)
	}
	live := selectedCommit(t, current)
	stale.Release()
	if stale.TryMarkBridged() || !current.TryMarkBridged() {
		t.Fatal("bridge identity not fenced")
	}
	selectedAccept(t, c, "a", "b", false)
	if len(live.calls()) != 2 || len(late.calls()) != 0 {
		t.Fatalf("cleanup current=%v stale=%v", live.calls(), late.calls())
	}
}

func TestTerminateBLeg_SelectedDirectRegistration(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	a := c.StartObservedALeg("a", false, leglifecycle.LiveFacts{})
	b := &recordingBLeg{}
	p, err := a.RegisterBLegWithPermit(t.Context(), leglifecycle.BLegHandle{ID: "b", Attempt: b})
	if err != nil || p == nil {
		t.Fatalf("direct receipt = %v %v", p, err)
	}
	if !p.TryMarkBridged() {
		t.Fatal("direct registration cannot bridge")
	}
	selectedAccept(t, c, "a", "b", false)
	replacement := &recordingBLeg{}
	res, err := p.Commit(replacement)
	if !res.Canceled || !errors.Is(err, leglifecycle.ErrBLegWithdrawn) || len(replacement.calls()) != 0 {
		t.Fatalf("direct fallback resurrected withdrawn entry: %+v %v", res, err)
	}
	if !errors.Is(p.Err(), leglifecycle.ErrOperatorTerminated) || a.Err() != nil {
		t.Fatalf("direct marker=%v scope=%v", p.Err(), a.Err())
	}
}

func TestTerminateBLeg_SelectedCurrentEntry(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	first := c.StartObservedALeg("a", false, leglifecycle.LiveFacts{Principal: "first"})
	next := c.StartObservedALeg("a", false, leglifecycle.LiveFacts{Principal: "next"})
	_, opened := selectedLaunch(t, first, "b")
	handle := selectedCommit(t, opened)
	_, launching := selectedLaunch(t, next, "b")
	selectedAccept(t, c, "a", "b", true)
	if len(handle.calls()) != 0 || !opened.TryMarkBridged() {
		t.Fatal("withdrew hidden older entry instead of current launch")
	}
	if !errors.Is(launching.Err(), leglifecycle.ErrBLegWithdrawn) || first.Err() != nil || next.Err() != nil {
		t.Fatal("wrong incarnation/observation marked")
	}
	selectedAccept(t, c, "a", "b", false)
	if len(handle.calls()) != 2 {
		t.Fatalf("older still-live entry cleanup=%v", handle.calls())
	}
}

func TestTerminateBLeg_SelectedDirectSuccessorFencesLateLaunch(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	a := c.StartObservedALeg("a", false, leglifecycle.LiveFacts{})
	ctx, old := selectedLaunch(t, a, "b")
	handle := &recordingBLeg{}
	next, err := a.RegisterBLegWithPermit(t.Context(), leglifecycle.BLegHandle{ID: "b", Attempt: handle})
	if err != nil {
		t.Fatal(err)
	}
	late := &recordingBLeg{}
	if result, err := old.Commit(late); !result.Canceled || !errors.Is(err, leglifecycle.ErrBLegInactive) {
		t.Fatalf("old launch replaced direct successor: %+v %v", result, err)
	}
	old.Release()
	if ctx.Err() == nil || !next.TryMarkBridged() || len(late.calls()) != 0 {
		t.Fatal("direct registration lost current incarnation/late cleanup ownership")
	}
	selectedAccept(t, c, "a", "b", false)
	if len(handle.calls()) != 2 {
		t.Fatalf("direct successor cleanup=%v", handle.calls())
	}
}

type selectedBlockingBLeg struct {
	entered    chan struct{}
	release    chan struct{}
	closeCalls atomic.Int32
	cause      leglifecycle.CancelCause
}

func (b *selectedBlockingBLeg) Recv(context.Context) (aipapi.Event, error) {
	return aipapi.Event{}, nil
}

func (b *selectedBlockingBLeg) Cancel(ctx context.Context, cause leglifecycle.CancelCause) leglifecycle.CancelResult {
	b.cause = cause
	close(b.entered)
	select {
	case <-b.release:
		return leglifecycle.CancelResult{Mode: leglifecycle.CancelModeProvider}
	case <-ctx.Done():
		return leglifecycle.CancelResult{Err: ctx.Err()}
	}
}
func (b *selectedBlockingBLeg) Close() error { b.closeCalls.Add(1); return nil }

func TestTerminateBLeg_SelectedCleanupDisconnect(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	a := c.StartObservedALeg("a", false, leglifecycle.LiveFacts{})
	_, p := selectedLaunch(t, a, "b")
	b := &selectedBlockingBLeg{entered: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(b.release) }) }
	t.Cleanup(release)
	if _, err := p.Commit(b); err != nil {
		t.Fatal(err)
	}
	management, disconnect := context.WithCancel(t.Context())
	type outcome struct {
		result leglifecycle.BLegTerminationResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() { result, err := c.TerminateBLeg(management, "a", "b"); done <- outcome{result, err} }()
	select {
	case <-b.entered:
	case early := <-done:
		t.Fatalf("withdrawal returned without cleanup: %+v", early)
	}
	disconnect()
	// These operations require both lifecycle locks; cleanup must not retain either.
	_, next := selectedLaunch(t, a, "next")
	selectedCommit(t, next)
	got, err := c.TerminateBLeg(t.Context(), "a", "b")
	if err != nil || got.Accepted {
		t.Fatalf("duplicate acceptance: %+v %v", got, err)
	}
	if len(c.Snapshot()) != 1 || a.Err() != nil {
		t.Fatal("cleanup withdrew observation")
	}
	release()
	result := <-done
	if result.err != nil || !result.result.Accepted || result.result.Partial || b.closeCalls.Load() != 1 || b.cause != leglifecycle.OperatorCancelCause() {
		t.Fatalf("cleanup = %+v closes=%d cause=%+v", result, b.closeCalls.Load(), b.cause)
	}
}

func TestTerminateBLeg_SelectedCleanupTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{CancelTimeout: time.Second})
		a := c.StartObservedALeg("a", false, leglifecycle.LiveFacts{})
		_, p := selectedLaunch(t, a, "b")
		b := &selectedBlockingBLeg{entered: make(chan struct{}), release: make(chan struct{})}
		if _, err := p.Commit(b); err != nil {
			t.Fatal(err)
		}
		result, err := c.TerminateBLeg(t.Context(), "a", "b")
		if !result.Accepted || !result.Partial || !errors.Is(err, context.DeadlineExceeded) || b.closeCalls.Load() != 1 {
			t.Fatalf("timeout=%+v %v closes=%d", result, err, b.closeCalls.Load())
		}
		_, next := selectedLaunch(t, a, "b")
		selectedCommit(t, next)
		if !next.TryMarkBridged() || a.Err() != nil {
			t.Fatal("timeout reattached or reserved ID")
		}
	})
}

func TestTerminateBLeg_SelectedWake(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	a := c.StartObservedALeg("a", false, leglifecycle.LiveFacts{})
	_, p := selectedLaunch(t, a, "b")
	selectedCommit(t, p)
	if !p.TryMarkBridged() {
		t.Fatal("bridge refused")
	}
	wake := make(chan struct{})
	stop := p.OnOperatorTermination(func() { close(wake) })
	defer stop()
	stopped := p.OnOperatorTermination(func() { t.Error("stopped callback invoked") })
	if !stopped() {
		t.Fatal("callback already started before withdrawal")
	}
	selectedAccept(t, c, "a", "b", false)
	select {
	case <-wake:
	case <-time.After(time.Second):
		t.Fatal("entry wake not delivered")
	}
	if stop() {
		t.Fatal("stop claimed to prevent an already invoked wake")
	}
	if a.Err() != nil {
		t.Fatal("wake canceled shared authority")
	}
	late := make(chan struct{})
	stopLate := p.OnOperatorTermination(func() { close(late) })
	defer stopLate()
	select {
	case <-late:
	case <-time.After(time.Second):
		t.Fatal("late subscription missed withdrawal")
	}
}
