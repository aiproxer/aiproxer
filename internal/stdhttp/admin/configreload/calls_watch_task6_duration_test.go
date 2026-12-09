//go:build integration

package configreload

// Task 6 intentional wallclock proofs (integration-tagged by approved plan):
// one >=65s stock-listener hold past the ordinary 60s WriteTimeout and one
// real-TCP slow-reader isolation. The fast lifecycle/unit suite stays
// untagged; the parent reruns this file explicitly against real listeners.
// All waits are stream-event barriers or bounded failure caps: no
// time.Sleep synchronization anywhere in this file.

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
)

// TestWatchLifecycle_HoldBeyondOrdinaryWriteTimeout is the ONE intentional
// wallclock proof: a single connection stays open past the stock 60s JSON
// WriteTimeout and receives a real post-60s replacement AND a later event
// without reconnecting, proving the per-response deadline override plus the
// idle clear. Mutations are scheduled by observed stream events (heartbeats
// arrive every ~10s of quiet, so blocking reads advance the barriers), never
// by sleeps: the first mutation fires only after the stream itself proves
// >=60s elapsed, the second only after >=65s is observed.
func TestWatchLifecycle_HoldBeyondOrdinaryWriteTimeout(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	srv := startTask6Server(t, terminationTestCoordinator{Coordinator: coord})

	res, br := openWatchStream(t, srv.Addr(), "?view=active", nil)
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("watch status=%d %s", res.StatusCode, body)
	}
	if ev := readWatchEvent(t, br); ev.typ != "snapshot" || ev.id != "1" {
		t.Fatalf("initial=%+v", ev)
	}
	start := time.Now()

	// Barrier 1: consume stream events (snapshots or heartbeats) until the
	// stream itself proves 60s elapsed. No churn runs here, so heartbeats
	// arrive every ~10s and the blocking reads advance on stream activity.
	for {
		ev := readWatchEvent(t, br)
		if elapsed := time.Since(start); elapsed >= 60*time.Second {
			t.Logf("60s barrier crossed on event type=%s id=%s elapsed=%v", ev.typ, ev.id, elapsed)
			break
		}
	}
	late := coord.StartObservedALeg("post-60s-leg", false, leglifecycle.LiveFacts{Principal: "alice", Credential: "slow-key", Frontend: "http"})
	second := readNextSnapshot(t, br, "1")
	if elapsed := time.Since(start); elapsed < 60*time.Second {
		t.Fatalf("post-60s replacement arrived too early (%v): not beyond WriteTimeout", elapsed)
	}
	t.Logf("post-60s replacement id=%s elapsed=%v", second.id, time.Since(start))

	// Barrier 2: consume stream events until 65s is observed (the next
	// quiet-heartbeat lands past the mark), then end the held leg.
	for {
		ev := readWatchEvent(t, br)
		if elapsed := time.Since(start); elapsed >= 65*time.Second {
			t.Logf("65s barrier crossed on event type=%s id=%s elapsed=%v", ev.typ, ev.id, elapsed)
			break
		}
	}
	late.End()
	third := readNextSnapshot(t, br, second.id)
	elapsed := time.Since(start)
	if elapsed < 65*time.Second {
		t.Fatalf("65s hold not proven: final replacement at %v", elapsed)
	}
	t.Logf("65s+ replacement id=%s elapsed=%v", third.id, elapsed)
	_ = res.Body.Close()
	shutdownTask6Server(t, srv)
}

// TestWatchLifecycle_SlowReaderIsolatedByWriteDeadline blocks a REAL TCP
// reader (locked 4 KiB receive buffer, headers consumed, body never read)
// while the view mutates every tick, so bounded frames accumulate into real
// kernel backpressure. The server's 5s per-frame write deadline must end the
// stalled stream (EOF) while a second watcher and ordinary JSON reads stay
// healthy. Enough bounded frames, not one hopeful write: the churn mutator
// guarantees a replacement every 2s tick until the kernel buffers fill.
// Termination is proven by ONE blocking bulk write (real backpressure
// observability): it blocks while the server holds the stream and fails
// when the server's own deadline kills it. The ~30s total is fill time plus
// the inferred configured 5s budget, not a measurement that 30s == 5s; the
// >=4s lower bound below is what distinguishes the 5s deadline kill from an
// instant close on any host.
func TestWatchLifecycle_SlowReaderIsolatedByWriteDeadline(t *testing.T) {
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	srv := startTask6Server(t, terminationTestCoordinator{Coordinator: coord})

	const held = 490
	for i := 0; i < held; i++ {
		obs := coord.StartObservedALeg(fmt.Sprintf("slow-held-%04d", i), false, leglifecycle.LiveFacts{Principal: "slow", Credential: "slow-key", Frontend: "http"})
		defer obs.End()
	}

	stopMut := make(chan struct{})
	var mutDone sync.WaitGroup
	mutDone.Add(1)
	go func() {
		defer mutDone.Done()
		for n := 0; ; n++ {
			select {
			case <-stopMut:
				return
			default:
			}
			obs := coord.StartObservedALeg(fmt.Sprintf("slow-churn-%d", n), false, leglifecycle.LiveFacts{Principal: "slow", Credential: "slow-key", Frontend: "http"})
			select {
			case <-stopMut:
				obs.End()
				return
			case <-time.After(200 * time.Millisecond):
			}
			obs.End()
		}
	}()
	defer func() {
		close(stopMut)
		mutDone.Wait()
	}()

	// Second watcher drains promptly in the background and records the
	// latest snapshot id; it must survive the slow reader's death.
	res2, br2 := openWatchStream(t, srv.Addr(), "?view=active&limit=100", nil)
	if res2.StatusCode != http.StatusOK {
		t.Fatalf("second watcher status=%d", res2.StatusCode)
	}
	if ev := readWatchEvent(t, br2); ev.typ != "snapshot" {
		t.Fatalf("second watcher initial=%+v", ev)
	}
	ch2 := watchStreamChan(res2.Body)
	// snapIDs carries every snapshot id the second watcher receives; the
	// buffer holds a whole test worth of frames so the drain never applies
	// backpressure to the watched server.
	snapIDs := make(chan uint64, 1024)
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for r := range ch2 {
			if r.err != nil {
				return
			}
			if r.ev.typ == "snapshot" {
				if id, err := strconv.ParseUint(r.ev.id, 10, 64); err == nil {
					snapIDs <- id
				}
			}
		}
	}()

	// Raw stalled connection: tiny locked receive buffer, headers read,
	// then the body is never consumed.
	addr, err := net.ResolveTCPAddr("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTCP("tcp", nil, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetReadBuffer(4096); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "GET /calls/watch?view=active&limit=500 HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n\r\n", srv.Addr(), bulkTestBearer); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil || !strings.Contains(status, " 200 ") {
		t.Fatalf("slow status=%q err=%v", status, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("slow headers err=%v", err)
		}
		if strings.TrimSpace(line) == "" {
			break
		}
	}
	// The stall starts now: from here the test performs ZERO reads, so
	// bounded frames accumulate into real kernel backpressure. Termination
	// is proven by one blocking bulk write: it fills the remaining kernel
	// buffers, then blocks until the server's own 5s write deadline kills
	// the stalled stream and the fully-closed socket answers RST, which
	// fails the write. (Any read loop here, even 1-byte probes, would drain
	// the backlog itself and defeat the stall.)
	_ = br
	stallStart := time.Now()
	writeDone := make(chan error, 1)
	go func() {
		_ = conn.SetWriteDeadline(time.Now().Add(150 * time.Second))
		_, err := conn.Write(make([]byte, 8<<20))
		writeDone <- err
	}()
	var stalled time.Duration
	select {
	case err := <-writeDone:
		stalled = time.Since(stallStart)
		if err == nil {
			t.Fatal("bulk write succeeded on a zero-read stalled stream: no backpressure observed")
		}
		t.Logf("slow write failed after %v: %v", stalled, err)
	case <-time.After(150 * time.Second):
		t.Fatal("slow stream still open after 150s: 5s write deadline never fired")
	}
	t.Logf("slow reader terminated after %v", stalled)
	if stalled < 4*time.Second {
		t.Fatalf("slow stream died in %v: instant kill, not the 5s write deadline", stalled)
	}

	// Slot released with the handler: a fresh watch admits immediately.
	res3, br3 := openWatchStream(t, srv.Addr(), "?view=active", nil)
	if res3.StatusCode != http.StatusOK {
		t.Fatalf("watch after slow release status=%d", res3.StatusCode)
	}
	_ = res3.Body.Close()
	_ = br3

	// Second watcher unaffected: it observes a post-mortem change. The
	// baseline is the latest id already received; the barrier completes on
	// a strictly greater id, never on a sleep poll.
	var baseline uint64
drainLoop:
	for {
		select {
		case id, ok := <-snapIDs:
			if !ok {
				t.Fatal("second watcher stream ended during the stall")
			}
			if id > baseline {
				baseline = id
			}
		default:
			break drainLoop
		}
	}
	after := coord.StartObservedALeg("post-slow-leg", false, leglifecycle.LiveFacts{Principal: "alice", Credential: "slow-key", Frontend: "http"})
	defer after.End()
	observed := false
	postMortem := time.After(15 * time.Second)
	for !observed {
		select {
		case id, ok := <-snapIDs:
			if !ok {
				t.Fatal("second watcher stream ended after the slow reader died")
			}
			if id > baseline {
				observed = true
			}
		case <-postMortem:
			t.Fatal("second watcher stopped receiving after the slow reader died")
		}
	}

	// Ordinary JSON path still healthy on the same server.
	req, err := http.NewRequest(http.MethodGet, "http://"+srv.Addr()+"/calls/sessions?view=active&limit=10", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bulkTestBearer)
	sres, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, sres.Body)
	_ = sres.Body.Close()
	if sres.StatusCode != http.StatusOK {
		t.Fatalf("sessions after slow death status=%d", sres.StatusCode)
	}

	_ = res2.Body.Close()
	<-drainDone
	shutdownTask6Server(t, srv)
}
