package configreload

// Task 6 lifecycle RED: same-Server restart incarnation rotation, shutdown
// join-before-return on the error path, admission racing stop, failed-listen
// retry, and the unchanged ordinary 60s JSON WriteTimeout.
//
// These tests run against the CURRENT Server on real stock listeners. They
// fail behaviorally before the Task 6 closer/rotation lands (503 second
// cycle, open watch after error Shutdown, 200 after terminal stop) and pass
// after, with no compile-only RED.

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
)

// blockReloadCoord blocks Reload until release is closed while serving live
// visibility from a real coordinator, so a forced drain timeout can coexist
// with a held watch on the same Server. releaseOnce guards the release
// close so server-cleanup ordering (release before join cleanup) is safe to
// register alongside explicit closes.
type blockReloadCoord struct {
	terminationTestCoordinator
	entered     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
}

func (c *blockReloadCoord) closeRelease() {
	c.releaseOnce.Do(func() { close(c.release) })
}

func (c *blockReloadCoord) Reload(ctx context.Context, trigger sdkreload.Trigger) sdkreload.Result {
	close(c.entered)
	<-c.release
	return sdkreload.Result{Category: sdkreload.ResultNoop, ActiveGeneration: 1}
}

func startTask6Server(t *testing.T, coord ReloadCoordinator) *Server {
	t.Helper()
	srv, err := New(Options{Address: "127.0.0.1:0", AuthMode: AuthModeBearer, BearerToken: bulkTestBearer}, coord)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Owned bounded cleanup registered immediately: no listener/handler
	// leaks on Fatal. Explicit shutdowns stay first; this only runs when
	// the test did not shut down (or retries a failed drain). Held
	// reload/provider releases must register AFTER this so they run BEFORE
	// the join cleanup (LIFO).
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Logf("server cleanup shutdown: %v", err)
		}
	})
	return srv
}

func shutdownTask6Server(t *testing.T, srv *Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

// awaitWatchEnd drains one held watch until the server closes it (handler
// joined) or the bounded wait expires. Any intermediate frames are
// discarded; only termination before the deadline passes.
func awaitWatchEnd(t *testing.T, res *http.Response, what string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(io.Discard, res.Body)
	}()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatalf("%s was not joined before Shutdown returned", what)
	}
	_ = res.Body.Close()
}

// TestWatchLifecycle_SameServerRestartRotatesIncarnation proves the Task 6
// rotation contract on one Server object: watch, Shutdown, watch again on a
// fresh incarnation, Shutdown again. After the first Shutdown the old fence
// is terminal (503, never 429 or 200); after restart a full 32-slot
// incarnation admits cleanly, proving old stops/releases cannot leak into
// the new counter.
func TestWatchLifecycle_SameServerRestartRotatesIncarnation(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	srv := startTask6Server(t, terminationTestCoordinator{Coordinator: coord})

	res, br := openWatchStream(t, srv.Addr(), "?view=active", nil)
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("first incarnation watch status=%d %s", res.StatusCode, body)
	}
	if ev := readWatchEvent(t, br); ev.typ != "snapshot" || ev.id != "1" {
		t.Fatalf("first incarnation initial=%+v", ev)
	}
	// The first watch stays held across Shutdown: drain can only complete
	// because the Task 6 stop broadcast terminates the admitted handler.
	shutdownTask6Server(t, srv)

	// The retired incarnation fence is terminal even though its listener is
	// gone; a reopened stop or a reused counter would corrupt the next Start.
	oldFence := srv.handler.readFence
	oldFence.mu.Lock()
	oldClosed := oldFence.closed
	oldFence.mu.Unlock()
	if !oldClosed {
		t.Fatal("retired incarnation fence must be terminal after Shutdown")
	}

	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("same-Server restart must succeed after clean shutdown: %v", err)
	}
	res2, br2 := openWatchStream(t, srv.Addr(), "?view=active", nil)
	if res2.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(res2.Body)
		_ = res2.Body.Close()
		t.Fatalf("second incarnation watch status=%d %s", res2.StatusCode, body)
	}
	if ev := readWatchEvent(t, br2); ev.typ != "snapshot" || ev.id != "1" {
		t.Fatalf("second incarnation must reset from 1: %+v", ev)
	}

	// A full fresh incarnation admits 32 simultaneous watches: old releases
	// cannot have polluted the new counter.
	type held struct {
		res *http.Response
		br  *bufio.Reader
	}
	extra := make([]held, 0, 31)
	for i := 0; i < 31; i++ {
		r, b := openWatchStream(t, srv.Addr(), "?view=active", nil)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("fresh incarnation watch %d status=%d", i, r.StatusCode)
		}
		if ev := readWatchEvent(t, b); ev.typ != "snapshot" {
			t.Fatalf("fresh incarnation watch %d initial=%+v", i, ev)
		}
		extra = append(extra, held{r, b})
	}
	for _, h := range extra {
		_ = h.res.Body.Close()
	}
	shutdownTask6Server(t, srv)
}

// TestWatchLifecycle_ShutdownErrorJoinsWatchersBeforeReturn proves the error
// path still marks admission terminal, broadcasts stop and joins ALL
// admitted watch handlers BEFORE returning the original drain error, while
// the ordinary blocked request still drains on retry (preserved
// TestManagement_ServerShutdownTimeoutCanBeRetried contract: no transport
// force-close, no drained lie).
func TestWatchLifecycle_ShutdownErrorJoinsWatchersBeforeReturn(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	block := &blockReloadCoord{
		terminationTestCoordinator: terminationTestCoordinator{Coordinator: coord},
		entered:                    make(chan struct{}),
		release:                    make(chan struct{}),
	}
	srv, err := New(Options{Address: "127.0.0.1:0", AuthMode: AuthModeBearer, BearerToken: bulkTestBearer, ShutdownTimeout: 500 * time.Millisecond}, block)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Owned cleanup immediately (no leak on Fatal); the held reload
	// release registers after so it runs BEFORE the join cleanup.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Logf("server cleanup shutdown: %v", err)
		}
	})
	t.Cleanup(block.closeRelease)
	res, br := openWatchStream(t, srv.Addr(), "?view=active", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("watch status=%d", res.StatusCode)
	}
	if ev := readWatchEvent(t, br); ev.typ != "snapshot" {
		t.Fatalf("watch initial=%+v", ev)
	}

	reqErr := make(chan error, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, "http://"+srv.Addr()+ReloadPath, nil)
		if err != nil {
			reqErr <- err
			return
		}
		req.Header.Set("Authorization", "Bearer "+bulkTestBearer)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			reqErr <- err
			return
		}
		_ = res.Body.Close()
		reqErr <- nil
	}()
	select {
	case <-block.entered:
	case err := <-reqErr:
		t.Fatalf("reload failed before coordinator entry: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for reload handler entry")
	}

	firstCtx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	firstErr := srv.Shutdown(firstCtx)
	cancel()
	if !errors.Is(firstErr, context.DeadlineExceeded) {
		t.Fatalf("first shutdown error=%v want context deadline exceeded", firstErr)
	}

	// The admitted watch must already be joined: its connection is closed
	// even though Shutdown returned an error and the ordinary request is
	// still blocked. (The listener is already closed by the failed drain,
	// so terminal admission is proven by the held connection, not a dial.)
	awaitWatchEnd(t, res, "admitted watch")

	select {
	case err := <-reqErr:
		t.Fatalf("ordinary request must still be blocked after failed shutdown: %v", err)
	default:
	}

	retryErr := make(chan error, 1)
	go func() { retryErr <- srv.Shutdown(context.Background()) }()
	select {
	case err := <-retryErr:
		block.closeRelease()
		t.Fatalf("retry returned before active request drained: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	block.closeRelease()
	select {
	case err := <-retryErr:
		if err != nil {
			t.Fatalf("retry shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for retry shutdown")
	}
	select {
	case err := <-reqErr:
		if err != nil {
			t.Fatalf("reload request cleanup: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for reload request cleanup")
	}
}

// TestWatchLifecycle_RacingWatchVsShutdown proves a watch racing Shutdown is
// either admitted-then-terminated (200 + prompt EOF) or refused terminal
// (503): never 429 with free slots, never a hang, and the post-shutdown
// state is terminal until the next successful Start.
func TestWatchLifecycle_RacingWatchVsShutdown(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	srv := startTask6Server(t, terminationTestCoordinator{Coordinator: coord})
	// One watch stays held across Shutdown so drain success genuinely
	// requires the stop broadcast to terminate an admitted handler.
	heldRes, heldBR := openWatchStream(t, srv.Addr(), "?view=active", nil)
	if heldRes.StatusCode != http.StatusOK {
		t.Fatalf("held watch status=%d", heldRes.StatusCode)
	}
	if ev := readWatchEvent(t, heldBR); ev.typ != "snapshot" {
		t.Fatalf("held watch initial=%+v", ev)
	}

	addr := srv.Addr()
	shutDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		shutDone <- srv.Shutdown(ctx)
	}()

	var wg sync.WaitGroup
	results := make(chan string, 16)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/calls/watch?view=active", nil)
			if err != nil {
				results <- "req-err"
				return
			}
			req.Header.Set("Authorization", "Bearer "+bulkTestBearer)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				// Listener teardown mid-dial (refused/reset/EOF before any
				// response) granted no admission: a terminal outcome.
				// A Do error means no 200 was ever served; resets after
				// admission surface in body reads, not here.
				if msg := err.Error(); strings.Contains(msg, "refused") || strings.Contains(msg, "reset") || strings.Contains(msg, "forcibly closed") || strings.Contains(msg, "EOF") {
					results <- "503"
					return
				}
				results <- "do-err: " + err.Error()
				return
			}
			defer func() { _ = res.Body.Close() }()
			if res.StatusCode == http.StatusServiceUnavailable {
				_, _ = io.Copy(io.Discard, res.Body)
				results <- "503"
				return
			}
			if res.StatusCode != http.StatusOK {
				results <- "other"
				return
			}
			br := bufio.NewReader(res.Body)
			if ev, rerr := readRaceEvent(br); rerr != nil || ev.typ != "snapshot" {
				results <- "no-snapshot"
				return
			}
			// Admitted just before stop: the stream must end promptly.
			_ = res.Body.Close()
			results <- "200-then-close"
		}()
	}
	wg.Wait()
	close(results)
	for r := range results {
		switch r {
		case "200-then-close", "503":
		default:
			t.Fatalf("racing watch must be admitted-then-terminated or terminal, got %q", r)
		}
	}

	select {
	case err := <-shutDone:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(12 * time.Second):
		t.Fatal("shutdown did not join racing watches")
	}
	// The listener is closed after a clean shutdown, so terminal state is
	// proven by the restart below: a fresh incarnation must admit again.
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("restart after racing shutdown: %v", err)
	}
	defer shutdownTask6Server(t, srv)
	res, br := openWatchStream(t, srv.Addr(), "?view=active", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("post-restart watch status=%d", res.StatusCode)
	}
	if ev := readWatchEvent(t, br); ev.typ != "snapshot" || ev.id != "1" {
		t.Fatalf("post-restart initial=%+v", ev)
	}
}

// TestWatchLifecycle_FailedListenRetryable proves a failed Start installs no
// new live fence and stays retryable, and the standalone Handler/Mux works
// without any Server.
func TestWatchLifecycle_FailedListenRetryable(t *testing.T) {
	occupier, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	srv, err := New(Options{Address: occupier.Addr().String(), AuthMode: AuthModeBearer, BearerToken: bulkTestBearer}, terminationTestCoordinator{Coordinator: coord})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(context.Background()); err == nil {
		t.Fatal("Start on an occupied port must fail")
	}
	// Failed Start leaves the server stopped and retryable.
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown after failed start: %v", err)
	}
	if err := occupier.Close(); err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("retry Start after failed listen: %v", err)
	}
	defer shutdownTask6Server(t, srv)
	res, br := openWatchStream(t, srv.Addr(), "?view=active", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("watch after retry status=%d", res.StatusCode)
	}
	if ev := readWatchEvent(t, br); ev.typ != "snapshot" {
		t.Fatalf("watch after retry initial=%+v", ev)
	}
	// Explicit close: deferred Shutdown runs before test cleanups, and the
	// retryable server must drain without depending on the stop broadcast.
	_ = res.Body.Close()

	// Standalone Handler/Mux needs no Server at all.
	h, err := NewHandler(Options{Address: "127.0.0.1:0", AuthMode: AuthModeBearer, BearerToken: bulkTestBearer}, terminationTestCoordinator{Coordinator: coord})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/calls/sessions?view=active", nil)
	req.Header.Set("Authorization", "Bearer "+bulkTestBearer)
	w := httptest.NewRecorder()
	h.Mux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("standalone sessions status=%d %s", w.Code, w.Body.String())
	}
}

// readRaceEvent parses one SSE event without touching testing.T so racing
// goroutines stay legal; the outcome is asserted by the test goroutine.
func readRaceEvent(br *bufio.Reader) (watchTestEvent, error) {
	var ev watchTestEvent
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return ev, err
		}
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			return ev, nil
		}
		switch {
		case strings.HasPrefix(line, ":"):
			ev.comment += strings.TrimPrefix(line, ":")
		case strings.HasPrefix(line, "id:"):
			ev.id = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
		case strings.HasPrefix(line, "event:"):
			ev.typ = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			ev.data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		default:
			return ev, errors.New("unexpected SSE line")
		}
	}
}

// TestWatchLifecycle_OrdinaryWriteTimeoutStill60s guards the static JSON
// contract: the stock 60s WriteTimeout is unchanged while watch responses
// override and clear per-frame deadlines.
func TestWatchLifecycle_OrdinaryWriteTimeoutStill60s(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	srv := startTask6Server(t, terminationTestCoordinator{Coordinator: coord})
	defer shutdownTask6Server(t, srv)
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.httpServer == nil {
		t.Fatal("no live http.Server after Start")
	}
	if got := srv.httpServer.WriteTimeout; got != 60*time.Second {
		t.Fatalf("ordinary WriteTimeout=%v want 60s", got)
	}
}

// streamResult carries one parsed SSE event or the terminal stream error.
type streamResult struct {
	ev  watchTestEvent
	err error
}

// watchStreamChan drains res.Body in its own goroutine so a second watcher
// can never apply TCP backpressure while the test is busy elsewhere. The
// buffer holds a whole test worth of frames; the goroutine exits when the
// server closes the stream.
func watchStreamChan(body io.Reader) <-chan streamResult {
	ch := make(chan streamResult, 1024)
	go func() {
		defer close(ch)
		br := bufio.NewReader(body)
		for {
			ev, err := readRaceEvent(br)
			ch <- streamResult{ev: ev, err: err}
			if err != nil {
				return
			}
		}
	}()
	return ch
}

// TestWatchLifecycle_FiniteEndDeliveredWhileWritable proves Task 6 owns the
// finite-lifetime end: with a short lifetime over a REAL listener, a healthy
// client receives `event: end` (reason reconnect) BEFORE the deadline
// expires, while a write deadline can still be armed. The old code attempts
// the end frame at/after the lifetime with a past deadline, so the write
// fails fast and the client sees EOF with no end event.
func TestWatchLifecycle_FiniteEndDeliveredWhileWritable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped in short mode (slow); run without -short for full coverage")
	}
	t.Parallel()
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	hCoord := terminationTestCoordinator{Coordinator: coord}
	h, err := NewHandler(Options{Address: "127.0.0.1:0", AuthMode: AuthModeBearer, BearerToken: bulkTestBearer}, hCoord)
	if err != nil {
		t.Fatal(err)
	}
	// Same admission as handleCallsWatch; the request below drives the real
	// production serveCallsWatch over real TCP with a short lifetime seam.
	// Auth/selector classification is covered elsewhere; this test owns the
	// end-delivery mechanics only. Admission happens per request inside the
	// handler, exactly like the production route.
	const lifetime = 8 * time.Second
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q, limit, view, scope, ok := parseSessionFilters(r.URL.RawQuery)
		if !ok {
			writeCategory(w, http.StatusBadRequest, "invalid-filter")
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		claim, admitted, closing := h.readFence.admitClaim(cancel, w)
		if closing || !admitted {
			writeCategory(w, http.StatusServiceUnavailable, "visibility-unavailable")
			return
		}
		defer h.readFence.releaseClaim(claim)
		h.serveCallsWatch(ctx, w, r, claim, hCoord, globalVisibilityGrant, q, limit, view, scope, lifetime)
	})}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = srv.Serve(ln)
	}()
	defer func() {
		_ = srv.Close()
		<-serveDone
	}()

	req, err := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/?view=active", nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("watch status=%d %s", res.StatusCode, body)
	}
	ch := watchStreamChan(res.Body)
	var ids []string
	gotEnd := false
	timeout := time.After(20 * time.Second)
	for !gotEnd {
		select {
		case r, ok := <-ch:
			if !ok || r.err != nil {
				t.Fatalf("stream ended without an end event (ids=%v)", ids)
			}
			if r.ev.typ == "snapshot" || r.ev.typ == "end" {
				ids = append(ids, r.ev.typ+":"+r.ev.id)
			}
			if r.ev.typ == "end" {
				if !strings.Contains(r.ev.data, `"reason":"reconnect"`) {
					t.Fatalf("end data=%q", r.ev.data)
				}
				gotEnd = true
			}
		case <-timeout:
			t.Fatalf("no end event within 20s (ids=%v)", ids)
		}
	}
	if elapsed := time.Since(start); elapsed >= lifetime {
		t.Fatalf("end arrived at %v, at/after the lifetime: unwritable past-deadline path", elapsed)
	}
	if len(ids) != 2 || ids[0] != "snapshot:1" || ids[1] != "end:2" {
		t.Fatalf("expected snapshot:1 then end:2, got %v", ids)
	}
	// The server closes the connection right after the end frame.
	select {
	case r, ok := <-ch:
		if ok && r.err == nil {
			t.Fatalf("unexpected event after end: %+v", r.ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not close the stream after the end frame")
	}
}

// readNextSnapshot skips keepalive comments and returns the next snapshot
// with an id different from lastID.
func readNextSnapshot(t *testing.T, br *bufio.Reader, lastID string) watchTestEvent {
	t.Helper()
	for {
		ev := readWatchEvent(t, br)
		if ev.typ == "snapshot" && ev.id != lastID {
			return ev
		}
	}
}

// TestWatchEndDue_Boundary pins the end-early timing math: the end frame
// goes out on the last tick whose next refresh would land at/past the
// lifetime deadline, so the armed write deadline is always still valid.
func TestWatchEndDue_Boundary(t *testing.T) {
	deadline := time.Now()
	if watchEndDue(deadline.Add(-3*time.Second), deadline) {
		t.Fatal("tick with a full refresh of time left must not end yet")
	}
	if !watchEndDue(deadline.Add(-2*time.Second), deadline) {
		t.Fatal("tick exactly one refresh before the deadline must end now")
	}
	if !watchEndDue(deadline.Add(-time.Second), deadline) {
		t.Fatal("tick inside the last refresh window must end now")
	}
	if !watchEndDue(deadline, deadline) {
		t.Fatal("tick at the deadline must end now")
	}
}

// TestSessionReadFence_CloseTerminalIdempotent pins the retry contract: a
// repeated Shutdown on the same incarnation keeps reporting closing without
// panicking, and never reopens admission.
func TestSessionReadFence_CloseTerminalIdempotent(t *testing.T) {
	f := newSessionReadFence()
	f.closeTerminal()
	f.closeTerminal()
	for i := 0; i < 4; i++ {
		_, ok, closing := f.admitClaim(func() {}, nil)
		if ok || !closing {
			t.Fatalf("closed incarnation must report closing, got ok=%v closing=%v", ok, closing)
		}
	}
	f.join()
}

// TestWatchLifecycle_StaleSourceRowsStayVisibleAsUnknown pins the
// status-change wire contract at the projection seam: when a source ages
// from fresh to stale with IDENTICAL observations, its rows stay visible
// (never silently dropped, never a local fallback) but their activity
// degrades to unknown — never a stale active/idle claim — and the change
// signature fires a replacement.
func TestWatchLifecycle_StaleSourceRowsStayVisibleAsUnknown(t *testing.T) {
	now := time.Now().UTC()
	mkObs := func(aleg string, id uint64) leglifecycle.ObservationValue {
		return leglifecycle.ObservationValue{
			ID: id,
			Call: leglifecycle.LiveCall{
				LiveFacts: leglifecycle.LiveFacts{
					StartedAt:  now.Add(-time.Minute),
					Frontend:   "http",
					Principal:  "alice",
					Credential: "slow-key",
				},
				ALegID: aleg,
			},
			State: "bridged",
		}
	}
	mkView := func(bStatus string) leglifecycle.VisibilityView {
		return leglifecycle.VisibilityView{
			Scope:    "cluster",
			Coverage: "observed-instances",
			Status:   "partial",
			AsOf:     now,
			Sources: []leglifecycle.VisibilitySource{
				{ID: "src-a", Revision: 3, Status: "fresh", Observations: []leglifecycle.ObservationValue{mkObs("held-a", 1)}},
				{ID: "src-b", Revision: 5, Status: bStatus, Observations: []leglifecycle.ObservationValue{mkObs("held-b", 2)}},
			},
		}
	}
	q := url.Values{}

	fresh := listCallSessions(mkView("fresh"), q, 100, "recent", now)
	if len(fresh.Sessions) != 2 {
		t.Fatalf("fresh recent must show both sources, got %d", len(fresh.Sessions))
	}
	stale := listCallSessions(mkView("stale"), q, 100, "recent", now)
	if len(stale.Sessions) != 2 {
		t.Fatalf("stale rows must stay visible, got %d sessions", len(stale.Sessions))
	}
	bySource := map[string]sessionRow{}
	for _, row := range stale.Sessions {
		if len(row.Turns) != 1 {
			t.Fatalf("session shape: %+v", row)
		}
		bySource[row.Turns[0].Source] = row
	}
	if bySource["src-a"].Activity != "active" {
		t.Fatalf("fresh source must stay active, got %q", bySource["src-a"].Activity)
	}
	if got := bySource["src-b"].Activity; got == "active" || got == "idle" {
		t.Fatalf("stale source must never claim active/idle, got %q", got)
	}
	if got := bySource["src-b"].Activity; got != "unknown" {
		t.Fatalf("stale source activity must be unknown, got %q", got)
	}

	active := listCallSessions(mkView("stale"), q, 100, "active", now)
	if len(active.Sessions) != 1 || active.Sessions[0].Turns[0].Source != "src-a" {
		t.Fatalf("active view must exclude the stale source: %+v", active.Sessions)
	}

	freshFrame, freshSig, _, _, _, err := fetchWatchFrame(context.Background(), &watchStubCoordinator{view: mkView("fresh")}, globalVisibilityGrant, q, 100, "recent", "cluster", now, false, 9)
	if err != nil {
		t.Fatal(err)
	}
	staleFrame, staleSig, _, _, _, err := fetchWatchFrame(context.Background(), &watchStubCoordinator{view: mkView("stale")}, globalVisibilityGrant, q, 100, "recent", "cluster", now, false, 9)
	if err != nil {
		t.Fatal(err)
	}
	if freshSig == staleSig {
		t.Fatal("source freshness change with identical rows must change the replacement signature")
	}
	if !strings.Contains(string(staleFrame), `"activity":"unknown"`) {
		t.Fatalf("stale frame must carry unknown activity: %s", staleFrame[:min(512, len(staleFrame))])
	}
	_ = freshFrame
}

// gateReloadCoord serves the first visibility fetch from the real
// coordinator (so the watch passes headers) and blocks every later fetch
// until the fetch context is done, honoring ctx exactly like the
// cooperative production readers must. A pre-fetch stop check ALONE cannot
// release a read already inside CallVisibility; only the derived claim
// cancel unblocks it. Reload stays blocked like blockReloadCoord.
type gateReloadCoord struct {
	*blockReloadCoord
	calls     atomic.Int64
	fetchGate chan struct{}
}

func (c *gateReloadCoord) CallVisibility(ctx context.Context, cluster bool) (leglifecycle.VisibilityView, error) {
	if c.calls.Add(1) == 1 {
		return c.blockReloadCoord.CallVisibility(ctx, cluster)
	}
	closeOnce := sync.OnceFunc(func() { close(c.fetchGate) })
	closeOnce()
	<-ctx.Done()
	return leglifecycle.VisibilityView{}, ctx.Err()
}

// TestVisibilityForce_MidFetchCancelJoinsBeforeFailedDrainReturns is the
// combined-case force proof: an admitted watch stuck mid-fetch (past
// headers) plus a held ordinary reload on the same Server. On a failed
// drain the terminal stop must cancel the derived read context so the
// handler is joined BEFORE Shutdown returns the original drain error,
// while the ordinary request stays connected, retries until release, and
// completes with no EOF. Pre-force code has no derived cancel: the fetch
// never unblocks, the join hangs, and Shutdown never returns (RED).
func TestVisibilityForce_MidFetchCancelJoinsBeforeFailedDrainReturns(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	block := &blockReloadCoord{
		terminationTestCoordinator: terminationTestCoordinator{Coordinator: coord},
		entered:                    make(chan struct{}),
		release:                    make(chan struct{}),
	}
	gate := &gateReloadCoord{blockReloadCoord: block, fetchGate: make(chan struct{})}
	srv, err := New(Options{Address: "127.0.0.1:0", AuthMode: AuthModeBearer, BearerToken: bulkTestBearer, ShutdownTimeout: 500 * time.Millisecond}, gate)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Logf("server cleanup shutdown: %v", err)
		}
	})
	t.Cleanup(block.closeRelease)

	res, br := openWatchStream(t, srv.Addr(), "?view=active", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("watch status=%d", res.StatusCode)
	}
	if ev := readWatchEvent(t, br); ev.typ != "snapshot" {
		t.Fatalf("watch initial=%+v", ev)
	}

	reqErr := make(chan error, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, "http://"+srv.Addr()+ReloadPath, nil)
		if err != nil {
			reqErr <- err
			return
		}
		req.Header.Set("Authorization", "Bearer "+bulkTestBearer)
		res, err := http.DefaultClient.Do(req)
		if err == nil {
			err = res.Body.Close()
		}
		reqErr <- err
	}()
	select {
	case <-block.entered:
	case err := <-reqErr:
		t.Fatalf("reload failed before coordinator entry: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for reload handler entry")
	}

	// Wait until the admitted handler is genuinely stuck inside its second
	// fetch (event signal from the reader, not a sleep).
	select {
	case <-gate.fetchGate:
	case <-time.After(5 * time.Second):
		t.Fatal("watch handler never entered the blocking second fetch")
	}

	shutDone := make(chan error, 1)
	shutStart := time.Now()
	go func() {
		firstCtx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()
		shutDone <- srv.Shutdown(firstCtx)
	}()
	select {
	case err := <-shutDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first shutdown error=%v want context deadline exceeded", err)
		}
	case <-time.After(8 * time.Second):
		_ = res.Body.Close()
		<-shutDone
		t.Fatal("RED: Shutdown did not return: mid-fetch watch was not force-interrupted, join hung")
	}
	if elapsed := time.Since(shutStart); elapsed > 3*time.Second {
		t.Fatalf("forced join took %v: want prompt interruption well under the 5s frame budget", elapsed)
	}

	// The admitted watch is already joined (EOF) even though Shutdown
	// returned an error and the ordinary request is still blocked.
	awaitWatchEnd(t, res, "mid-fetch watch")

	select {
	case err := <-reqErr:
		t.Fatalf("ordinary request must still be blocked after failed shutdown: %v", err)
	default:
	}

	retryErr := make(chan error, 1)
	go func() { retryErr <- srv.Shutdown(context.Background()) }()
	select {
	case err := <-retryErr:
		block.closeRelease()
		t.Fatalf("retry returned before active request drained: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	block.closeRelease()
	select {
	case err := <-retryErr:
		if err != nil {
			t.Fatalf("retry shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for retry shutdown")
	}
	select {
	case err := <-reqErr:
		if err != nil {
			t.Fatalf("reload request cleanup: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for reload request cleanup")
	}
}

func TestVisibilityForce_BlockedJSONAndOrdinaryRetryBeforeStorageClose(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	block := &blockReloadCoord{terminationTestCoordinator: terminationTestCoordinator{Coordinator: coord}, entered: make(chan struct{}), release: make(chan struct{})}
	srv := startTask6Server(t, block)
	t.Cleanup(block.closeRelease)
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	writer := &pipeDeadlineWriter{conn: a, started: make(chan struct{})}
	request := httptest.NewRequest(http.MethodGet, CallSessionsPath, nil)
	request.Header.Set("Authorization", "Bearer "+bulkTestBearer)
	handlerDone := make(chan struct{})
	go func() {
		defer close(handlerDone)
		srv.Handler().ServeHTTP(writer, request)
	}()
	select {
	case <-writer.started:
	case <-time.After(5 * time.Second):
		t.Fatal("visibility JSON never reached the blocked native write")
	}

	reloadDone := make(chan error, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, "http://"+srv.Addr()+ReloadPath, nil)
		if err != nil {
			reloadDone <- err
			return
		}
		req.Header.Set("Authorization", "Bearer "+bulkTestBearer)
		res, err := http.DefaultClient.Do(req)
		if err == nil {
			err = res.Body.Close()
		}
		reloadDone <- err
	}()
	select {
	case <-block.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("ordinary reload never entered")
	}

	shutdownDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()
		shutdownDone <- srv.Shutdown(ctx)
	}()
	select {
	case err := <-shutdownDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("original drain error lost: %v", err)
		}
	case <-time.After(2 * time.Second):
		_ = a.Close()
		<-shutdownDone
		t.Fatal("failed drain did not force and join the blocked visibility write")
	}
	fence := srv.handler.readFence
	fence.mu.Lock()
	admittedAtStorageClose := len(fence.claims)
	fence.mu.Unlock()
	if admittedAtStorageClose != 0 {
		t.Fatalf("visibility claims survived to the Host/storage close point: %d", admittedAtStorageClose)
	}
	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("visibility handler did not return after its forced write")
	}
	select {
	case err := <-reloadDone:
		t.Fatalf("unrelated ordinary connection aborted before release: %v", err)
	default:
	}
	retryDone := make(chan error, 1)
	go func() { retryDone <- srv.Shutdown(context.Background()) }()
	select {
	case err := <-retryDone:
		t.Fatalf("retry returned before ordinary drain: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	block.closeRelease()
	select {
	case err := <-retryDone:
		if err != nil {
			t.Fatalf("retry failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("retry did not drain ordinary reload")
	}
	select {
	case err := <-reloadDone:
		if err != nil {
			t.Fatalf("ordinary reload did not complete without EOF: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ordinary reload never completed")
	}
}

// TestVisibilityClaim_ForceLatchedAndReleased proves the concrete RC
// ownership pattern through the actual claim: force's past-deadline expiry
// runs while the claim lock is held, a racing future arm or post-flush
// clear cannot revive the latched past deadline, the terminal stop cancels
// the derived read context, and a force after release touches no response
// controller (no use after handler return).
func TestVisibilityClaim_ForceLatchedAndReleased(t *testing.T) {
	f := newSessionReadFence()
	w := &deadlineRecordingWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	claim, ok, closing := f.admitClaim(cancel, w)
	if !ok || closing {
		t.Fatal("fence must admit the claim")
	}
	if err := claim.armFrame(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("normal arm: %v", err)
	}
	if len(w.deadlines) != 1 || w.deadlines[0].Before(time.Now()) {
		t.Fatalf("normal arm must record a future deadline: %v", w.deadlines)
	}

	select {
	case <-ctx.Done():
		t.Fatal("derived read context must stay live until the terminal stop")
	default:
	}
	f.closeTerminal()
	f.forcePastDeadline()
	select {
	case <-ctx.Done():
	default:
		t.Fatal("terminal stop must cancel the derived read context")
	}
	if len(w.deadlines) != 2 || !w.deadlines[1].Before(time.Now()) {
		t.Fatalf("force must latch a past deadline: %v", w.deadlines)
	}

	// Racing future arm cannot revive the forced past deadline.
	if err := claim.armFrame(time.Now().Add(5 * time.Second)); !errors.Is(err, errVisibilityForced) {
		t.Fatalf("arm after force must fail forced, got %v", err)
	}
	if len(w.deadlines) != 2 {
		t.Fatalf("future arm revived the forced deadline: %v", w.deadlines)
	}
	// Post-flush clear cannot revive it either.
	if err := claim.clearFrame(); err != nil {
		t.Fatalf("clear after force: %v", err)
	}
	if len(w.deadlines) != 2 {
		t.Fatalf("clear revived the forced deadline: %v", w.deadlines)
	}
	// A frame write fails without touching IO after force.
	if err := claim.writeFrame(w, []byte("id: 1\n\n"), time.Now().Add(time.Minute)); !errors.Is(err, errVisibilityForced) {
		t.Fatalf("write after force must fail forced, got %v", err)
	}

	// Release marks inactive before ServeHTTP returns; a later force is a
	// latched no-op that never touches the retired response controller.
	f.releaseClaim(claim)
	recorded := len(w.deadlines)
	claim.force(time.Now().Add(-time.Second))
	if len(w.deadlines) != recorded {
		t.Fatalf("force after release used a retired controller: %v", w.deadlines)
	}
	f.join()
}

// pipeDeadlineWriter backs a claim with a real blocking transport: writes
// block until read or until the write deadline fires, so the test proves a
// genuinely blocked Write is interrupted by the forced past deadline.
type pipeDeadlineWriter struct {
	header  http.Header
	code    int
	conn    net.Conn
	started chan struct{}
	once    sync.Once
}

func (w *pipeDeadlineWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *pipeDeadlineWriter) Write(b []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.conn.Write(b)
}

func (w *pipeDeadlineWriter) WriteHeader(code int) { w.code = code }

func (w *pipeDeadlineWriter) Flush() {}

func (w *pipeDeadlineWriter) SetWriteDeadline(d time.Time) error {
	return w.conn.SetWriteDeadline(d)
}

// TestVisibilityClaim_BlockedWriteInterruptedByForce proves a handler
// genuinely blocked inside a frame Write is released by the forced past
// deadline: the blocking write fails promptly (well under the 5s frame
// budget it armed), so the join completes instead of waiting out the
// budget. The far end is never read, so the block is real backpressure,
// not a drained buffer.
func TestVisibilityClaim_BlockedWriteInterruptedByForce(t *testing.T) {
	f := newSessionReadFence()
	a, b := net.Pipe()
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	w := &pipeDeadlineWriter{conn: a, started: make(chan struct{})}
	claim, ok, closing := f.admitClaim(func() {}, w)
	if !ok || closing {
		t.Fatal("fence must admit the claim")
	}
	writeErr := make(chan error, 1)
	go func() {
		writeErr <- claim.writeFrame(w, make([]byte, 1<<20), time.Now().Add(time.Hour))
	}()
	select {
	case <-w.started:
	case <-time.After(5 * time.Second):
		t.Fatal("frame write never started")
	}

	forceStart := time.Now()
	f.closeTerminal()
	f.forcePastDeadline()
	select {
	case err := <-writeErr:
		if err == nil {
			t.Fatal("blocked write must fail after force, not succeed")
		}
		t.Logf("blocked write interrupted after %v: %v", time.Since(forceStart), err)
	case <-time.After(5 * time.Second):
		t.Fatal("blocked write was not interrupted by force within the frame budget")
	}
	if elapsed := time.Since(forceStart); elapsed > 3*time.Second {
		t.Fatalf("force interruption took %v: want prompt, well under the 5s budget", elapsed)
	}
	f.releaseClaim(claim)
	f.join()
}

// TestVisibilityClaim_OldForceCannotTouchNewIncarnation proves incarnation
// isolation through the actual claims: a force latched on the retired
// fence affects only its own claims, and a fresh fence admits cleanly with
// normal arm semantics.
func TestVisibilityClaim_OldForceCannotTouchNewIncarnation(t *testing.T) {
	old := newSessionReadFence()
	wOld := &deadlineRecordingWriter{}
	cOld, ok, closing := old.admitClaim(func() {}, wOld)
	if !ok || closing {
		t.Fatal("old fence must admit")
	}
	old.closeTerminal()
	old.forcePastDeadline()
	if len(wOld.deadlines) != 1 || !wOld.deadlines[0].Before(time.Now()) {
		t.Fatalf("old force must latch past: %v", wOld.deadlines)
	}
	old.releaseClaim(cOld)
	old.join()

	next := newSessionReadFence()
	wNew := &deadlineRecordingWriter{}
	cNew, ok, closing := next.admitClaim(func() {}, wNew)
	if !ok || closing {
		t.Fatal("fresh incarnation must admit after old join")
	}
	if err := cNew.armFrame(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("fresh claim arm: %v", err)
	}
	if len(wNew.deadlines) != 1 || wNew.deadlines[0].Before(time.Now()) {
		t.Fatalf("fresh arm must be future: %v", wNew.deadlines)
	}
	next.releaseClaim(cNew)
	next.join()
}
