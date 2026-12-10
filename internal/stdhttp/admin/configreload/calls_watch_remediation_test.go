package configreload

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
)

// flushErrOnlyWriter supports only FlushError, never http.Flusher.
type flushErrOnlyWriter struct {
	header http.Header
	code   int
}

func (w *flushErrOnlyWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *flushErrOnlyWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return len(b), nil
}

func (w *flushErrOnlyWriter) WriteHeader(code int) { w.code = code }

func (w *flushErrOnlyWriter) FlushError() error { return nil }

// unwrapLayer wraps a writer with a standard Unwrap method.
type unwrapLayer struct {
	http.ResponseWriter
	inner http.ResponseWriter
}

func (u *unwrapLayer) Unwrap() http.ResponseWriter { return u.inner }

func wrapDistinct(base http.ResponseWriter, depth int) http.ResponseWriter {
	w := base
	for i := 0; i < depth; i++ {
		inner := w
		w = &unwrapLayer{ResponseWriter: inner, inner: inner}
	}
	return w
}

// plainWriter supports neither flush contract.
type plainWriter struct {
	header http.Header
	code   int
}

func (w *plainWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *plainWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return len(b), nil
}

func (w *plainWriter) WriteHeader(code int) { w.code = code }

// TestWatchFlushSupportedStandardContract proves the pre-headers flush probe
// honors the actual standard capability contract: FlushError-only writers
// are supported, and deeply wrapped flushers are found without an arbitrary
// depth cap. The pre-remediation probe (http.Flusher only, 5 Unwrap levels)
// rejects both.
func TestWatchFlushSupportedStandardContract(t *testing.T) {
	if !watchFlushSupported(&flushErrOnlyWriter{}) {
		t.Fatal("FlushError-only writer must be flush-supported")
	}
	// httptest-free flusher: recorder-free minimal Flusher below.
	deep := wrapDistinct(&flushErrOnlyWriter{}, 8)
	if !watchFlushSupported(deep) {
		t.Fatal("8-deep wrapped flusher must be flush-supported (no depth cap)")
	}
	if watchFlushSupported(&plainWriter{}) {
		t.Fatal("writer with no flush contract must be unsupported")
	}
}

// deadlineRecordingWriter captures SetWriteDeadline calls for the
// response controller.
type deadlineRecordingWriter struct {
	header    http.Header
	code      int
	deadlines []time.Time
	flushed   int
	writeErr  error
	flushErr  error
}

func (w *deadlineRecordingWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *deadlineRecordingWriter) Write(b []byte) (int, error) {
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return len(b), nil
}

func (w *deadlineRecordingWriter) WriteHeader(code int) { w.code = code }

func (w *deadlineRecordingWriter) Flush() { w.flushed++ }

func (w *deadlineRecordingWriter) FlushError() error {
	w.flushed++
	return w.flushErr
}

func (w *deadlineRecordingWriter) SetWriteDeadline(d time.Time) error {
	w.deadlines = append(w.deadlines, d)
	return nil
}

// TestWatchWriteDeadlineCapped proves one frame's write budget is
// min(now+5s, connectionLifetimeDeadline): a near-lifetime write caps at
// the lifetime, and an expired lifetime stays past (no fresh-5s revival).
func TestWatchWriteDeadlineCapped(t *testing.T) {
	now := time.Now()
	far := now.Add(10 * time.Minute)
	if got := watchWriteDeadline(now, far); got.Sub(now.Add(watchWriteBudget)) > time.Second || now.Add(watchWriteBudget).Sub(got) > time.Second {
		t.Fatalf("far lifetime must arm now+5s, got %v", got.Sub(now))
	}
	nearLifetime := now.Add(2 * time.Second)
	if got := watchWriteDeadline(now, nearLifetime); !got.Equal(nearLifetime) {
		t.Fatalf("near lifetime must cap at lifetime, got %v", got.Sub(now))
	}
	past := now.Add(-time.Second)
	if got := watchWriteDeadline(now, past); !got.Equal(past) || !got.Before(now) {
		t.Fatalf("expired lifetime must stay past (no revival), got %v", got)
	}
}

// TestWriteWatchFrameRespectsLifetimeDeadline proves the armed deadline
// actually recorded on the connection is the capped value, including the
// expired-lifetime fast-fail with no revival.
func TestWriteWatchFrameRespectsLifetimeDeadline(t *testing.T) {
	lifetime := time.Now().Add(2 * time.Second)
	w := &deadlineRecordingWriter{}
	f := newSessionReadFence()
	claim, _, _ := f.admitClaim(func() {}, w)
	defer f.releaseClaim(claim)
	if err := claim.writeFrame(w, []byte("id: 1\n\n"), lifetime); err != nil {
		t.Fatalf("capped write: %v", err)
	}
	if len(w.deadlines) == 0 {
		t.Fatal("no write deadline armed")
	}
	if !w.deadlines[0].Equal(lifetime) {
		t.Fatalf("armed deadline must equal lifetime cap, got %v", w.deadlines[0])
	}
	if w.flushed != 1 {
		t.Fatalf("expected one flush, got %d", w.flushed)
	}
	if !w.deadlines[len(w.deadlines)-1].IsZero() {
		t.Fatal("deadline must clear after success before idle")
	}

	expired := time.Now().Add(-time.Second)
	w2 := &deadlineRecordingWriter{}
	claim2, _, _ := f.admitClaim(func() {}, w2)
	defer f.releaseClaim(claim2)
	if err := claim2.writeFrame(w2, []byte("id: 2\n\n"), expired); err != nil {
		t.Fatalf("expired write path: %v", err)
	}
	if !w2.deadlines[0].Equal(expired) || !w2.deadlines[0].Before(time.Now()) {
		t.Fatalf("expired lifetime must arm a past deadline (no revival), got %v", w2.deadlines[0])
	}
}

func TestWatchFrameIgnoresPublicationRenewal(t *testing.T) {
	now := time.Now()
	page := sessionPage{
		Scope: "cluster", Coverage: "observed-instances", Status: "ok", AsOf: now,
		Instances: []sessionInstance{{ID: "a", Revision: 1, Status: "fresh"}},
		Sessions:  []sessionRow{{ALegID: "held", Activity: "active", LastActivityAt: now}},
	}
	_, initial, err := buildWatchFrame(&page, true, 1, "snapshot")
	if err != nil {
		t.Fatal(err)
	}
	page.AsOf = now.Add(2 * time.Second)
	page.Instances[0].Revision = 2
	page.Instances[0].AgeMS = 20
	frame, renewed, err := buildWatchFrame(&page, false, 2, "snapshot")
	if err != nil {
		t.Fatal(err)
	}
	if initial != renewed {
		t.Error("publication renewal changed the watch signature")
	}
	ev := readWatchEvent(t, bufio.NewReader(bytes.NewReader(frame)))
	var got watchDataPage
	if err := json.Unmarshal([]byte(ev.data), &got); err != nil || len(got.Instances) != 1 || got.Instances[0].Revision != 2 {
		t.Fatalf("latest revision missing from replacement frame: %s", ev.data)
	}
	page.Instances[0].Status = "stale"
	_, stale, err := buildWatchFrame(&page, false, 2, "snapshot")
	if err != nil || stale == renewed {
		t.Fatalf("source status change did not change signature: %v", err)
	}
}

func TestWatchFrameTracksEncodedTruncation(t *testing.T) {
	now := time.Now()
	values := leglifecycle.VisibilityView{Scope: "cluster", Coverage: "observed-instances", Status: "ok"}
	for i, source := range []string{"a", "b", "c"} {
		s := leglifecycle.VisibilitySource{ID: source, Status: "fresh", Revision: 1}
		for n := range 250 {
			v := leglifecycle.ObservationValue{ID: uint64(n + 1), Call: leglifecycle.LiveCall{ALegID: source, LiveFacts: leglifecycle.LiveFacts{StartedAt: now.Add(-time.Duration(i+1) * time.Second), Frontend: "http", Principal: strings.Repeat("<", 512), Credential: "key", Agent: "pi"}}, State: "unbridged"}
			if i == 2 {
				v.State = "ended"
				v.Call.StartedAt = now.Add(-10 * time.Minute)
				v.EndedAt = now.Add(-10*time.Minute + time.Second)
				v.ExpiresAt = now.Add(time.Second)
			}
			s.Observations = append(s.Observations, v)
		}
		raw, err := json.Marshal(s)
		if err != nil || len(raw) > 1<<20 {
			t.Fatalf("fixture exceeds source cap: %d %v", len(raw), err)
		}
		values.Sources = append(values.Sources, s)
	}
	reader := &watchStubCoordinator{view: values}
	var prev [32]byte
	for i, tc := range []struct {
		at        time.Time
		truncated bool
		status    string
	}{{now, true, "partial"}, {now.Add(2 * time.Second), false, "ok"}} {
		frame, sig, _, _, status, err := fetchWatchFrame(t.Context(), reader, globalVisibilityGrant, nil, 100, "recent", "cluster", tc.at, i == 0, uint64(i+1))
		if err != nil {
			t.Fatal(err)
		}
		ev := readWatchEvent(t, bufio.NewReader(bytes.NewReader(frame)))
		var page watchDataPage
		if err := json.Unmarshal([]byte(ev.data), &page); err != nil || page.Truncated != tc.truncated || page.Status != tc.status || len(page.Sessions) != 2 {
			t.Fatalf("incorrect emitted coverage: %+v", page.sessionPage)
		}
		if status != tc.status {
			t.Errorf("frame result status=%q, encoded status=%q", status, tc.status)
		}
		if i != 0 && sig == prev {
			t.Error("encoded coverage change did not change signature")
		}
		prev = sig
	}
}

func TestBuildWatchFrameIncludesFramingWithinBound(t *testing.T) {
	page := sessionPage{Status: "ok", Sessions: []sessionRow{{ALegID: "small", Turns: []sessionTurn{}}, {ALegID: strings.Repeat("x", watchFrameBytes), Turns: []sessionTurn{}}}}
	frame, _, err := buildWatchFrame(&page, true, ^uint64(0), "snapshot")
	if err != nil {
		t.Fatal(err)
	}
	ev := readWatchEvent(t, bufio.NewReader(bytes.NewReader(frame)))
	var got watchDataPage
	if len(frame) > watchFrameBytes || json.Unmarshal([]byte(ev.data), &got) != nil || len(got.Sessions) != 1 || got.Sessions[0].ALegID != "small" || !got.Reset || !got.Truncated || got.Status != "partial" {
		t.Fatalf("unbounded or split SSE: bytes=%d", len(frame))
	}
}

func TestWriteWatchFrameFailureKeepsDeadline(t *testing.T) {
	failure := errors.New("test write or flush failure")
	for _, phase := range []string{"write", "flush"} {
		t.Run(phase, func(t *testing.T) {
			w := &deadlineRecordingWriter{}
			wantFlushes := 0
			if phase == "write" {
				w.writeErr = failure
			} else {
				w.flushErr = failure
				wantFlushes = 1
			}
			f := newSessionReadFence()
			claim, _, _ := f.admitClaim(func() {}, w)
			defer f.releaseClaim(claim)
			err := claim.writeFrame(w, []byte("id: 1\n\n"), time.Now().Add(time.Minute))
			if !errors.Is(err, failure) {
				t.Fatalf("lost %s failure: %v", phase, err)
			}
			if len(w.deadlines) != 1 || w.deadlines[0].IsZero() || w.flushed != wantFlushes {
				t.Fatalf("%s failure cleared deadline or continued IO: deadlines=%v flushes=%d", phase, w.deadlines, w.flushed)
			}
		})
	}
}

// TestFetchWatchFrameDetachedAndBounded proves fetch→project→encode returns
// only the bounded detached frame, its change digest and small
// scope/coverage/status strings: bounded within the 2MiB TOTAL frame cap,
// stable while the view is unchanged, and sensitive to coverage/status
// changes with AsOf jitter excluded.
func TestFetchWatchFrameDetachedAndBounded(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	obs := coord.StartObservedALeg("fetch-detach", false, leglifecycle.LiveFacts{Principal: "alice", Credential: "key", Frontend: "http"})
	defer obs.End()
	view, err := coord.Visibility(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stub := &watchStubCoordinator{view: view}
	frame, sig, coverage, scope, status, err := fetchWatchFrame(context.Background(), stub, globalVisibilityGrant, nil, 100, "active", "local", view.AsOf, true, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(frame) > watchFrameBytes {
		t.Fatalf("frame exceeds TOTAL cap: %d", len(frame))
	}
	if !strings.Contains(string(frame), `"reset":true`) {
		t.Fatalf("initial fetch must carry reset:true: %s", frame[:min(256, len(frame))])
	}
	if coverage == "" || scope == "" || status == "" {
		t.Fatalf("fetch must return small coverage/scope/status, got %q %q %q", coverage, scope, status)
	}
	frame2, sig2, _, _, _, err := fetchWatchFrame(context.Background(), stub, globalVisibilityGrant, nil, 100, "active", "local", view.AsOf, false, 2)
	if err != nil {
		t.Fatal(err)
	}
	_ = frame2
	if sig != sig2 {
		t.Fatal("unchanged view must keep a stable digest (no AsOf-jitter replacement)")
	}
	stub.setStatus("partial")
	_, sig3, _, _, _, err := fetchWatchFrame(context.Background(), stub, globalVisibilityGrant, nil, 100, "active", "local", view.AsOf, false, 2)
	if err != nil {
		t.Fatal(err)
	}
	if sig3 == sig {
		t.Fatal("coverage/status change with identical rows must change the digest")
	}
}

// TestSessionReadFenceTerminalAdmission proves terminal withdrawal takes
// precedence over capacity and releasing a claim frees admission.
func TestSessionReadFenceTerminalAdmission(t *testing.T) {
	f := newSessionReadFence()
	f.closeTerminal()
	for i := 0; i < 10; i++ {
		_, ok, closing := f.admitClaim(func() {}, nil)
		if ok || !closing {
			t.Fatalf("closed incarnation must report closing, got ok=%v closing=%v", ok, closing)
		}
	}

	open := newSessionReadFence()
	var held []*visibilityClaim
	for {
		c, ok, closing := open.admitClaim(func() {}, nil)
		if closing {
			t.Fatal("open fence must not report closing")
		}
		if !ok {
			break
		}
		held = append(held, c)
	}
	if len(held) != sessionReadSlots {
		t.Fatalf("fence must hold %d slots, held %d", sessionReadSlots, len(held))
	}
	if _, ok, closing := open.admitClaim(func() {}, nil); ok || closing {
		t.Fatalf("full fence must report 429 (ok=false closing=false), got %v %v", ok, closing)
	}
	for _, c := range held {
		open.releaseClaim(c)
	}
	claim, ok, _ := open.admitClaim(func() {}, nil)
	if !ok {
		t.Fatal("release must free a slot")
	}
	open.closeTerminal()
	open.releaseClaim(claim)
	open.join()
}
