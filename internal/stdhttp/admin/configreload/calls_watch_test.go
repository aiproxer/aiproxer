package configreload

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
)

type watchTestEvent struct {
	id      string
	typ     string
	data    string
	comment string
}

func readWatchEvent(t *testing.T, br *bufio.Reader) watchTestEvent {
	t.Helper()
	var ev watchTestEvent
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("watch stream ended: %v", err)
		}
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			return ev
		}
		switch {
		case strings.HasPrefix(line, ":"):
			ev.comment += strings.TrimPrefix(line, ":")
		case strings.HasPrefix(line, "id:"):
			ev.id = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
		case strings.HasPrefix(line, "event:"):
			ev.typ = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			if ev.data != "" {
				t.Fatal("multi-line data frame unsupported")
			}
			ev.data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		default:
			t.Fatalf("unexpected SSE line %q", line)
		}
	}
}

func startWatchListener(t *testing.T, coord ReloadCoordinator) (string, func()) {
	t.Helper()
	srv, err := New(Options{Address: "127.0.0.1:0", AuthMode: AuthModeBearer, BearerToken: bulkTestBearer}, coord)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return srv.Addr(), func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
}

func openWatchStream(t *testing.T, addr, query string, headers map[string]string) (*http.Response, *bufio.Reader) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/calls/watch"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bulkTestBearer)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	return res, bufio.NewReader(res.Body)
}

func decodeWatchSessions(t *testing.T, data string) []map[string]any {
	t.Helper()
	var envelope struct {
		Reset    bool             `json:"reset"`
		Status   string           `json:"status"`
		Coverage string           `json:"coverage"`
		Sessions []map[string]any `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(data), &envelope); err != nil {
		t.Fatalf("watch data not JSON: %v: %s", err, data)
	}
	return envelope.Sessions
}

// TestCallsWatch_InitialSnapshotRealListener is the first-consumer proof: a
// stock HTTP client watches the real management listener and receives a
// flushed initial RESET snapshot before the handler completes.
func TestCallsWatch_InitialSnapshotRealListener(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	addr, done := startWatchListener(t, terminationTestCoordinator{Coordinator: coord})
	defer done()
	res, br := openWatchStream(t, addr, "?view=recent", nil)
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("watch status=%d %s", res.StatusCode, body)
	}
	if ct := res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type=%q", ct)
	}
	if res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("missing no-store: %v", res.Header)
	}
	ev := readWatchEvent(t, br)
	if ev.id != "1" || ev.typ != "snapshot" {
		t.Fatalf("initial event=%+v", ev)
	}
	var envelope struct {
		Reset    bool  `json:"reset"`
		Sessions []any `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(ev.data), &envelope); err != nil || !envelope.Reset {
		t.Fatalf("initial snapshot must reset: %v %s", err, ev.data)
	}
}

// TestCallsWatch_LiveUpdateFiltersRedaction proves the watch shares the exact
// JSON projection: held executions appear, predicates match, and attribution
// is redacted identically.
func TestCallsWatch_LiveUpdateFiltersRedaction(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped in short mode (slow); run without -short for full coverage")
	}
	t.Parallel()
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	addr, done := startWatchListener(t, terminationTestCoordinator{Coordinator: coord})
	defer done()
	res, br := openWatchStream(t, addr, "?view=recent&agent=pi&limit=100", nil)
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("watch status=%d %s", res.StatusCode, body)
	}
	first := readWatchEvent(t, br)
	if first.typ != "snapshot" || first.id != "1" {
		t.Fatalf("initial event=%+v", first)
	}
	pi := coord.StartObservedALeg("watch-pi", false, leglifecycle.LiveFacts{Principal: "alice", Credential: "key", Frontend: "http", Agent: "pi"})
	defer pi.End()
	strange := coord.StartObservedALeg("watch-strange", false, leglifecycle.LiveFacts{Principal: "alice", Credential: "key", Frontend: "http", Agent: "http://evil/x"})
	defer strange.End()
	var second watchTestEvent
	for i := 0; i < 5; i++ {
		second = readWatchEvent(t, br)
		if second.typ == "snapshot" {
			break
		}
	}
	if second.typ != "snapshot" || second.id == "1" {
		t.Fatalf("replacement event=%+v", second)
	}
	var envelope struct {
		Reset    bool `json:"reset"`
		Sessions []struct {
			ALegID string `json:"a_leg_id"`
			Turns  []struct {
				Agent string `json:"agent"`
			} `json:"turns"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(second.data), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Reset || len(envelope.Sessions) != 1 || envelope.Sessions[0].ALegID != "watch-pi" {
		t.Fatalf("watch filter mismatch: %s", second.data)
	}
	if envelope.Sessions[0].Turns[0].Agent != "pi" {
		t.Fatalf("watch redaction mismatch: %s", second.data)
	}
}

// TestCallsWatch_RejectsBeforeHeaders covers auth, browser, filter, scope,
// transport and pre-establishment availability classification.
func TestCallsWatch_RejectsBeforeHeaders(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	h, _ := bulkTestHandler(t, coord)
	get := func(path string, mutate func(*http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer "+bulkTestBearer)
		if mutate != nil {
			mutate(r)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := get("/calls/watch", func(r *http.Request) { r.Header.Del("Authorization") }); w.Code != http.StatusUnauthorized {
		t.Fatalf("watch auth: %d", w.Code)
	}
	if w := get("/calls/watch", func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }); w.Code != http.StatusForbidden {
		t.Fatalf("watch origin: %d", w.Code)
	}
	for _, q := range []string{"?limit=501", "?view=other", "?wat=x", "?a_leg_id=a&a_leg_id=b"} {
		if w := get("/calls/watch"+q, nil); w.Code != http.StatusBadRequest {
			t.Fatalf("watch filter %s: %d %s", q, w.Code, w.Body)
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/calls/watch", nil)
	r.Header.Set("Authorization", "Bearer "+bulkTestBearer)
	w := &watchNoFlushWriter{header: http.Header{}}
	h.ServeHTTP(w, r)
	if w.code != 501 {
		t.Fatalf("watch unsupported transport: %d %s", w.code, w.body.String())
	}
	// Pre-establishment availability classification needs a supported
	// transport, so it runs over the real listener with canned views.
	unavailable := &watchStubCoordinator{view: leglifecycle.VisibilityView{Scope: "cluster", Coverage: "observed-instances", Status: "unavailable"}}
	addr, done := startWatchListener(t, unavailable)
	defer done()
	getNet := func(path string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "http://"+addr+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+bulkTestBearer)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body)
	}
	if code, body := getNet("/calls/watch?view=active"); code != http.StatusServiceUnavailable || !strings.Contains(body, "visibility-unavailable") {
		t.Fatalf("watch unavailable before headers: %d %s", code, body)
	}
	unconfigured := &watchStubCoordinator{err: leglifecycle.ErrVisibilityClusterNotConfigured}
	addr2, done2 := startWatchListener(t, unconfigured)
	defer done2()
	req, err := http.NewRequest(http.MethodGet, "http://"+addr2+"/calls/watch?view=active&scope=cluster", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bulkTestBearer)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "cluster-not-configured") {
		t.Fatalf("watch cluster scope: %d %s", res.StatusCode, body)
	}
}

// TestCallsWatch_CoverageChangeEmitsReplacement proves freshness/coverage
// changes are reported even when every row is unchanged.
func TestCallsWatch_CoverageChangeEmitsReplacement(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped in short mode (slow); run without -short for full coverage")
	}
	t.Parallel()
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	obs := coord.StartObservedALeg("steady", false, leglifecycle.LiveFacts{Principal: "alice", Credential: "key", Frontend: "http"})
	defer obs.End()
	view, err := coord.Visibility(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stub := &watchStubCoordinator{view: view}
	addr, done := startWatchListener(t, stub)
	defer done()
	res, br := openWatchStream(t, addr, "?view=active", nil)
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("watch status=%d %s", res.StatusCode, body)
	}
	if first := readWatchEvent(t, br); first.typ != "snapshot" || first.id != "1" {
		t.Fatalf("initial event=%+v", first)
	}
	stub.setStatus("partial")
	second := readWatchEvent(t, br)
	if second.typ != "snapshot" || second.id == "1" {
		t.Fatalf("coverage replacement event=%+v", second)
	}
	var envelope struct {
		Reset  bool   `json:"reset"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(second.data), &envelope); err != nil || envelope.Reset || envelope.Status != "partial" {
		t.Fatalf("coverage replacement=%v %s", err, second.data)
	}
}

// TestCallsWatch_ReconnectAlwaysResets proves Last-Event-ID never replays.
func TestCallsWatch_ReconnectAlwaysResets(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	addr, done := startWatchListener(t, terminationTestCoordinator{Coordinator: coord})
	defer done()
	res, br := openWatchStream(t, addr, "?view=active", map[string]string{"Last-Event-ID": "41"})
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("watch status=%d", res.StatusCode)
	}
	ev := readWatchEvent(t, br)
	var envelope struct {
		Reset bool `json:"reset"`
	}
	if err := json.Unmarshal([]byte(ev.data), &envelope); err != nil || !envelope.Reset || ev.id != "1" {
		t.Fatalf("reconnect must reset from 1: %+v %s", ev, ev.data)
	}
	if res.Header.Get("Last-Event-ID") != "" {
		t.Fatal("watch echoed Last-Event-ID header")
	}
}

// TestCallsWatch_AdmissionSharedAndReleased proves the shared 32-slot fence:
// the 33rd watcher and JSON reads are refused with Retry-After, and a
// disconnect releases its slot.
func TestCallsWatch_AdmissionSharedAndReleased(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	hCoord := terminationTestCoordinator{Coordinator: coord}
	handler, err := NewHandler(Options{Address: "127.0.0.1:0", AuthMode: AuthModeBearer, BearerToken: bulkTestBearer}, hCoord)
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan struct{})
	mux := handler.Mux()
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Watch-Exit") == "target" {
			defer close(finished)
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(listener.Close)
	addr := strings.TrimPrefix(listener.URL, "http://")
	type held struct {
		res *http.Response
		br  *bufio.Reader
	}
	heldStreams := make([]held, 0, 32)
	for i := 0; i < 32; i++ {
		headers := map[string]string{}
		if i == 0 {
			headers["X-Test-Watch-Exit"] = "target"
		}
		res, br := openWatchStream(t, addr, "?view=active", headers)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("watch %d status=%d", i, res.StatusCode)
		}
		if ev := readWatchEvent(t, br); ev.typ != "snapshot" {
			t.Fatalf("watch %d initial=%+v", i, ev)
		}
		heldStreams = append(heldStreams, held{res, br})
	}
	refused := func(path string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "http://"+addr+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+bulkTestBearer)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		_, _ = io.Copy(io.Discard, res.Body)
		return res
	}
	if res := refused("/calls/watch?view=active"); res.StatusCode != http.StatusTooManyRequests || res.Header.Get("Retry-After") != "2" {
		t.Fatalf("33rd watcher: %d retry=%q", res.StatusCode, res.Header.Get("Retry-After"))
	}
	if res := refused("/calls/sessions?view=active"); res.StatusCode != http.StatusTooManyRequests || res.Header.Get("Retry-After") != "2" {
		t.Fatalf("sessions under watch pressure: %d retry=%q", res.StatusCode, res.Header.Get("Retry-After"))
	}
	_ = heldStreams[0].res.Body.Close()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("disconnected watch handler did not return")
	}
	res, br := openWatchStream(t, addr, "?view=active", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("disconnect did not release slot: %d", res.StatusCode)
	}
	if ev := readWatchEvent(t, br); ev.typ != "snapshot" {
		t.Fatalf("readmitted initial=%+v", ev)
	}
	_ = res.Body.Close()
	for _, h := range heldStreams[1:] {
		_ = h.res.Body.Close()
	}
}

// TestCallsWatch_HeartbeatWhileUnchanged proves the stream stays alive with
// keepalive comments and no spurious snapshots while the projection is idle:
// exactly one snapshot, then silence until the ~10s heartbeat comment. The
// real-cadence wait runs in parallel so it overlaps the package's other tests.
func TestCallsWatch_HeartbeatWhileUnchanged(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped in short mode (slow); run without -short for full coverage")
	}
	t.Parallel()
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	addr, done := startWatchListener(t, terminationTestCoordinator{Coordinator: coord})
	defer done()
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/calls/watch?view=active", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bulkTestBearer)
	client := &http.Client{Timeout: 20 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("watch status=%d", res.StatusCode)
	}
	start := time.Now()
	br := bufio.NewReader(res.Body)
	if ev := readWatchEvent(t, br); ev.typ != "snapshot" || ev.id != "1" {
		t.Fatalf("initial=%+v", ev)
	}
	for {
		ev := readWatchEvent(t, br)
		if ev.typ == "snapshot" {
			t.Fatalf("spurious snapshot while unchanged after %v: %+v", time.Since(start), ev)
		}
		if ev.comment != "" {
			break
		}
	}
	elapsed := time.Since(start)
	if elapsed < 9*time.Second || elapsed > 15*time.Second {
		t.Fatalf("heartbeat cadence=%v, want ~10s of silence first", elapsed)
	}
}

// watchStubCoordinator serves canned visibility views for coverage transitions.
type watchStubCoordinator struct {
	ReloadCoordinator
	mu   sync.Mutex
	view leglifecycle.VisibilityView
	err  error
}

func (m *watchStubCoordinator) CallVisibility(_ context.Context, _ bool) (leglifecycle.VisibilityView, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return leglifecycle.VisibilityView{}, m.err
	}
	return m.view, nil
}

func (m *watchStubCoordinator) setStatus(status string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.view.Status = status
}

// watchNoFlushWriter hides http.Flusher to prove 501 classification.
type watchNoFlushWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (w *watchNoFlushWriter) Header() http.Header { return w.header }
func (w *watchNoFlushWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.body.Write(b)
}
func (w *watchNoFlushWriter) WriteHeader(code int) { w.code = code }
