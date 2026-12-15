package keepwarm

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/promptcache"
)

type fixedResultController struct {
	response promptcache.RenewResponse
	err      error
	calls    atomic.Int64
	releases atomic.Int64
}

type releaseTrackingController struct {
	fixedResultController
	releaseStarted chan struct{}
	unblockFirst   chan struct{}
}

func (c *releaseTrackingController) Release(ctx context.Context, _ promptcache.ReleaseRequest) error {
	if c.releases.Add(1) == 1 {
		close(c.releaseStarted)
		select {
		case <-c.unblockFirst:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (c *fixedResultController) Renew(context.Context, promptcache.RenewRequest) (promptcache.RenewResponse, error) {
	c.calls.Add(1)
	return c.response, c.err
}

func (c *fixedResultController) Release(context.Context, promptcache.ReleaseRequest) error {
	c.releases.Add(1)
	return nil
}

func armTestTarget(t *testing.T, m *Manager, ctl promptcache.Controller, observation promptcache.Observation) ArmResult {
	t.Helper()
	return m.ArmFromCommittedTurn(ArmInput{
		ALegID: "a", BLegID: "b", CommittedSuccessful: true, ToolEvents: osTool(),
		Observations: []promptcache.Observation{observation}, BackendInstanceID: "backend",
		CanonicalModelID: "model", Controller: ctl,
	})
}

func TestManagerMinimumResidencyNeedsExplicitHeuristic(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	ctl := &fixedResultController{}
	o := testObservation(now, promptcache.LifecycleMinimumResidency, 0)
	m, err := NewManager(DefaultConfig(), clock, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if got := armTestTarget(t, m, ctl, o); got.Armed {
		t.Fatalf("minimum-residency target unexpectedly armed: %+v", got)
	}
	cfg := DefaultConfig()
	cfg.HeuristicOverrides = []HeuristicOverride{{BackendInstance: "backend", CanonicalModel: "model", Interval: time.Minute}}
	m, err = NewManager(cfg, clock, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if got := armTestTarget(t, m, ctl, o); !got.Armed {
		t.Fatalf("heuristic target did not arm: %+v", got)
	}
	due, ok := m.NextDue()
	if !ok || !due.Equal(now.Add(time.Minute)) {
		t.Fatalf("due=%v ok=%v", due, ok)
	}
}

func TestManagerCapacityKeepsEarliestDueTarget(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	ctl := &fixedResultController{}
	cfg := DefaultConfig()
	cfg.MaxActiveTargets = 1
	m, err := NewManager(cfg, clock, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	late := testObservation(now, promptcache.LifecycleSlidingExpiry, 10*time.Minute)
	late.TargetID = "late"
	early := testObservation(now, promptcache.LifecycleSlidingExpiry, time.Minute)
	early.TargetID = "early"
	result := m.ArmFromCommittedTurn(ArmInput{ALegID: "a", BLegID: "b", CommittedSuccessful: true, ToolEvents: osTool(), Observations: []promptcache.Observation{late, early}, BackendInstanceID: "backend", CanonicalModelID: "model", Controller: ctl})
	if !result.Armed || result.TargetCount != 1 {
		t.Fatalf("result=%+v", result)
	}
	due, ok := m.NextDue()
	if !ok || due.After(now.Add(50*time.Second)) {
		t.Fatalf("earliest target was not retained: due=%v ok=%v", due, ok)
	}
	if err := m.Quiesce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ctl.releases.Load() < 1 {
		t.Fatalf("releases=%d", ctl.releases.Load())
	}
}

func TestManagerBudgetExpiryStopsWithoutProviderCall(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	ctl := &fixedResultController{}
	cfg := DefaultConfig()
	cfg.MaxIdleDuration = 10 * time.Second
	m, err := NewManager(cfg, clock, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if got := armTestTarget(t, m, ctl, testObservation(now, promptcache.LifecycleSlidingExpiry, time.Minute)); !got.Armed {
		t.Fatal(got)
	}
	clock.Advance(11 * time.Second)
	m.RunDue(context.Background())
	m.renewWG.Wait()
	if ctl.calls.Load() != 0 || m.ActiveEpochCount() != 0 {
		t.Fatalf("calls=%d epochs=%d", ctl.calls.Load(), m.ActiveEpochCount())
	}
}

func TestManagerStopsOnStatusesAndDoesNotRetry(t *testing.T) {
	t.Parallel()
	statuses := []promptcache.RenewStatus{promptcache.Stale, promptcache.Unsupported, promptcache.ColdRecreated, promptcache.StillResident}
	for _, status := range statuses {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
			clock := &testClock{now: now}
			ctl := &fixedResultController{response: promptcache.RenewResponse{Result: promptcache.RenewResult{Status: status}}}
			m, err := NewManager(DefaultConfig(), clock, Hooks{})
			if err != nil {
				t.Fatal(err)
			}
			if got := armTestTarget(t, m, ctl, testObservation(now, promptcache.LifecycleSlidingExpiry, time.Minute)); !got.Armed {
				t.Fatal(got)
			}
			clock.Advance(50 * time.Second)
			m.RunDue(context.Background())
			m.renewWG.Wait()
			if ctl.calls.Load() != 1 {
				t.Fatalf("calls=%d", ctl.calls.Load())
			}
			if m.ActiveEpochCount() != 0 {
				t.Fatalf("status %s retained epoch", status)
			}
		})
	}
}

func TestManagerQuiesceRejectsLateArmAndWaitsForRelease(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	ctl := &fixedResultController{}
	m, err := NewManager(DefaultConfig(), clock, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if got := armTestTarget(t, m, ctl, testObservation(now, promptcache.LifecycleSlidingExpiry, time.Minute)); !got.Armed {
		t.Fatal(got)
	}
	if err := m.Quiesce(context.Background()); err != nil {
		t.Fatal(err)
	}
	late := armTestTarget(t, m, ctl, testObservation(now, promptcache.LifecycleSlidingExpiry, time.Minute))
	if late.Armed || late.Reason != "generation_quiescing" {
		t.Fatalf("late arm=%+v", late)
	}
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	for ctl.releases.Load() < 2 {
		select {
		case <-deadline.C:
			t.Fatalf("releases=%d", ctl.releases.Load())
		case <-time.After(time.Millisecond):
		}
	}
}

func TestManagerQuiesceDoesNotDropReleasesAcrossEpochs(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	ctl := &releaseTrackingController{
		releaseStarted: make(chan struct{}),
		unblockFirst:   make(chan struct{}),
	}
	cfg := DefaultConfig()
	cfg.MaxActiveTargets = 3
	m, err := NewManager(cfg, clock, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	for _, aLegID := range []string{"a", "c", "d"} {
		o := testObservation(now, promptcache.LifecycleSlidingExpiry, time.Minute)
		o.ALegID = aLegID
		result := m.ArmFromCommittedTurn(ArmInput{
			ALegID: aLegID, BLegID: "b", CommittedSuccessful: true, ToolEvents: osTool(),
			Observations: []promptcache.Observation{o}, BackendInstanceID: "backend", Controller: ctl,
		})
		if !result.Armed {
			t.Fatalf("a-leg %q was not armed: %+v", aLegID, result)
		}
	}

	done := make(chan error, 1)
	go func() { done <- m.Quiesce(context.Background()) }()
	select {
	case <-ctl.releaseStarted:
	case <-time.After(time.Second):
		t.Fatal("first release did not start")
	}
	close(ctl.unblockFirst)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("quiesce did not finish")
	}
	if got := ctl.releases.Load(); got != 3 {
		t.Fatalf("releases=%d, expected every epoch target to be released", got)
	}
}

func TestManagerQuiesceRejectsConcurrentArmWhileShutdownIsInProgress(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	started := make(chan struct{}, 1)
	unblock := make(chan struct{})
	ctl := &testController{started: started, unblock: unblock, ignoreCancel: true}
	m, err := NewManager(DefaultConfig(), clock, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if got := armTestTarget(t, m, ctl, testObservation(now, promptcache.LifecycleSlidingExpiry, time.Minute)); !got.Armed {
		t.Fatal(got)
	}
	clock.Advance(50 * time.Second)
	m.RunDue(context.Background())
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("renewal did not start")
	}

	short, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	if err := m.Quiesce(short); err == nil {
		t.Fatal("quiesce unexpectedly completed while renewal was blocked")
	}
	cancel()

	lateObservation := testObservation(now, promptcache.LifecycleSlidingExpiry, time.Minute)
	lateObservation.Handle = promptcache.Handle("late-observation")
	late := m.ArmFromCommittedTurn(ArmInput{
		ALegID: "a", BLegID: "b", CommittedSuccessful: true, ToolEvents: []aipapi.ToolEvent{{Kind: aipapi.ToolEventFinished, Category: aipapi.ToolCategoryOSCommand}},
		Observations: []promptcache.Observation{lateObservation}, BackendInstanceID: "backend", Controller: ctl,
	})
	if late.Armed || late.Reason != "generation_quiescing" {
		t.Fatalf("concurrent late arm = %+v", late)
	}

	close(unblock)
	if err := m.Quiesce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := ctl.releases.Load(); got != 3 {
		t.Fatalf("released handles = %d, want original, stale renewal replacement and rejected late observation", got)
	}
}

func TestManagerControlErrorIsRetiredWithoutRetry(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	ctl := &fixedResultController{err: errors.New("provider unavailable")}
	m, err := NewManager(DefaultConfig(), clock, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if got := armTestTarget(t, m, ctl, testObservation(now, promptcache.LifecycleSlidingExpiry, time.Minute)); !got.Armed {
		t.Fatal(got)
	}
	clock.Advance(50 * time.Second)
	m.RunDue(context.Background())
	m.renewWG.Wait()
	if ctl.calls.Load() != 1 || m.ActiveEpochCount() != 0 {
		t.Fatalf("calls=%d epochs=%d", ctl.calls.Load(), m.ActiveEpochCount())
	}
}

// gatedReleaseController blocks Release for handles present in gates until
// the gate channel is closed, so a test can hold a release in flight.
type gatedReleaseController struct {
	releases atomic.Int64
	started  chan string
	gates    map[string]chan struct{}
}

func (c *gatedReleaseController) Renew(context.Context, promptcache.RenewRequest) (promptcache.RenewResponse, error) {
	return promptcache.RenewResponse{}, nil
}

func (c *gatedReleaseController) Release(ctx context.Context, req promptcache.ReleaseRequest) error {
	c.releases.Add(1)
	c.started <- string(req.Handle)
	if gate, ok := c.gates[string(req.Handle)]; ok {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func waitReleaseStarted(t *testing.T, ctl *gatedReleaseController, want string) {
	t.Helper()
	select {
	case got := <-ctl.started:
		if got != want {
			t.Fatalf("release started for handle %q, want %q", got, want)
		}
	case <-time.After(time.Second):
		t.Fatalf("release for handle %q did not start", want)
	}
}

func TestManagerQuiesceWaitsForLateReleaseDeliveredWhileQuiescing(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	firstGate := make(chan struct{})
	lateGate := make(chan struct{})
	openFirst := sync.OnceFunc(func() { close(firstGate) })
	openLate := sync.OnceFunc(func() { close(lateGate) })
	t.Cleanup(openFirst)
	t.Cleanup(openLate)
	ctl := &gatedReleaseController{
		started: make(chan string, 4),
		gates: map[string]chan struct{}{
			"opaque":           firstGate,
			"late-observation": lateGate,
		},
	}
	m, err := NewManager(DefaultConfig(), clock, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if got := armTestTarget(t, m, ctl, testObservation(now, promptcache.LifecycleSlidingExpiry, time.Minute)); !got.Armed {
		t.Fatal(got)
	}
	quiesceDone := make(chan error, 1)
	go func() { quiesceDone <- m.Quiesce(context.Background()) }()
	waitReleaseStarted(t, ctl, "opaque")

	// The first release is still blocked inside the serialized release
	// loop, so the late delivery queues behind it and finishQuiesce
	// cannot publish quiesce completion before the late release runs.
	late := testObservation(now, promptcache.LifecycleSlidingExpiry, time.Minute)
	late.Handle = promptcache.Handle("late-observation")
	if got := armTestTarget(t, m, ctl, late); got.Armed || got.Reason != "generation_quiescing" {
		t.Fatalf("late arm=%+v", got)
	}

	openFirst()
	waitReleaseStarted(t, ctl, "late-observation")
	select {
	case err := <-quiesceDone:
		t.Fatalf("Quiesce returned (%v) while the late release was still blocked", err)
	case <-time.After(200 * time.Millisecond):
	}
	openLate()
	select {
	case err := <-quiesceDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Quiesce did not return after the late release finished")
	}
	if got := ctl.releases.Load(); got != 2 {
		t.Fatalf("releases=%d, want queued and late releases", got)
	}
}

func TestManagerQuiesceWaitsForLateReleaseDeliveredAfterQuiesce(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	lateGate := make(chan struct{})
	openLate := sync.OnceFunc(func() { close(lateGate) })
	t.Cleanup(openLate)
	ctl := &gatedReleaseController{
		started: make(chan string, 4),
		gates:   map[string]chan struct{}{"late-observation": lateGate},
	}
	m, err := NewManager(DefaultConfig(), clock, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Quiesce(context.Background()); err != nil {
		t.Fatal(err)
	}
	late := testObservation(now, promptcache.LifecycleSlidingExpiry, time.Minute)
	late.Handle = promptcache.Handle("late-observation")
	if got := armTestTarget(t, m, ctl, late); got.Armed || got.Reason != "generation_quiescing" {
		t.Fatalf("late arm=%+v", got)
	}
	waitReleaseStarted(t, ctl, "late-observation")

	quiesceDone := make(chan error, 1)
	go func() { quiesceDone <- m.Quiesce(context.Background()) }()
	select {
	case err := <-quiesceDone:
		t.Fatalf("Quiesce returned (%v) while the late release was still blocked", err)
	case <-time.After(200 * time.Millisecond):
	}
	openLate()
	select {
	case err := <-quiesceDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Quiesce did not return after the late release finished")
	}
	if got := ctl.releases.Load(); got != 1 {
		t.Fatalf("releases=%d, want the late release", got)
	}
}

// Late releases delivered after quiesce must run through the same
// serialized, in-flight-deduped release path as queued releases: a
// duplicate delivery of the handle currently releasing and a distinct
// delivery both wait behind the blocked release instead of each
// spawning a concurrent goroutine.
func TestManagerQuiesceSerializesLateReleasesAfterQuiesce(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	clock := &testClock{now: now}
	lateGate := make(chan struct{})
	openLate := sync.OnceFunc(func() { close(lateGate) })
	t.Cleanup(openLate)
	ctl := &gatedReleaseController{
		started: make(chan string, 8),
		gates:   map[string]chan struct{}{"late-a": lateGate},
	}
	m, err := NewManager(DefaultConfig(), clock, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Quiesce(context.Background()); err != nil {
		t.Fatal(err)
	}
	lateA := testObservation(now, promptcache.LifecycleSlidingExpiry, time.Minute)
	lateA.Handle = promptcache.Handle("late-a")
	if got := armTestTarget(t, m, ctl, lateA); got.Armed || got.Reason != "generation_quiescing" {
		t.Fatalf("late arm=%+v", got)
	}
	waitReleaseStarted(t, ctl, "late-a")

	if got := armTestTarget(t, m, ctl, lateA); got.Armed || got.Reason != "generation_quiescing" {
		t.Fatalf("duplicate late arm=%+v", got)
	}
	lateB := testObservation(now, promptcache.LifecycleSlidingExpiry, time.Minute)
	lateB.Handle = promptcache.Handle("late-b")
	if got := armTestTarget(t, m, ctl, lateB); got.Armed || got.Reason != "generation_quiescing" {
		t.Fatalf("late-b arm=%+v", got)
	}
	select {
	case got := <-ctl.started:
		t.Fatalf("release for %q started while the late-a release was blocked; late releases must serialize and dedupe the in-flight handle", got)
	case <-time.After(200 * time.Millisecond):
	}

	openLate()
	waitReleaseStarted(t, ctl, "late-b")
	if err := m.Quiesce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := ctl.releases.Load(); got != 2 {
		t.Fatalf("releases=%d, want late-a once (duplicate deduped) and late-b once", got)
	}
}
