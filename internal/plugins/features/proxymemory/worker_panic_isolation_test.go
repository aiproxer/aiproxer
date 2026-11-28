package proxymemory

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
)

// Panic containment of the background worker (crash safety CS10): a panicking
// store, auxiliary client or claim-release write must end only the affected
// claim or step. The claim is released through its existing failure path — or
// left to its lease expiry — the rest of the tick still runs, a later unrelated
// owner is still processed, and no panic payload (which embeds an A-leg in this
// stub), owner, A-leg or memory text reaches a log.
const (
	workerPanicSecret = "proxy-memory-worker-panic-secret-NEVER-IN-LOGS"
	workerChildEnv    = "AIP_PROXY_MEMORY_WORKER_PANIC_CHILD"
	// workerStubPanicText is the payload of the stub's injected panic. The
	// method name it embeds carries an A-leg, so a leaked payload is also a
	// leaked identity.
	workerStubPanicText = "worker fake store: injected panic in "
	workerPanicOwnerBID = "bob-worker-panic"
)

// workerPanicStore arms the stub to panic on one method, without racing the live
// worker loop.
func workerPanicStore(h *workerTestHarness, method string) {
	h.store.armPanic(method)
}

// armPanic arms (or clears, with an empty method) the stub's injected panic.
func (s *workerStoreStub) armPanic(method string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.panicMethod = method
}

// pendingBankCount reports the canned banks no claim has consumed.
func (s *workerStoreStub) pendingBankCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.banks)
}

// waitForCallCount waits until method has been recorded count times. It is
// event-driven: only an actually missing call times out.
func (s *workerStoreStub) waitForCallCount(t *testing.T, method string, count int) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		s.mu.Lock()
		found := 0
		for _, recorded := range s.order {
			if recorded == method {
				found++
			}
		}
		s.mu.Unlock()
		if found >= count {
			return
		}
		select {
		case <-s.callsCh:
		case <-timeout:
			t.Fatalf("store recorded %q %d times, want %d", method, found, count)
		}
	}
}

// workerOwnerFor builds one distinct owner, so a case can prove that a panic in
// one principal's work never changes another principal's outcome.
func workerOwnerFor(principalID, projectKey string) Owner {
	return Owner{TenantID: workerTestTenant, PrincipalID: principalID, ProjectKey: ProjectKey(projectKey)}
}

// workerSessionFor builds one claimed session of a specific owner.
func workerSessionFor(owner Owner, aLegID string, base time.Time) ClaimedSession {
	session := workerClaimedSession(aLegID, base)
	session.Owner = owner
	return session
}

// workerAssertNoPanicLeak fails when a retained record carries the panic payload,
// an owner identity, an A-leg or memory text.
func workerAssertNoPanicLeak(t *testing.T, h *workerTestHarness, extra ...string) {
	t.Helper()
	forbidden := append([]string{
		workerStubPanicText, workerPanicSecret, workerTestProject, workerTestPrincipal,
		workerTestALeg1, workerTestALeg2, workerTestALeg3, workerPanicOwnerBID,
		workerPhase1Output, workerPhase2Output,
	}, extra...)
	for _, record := range h.logs.snapshot() {
		text := captureRecordText(record)
		for _, value := range forbidden {
			if strings.Contains(text, value) {
				t.Fatalf("worker panic diagnostic leaks %q: %q", value, text)
			}
		}
	}
}

// TestWorkerPanicClassificationIsBounded pins the classification itself: a
// recovered panic is one bounded error naming a static operation, it classifies
// as `panic`, and a genuine error is never reclassified.
func TestWorkerPanicClassificationIsBounded(t *testing.T) {
	t.Parallel()

	err := isolate(panicOpWorkerTick, func() error { panic(workerPanicSecret) })
	if !isIsolatedPanic(err) {
		t.Fatalf("isolate returned %v, want an isolated panic", err)
	}
	if got, want := err.Error(), ID+": isolated panic: operation=worker_tick"; got != want {
		t.Fatalf("isolated panic text = %q, want %q", got, want)
	}
	if strings.Contains(err.Error(), workerPanicSecret) {
		t.Fatalf("isolated panic text carries the payload: %q", err.Error())
	}
	if got := workerErrorKind(err); got != "panic" {
		t.Fatalf("workerErrorKind(panic) = %q, want panic", got)
	}
	if got := captureErrorKind(err); got != "panic" {
		t.Fatalf("captureErrorKind(panic) = %q, want panic", got)
	}

	genuine := errors.New("store unavailable for " + workerTestProject)
	if got := isolate(panicOpWorkerTick, func() error { return genuine }); !errors.Is(got, genuine) || isIsolatedPanic(got) {
		t.Fatalf("isolate(%v) = %v, want the unchanged genuine error", genuine, got)
	}
	if got := workerErrorKind(genuine); got != "error" {
		t.Fatalf("workerErrorKind(genuine) = %q, want error", got)
	}

	// A typed value is zeroed on a panic, so no caller can read a result.
	value, err := isolateValue(panicOpWorkerClaimSessions, func() ([]ClaimedSession, error) {
		panic(workerPanicSecret)
	})
	if value != nil || !isIsolatedPanic(err) {
		t.Fatalf("isolateValue = (%v, %v), want a nil result and an isolated panic", value, err)
	}
}

// TestWorkerPhase1AttemptPanicReleasesClaimAndProcessesNextOwner pins the phase 1
// attempt boundary: the panicking claim is released through FailSession at
// now+RetryBackoff, counted as phase1_failed, and the next claim — another
// principal — is still extracted and completed.
func TestWorkerPhase1AttemptPanicReleasesClaimAndProcessesNextOwner(t *testing.T) {
	cfg := workerTestConfig()
	cfg.Phase1Batch = 2
	h := newWorkerTestHarness(t, cfg)
	ownerA := workerOwnerFor(workerTestPrincipal, workerTestProject)
	ownerB := workerOwnerFor(workerPanicOwnerBID, "project-owner-b")
	h.store.sessions = []ClaimedSession{
		workerSessionFor(ownerA, workerTestALeg1, h.base),
		workerSessionFor(ownerB, workerTestALeg2, h.base),
	}
	workerPanicStore(h, "complete-session:"+workerTestALeg1)

	h.worker.Tick(context.Background())

	if got := captureCounter(t, h.metrics, EventWorkerPanic); got != 1 {
		t.Fatalf("worker_panic = %v, want 1", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase1Failed); got != 1 {
		t.Fatalf("phase1_failed = %v, want 1", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase1Succeeded); got != 1 {
		t.Fatalf("phase1_succeeded = %v, want the healthy owner's extraction", got)
	}
	fails := h.store.sessionFailCalls()
	if len(fails) != 1 {
		t.Fatalf("FailSession calls = %d, want the panicking claim released exactly once", len(fails))
	}
	if got := fails[0].session.ALegID; got != workerTestALeg1 {
		t.Fatalf("released claim = %q, want %q", got, workerTestALeg1)
	}
	if got, want := fails[0].retryAtMS, h.base.Add(cfg.RetryBackoff).UnixMilli(); got != want {
		t.Fatalf("release retry = %d, want the existing %d backoff", got, want)
	}
	if got := fails[0].session.Owner; got != ownerA {
		t.Fatalf("release owner = %+v, want the panicking claim's own %+v", got, ownerA)
	}
	completes := h.store.completeCalls()
	if len(completes) != 1 {
		t.Fatalf("CompleteSession calls = %d, want only the healthy owner", len(completes))
	}
	if got := completes[0].session.Owner; got != ownerB {
		t.Fatalf("completed owner = %+v, want %+v", got, ownerB)
	}
	if got := completes[0].extraction.Owner; got != ownerB {
		t.Fatalf("extraction owner = %+v, want %+v", got, ownerB)
	}
	workerAssertNoPanicLeak(t, h)
	requireLogClassification(t, h.logs.warnRecords(), "panic")
}

// TestWorkerPhase1ClaimPanicStillRunsPhase2 pins the step boundary: a panicking
// ClaimSessions ends phase 1 only, and phase 2 still consolidates.
func TestWorkerPhase1ClaimPanicStillRunsPhase2(t *testing.T) {
	h := newWorkerTestHarness(t, workerTestConfig())
	h.aux.text = workerPhase2Output
	h.store.banks = []ClaimedBank{workerClaimedBank()}
	h.store.extractions = []Extraction{workerExtraction(h.base)}
	workerPanicStore(h, "claim-sessions")

	h.worker.Tick(context.Background())

	if got := captureCounter(t, h.metrics, EventWorkerPanic); got != 1 {
		t.Fatalf("worker_panic = %v, want 1", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase1Failed); got != 1 {
		t.Fatalf("phase1_failed = %v, want the refused claim", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase2Published); got != 1 {
		t.Fatalf("phase2_published = %v, want phase 2 to run after a phase 1 panic", got)
	}
	order := h.store.callOrder()
	if !slices.Contains(order, "publish-bank") {
		t.Fatalf("call order = %v, want a publication after the panicking claim", order)
	}
	workerAssertNoPanicLeak(t, h)
	requireLogClassification(t, h.logs.warnRecords(), "panic")
}

// TestWorkerPhase2AttemptPanicReleasesBankAndProcessesNextBank pins the phase 2
// attempt boundary: a panicking publication fails only that bank — released
// through FailBank at now+RetryBackoff — and another principal's bank is still
// published. The panicking owner's memory is never recorded as published.
func TestWorkerPhase2AttemptPanicReleasesBankAndProcessesNextBank(t *testing.T) {
	cfg := workerTestConfig()
	cfg.Phase2Batch = 2
	h := newWorkerTestHarness(t, cfg)
	h.aux.text = workerPhase2Output
	ownerA := workerOwnerFor(workerTestPrincipal, workerTestProject)
	ownerB := workerOwnerFor(workerPanicOwnerBID, "project-owner-b")
	bankA, bankB := workerBankOfOwner(ownerA), workerBankOfOwner(ownerB)
	h.store.bankPool = []ClaimedBank{bankA, bankB}
	h.store.extractions = []Extraction{workerExtraction(h.base)}
	h.store.onPublish = func(bank ClaimedBank, _ Publication) {
		if bank.Owner == ownerA {
			panic(workerPanicSecret)
		}
	}

	h.worker.Tick(context.Background())

	if got := captureCounter(t, h.metrics, EventWorkerPanic); got != 1 {
		t.Fatalf("worker_panic = %v, want 1", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase2Failed); got != 1 {
		t.Fatalf("phase2_failed = %v, want 1", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase2Published); got != 1 {
		t.Fatalf("phase2_published = %v, want only the unrelated owner's publication", got)
	}
	fails := h.store.bankFailCalls()
	if len(fails) != 1 {
		t.Fatalf("FailBank calls = %d, want the panicking bank released exactly once", len(fails))
	}
	if got := fails[0].bank.Owner; got != ownerA {
		t.Fatalf("released bank owner = %+v, want %+v", got, ownerA)
	}
	if got, want := fails[0].retryAtMS, h.base.Add(cfg.RetryBackoff).UnixMilli(); got != want {
		t.Fatalf("release retry = %d, want the existing %d backoff", got, want)
	}
	publishes := h.store.publishCalls()
	if len(publishes) != 2 || publishes[1].bank.Owner != ownerB {
		t.Fatalf("publication order = %+v, want the unrelated owner's bank published after the panic", publishes)
	}
	workerAssertNoPanicLeak(t, h)
	requireLogClassification(t, h.logs.warnRecords(), "panic")
}

// TestWorkerPhase2ClaimPanicEndsPhase2Only pins the phase 2 claim boundary: a
// panicking ClaimBanks ends phase 2 for this tick only, is counted once, and
// strands no claim of another principal.
func TestWorkerPhase2ClaimPanicEndsPhase2Only(t *testing.T) {
	h := newWorkerTestHarness(t, workerTestConfig())
	h.store.banks = []ClaimedBank{workerClaimedBank()}
	h.store.extractions = []Extraction{workerExtraction(h.base)}
	workerPanicStore(h, "claim-banks")

	h.worker.Tick(context.Background())

	if got := captureCounter(t, h.metrics, EventWorkerPanic); got != 1 {
		t.Fatalf("worker_panic = %v, want 1", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase2Failed); got != 1 {
		t.Fatalf("phase2_failed = %v, want the refused claim", got)
	}
	if got := h.store.publishCalls(); len(got) != 0 {
		t.Fatalf("PublishBank calls = %d, want 0 after a panicking claim", len(got))
	}
	if got := h.store.bankFailCalls(); len(got) != 0 {
		t.Fatalf("FailBank calls = %d, want 0: no claim was ever taken", len(got))
	}
	if got := h.store.pendingBankCount(); got != 1 {
		t.Fatalf("pending banks = %d, want the unclaimed bank left claimable", got)
	}
	workerAssertNoPanicLeak(t, h)
	requireLogClassification(t, h.logs.warnRecords(), "panic")
}

// TestWorkerPurgePanicKeepsTheRestOfTheTick pins the maintenance-step boundary:
// a panicking purge reports no row total and the rest of the tick still runs.
func TestWorkerPurgePanicKeepsTheRestOfTheTick(t *testing.T) {
	h := newWorkerTestHarness(t, workerTestConfig())
	h.aux.text = workerPhase2Output
	h.store.banks = []ClaimedBank{workerClaimedBank()}
	h.store.extractions = []Extraction{workerExtraction(h.base)}
	workerPanicStore(h, "purge")

	h.worker.Tick(context.Background())

	if got := captureCounter(t, h.metrics, EventWorkerPanic); got != 1 {
		t.Fatalf("worker_panic = %v, want 1", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase1Purged); got != 0 {
		t.Fatalf("phase1_purged = %v, want 0: a panicking purge reports no row total", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase2Published); got != 1 {
		t.Fatalf("phase2_published = %v, want consolidation after a panicking purge", got)
	}
	workerAssertNoPanicLeak(t, h)
	requireLogClassification(t, h.logs.warnRecords(), "panic")
}

// TestWorkerReleaseWritePanicLeavesTheClaimToItsLease pins the release-write
// boundary: when FailSession itself panics, the attempt is counted once and the
// claim falls to its lease expiry instead of a second failure write.
func TestWorkerReleaseWritePanicLeavesTheClaimToItsLease(t *testing.T) {
	h := newWorkerTestHarness(t, workerTestConfig())
	h.store.sessions = []ClaimedSession{workerClaimedSession(workerTestALeg1, h.base)}
	h.aux.awaitErr = errors.New("auxiliary collection failed")
	workerPanicStore(h, "fail-session:"+workerTestALeg1)

	h.worker.Tick(context.Background())

	if got := captureCounter(t, h.metrics, EventWorkerPanic); got != 1 {
		t.Fatalf("worker_panic = %v, want 1", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase1Failed); got != 1 {
		t.Fatalf("phase1_failed = %v, want the attempt counted exactly once", got)
	}
	if got := h.store.sessionFailCalls(); len(got) != 0 {
		t.Fatalf("FailSession calls = %d, want 0: the panicking release never records", len(got))
	}
	if got := captureCounter(t, h.metrics, EventPhase1LeaseLost); got != 0 {
		t.Fatalf("phase1_lease_lost = %v, want 0: a panic is not a lost lease", got)
	}
	workerAssertNoPanicLeak(t, h)
	requireLogClassification(t, h.logs.warnRecords(), "panic")
}

// panicForgetAux is an auxiliary client whose Forget panics, modeling a
// scheduler defect on the one call the worker makes outside its claim handling.
type panicForgetAux struct{ *workerAuxStub }

func (panicForgetAux) Forget(auxiliary.JobID) { panic(workerPanicSecret) }

// TestWorkerAuxForgetPanicKeepsTheAttemptSuccessful pins the submission-cleanup
// boundary: a panicking Forget does not turn a completed extraction into a
// failure.
func TestWorkerAuxForgetPanicKeepsTheAttemptSuccessful(t *testing.T) {
	h := newWorkerTestHarness(t, workerTestConfig())
	h.worker.aux = panicForgetAux{workerAuxStub: h.aux}
	h.store.sessions = []ClaimedSession{workerClaimedSession(workerTestALeg1, h.base)}

	h.worker.Tick(context.Background())

	if got := captureCounter(t, h.metrics, EventWorkerPanic); got != 1 {
		t.Fatalf("worker_panic = %v, want 1", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase1Succeeded); got != 1 {
		t.Fatalf("phase1_succeeded = %v, want the completed extraction stored", got)
	}
	if got := h.store.sessionFailCalls(); len(got) != 0 {
		t.Fatalf("FailSession calls = %d, want 0: a panicking Forget must not fail the attempt", len(got))
	}
	if got := len(h.store.completeCalls()); got != 1 {
		t.Fatalf("CompleteSession calls = %d, want 1", got)
	}
	workerAssertNoPanicLeak(t, h)
}

// TestWorkerAwaitPanicFailsOnlyItsClaim pins the auxiliary client boundary: a
// panicking Await fails only its own claim, which is released, and every claim of
// the batch is still attempted.
func TestWorkerAwaitPanicFailsOnlyItsClaim(t *testing.T) {
	cfg := workerTestConfig()
	cfg.Phase1Batch = 2
	h := newWorkerTestHarness(t, cfg)
	h.store.sessions = []ClaimedSession{
		workerClaimedSession(workerTestALeg1, h.base),
		workerClaimedSession(workerTestALeg2, h.base),
	}
	h.aux.collect = func(auxiliary.JobID) (aipapi.Collected, error) { panic(workerPanicSecret) }

	h.worker.Tick(context.Background())

	if got := captureCounter(t, h.metrics, EventWorkerPanic); got != 2 {
		t.Fatalf("worker_panic = %v, want one per panicking collection", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase1Failed); got != 2 {
		t.Fatalf("phase1_failed = %v, want both claims released", got)
	}
	if got := len(h.store.sessionFailCalls()); got != 2 {
		t.Fatalf("FailSession calls = %d, want both claims released exactly once", got)
	}
	workerAssertNoPanicLeak(t, h)
}

// TestWorkerPanickingLogHandlerCannotHideProgress pins the diagnostic boundary
// for the worker: an operator handler that panics on every record must not stop
// the tick, and the next claim still succeeds.
func TestWorkerPanickingLogHandlerCannotHideProgress(t *testing.T) {
	h := newWorkerTestHarness(t, workerTestConfig())
	h.worker.log = slog.New(capturePanicLogHandler{payload: workerPanicSecret})
	h.store.sessions = []ClaimedSession{
		workerClaimedSession(workerTestALeg1, h.base),
		workerClaimedSession(workerTestALeg2, h.base),
	}
	workerPanicStore(h, "complete-session:"+workerTestALeg1)

	h.worker.Tick(context.Background())

	if got := captureCounter(t, h.metrics, EventWorkerPanic); got != 1 {
		t.Fatalf("worker_panic = %v, want 1", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase1Succeeded); got != 1 {
		t.Fatalf("phase1_succeeded = %v, want the healthy claim after a panicking handler", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase1Failed); got != 1 {
		t.Fatalf("phase1_failed = %v, want 1", got)
	}
}

// TestWorkerRepeatedPanicsStayBoundedAndLoopSurvives pins bounded ownership over
// a live loop: the panicking claim is released, the same tick still processes its
// healthy claims, and the next tick runs and reports its own recovered panic, so
// no worker death is hidden from operators.
func TestWorkerRepeatedPanicsStayBoundedAndLoopSurvives(t *testing.T) {
	cfg := workerTestConfig()
	cfg.Phase1Batch = 3
	h := newWorkerTestHarness(t, cfg)
	h.store.sessions = []ClaimedSession{
		workerClaimedSession(workerTestALeg1, h.base),
		workerClaimedSession(workerTestALeg2, h.base),
		workerClaimedSession(workerTestALeg3, h.base),
	}
	workerPanicStore(h, "complete-session:"+workerTestALeg1)
	if err := h.worker.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	h.ticker.fire(t)
	h.store.waitForCallCount(t, "claim-banks", 1)

	if got := captureCounter(t, h.metrics, EventWorkerPanic); got != 1 {
		t.Fatalf("worker_panic = %v, want 1", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase1Failed); got != 1 {
		t.Fatalf("phase1_failed = %v, want the panicking claim released", got)
	}
	if got := captureCounter(t, h.metrics, EventPhase1Succeeded); got != 2 {
		t.Fatalf("phase1_succeeded = %v, want the healthy claims of the same tick", got)
	}

	// A second tick proves the loop survived the first one's panic and that a
	// recovered panic is reported on every tick that hits it. The wait is for the
	// second tick's phase 2 claim, which runs strictly after its purge step, so the
	// recovery the purge hit has already been counted when the wait returns — the
	// assertion never races an unfinished tick.
	workerPanicStore(h, "purge")
	h.ticker.fire(t)
	h.store.waitForCallCount(t, "claim-banks", 2)
	if got := captureCounter(t, h.metrics, EventWorkerPanic); got != 2 {
		t.Fatalf("worker_panic after the second tick = %v, want 2", got)
	}

	if err := h.worker.Stop(context.Background()); err != nil {
		t.Fatalf("Stop after repeated panics: %v", err)
	}
	select {
	case <-h.worker.done:
	default:
		t.Fatal("worker loop still running after Stop")
	}
}

// panickingTicker models a tick source whose own bookkeeping panics: the loop
// boundary, not a tick step, is what must contain it.
type panickingTicker struct{ payload any }

func (p panickingTicker) ticks() <-chan time.Time { panic(p.payload) }

func (panickingTicker) stop() {}

// TestWorkerPanicContainmentProcessSurvives runs the fatal negative cases in a
// child process: a panicking purge, a panicking phase 1 attempt, a panicking
// phase 2 publication, a panicking release write and a panicking loop plumbing
// step. The parent fails when the child dies, hangs or leaks the raw panic
// payload.
func TestWorkerPanicContainmentProcessSurvives(t *testing.T) {
	if os.Getenv(workerChildEnv) == "" {
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0],
			"-test.run=^TestWorkerPanicContainmentProcessSurvives$", "-test.v")
		cmd.Env = append(os.Environ(), workerChildEnv+"=1")
		out, err := cmd.CombinedOutput()
		redacted := strings.ReplaceAll(string(out), workerPanicSecret, "[REDACTED]")
		if err != nil {
			t.Fatalf("proxy-memory worker panic escaped containment: %v\n%s", err, redacted)
		}
		if strings.Contains(string(out), workerPanicSecret) {
			t.Fatalf("raw panic payload reached process output:\n%s", redacted)
		}
		return
	}

	t.Run("purge panic", func(t *testing.T) {
		h := newWorkerTestHarness(t, workerTestConfig())
		workerPanicStore(h, "purge")
		h.worker.Tick(context.Background())
		if got := len(h.store.bankClaimCalls()); got != 1 {
			t.Fatalf("ClaimBanks calls = %d, want the tick's phase 2 to have run", got)
		}
	})
	t.Run("attempt panic", func(t *testing.T) {
		h := newWorkerTestHarness(t, workerTestConfig())
		h.store.sessions = []ClaimedSession{workerClaimedSession(workerTestALeg1, h.base)}
		workerPanicStore(h, "complete-session:"+workerTestALeg1)
		h.worker.Tick(context.Background())
		if got := len(h.store.sessionFailCalls()); got != 1 {
			t.Fatalf("FailSession calls = %d, want the panicking claim released", got)
		}
	})
	t.Run("publication panic", func(t *testing.T) {
		h := newWorkerTestHarness(t, workerTestConfig())
		h.aux.text = workerPhase2Output
		h.store.banks = []ClaimedBank{workerClaimedBank()}
		h.store.extractions = []Extraction{workerExtraction(h.base)}
		workerPanicStore(h, "publish-bank")
		h.worker.Tick(context.Background())
		if got := len(h.store.bankFailCalls()); got != 1 {
			t.Fatalf("FailBank calls = %d, want the panicking bank released", got)
		}
	})
	t.Run("release panic", func(t *testing.T) {
		h := newWorkerTestHarness(t, workerTestConfig())
		h.store.sessions = []ClaimedSession{workerClaimedSession(workerTestALeg1, h.base)}
		h.aux.awaitErr = errors.New("auxiliary collection failed")
		workerPanicStore(h, "fail-session:"+workerTestALeg1)
		h.worker.Tick(context.Background())
		if got := captureCounter(t, h.metrics, EventPhase1Failed); got != 1 {
			t.Fatalf("phase1_failed = %v, want the attempt counted once", got)
		}
	})
	t.Run("loop panic", func(t *testing.T) {
		h := newWorkerTestHarness(t, workerTestConfig())
		h.worker.newTicker = func(time.Duration) workerTicker {
			return panickingTicker{payload: workerPanicSecret}
		}
		if err := h.worker.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		// Stop joins the loop, so the recovery that ended it has already
		// published its event when Stop returns.
		if err := h.worker.Stop(context.Background()); err != nil {
			t.Fatalf("Stop after a panicking tick source: %v", err)
		}
		if got := captureCounter(t, h.metrics, EventWorkerPanic); got != 1 {
			t.Fatalf("worker_panic = %v, want the loop boundary to report the recovered panic", got)
		}
		select {
		case <-h.worker.done:
		default:
			t.Fatal("worker loop still running after Stop")
		}
	})
}
