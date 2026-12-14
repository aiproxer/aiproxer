package decodeqos

import (
	"context"
	"errors"
	"math"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
)

func TestNew_unlimitedReturnsNil(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		conc  int
		bytes int64
	}{
		{"zero concurrent", 0, 1024},
		{"negative concurrent", -1, 1024},
		{"zero bytes", 1, 0},
		{"negative bytes", 1, -1},
		{"both zero", 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := New(tc.conc, tc.bytes); got != nil {
				t.Fatalf("New(%d, %d) = %#v, want nil", tc.conc, tc.bytes, got)
			}
		})
	}
}

func TestLimiter_TryAcquire_nilLimiterIsNoop(t *testing.T) {
	t.Parallel()

	var l *Limiter
	release, ok, err := l.TryAcquire(context.Background(), 8)
	if err != nil || !ok {
		t.Fatalf("TryAcquire nil limiter = release:%v ok:%v err:%v, want ok", release != nil, ok, err)
	}
	release()
}

func TestLimiter_TryAcquire_capacityOneFailsFastUntilRelease(t *testing.T) {
	t.Parallel()

	l := New(1, math.MaxInt64)
	release, ok, err := l.TryAcquire(context.Background(), 0)
	if err != nil || !ok {
		t.Fatalf("first TryAcquire = ok:%v err:%v, want ok", ok, err)
	}

	_, ok, err = l.TryAcquire(context.Background(), 0)
	if err != nil || ok {
		t.Fatalf("second TryAcquire while saturated = ok:%v err:%v, want saturated without error", ok, err)
	}

	release()
	release, ok, err = l.TryAcquire(context.Background(), 0)
	if err != nil || !ok {
		t.Fatalf("TryAcquire after release = ok:%v err:%v, want ok", ok, err)
	}
	release()
}

func TestLimiter_TryAcquire_byteBudgetBlocksSecondHeavyRequest(t *testing.T) {
	t.Parallel()

	l := New(100, 12)
	releaseA, ok, err := l.TryAcquire(context.Background(), 8)
	if err != nil || !ok {
		t.Fatalf("first TryAcquire = ok:%v err:%v", ok, err)
	}
	defer releaseA()

	_, ok, err = l.TryAcquire(context.Background(), 8)
	if err != nil || ok {
		t.Fatalf("second weight-8 TryAcquire = ok:%v err:%v, want saturated", ok, err)
	}

	releaseA()
	releaseSmall, ok, err := l.TryAcquire(context.Background(), 4)
	if err != nil || !ok {
		t.Fatalf("small TryAcquire after release = ok:%v err:%v", ok, err)
	}
	releaseSmall()
}

func TestLimiter_TryAcquire_overweightReturnsErrOverweight(t *testing.T) {
	t.Parallel()

	l := New(10, 12)
	release, ok, err := l.TryAcquire(context.Background(), 13)
	if release != nil || ok || !errors.Is(err, ErrOverweight) {
		t.Fatalf("TryAcquire overweight = release:%v ok:%v err:%v, want ErrOverweight", release != nil, ok, err)
	}
}

func TestLimiter_TryAcquire_negativeWeightInvalid(t *testing.T) {
	t.Parallel()

	l := New(1, 8)
	release, ok, err := l.TryAcquire(context.Background(), -5)
	if release != nil || ok || !errors.Is(err, ErrInvalidWeight) {
		t.Fatalf("TryAcquire negative weight = release:%v ok:%v err:%v, want ErrInvalidWeight", release != nil, ok, err)
	}
}

func TestLimiter_TryAcquire_overflowSafeNearMaxInt64(t *testing.T) {
	t.Parallel()

	l := New(2, math.MaxInt64)
	release, ok, err := l.TryAcquire(context.Background(), math.MaxInt64)
	if err != nil || !ok {
		t.Fatalf("first TryAcquire MaxInt64 = ok:%v err:%v", ok, err)
	}
	defer release()

	_, ok, err = l.TryAcquire(context.Background(), 1)
	if err != nil || ok {
		t.Fatalf("second TryAcquire while byte budget full = ok:%v err:%v, want saturated", ok, err)
	}
}

func TestLimiter_TryAcquire_zeroWeightStillTakesConcurrencySlot(t *testing.T) {
	t.Parallel()

	l := New(1, 8)
	release, ok, err := l.TryAcquire(context.Background(), 0)
	if err != nil || !ok {
		t.Fatalf("first zero-weight TryAcquire = ok:%v err:%v", ok, err)
	}
	defer release()

	_, ok, err = l.TryAcquire(context.Background(), 0)
	if err != nil || ok {
		t.Fatalf("second zero-weight TryAcquire = ok:%v err:%v, want saturated", ok, err)
	}
}

func TestLimiter_TryAcquire_releaseOnlyOnce(t *testing.T) {
	t.Parallel()

	l := New(1, 8)
	release, ok, err := l.TryAcquire(context.Background(), 4)
	if err != nil || !ok {
		t.Fatalf("TryAcquire = ok:%v err:%v", ok, err)
	}
	release()
	release()

	release, ok, err = l.TryAcquire(context.Background(), 4)
	if err != nil || !ok {
		t.Fatalf("TryAcquire after double release = ok:%v err:%v", ok, err)
	}
	release()
}

func TestLimiter_TryAcquire_canceledContextReturnsPromptly(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	l := New(1, 8)
	release, ok, err := l.TryAcquire(ctx, 1)
	if release != nil || ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("TryAcquire canceled context = release:%v ok:%v err:%v, want context canceled", release != nil, ok, err)
	}
}

func TestLimiter_Acquire_preCanceledContextRejectsWhenCapacityAvailable(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	l := New(1, 8)
	release, err := l.Acquire(ctx, 1)
	if release != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire canceled context = release:%v err:%v, want context canceled", release != nil, err)
	}
}

func TestLimiter_Acquire_waitsUntilRelease(t *testing.T) {
	t.Parallel()

	l := New(1, 8, WithQueue(4, time.Second))
	firstRelease, ok, err := l.TryAcquire(context.Background(), 4)
	if err != nil || !ok {
		t.Fatalf("TryAcquire = ok:%v err:%v", ok, err)
	}

	done := make(chan struct{})
	go func() {
		release, err := l.Acquire(context.Background(), 4)
		if err != nil {
			t.Errorf("Acquire: %v", err)
			close(done)
			return
		}
		release()
		close(done)
	}()

	select {
	case <-done:
		t.Fatal("Acquire returned before first release")
	case <-time.After(20 * time.Millisecond):
	}

	firstRelease()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Acquire did not return after release")
	}
}

func TestLimiter_Acquire_respectsContextCancelWhileWaiting(t *testing.T) {
	t.Parallel()

	l := New(1, 8, WithQueue(4, time.Second))
	release, ok, err := l.TryAcquire(context.Background(), 4)
	if err != nil || !ok {
		t.Fatalf("TryAcquire = ok:%v err:%v", ok, err)
	}
	defer release()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := l.Acquire(ctx, 4)
		done <- err
	}()

	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Acquire err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Acquire did not return after context cancel")
	}
}

func TestGuard_releasesOnReturnAndPanic(t *testing.T) {
	t.Parallel()

	t.Run("return", func(t *testing.T) {
		t.Parallel()
		var released int
		err := Guard(func() { released++ }, func() error { return errors.New("decode failed") })
		if err == nil || released != 1 {
			t.Fatalf("err=%v released=%d, want error and one release", err, released)
		}
	})

	t.Run("panic", func(t *testing.T) {
		t.Parallel()
		var released int
		defer func() {
			_ = recover()
			if released != 1 {
				t.Fatalf("released=%d, want 1 after panic", released)
			}
		}()
		_ = Guard(func() { released++ }, func() error { panic("decode panic") })
	})
}

func TestHTTPStatus(t *testing.T) {
	t.Parallel()

	cases := []struct {
		ok         bool
		err        error
		wantStatus int
		wantRetry  bool
	}{
		{true, nil, 0, false},
		{false, nil, http.StatusTooManyRequests, true},
		{false, ErrOverweight, http.StatusTooManyRequests, true},
		{false, ErrQueueFull, http.StatusTooManyRequests, true},
		{false, ErrWaitTimeout, http.StatusTooManyRequests, true},
		{false, ErrSaturated, http.StatusTooManyRequests, true},
		{false, ErrInvalidWeight, http.StatusInternalServerError, false},
		{false, context.Canceled, http.StatusServiceUnavailable, false},
	}
	for _, tc := range cases {
		status, retry := HTTPStatus(tc.ok, tc.err)
		if status != tc.wantStatus || retry != tc.wantRetry {
			t.Fatalf("HTTPStatus(ok=%v err=%v) = (%d,%v), want (%d,%v)", tc.ok, tc.err, status, retry, tc.wantStatus, tc.wantRetry)
		}
	}
}

func TestDecide(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		ok          bool
		err         error
		wantStatus  int
		wantRetry   bool
		wantMessage string
	}{
		{name: "ok", ok: true, wantStatus: 0},
		{name: "saturated", ok: false, wantStatus: http.StatusTooManyRequests, wantRetry: true, wantMessage: AdmissionRejectedWireMessage},
		{name: "overweight", ok: false, err: ErrOverweight, wantStatus: http.StatusTooManyRequests, wantRetry: true, wantMessage: AdmissionRejectedWireMessage},
		{name: "invalid_weight", ok: false, err: ErrInvalidWeight, wantStatus: http.StatusInternalServerError, wantMessage: execerr.InternalWireMessage},
		{name: "canceled", ok: false, err: context.Canceled, wantStatus: http.StatusServiceUnavailable, wantMessage: execerr.InternalWireMessage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := Decide(tc.ok, tc.err)
			if d.Status != tc.wantStatus || d.RetryAfter != tc.wantRetry || d.Message != tc.wantMessage {
				t.Fatalf("Decide = %+v, want status=%d retry=%v msg=%q", d, tc.wantStatus, tc.wantRetry, tc.wantMessage)
			}
		})
	}
}

func waitForWaiters(t *testing.T, l *Limiter, want int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := l.Stats().Waiters; got == want {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("waiters = %d, want %d", l.Stats().Waiters, want)
}

func TestLimiter_Acquire_queuedBurstCompletesWithoutReject(t *testing.T) {
	t.Parallel()

	l := New(4, 1<<20, WithQueue(64, 10*time.Second))
	var holders []func()
	for range 4 {
		release, ok, err := l.TryAcquire(context.Background(), 0)
		if err != nil || !ok {
			t.Fatalf("pre-acquire: ok=%v err=%v", ok, err)
		}
		holders = append(holders, release)
	}

	var inUse, maxInUse atomic.Int64
	errCh := make(chan error, 32)
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			release, err := l.Acquire(context.Background(), 0)
			if err != nil {
				errCh <- err
				return
			}
			cur := inUse.Add(1)
			for {
				m := maxInUse.Load()
				if cur <= m || maxInUse.CompareAndSwap(m, cur) {
					break
				}
			}
			runtime.Gosched()
			inUse.Add(-1)
			release()
		})
	}
	waitForWaiters(t, l, 32)
	for _, release := range holders {
		release()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("queued Acquire rejected: %v", err)
	}
	if got := maxInUse.Load(); got > 4 {
		t.Fatalf("max concurrent holders = %d, want <= 4 (active width)", got)
	}
	stats := l.Stats()
	if stats.Waiters != 0 || stats.QueueFullRejects != 0 || stats.WaitTimeoutRejects != 0 {
		t.Fatalf("stats after burst = %+v, want drained queue with no rejects", stats)
	}
	if stats.QueuedAcquires != 32 {
		t.Fatalf("QueuedAcquires = %d, want 32", stats.QueuedAcquires)
	}
}

func TestLimiter_Acquire_queueFullRejectsImmediately(t *testing.T) {
	t.Parallel()

	l := New(1, 1<<20, WithQueue(2, 10*time.Second))
	holder, ok, err := l.TryAcquire(context.Background(), 0)
	if err != nil || !ok {
		t.Fatalf("pre-acquire: ok=%v err=%v", ok, err)
	}

	granted := make(chan func(), 2)
	for range 2 {
		go func() {
			release, err := l.Acquire(context.Background(), 0)
			if err != nil {
				granted <- nil
				return
			}
			granted <- release
		}()
	}
	waitForWaiters(t, l, 2)

	start := time.Now()
	_, err = l.Acquire(context.Background(), 0)
	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("Acquire beyond queue bound err = %v, want ErrQueueFull", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("queue-full reject took %v, want immediate", elapsed)
	}
	if got := l.Stats().QueueFullRejects; got != 1 {
		t.Fatalf("QueueFullRejects = %d, want 1", got)
	}

	holder()
	for range 2 {
		release := <-granted
		if release == nil {
			t.Fatal("queued waiter rejected unexpectedly")
		}
		release()
	}
}

func TestLimiter_Acquire_waitTimeoutRejects(t *testing.T) {
	t.Parallel()

	l := New(1, 1<<20, WithQueue(4, 60*time.Millisecond))
	holder, ok, err := l.TryAcquire(context.Background(), 0)
	if err != nil || !ok {
		t.Fatalf("pre-acquire: ok=%v err=%v", ok, err)
	}
	defer holder()

	start := time.Now()
	_, err = l.Acquire(context.Background(), 0)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrWaitTimeout) {
		t.Fatalf("Acquire err = %v, want ErrWaitTimeout", err)
	}
	if elapsed < 60*time.Millisecond {
		t.Fatalf("wait timeout fired after %v, want >= 60ms", elapsed)
	}
	stats := l.Stats()
	if stats.WaitTimeoutRejects != 1 || stats.Waiters != 0 {
		t.Fatalf("stats = %+v, want one timeout reject and drained queue", stats)
	}
}

func TestLimiter_Acquire_contextCancelWhileQueued(t *testing.T) {
	t.Parallel()

	l := New(1, 1<<20, WithQueue(4, 10*time.Second))
	holder, ok, err := l.TryAcquire(context.Background(), 0)
	if err != nil || !ok {
		t.Fatalf("pre-acquire: ok=%v err=%v", ok, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := l.Acquire(ctx, 0)
		errCh <- err
	}()
	waitForWaiters(t, l, 1)
	// Let the queued wait actually start and accumulate measurable
	// duration: waiter registration precedes the wait timestamp, and an
	// immediate cancel can account 0ns on coarse clocks (Windows).
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Acquire err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Acquire did not return after ctx cancel")
	}
	stats := l.Stats()
	if stats.CanceledWaits != 1 || stats.Waiters != 0 {
		t.Fatalf("stats = %+v, want one canceled wait and drained queue", stats)
	}
	if stats.TotalWaitNanos <= 0 {
		t.Fatalf("TotalWaitNanos = %d, want canceled wait duration accounted", stats.TotalWaitNanos)
	}

	holder()
	release, err := l.Acquire(context.Background(), 0)
	if err != nil {
		t.Fatalf("Acquire after cancel cleanup: %v", err)
	}
	release()
}

func TestLimiter_Acquire_strictNoQueueRejectsFast(t *testing.T) {
	t.Parallel()

	l := New(1, 8)
	holder, ok, err := l.TryAcquire(context.Background(), 0)
	if err != nil || !ok {
		t.Fatalf("pre-acquire: ok=%v err=%v", ok, err)
	}
	defer holder()

	_, err = l.Acquire(context.Background(), 0)
	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("strict Acquire err = %v, want ErrQueueFull", err)
	}
}

func TestLimiter_Acquire_byteBudgetFailFastAfterGrant(t *testing.T) {
	t.Parallel()

	l := New(4, 10, WithQueue(4, time.Second))
	heavy, ok, err := l.TryAcquire(context.Background(), 8)
	if err != nil || !ok {
		t.Fatalf("pre-acquire: ok=%v err=%v", ok, err)
	}
	defer heavy()

	_, err = l.Acquire(context.Background(), 4)
	if !errors.Is(err, ErrSaturated) {
		t.Fatalf("Acquire err = %v, want ErrSaturated", err)
	}
	if got := l.Stats().SaturatedRejects; got != 1 {
		t.Fatalf("SaturatedRejects = %d, want 1", got)
	}

	// The granted slot was handed back: a request that fits the byte budget
	// still acquires immediately.
	small, err := l.Acquire(context.Background(), 2)
	if err != nil {
		t.Fatalf("fitting Acquire after saturated reject: %v", err)
	}
	small()
}

// Grants are single-wake and strictly serial: releasing one holder admits
// exactly one waiter (the channel FIFO head), never a broadcast herd. The
// ack handshake makes the assertion deterministic: the next grant can only
// happen after the current holder releases.
func TestLimiter_Acquire_singleWakeSerialGrants(t *testing.T) {
	t.Parallel()

	l := New(1, 1<<20, WithQueue(8, 10*time.Second))
	holder, ok, err := l.TryAcquire(context.Background(), 0)
	if err != nil || !ok {
		t.Fatalf("pre-acquire: ok=%v err=%v", ok, err)
	}

	const waiters = 5
	granted := make(chan int, waiters)
	ack := make(chan struct{})
	for i := range waiters {
		go func(id int) {
			release, err := l.Acquire(context.Background(), 0)
			if err != nil {
				granted <- -1
				return
			}
			granted <- id
			<-ack
			release()
		}(i)
	}
	waitForWaiters(t, l, waiters)

	holder()
	seen := make(map[int]bool, waiters)
	for range waiters {
		select {
		case got := <-granted:
			if got < 0 || seen[got] {
				t.Fatalf("duplicate or failed grant: %d", got)
			}
			seen[got] = true
		case <-time.After(2 * time.Second):
			t.Fatal("waiter never granted")
		}
		// Exactly one waiter was admitted by the single release: no second
		// grant may arrive before this holder releases.
		select {
		case got := <-granted:
			t.Fatalf("extra concurrent grant %d without a release (broadcast wake)", got)
		case <-time.After(20 * time.Millisecond):
		}
		ack <- struct{}{}
	}
	if len(seen) != waiters {
		t.Fatalf("granted set = %v, want all %d waiters", seen, waiters)
	}
}

// A release func retained from a completed admission must stay a no-op after
// its pooled token is reissued to a new holder: the stale call must not free
// the successor's slot or bytes.
func TestLimiter_release_staleAfterReuseIsNoop(t *testing.T) {
	t.Parallel()

	l := New(1, 8, WithQueue(2, time.Second))
	stale, err := l.Acquire(context.Background(), 4)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	stale()

	current, err := l.Acquire(context.Background(), 4)
	if err != nil {
		t.Fatalf("re-Acquire: %v", err)
	}
	stale()

	if _, ok, err := l.TryAcquire(context.Background(), 0); err != nil || ok {
		t.Fatalf("TryAcquire after stale release = ok:%v err:%v, want slot still held by current holder", ok, err)
	}
	if got := l.Stats().Inflight; got != 1 {
		t.Fatalf("Inflight = %d, want 1 (current holder unaffected by stale release)", got)
	}

	current()
	if got := l.Stats().Inflight; got != 0 {
		t.Fatalf("Inflight = %d, want 0 after current release", got)
	}
}

func TestLimiter_Acquire_releaseExactlyOnceUnderReuse(t *testing.T) {
	t.Parallel()

	l := New(1, 8, WithQueue(2, time.Second))
	release, err := l.Acquire(context.Background(), 4)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	release()
	release()
	release()

	// Triple release must not have freed phantom slots: exactly one holder fits.
	release, err = l.Acquire(context.Background(), 4)
	if err != nil {
		t.Fatalf("re-Acquire: %v", err)
	}
	if _, ok, err := l.TryAcquire(context.Background(), 0); err != nil || ok {
		t.Fatalf("second concurrent slot acquired (ok=%v err=%v); release over-freed", ok, err)
	}
	release()
	if got := l.Stats().Inflight; got != 0 {
		t.Fatalf("Inflight = %d, want 0 after release", got)
	}
}

// Not parallel: AllocsPerRun pins GOMAXPROCS process-wide.
//
// The uncontended path allocates at most the generation-capturing release
// closure (1 alloc/run measured on go1.27); the stale-release generation
// guard is what the allocation buys. No timers or other allocations may
// creep in.
func TestLimiter_Acquire_uncontendedBoundedAllocs(t *testing.T) {
	l := New(4, 1<<20, WithQueue(DefaultMaxWaiters, DefaultMaxWait))
	allocs := testing.AllocsPerRun(100, func() {
		release, err := l.Acquire(context.Background(), 0)
		if err != nil || release == nil {
			panic(err)
		}
		release()
	})
	if allocs > 1 {
		t.Fatalf("uncontended Acquire allocs/run = %v, want <= 1 (generation closure only)", allocs)
	}
}

func BenchmarkLimiter_Acquire_uncontended(b *testing.B) {
	l := New(32, 64<<20, WithQueue(DefaultMaxWaiters, DefaultMaxWait))
	b.ReportAllocs()
	for b.Loop() {
		release, err := l.Acquire(context.Background(), 64)
		if err != nil {
			b.Fatalf("Acquire: %v", err)
		}
		release()
	}
}

func BenchmarkLimiter_TryAcquire_manySmallAdmits(b *testing.B) {
	l := New(32, 64<<20)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			release, ok, err := l.TryAcquire(context.Background(), 64)
			if err != nil || !ok {
				b.Fatalf("TryAcquire = ok:%v err:%v", ok, err)
			}
			release()
		}
	})
}

func BenchmarkLimiter_TryAcquire_fewLargeAdmits(b *testing.B) {
	l := New(8, 64<<20)
	b.ReportAllocs()
	for b.Loop() {
		release, ok, err := l.TryAcquire(context.Background(), 8<<20)
		if err != nil || !ok {
			b.Fatalf("TryAcquire = ok:%v err:%v", ok, err)
		}
		release()
	}
}

func TestLimiter_concurrentTryAcquireWithinBudget(t *testing.T) {
	t.Parallel()

	l := New(8, 64)
	var (
		wg       sync.WaitGroup
		admitted atomic.Int64
		failures atomic.Int64
	)
	for range 32 {
		wg.Go(func() {
			release, ok, err := l.TryAcquire(context.Background(), 4)
			if err != nil {
				failures.Add(1)
				return
			}
			if !ok {
				return
			}
			admitted.Add(1)
			release()
		})
	}
	wg.Wait()
	if failures.Load() != 0 {
		t.Fatalf("unexpected TryAcquire errors: %d", failures.Load())
	}
	if admitted.Load() == 0 {
		t.Fatal("expected at least one successful admission")
	}
}
