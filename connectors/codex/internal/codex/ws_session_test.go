package codex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func cancelledContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cancel()
	return ctx
}

// heldSession registers a session whose semaphore is already held, mimicking
// an active owner (dialing when conn is nil, mid-turn when conn is live).
func heldSession(store *wsSessionStore, key wsSessionKey, conn *websocket.Conn) *wsSessionConn {
	session := &wsSessionConn{
		key:      key,
		store:    store,
		sem:      make(chan struct{}, 1),
		conn:     conn,
		lastUsed: store.now(),
	}
	session.sem <- struct{}{}
	store.sessions[key] = session
	return session
}

func liveWSConn(t *testing.T) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(liveWSURL(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// liveWSURL serves a WebSocket endpoint whose handler drains messages
// until the client disconnects, then exits. Blocking on the request
// context instead would leak the handler goroutine: Upgrade hijacks
// the connection, so the context is cancelled only when the handler
// returns and httptest.Server.Close no longer tracks the socket.
func liveWSURL(t *testing.T) string {
	t.Helper()
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		stop := context.AfterFunc(t.Context(), func() { _ = conn.Close() })
		defer stop()
		defer func() { _ = conn.Close() }()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http")
}

// goroutineStacks returns a full dump of all goroutine stacks, growing
// the buffer until the dump is not truncated.
func goroutineStacks() []byte {
	buf := make([]byte, 1<<16)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return buf[:n]
		}
		buf = make([]byte, 2*len(buf))
	}
}

// The liveWSURL server handler must exit once its client disconnects:
// a hijacked handler blocked on the request context would leak the
// goroutine and the server-side socket for the rest of the test binary.
// Not parallel: parallel tests run only after sequential tests finish,
// so no sibling liveWS handler can be present in the stacks.
func TestLiveWSServer_HandlerExitsWhenClientCloses(t *testing.T) {
	wsURL := liveWSURL(t)
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(goroutineStacks()), "liveWSURL.func1") {
		t.Fatal("liveWSURL handler goroutine not found while client is connected")
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for strings.Contains(string(goroutineStacks()), "liveWSURL.func1") {
		if time.Now().After(deadline) {
			t.Fatal("liveWSURL handler goroutine leaked after client close")
		}
		runtime.Gosched()
	}
}

func TestParkedInSameGoroutine_MatchesOnlyWithinOneGoroutine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		stack string
		want  bool
	}{
		{
			name: "owner and parked frame in same goroutine",
			stack: "goroutine 7 [select]:\n" +
				"example.com/OwnerTest.func1()\n" +
				"example.com/session.acquire()\n",
			want: true,
		},
		{
			name: "owner in one goroutine, parked frame in another",
			stack: "goroutine 7 [running]:\n" +
				"example.com/OwnerTest.func1()\n\n" +
				"goroutine 8 [select]:\n" +
				"example.com/session.acquire()\n",
			want: false,
		},
		{
			name:  "parked frame absent",
			stack: "goroutine 7 [running]:\nexample.com/OwnerTest.func1()\n",
			want:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parkedInSameGoroutine([]byte(tc.stack), "OwnerTest", "session.acquire"); got != tc.want {
				t.Fatalf("parkedInSameGoroutine = %v, want %v", got, tc.want)
			}
		})
	}
}

// parkedInSameGoroutine reports whether one goroutine block in a full
// stack dump contains both owner and parked. Matching across the whole
// dump could credit a sibling goroutine's parked frame to this test.
func parkedInSameGoroutine(stack []byte, owner, parked string) bool {
	for _, block := range strings.Split(string(stack), "\n\n") {
		if strings.Contains(block, owner) && strings.Contains(block, parked) {
			return true
		}
	}
	return false
}

// A cancelled waiter queued behind an active dial must not evict the dialer's
// session from the store: the dialer still owns the semaphore and will publish
// its connection into that session.
func TestWSSessionStore_CancelledWaiterKeepsDialingSessionRegistered(t *testing.T) {
	t.Parallel()
	store := newWSSessionStore()
	key := wsSessionKey{baseURL: "https://example.test", conversation: "conv-1"}
	session := heldSession(store, key, nil)
	defer session.unlock()

	_, _, _, err := store.acquire(cancelledContext(t), nil, "https://example.test", &Config{}, "conv-1")
	if err == nil {
		t.Fatal("cancelled acquire must fail")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if got := store.sessions[key]; got != session {
		t.Fatal("cancelled waiter must not evict the dialing owner's session")
	}
}

// A cancelled waiter queued behind an active turn must not arm an idle timer
// (or otherwise mutate the session): only the semaphore owner may stop/arm
// the idle timer, on release.
func TestWSSessionStore_CancelledWaiterDoesNotArmIdleTimerOnHeldSession(t *testing.T) {
	t.Parallel()
	conn := liveWSConn(t)
	store := newWSSessionStore()
	key := wsSessionKey{baseURL: "https://example.test", conversation: "conv-1"}
	session := heldSession(store, key, conn)
	defer session.unlock()

	_, _, _, err := store.acquire(cancelledContext(t), nil, "https://example.test", &Config{}, "conv-1")
	if err == nil {
		t.Fatal("cancelled acquire must fail")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if session.idleTimer != nil {
		session.stopIdleTimerLocked()
		t.Fatal("cancelled waiter must not arm the idle timer on a held session")
	}
	if got := store.sessions[key]; got != session {
		t.Fatal("cancelled waiter must not evict the held session")
	}
}

// An already-cancelled acquire must leave an idle session completely
// untouched: still registered, same armed idle timer, and it must fail.
func TestWSSessionStore_CancelledAcquireLeavesIdleSessionUntouched(t *testing.T) {
	t.Parallel()
	conn := liveWSConn(t)
	store := newWSSessionStore()
	store.idleTTL = time.Minute
	key := wsSessionKey{baseURL: "https://example.test", conversation: "conv-1"}
	session := &wsSessionConn{
		key:      key,
		store:    store,
		sem:      make(chan struct{}, 1),
		conn:     conn,
		lastUsed: store.now().Add(-time.Minute),
	}
	store.mu.Lock()
	store.sessions[key] = session
	session.scheduleIdleTimerLocked()
	timerBefore := session.idleTimer
	store.mu.Unlock()
	t.Cleanup(func() {
		store.mu.Lock()
		session.stopIdleTimerLocked()
		store.mu.Unlock()
	})

	_, _, _, err := store.acquire(cancelledContext(t), nil, "https://example.test", &Config{}, "conv-1")
	if err == nil {
		t.Fatal("cancelled acquire must fail")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if got := store.sessions[key]; got != session {
		t.Fatal("cancelled acquire must not evict the idle session")
	}
	if session.idleTimer != timerBefore {
		t.Fatal("cancelled acquire must not stop or re-arm the idle timer")
	}
}

// A waiter parked behind a dial that fails (release(true) forgets the
// session) must retry with a fresh, registered session rather than dialing
// into the forgotten one and returning an untracked connection.
func TestWSSessionStore_WaiterRegistersFreshSessionAfterDialFailure(t *testing.T) {
	t.Parallel()
	wsURL := liveWSURL(t)
	store := newWSSessionStore()
	key := wsSessionKey{baseURL: wsURL, conversation: "conv-1"}
	dialer := heldSession(store, key, nil)

	type result struct {
		session *wsSessionConn
		reused  bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		sess, _, reused, err := store.acquire(context.Background(), nil, wsURL, &Config{}, "conv-1")
		done <- result{sess, reused, err}
	}()

	// Wait until the waiter goroutine is inside session.acquire: by then
	// it has already looked up the dialer's session, so releasing the
	// dialer now exercises the forgotten-while-waiting path. Match within
	// a single goroutine block so a sibling test's parked acquire cannot
	// satisfy the wait before this waiter has looked the session up.
	deadline := time.Now().Add(2 * time.Second)
	for !parkedInSameGoroutine(goroutineStacks(), "TestWSSessionStore_WaiterRegistersFreshSessionAfterDialFailure", "wsSessionConn).acquire") {
		if time.Now().After(deadline) {
			t.Fatal("waiter goroutine never entered session.acquire")
		}
		runtime.Gosched()
	}

	dialer.release(true)

	var res result
	select {
	case res = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not return after dial failure")
	}
	if res.err != nil {
		t.Fatalf("waiter acquire err = %v, want fresh dial success", res.err)
	}
	defer res.session.release(true)
	if res.reused {
		t.Fatal("waiter after dial failure must dial a fresh session, not reuse")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if got := store.sessions[key]; got != res.session {
		t.Fatal("returned session must be the registered session for the key")
	}
}
