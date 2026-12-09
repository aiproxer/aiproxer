package proxymemory

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/response"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

// Panic containment of the capture plane (crash safety CS10): a panicking
// transcript or first-turn store must end only the affected captured turn, must
// never leave a first-turn decision usable as if it were committed, and must
// leave the writer draining and stopping inside its existing bounds. No panic
// payload and no captured content may reach a log.
const (
	capturePanicSecret      = "proxy-memory-capture-panic-secret-NEVER-IN-LOGS"
	capturePanicPrincipal   = "alice-capture-panic"
	captureHealthyPrincipal = "bob-capture-panic"
	capturePanicALeg        = "aleg-capture-panic"
	captureHealthyALeg      = "aleg-capture-healthy"
	captureChildEnv         = "AIP_PROXY_MEMORY_CAPTURE_PANIC_CHILD"
)

// capturePanicStore is the Store of the panic cases: the durable first-turn
// commit and one named principal's transcript upsert panic on demand; every
// other write succeeds and is recorded. The admission read mirrors the durable
// state, so an A-leg is bound only after a commit that actually succeeded.
type capturePanicStore struct {
	Store

	mu  sync.Mutex
	seq int64
	// bound is the durable binding of a pre-existing first turn. A successful
	// first-turn commit is what creates one.
	bound        bool
	upserts      []SessionCapture
	commits      []FirstTurnJob
	commitPanics bool
	// commitThenPanic models the ambiguous durable outcome: the commit lands and
	// the store panics afterwards.
	commitThenPanic bool
	upsertPanics    string
	payload         any
}

func newCapturePanicStore(upsertPanics string, payload any) *capturePanicStore {
	return &capturePanicStore{bound: true, upsertPanics: upsertPanics, payload: payload}
}

func (s *capturePanicStore) ReadAdmission(ctx context.Context, q AdmissionQuery) (AdmissionSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return AdmissionSnapshot{}, err
	}
	s.mu.Lock()
	s.seq++
	seq, bound := s.seq-1, s.bound
	s.mu.Unlock()
	if q.AuthoritativeFirstTurn {
		// A nil decision is the store's own answer: nothing is frozen yet.
		return AdmissionSnapshot{Project: q.Candidate, NextBSeq: seq}, nil
	}
	if !bound {
		return AdmissionSnapshot{Project: Project{Key: ProjectKey(captureTestProject), Label: captureTestProject}, NextBSeq: seq}, nil
	}
	return AdmissionSnapshot{
		Bound:    true,
		Project:  Project{Key: ProjectKey(captureTestProject), Label: captureTestProject},
		Decision: &FirstTurnDecision{Outcome: FirstTurnNoSummary},
		NextBSeq: seq,
	}, nil
}

func (s *capturePanicStore) CommitFirstTurn(_ context.Context, job FirstTurnJob) (bool, error) {
	s.mu.Lock()
	panics, commitThenPanic, payload := s.commitPanics, s.commitThenPanic, s.payload
	if !panics {
		s.commits = append(s.commits, job)
		s.bound = true
	}
	s.mu.Unlock()
	if panics {
		panic(payload)
	}
	if commitThenPanic {
		// The durable write succeeded and the outcome became ambiguous
		// afterwards: the store reports a panic after the commit.
		panic(payload)
	}
	return true, nil
}

func (s *capturePanicStore) UpsertSession(_ context.Context, c SessionCapture) (UpsertOutcome, error) {
	s.mu.Lock()
	panics, payload := c.Owner.PrincipalID == s.upsertPanics, s.payload
	if !panics {
		s.upserts = append(s.upserts, c)
	}
	s.mu.Unlock()
	if panics {
		panic(payload)
	}
	return UpsertStored, nil
}

func (s *capturePanicStore) captures() []SessionCapture {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]SessionCapture(nil), s.upserts...)
}

func (s *capturePanicStore) committed() []FirstTurnJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]FirstTurnJob(nil), s.commits...)
}

// capturePanicConfig enables both panic-case principals.
func capturePanicConfig() Config {
	cfg := captureTestConfig()
	cfg.Principals = []string{capturePanicPrincipal, captureHealthyPrincipal}
	return cfg
}

// capturePanicMeta builds eligible metadata for one principal, so a panic in one
// owner's write is distinguishable from another owner's healthy write.
func capturePanicMeta(traceID, aLegID, principalID string) request.RequestMeta {
	return request.RequestMeta{
		TraceID: traceID,
		Scope: scope.PrincipalScopeView{
			SubjectKind: scope.SubjectHuman,
			PrincipalID: scope.Known(principalID),
			TenantID:    scope.Known(captureTestTenant),
			Origin:      scope.OriginClient,
		},
		Session: session.SessionView{AuthoritativeSessionID: "sess-capture-panic", ALegID: aLegID},
	}
}

// captureQueueTurn drives one eligible, released turn of principalID. Assertions
// stay in the callers, so a RED fails on the containment claim itself rather than
// inside a helper.
func captureQueueTurn(t *testing.T, c *Capture, traceID, aLegID, principalID, output string, firstTurn bool) {
	t.Helper()
	meta := capturePanicMeta(traceID, aLegID, principalID)
	meta.Session.AuthoritativeFirstTurn = firstTurn
	if err := c.Handle(context.Background(), captureTestCall(t), meta, request.Services{}); err != nil {
		t.Fatalf("Handle(%s): %v", principalID, err)
	}
	obs, err := c.Open(context.Background(), response.StreamMeta{TraceID: traceID, ALegID: aLegID}, response.Services{})
	if err != nil {
		t.Fatalf("Open(%s): %v", principalID, err)
	}
	if err := obs.Observe(context.Background(), aipapi.Event{Kind: aipapi.EventTextDelta, Delta: output}); err != nil {
		t.Fatalf("Observe(%s): %v", principalID, err)
	}
	if err := obs.Finish(context.Background(), response.OutcomeSuccessReleased); err != nil {
		t.Fatalf("Finish(%s): %v", principalID, err)
	}
}

// captureStopWithin stops the writer with a bounded budget and fails the test
// while the writer goroutine is still live.
func captureStopWithin(t *testing.T, h *captureTestHarness) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.capture.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case <-h.capture.writerDone:
	case <-ctx.Done():
		t.Fatal("capture writer still running after Stop: a recovered panic must not kill the writer")
	}
	if got := len(h.capture.queue); got != 0 {
		t.Fatalf("queued jobs after Stop = %d, want 0", got)
	}
}

// captureAssertNoLeak fails when any retained log record carries a forbidden
// value. Every case reuses it, because a panic payload is exactly what must never
// be reported.
func captureAssertNoLeak(t *testing.T, h *captureTestHarness, forbidden ...string) []slog.Record {
	t.Helper()
	records := h.logs.snapshot()
	for _, record := range records {
		text := captureRecordText(record)
		for _, value := range forbidden {
			if strings.Contains(text, value) {
				t.Fatalf("capture panic diagnostic leaks %q: %q", value, text)
			}
		}
	}
	return records
}

// TestCaptureWriterPanicIsolatedAndUnrelatedOwnerStillCaptured pins the capture
// writer boundary: one owner's panicking transcript store is counted as a failed
// capture, the writer keeps draining, and another owner's turn is captured
// normally. No request ever fails.
func TestCaptureWriterPanicIsolatedAndUnrelatedOwnerStillCaptured(t *testing.T) {
	h := newCaptureTestHarness(t, capturePanicConfig())
	store := newCapturePanicStore(capturePanicPrincipal, capturePanicSecret)
	h.capture.store = store

	captureQueueTurn(t, h.capture, "trace-panic", capturePanicALeg, capturePanicPrincipal, "panicking owner output", false)
	captureQueueTurn(t, h.capture, "trace-healthy", captureHealthyALeg, captureHealthyPrincipal, "healthy owner output", false)
	if err := h.capture.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	captureStopWithin(t, h)

	captures := store.captures()
	if len(captures) != 1 {
		t.Fatalf("stored captures = %d, want 1: only the healthy owner's turn is durable", len(captures))
	}
	if got := captures[0].Owner.PrincipalID; got != captureHealthyPrincipal {
		t.Fatalf("stored owner = %q, want %q: a panicking owner's capture is never attributed elsewhere", got, captureHealthyPrincipal)
	}
	if got, want := captures[0].ALegID, captureHealthyALeg; got != want {
		t.Fatalf("stored A-leg = %q, want %q", got, want)
	}
	if got := captureCounter(t, h.metrics, EventCaptureError); got != 1 {
		t.Fatalf("%s = %v, want 1 for the isolated panic", EventCaptureError, got)
	}
	if got := captureCounter(t, h.metrics, EventCaptureRecorded); got != 1 {
		t.Fatalf("%s = %v, want the unrelated owner's capture", EventCaptureRecorded, got)
	}

	records := captureAssertNoLeak(t, h, capturePanicSecret, capturePanicPrincipal, captureHealthyPrincipal,
		capturePanicALeg, captureHealthyALeg, captureTestProject, "panicking owner output", "healthy owner output")
	var classified bool
	for _, record := range records {
		if strings.Contains(captureRecordText(record), "capture failed") {
			classified = strings.Contains(captureRecordText(record), "panic")
		}
	}
	if !classified {
		t.Fatalf("a recovered capture panic must be classified without content: %#v", records)
	}
}

// TestCaptureFirstTurnPanicNeverCommitsAndWriterSurvives pins the first-turn
// boundary: a panicking CommitFirstTurn leaves the decision in its terminal
// failed state, so a later turn applies no overlay and writes no capture; the
// capture queued behind the decision still writes, and the writer still stops.
func TestCaptureFirstTurnPanicNeverCommitsAndWriterSurvives(t *testing.T) {
	h := newCaptureTestHarness(t, capturePanicConfig())
	store := newCapturePanicStore("", capturePanicSecret)
	store.commitPanics = true
	// The A-leg has no durable binding yet: the first turn is what would create
	// one, and the panicking write never does.
	store.bound = false
	h.capture.store = store

	captureQueueTurn(t, h.capture, "trace-first-turn", capturePanicALeg, capturePanicPrincipal, "first turn output", true)
	if err := h.capture.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	captureStopWithin(t, h)

	job, status := h.capture.decisions.GetStatus(Principal{PrincipalID: capturePanicPrincipal, TenantID: captureTestTenant}, capturePanicALeg)
	if status != DecisionFailed {
		t.Fatalf("decision status after a panicking write = %v, want %v: an unknown durable outcome is never replayed", status, DecisionFailed)
	}
	if got := job.Decision.Outcome; got != FirstTurnNoSummary {
		t.Fatalf("cached decision outcome = %q, want the frozen %q", got, FirstTurnNoSummary)
	}
	if got := len(store.committed()); got != 0 {
		t.Fatalf("committed first-turn decisions = %d, want 0", got)
	}
	if got := captureCounter(t, h.metrics, EventInjectError); got != 1 {
		t.Fatalf("%s = %v, want 1", EventInjectError, got)
	}
	if got := captureCounter(t, h.metrics, EventCaptureRecorded); got != 1 {
		t.Fatalf("%s = %v, want the queued capture behind the failed decision to be written", EventCaptureRecorded, got)
	}

	// A later turn of the same A-leg reads the failed cache entry: the overlay is
	// never applied, the call stays byte-identical, and the unbound A-leg
	// authorizes no capture.
	call := captureTestCall(t)
	before := aipapi.CloneCall(*call)
	meta := capturePanicMeta("trace-later", capturePanicALeg, capturePanicPrincipal)
	if err := h.capture.Handle(context.Background(), call, meta, request.Services{}); err != nil {
		t.Fatalf("later Handle: %v", err)
	}
	if !reflect.DeepEqual(*call, before) {
		t.Fatalf("a failed first-turn decision mutated a later call\n got: %#v\nwant: %#v", *call, before)
	}
	if got := captureCounter(t, h.metrics, EventInjectMatched); got != 0 {
		t.Fatalf("%s = %v, want 0: a failed decision never authorizes recall", EventInjectMatched, got)
	}
	if got := capturePendingCount(h.capture); got != 0 {
		t.Fatalf("pending turns = %d, want 0: an unbound A-leg authorizes no capture", got)
	}
	captureAssertNoLeak(t, h, capturePanicSecret, capturePanicPrincipal, capturePanicALeg, "first turn output")
}

// TestCaptureStopDrainContinuesPastPanickingWrite pins the existing drain bound
// under a panic: the job in flight ends as a failed capture and every job already
// queued behind it is still written before Stop returns.
func TestCaptureStopDrainContinuesPastPanickingWrite(t *testing.T) {
	h := newCaptureTestHarness(t, capturePanicConfig())
	store := newCapturePanicStore(capturePanicPrincipal, capturePanicSecret)
	h.capture.store = store

	captureQueueTurn(t, h.capture, "trace-1", "aleg-1", capturePanicPrincipal, "one", false)
	captureQueueTurn(t, h.capture, "trace-2", "aleg-2", captureHealthyPrincipal, "two", false)
	captureQueueTurn(t, h.capture, "trace-3", "aleg-3", captureHealthyPrincipal, "three", false)
	if err := h.capture.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	captureStopWithin(t, h)

	captures := store.captures()
	if len(captures) != 2 {
		t.Fatalf("stored captures = %d, want 2: jobs queued behind the panicking write must still drain", len(captures))
	}
	for _, got := range captures {
		if got.Owner.PrincipalID != captureHealthyPrincipal {
			t.Fatalf("drained capture owner = %q, want only the healthy owner", got.Owner.PrincipalID)
		}
	}
	if got := captureCounter(t, h.metrics, EventCaptureError); got != 1 {
		t.Fatalf("%s = %v, want 1", EventCaptureError, got)
	}
	if got := captureCounter(t, h.metrics, EventCaptureRecorded); got != 2 {
		t.Fatalf("%s = %v, want 2", EventCaptureRecorded, got)
	}
}

// TestCapturePanickingLogHandlerCannotBreakShutdown pins the diagnostic
// boundary: an operator-installed handler that panics on every record must not
// escape the recovery that reports a capture panic, so the writer still drains
// and Stop still returns.
func TestCapturePanickingLogHandlerCannotBreakShutdown(t *testing.T) {
	h := newCaptureTestHarness(t, capturePanicConfig())
	h.capture.store = newCapturePanicStore(capturePanicPrincipal, capturePanicSecret)
	h.capture.log = slog.New(capturePanicLogHandler{payload: capturePanicSecret})

	captureQueueTurn(t, h.capture, "trace-log", capturePanicALeg, capturePanicPrincipal, "log handler output", false)
	if err := h.capture.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	captureStopWithin(t, h)
	if got := captureCounter(t, h.metrics, EventCaptureError); got != 1 {
		t.Fatalf("%s = %v, want 1", EventCaptureError, got)
	}
}

// capturePanicLogHandler panics with payload on every record. It keeps no state,
// so a re-entrant report cannot recurse.
type capturePanicLogHandler struct{ payload any }

func (h capturePanicLogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h capturePanicLogHandler) Handle(context.Context, slog.Record) error { panic(h.payload) }

func (h capturePanicLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h capturePanicLogHandler) WithGroup(string) slog.Handler { return h }

// TestCapturePanicContainmentProcessSurvives runs the fatal negative cases in a
// child process: an unrecovered panic in the capture writer goroutine, a
// panicking first-turn commit, and a panicking log handler. The parent fails when
// the child dies, hangs or leaks the raw panic payload.
func TestCapturePanicContainmentProcessSurvives(t *testing.T) {
	if os.Getenv(captureChildEnv) == "" {
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0],
			"-test.run=^TestCapturePanicContainmentProcessSurvives$", "-test.v")
		cmd.Env = append(os.Environ(), captureChildEnv+"=1")
		out, err := cmd.CombinedOutput()
		redacted := strings.ReplaceAll(string(out), capturePanicSecret, "[REDACTED]")
		if err != nil {
			t.Fatalf("proxy-memory capture panic escaped containment: %v\n%s", err, redacted)
		}
		if strings.Contains(string(out), capturePanicSecret) {
			t.Fatalf("raw panic payload reached process output:\n%s", redacted)
		}
		return
	}

	t.Run("writer panic", func(t *testing.T) {
		h := newCaptureTestHarness(t, capturePanicConfig())
		h.capture.store = newCapturePanicStore(capturePanicPrincipal, capturePanicSecret)
		captureQueueTurn(t, h.capture, "trace-panic", capturePanicALeg, capturePanicPrincipal, "x", false)
		captureQueueTurn(t, h.capture, "trace-healthy", captureHealthyALeg, captureHealthyPrincipal, "y", false)
		if err := h.capture.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		captureStopWithin(t, h)
		if got := captureCounter(t, h.metrics, EventCaptureRecorded); got != 1 {
			t.Fatalf("capture_recorded = %v, want the unrelated owner's turn", got)
		}
	})
	t.Run("first-turn panic", func(t *testing.T) {
		h := newCaptureTestHarness(t, capturePanicConfig())
		store := newCapturePanicStore("", capturePanicSecret)
		store.commitPanics = true
		store.bound = false
		h.capture.store = store
		captureQueueTurn(t, h.capture, "trace-ft", capturePanicALeg, capturePanicPrincipal, "x", true)
		if err := h.capture.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		captureStopWithin(t, h)
	})
	t.Run("log handler panic", func(t *testing.T) {
		h := newCaptureTestHarness(t, capturePanicConfig())
		h.capture.store = newCapturePanicStore(capturePanicPrincipal, capturePanicSecret)
		h.capture.log = slog.New(capturePanicLogHandler{payload: capturePanicSecret})
		captureQueueTurn(t, h.capture, "trace-log", capturePanicALeg, capturePanicPrincipal, "z", false)
		if err := h.capture.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		captureStopWithin(t, h)
	})
}
