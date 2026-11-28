package proxymemory

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/response"
)

// Claim-candidate isolation and shutdown evidence (crash safety CS10, review
// rework). These cases complement the store contract: the store isolates one
// candidate's claim transaction and keeps claiming, and the worker must turn
// that partial result into "the poisoned candidate is skipped for this tick, the
// healthy ones are still served" instead of "the phase ends".

// TestWorkerPhase1PoisonedCandidateDoesNotStarveTheTick pins the worker half of
// the anti-starvation rule: the store reports one isolated session candidate,
// the worker counts it on the bounded panic event, carries it into the next
// tick-local exclusion list, and still extracts the healthy session behind it.
// No phase 1 attempt fails, because no claim existed for the poisoned one.
func TestWorkerPhase1PoisonedCandidateDoesNotStarveTheTick(t *testing.T) {
	cfg := workerTestConfig()
	cfg.Phase1Batch = 2
	h := newWorkerTestHarness(t, cfg)
	ownerB := workerOwnerFor(workerPanicOwnerBID, "project-owner-b")
	h.store.sessionPool = []ClaimedSession{
		workerSessionFor(workerOwnerFor(workerTestPrincipal, workerTestProject), workerTestALeg1, h.base),
		workerSessionFor(ownerB, workerTestALeg2, h.base),
	}
	h.store.sessionClaimIsolations = []*ClaimIsolation{NewClaimIsolation(ClaimOperationSession,
		[]ClaimCandidate{{Owner: workerOwnerFor(workerTestPrincipal, workerTestProject), ALegID: workerTestALeg1}},
		nil)}

	h.worker.Tick(context.Background())

	if got := captureCounter(t, h.metrics, EventWorkerPanic); got != 1 {
		t.Fatalf("worker_panic = %v, want the isolated candidate reported once", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase1Failed); got != 0 {
		t.Fatalf("phase1_failed = %v, want 0: no claim existed for the poisoned candidate", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase1Succeeded); got != 1 {
		t.Fatalf("phase1_succeeded = %v, want the healthy owner's extraction", got)
	}
	completes := h.store.completeCalls()
	if len(completes) != 1 {
		t.Fatalf("CompleteSession calls = %d, want only the healthy session", len(completes))
	}
	if got := completes[0].session.Owner; got != ownerB {
		t.Fatalf("completed owner = %+v, want %+v", got, ownerB)
	}
	claims := h.store.sessionClaimCalls()
	if len(claims) < 2 {
		t.Fatalf("ClaimSessions calls = %d, want a second claim after the isolation", len(claims))
	}
	if got := claims[1].ExcludeSessionALegs; len(got) != 1 || got[0] != workerTestALeg1 {
		t.Fatalf("second claim exclusions = %v, want the isolated A-leg %q", got, workerTestALeg1)
	}
	workerAssertNoPanicLeak(t, h)
}

// TestWorkerPhase2PoisonedBankDoesNotStarveTheTick is the phase 2 half: a
// poisoned bank is skipped for the tick and another owner's bank is still
// published.
func TestWorkerPhase2PoisonedBankDoesNotStarveTheTick(t *testing.T) {
	cfg := workerTestConfig()
	cfg.Phase2Batch = 2
	h := newWorkerTestHarness(t, cfg)
	h.aux.text = workerPhase2Output
	ownerA := workerOwnerFor(workerTestPrincipal, workerTestProject)
	ownerB := workerOwnerFor(workerPanicOwnerBID, "project-owner-b")
	h.store.bankPool = []ClaimedBank{workerBankOfOwner(ownerA), workerBankOfOwner(ownerB)}
	h.store.extractions = []Extraction{workerExtraction(h.base)}
	h.store.bankClaimIsolations = []*ClaimIsolation{NewClaimIsolation(ClaimOperationBanks,
		[]ClaimCandidate{{Owner: ownerA}}, nil)}

	h.worker.Tick(context.Background())

	if got := captureCounter(t, h.metrics, EventWorkerPanic); got != 1 {
		t.Fatalf("worker_panic = %v, want the isolated bank reported once", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase2Failed); got != 0 {
		t.Fatalf("phase2_failed = %v, want 0: no lease existed for the poisoned bank", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase2Published); got != 1 {
		t.Fatalf("phase2_published = %v, want the healthy owner's publication", got)
	}
	publishes := h.store.publishCalls()
	if len(publishes) != 1 || publishes[0].bank.Owner != ownerB {
		t.Fatalf("publications = %+v, want only %+v", publishes, ownerB)
	}
	claims := h.store.bankClaimCalls()
	if len(claims) < 2 {
		t.Fatalf("ClaimBanks calls = %d, want a second claim after the isolation", len(claims))
	}
	if got := claims[1].ExcludeBankOwners; len(got) != 1 || got[0] != ownerA {
		t.Fatalf("second claim exclusions = %+v, want the isolated owner %+v", got, ownerA)
	}
	workerAssertNoPanicLeak(t, h)
}

// TestWorkerIsolationThenGenuineFailureEndsThePhase pins the combination: when a
// claim call isolates one candidate AND reports a genuine failure of its own, the
// isolation is still counted and the failure still ends the phase, so neither
// half of the report is lost.
func TestWorkerIsolationThenGenuineFailureEndsThePhase(t *testing.T) {
	h := newWorkerTestHarness(t, workerTestConfig())
	h.store.sessionClaimIsolations = []*ClaimIsolation{NewClaimIsolation(ClaimOperationSession,
		[]ClaimCandidate{{Owner: workerOwnerFor(workerTestPrincipal, workerTestProject), ALegID: workerTestALeg1}},
		errStoreUnavailableForTest)}
	h.store.sessions = []ClaimedSession{workerClaimedSession(workerTestALeg2, h.base)}

	h.worker.Tick(context.Background())

	if got := captureCounter(t, h.metrics, EventWorkerPanic); got != 1 {
		t.Fatalf("worker_panic = %v, want the isolated candidate reported", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase1Failed); got != 1 {
		t.Fatalf("phase1_failed = %v, want the genuine failure counted once", got)
	}
	if got := len(h.store.completeCalls()); got != 0 {
		t.Fatalf("CompleteSession calls = %d, want none after a genuine claim failure", got)
	}
	requireLogClassification(t, h.logs.warnRecords(), "panic")
}

// TestCaptureInFlightPanicRacingStopKeepsTheDrainBudget pins the shutdown
// evidence: the writer's single in-flight write panics while Stop is waiting, and
// Stop still joins the writer inside its budget with the queue fully drained, so
// a recovered panic never turns shutdown into a hang or an unbounded drain.
func TestCaptureInFlightPanicRacingStopKeepsTheDrainBudget(t *testing.T) {
	h := newCaptureTestHarness(t, capturePanicConfig())
	store := &capturePanicRacingStopStore{
		capturePanicStore: newCapturePanicStore("", capturePanicSecret),
		entered:           make(chan struct{}),
		release:           make(chan struct{}),
	}
	h.capture.store = store

	captureQueueTurn(t, h.capture, "trace-racing", capturePanicALeg, capturePanicPrincipal, "racing output", false)
	captureQueueTurn(t, h.capture, "trace-after", captureHealthyALeg, captureHealthyPrincipal, "after output", false)
	if err := h.capture.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-store.entered

	stopDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		stopDone <- h.capture.Stop(ctx)
	}()
	// The in-flight write panics only after Stop is already waiting for the
	// writer, which is the race this case exists for.
	store.releasePanic()

	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop = %v, want a clean join inside the budget", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stop never returned after an in-flight panicking write")
	}
	select {
	case <-h.capture.writerDone:
	default:
		t.Fatal("capture writer still running after Stop")
	}
	if got := len(h.capture.queue); got != 0 {
		t.Fatalf("queued jobs after the drain = %d, want 0", got)
	}
	if got := captureCounter(t, h.metrics, EventCaptureError); got != 1 {
		t.Fatalf("%s = %v, want the in-flight panic counted once", EventCaptureError, got)
	}
	if got := captureCounter(t, h.metrics, EventCaptureRecorded); got != 1 {
		t.Fatalf("%s = %v, want the job behind the panic drained", EventCaptureRecorded, got)
	}
}

// capturePanicRacingStopStore holds its first write until the test releases it,
// then panics with the shared payload; every later write succeeds.
type capturePanicRacingStopStore struct {
	*capturePanicStore
	once    sync.Once
	entered chan struct{}
	release chan struct{}
	panics  sync.Once
}

func (s *capturePanicRacingStopStore) UpsertSession(_ context.Context, c SessionCapture) (UpsertOutcome, error) {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
		s.panics.Do(func() { panic(capturePanicSecret) })
	})
	return s.capturePanicStore.UpsertSession(context.Background(), c)
}

// releasePanic lets the held write proceed into its panic.
func (s *capturePanicRacingStopStore) releasePanic() { close(s.release) }

// TestCaptureFirstTurnAmbiguousCommitIsNeverDuplicated pins the ambiguous durable
// outcome of a first-turn write: the commit lands and THEN the store panics. The
// decision must move to its terminal failed state (its own turn never replays it),
// and the writer must never write it a second time.
func TestCaptureFirstTurnAmbiguousCommitIsNeverDuplicated(t *testing.T) {
	h := newCaptureTestHarness(t, capturePanicConfig())
	store := newCapturePanicStore("", capturePanicSecret)
	store.commitThenPanic = true
	store.bound = false
	h.capture.store = store

	captureQueueTurn(t, h.capture, "trace-ambiguous", capturePanicALeg, capturePanicPrincipal, "ambiguous output", true)
	if err := h.capture.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	captureStopWithin(t, h)

	if got := len(store.committed()); got != 1 {
		t.Fatalf("committed first-turn decisions = %d, want exactly one durable commit", got)
	}
	if _, status := h.capture.decisions.GetStatus(Principal{PrincipalID: capturePanicPrincipal, TenantID: captureTestTenant}, capturePanicALeg); status != DecisionFailed {
		t.Fatalf("decision status = %v, want %v: an ambiguous commit is never replayed by its own turn", status, DecisionFailed)
	}
	if got := captureCounter(t, h.metrics, EventInjectError); got != 1 {
		t.Fatalf("%s = %v, want the ambiguous write counted once", EventInjectError, got)
	}

	// A second writer pass (a lifecycle restart over the same queue semantics)
	// must not write the job again: the failed cache state stays terminal.
	if err := h.capture.Start(context.Background()); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	captureStopWithin(t, h)
	if got := len(store.committed()); got != 1 {
		t.Fatalf("committed first-turn decisions after a second pass = %d, want still 1", got)
	}
}

// errStoreUnavailableForTest is one genuine (non-panic) claim failure.
var errStoreUnavailableForTest = errFakeStoreUnavailable{}

type errFakeStoreUnavailable struct{}

func (errFakeStoreUnavailable) Error() string { return "proxy-memory: test store unavailable" }

// keep imports honest for the composed request path used by the featurehost
// cases: this file only drives the feature-level planes.
var (
	_ = runtime.NumCPU
	_ = strings.TrimSpace
	_ = request.RequestMeta{}
	_ = response.StreamMeta{}
	_ = aipapi.Event{}
)

// TestWorkerBatchOfOneStillServesTheHealthyCandidate pins the exact batch the
// reviewer called out: with `phase1_batch: 1` / `phase2_batch: 1`, a poisoned first
// candidate must not consume the tick's whole budget. An isolated round takes no
// attempt, so the same tick still spends its one attempt on the healthy candidate
// behind the poisoned one.
func TestWorkerBatchOfOneStillServesTheHealthyCandidate(t *testing.T) {
	t.Run("phase 1", func(t *testing.T) {
		cfg := workerTestConfig()
		cfg.Phase1Batch = 1
		h := newWorkerTestHarness(t, cfg)
		ownerB := workerOwnerFor(workerPanicOwnerBID, "project-owner-b")
		h.store.sessionPool = []ClaimedSession{
			workerSessionFor(workerOwnerFor(workerTestPrincipal, workerTestProject), workerTestALeg1, h.base),
			workerSessionFor(ownerB, workerTestALeg2, h.base),
		}
		h.store.sessionClaimIsolations = []*ClaimIsolation{NewClaimIsolation(ClaimOperationSession,
			[]ClaimCandidate{{Owner: workerOwnerFor(workerTestPrincipal, workerTestProject), ALegID: workerTestALeg1}},
			nil)}

		h.worker.Tick(context.Background())

		if got := captureCounter(t, h.metrics, EventWorkerPanic); got != 1 {
			t.Fatalf("worker_panic = %v, want the isolated candidate reported once", got)
		}
		if got := captureCounter(t, h.metrics, EventPhase1Failed); got != 0 {
			t.Fatalf("phase1_failed = %v, want 0: a batch of one must not end on a poisoned candidate", got)
		}
		if got := captureCounter(t, h.metrics, EventPhase1Succeeded); got != 1 {
			t.Fatalf("phase1_succeeded = %v, want the tick's one attempt spent on the healthy session", got)
		}
		completes := h.store.completeCalls()
		if len(completes) != 1 || completes[0].session.Owner != ownerB {
			t.Fatalf("completions = %+v, want exactly the healthy owner's session", completes)
		}
		// Exactly one attempt: the isolated round did not become a second one.
		if got := len(h.store.sessionClaimCalls()); got != 2 {
			t.Fatalf("ClaimSessions calls = %d, want one isolating round and one attempt", got)
		}
		workerAssertNoPanicLeak(t, h)
	})

	t.Run("phase 2", func(t *testing.T) {
		cfg := workerTestConfig()
		cfg.Phase2Batch = 1
		h := newWorkerTestHarness(t, cfg)
		h.aux.text = workerPhase2Output
		ownerA := workerOwnerFor(workerTestPrincipal, workerTestProject)
		ownerB := workerOwnerFor(workerPanicOwnerBID, "project-owner-b")
		h.store.bankPool = []ClaimedBank{workerBankOfOwner(ownerA), workerBankOfOwner(ownerB)}
		h.store.extractions = []Extraction{workerExtraction(h.base)}
		h.store.bankClaimIsolations = []*ClaimIsolation{NewClaimIsolation(ClaimOperationBanks,
			[]ClaimCandidate{{Owner: ownerA}}, nil)}

		h.worker.Tick(context.Background())

		if got := captureCounter(t, h.metrics, EventWorkerPanic); got != 1 {
			t.Fatalf("worker_panic = %v, want the isolated bank reported once", got)
		}
		if got := captureCounter(t, h.metrics, EventPhase2Failed); got != 0 {
			t.Fatalf("phase2_failed = %v, want 0: a batch of one must not end on a poisoned bank", got)
		}
		if got := captureCounter(t, h.metrics, EventPhase2Published); got != 1 {
			t.Fatalf("phase2_published = %v, want the tick's one attempt spent on the healthy bank", got)
		}
		publishes := h.store.publishCalls()
		if len(publishes) != 1 || publishes[0].bank.Owner != ownerB {
			t.Fatalf("publications = %+v, want exactly the healthy owner's bank", publishes)
		}
		if got := len(h.store.bankClaimCalls()); got != 2 {
			t.Fatalf("ClaimBanks calls = %d, want one isolating round and one attempt", got)
		}
		workerAssertNoPanicLeak(t, h)
	})
}

// TestWorkerIsolatedRoundsAreBoundedPerTick proves the round budget: a tick whose
// candidates are ALL poisoned stops after workerIsolatedCandidateRoundsPerTick
// skipping rounds instead of looping, so one tick can never run unbounded work.
func TestWorkerIsolatedRoundsAreBoundedPerTick(t *testing.T) {
	cfg := workerTestConfig()
	cfg.Phase1Batch = 1
	h := newWorkerTestHarness(t, cfg)
	h.store.sessions = []ClaimedSession{workerClaimedSession(workerTestALeg1, h.base)}
	isolations := make([]*ClaimIsolation, 0, workerIsolatedCandidateRoundsPerTick+2)
	for range workerIsolatedCandidateRoundsPerTick + 2 {
		isolations = append(isolations, NewClaimIsolation(ClaimOperationSession,
			[]ClaimCandidate{{Owner: workerOwnerFor(workerTestPrincipal, workerTestProject), ALegID: workerTestALeg1}},
			nil))
	}
	h.store.sessionClaimIsolations = isolations

	h.worker.Tick(context.Background())

	if got := captureCounter(t, h.metrics, EventWorkerPanic); got != float64(workerIsolatedCandidateRoundsPerTick) {
		t.Fatalf("worker_panic = %v, want one report per bounded isolating round", got)
	}
	if got := len(h.store.sessionClaimCalls()); got != workerIsolatedCandidateRoundsPerTick {
		t.Fatalf("ClaimSessions calls = %d, want the round budget to stop the tick", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase1Succeeded); got != 0 {
		t.Fatalf("phase1_succeeded = %v, want no attempt from an all-poisoned tick", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase1Failed); got != 0 {
		t.Fatalf("phase1_failed = %v, want 0: no claim existed, so nothing failed", got)
	}
}
