package runtime

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/terminalwork"
	terminalworkapp "github.com/aiproxer/aiproxer/internal/core/terminalwork/app"
	"github.com/aiproxer/aiproxer/internal/infra/terminalwork/workstore"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
)

// A panic in the request lease heartbeat runs on a goroutine with no upstream
// recover, so an uncontained panic terminates the process and every unrelated
// stream with it. This case must therefore run in its own process: the parent
// spawns the child and requires a clean exit. On the unfixed code the child
// dies with a goroutine panic; after the fix every scenario terminalizes
// within the configured fail-open/fail-closed policy and exits 0.

const (
	leaseHeartbeatChildEnv    = "AIP_LEASE_HEARTBEAT_PANIC_CHILD"
	leaseHeartbeatPanicSecret = "lease-heartbeat-panic-credential-xyz"
)

type leaseHeartbeatPanicConc struct {
	renewCh        chan struct{}
	renewBlock     <-chan struct{}
	failRenew      bool
	panicRenew     bool
	panicDescribe  bool
	panicUncertain bool
	behavior       authority.FailureBehavior
	renewCalls     atomic.Int32
	describeCalls  atomic.Int32
	uncertainCalls atomic.Int32
	releaseCalls   atomic.Int32
}

func (c *leaseHeartbeatPanicConc) AdmitLease(context.Context, authority.LeaseAdmission) (authority.LeaseDecision, error) {
	return authority.LeaseDecision{}, errors.New("admit not used")
}

func (c *leaseHeartbeatPanicConc) RenewLease(_ context.Context, in authority.LeaseRenew) (authority.LeaseDecision, error) {
	c.renewCalls.Add(1)
	if c.renewCh != nil {
		select {
		case c.renewCh <- struct{}{}:
		default:
		}
	}
	if c.renewBlock != nil {
		<-c.renewBlock
	}
	if c.panicRenew {
		panic("renew boom secret=" + leaseHeartbeatPanicSecret)
	}
	if c.failRenew {
		return authority.LeaseDecision{}, errors.New("renew failed")
	}
	ttl := 200 * time.Millisecond
	return authority.LeaseDecision{
		Kind:       authority.LeaseAllow,
		LeaseID:    in.LeaseID,
		SetID:      in.SetID,
		Generation: in.ExpectedGeneration + 1,
		ExpiresAt:  time.Now().UTC().Add(ttl),
		TTL:        ttl,
	}, nil
}

func (c *leaseHeartbeatPanicConc) ReleaseLease(context.Context, authority.LeaseRelease) error {
	c.releaseCalls.Add(1)
	return nil
}

func (c *leaseHeartbeatPanicConc) QueryLeases(context.Context, authority.LeaseQuery) (authority.LeasePage, error) {
	return authority.LeasePage{}, nil
}

func (c *leaseHeartbeatPanicConc) Describe() authority.ProviderDescriptor {
	c.describeCalls.Add(1)
	if c.panicDescribe {
		panic("describe boom secret=" + leaseHeartbeatPanicSecret)
	}
	return authority.ProviderDescriptor{ID: "concurrency"}
}

func (c *leaseHeartbeatPanicConc) MarkLeaseSetUncertain(context.Context, string) error {
	c.uncertainCalls.Add(1)
	if c.panicUncertain {
		panic("uncertain boom secret=" + leaseHeartbeatPanicSecret)
	}
	return nil
}

func leaseHeartbeatPanicState(setID string, behavior authority.FailureBehavior, cancel context.CancelFunc) *requestAuthorityState {
	expires := time.Now().UTC().Add(80 * time.Millisecond)
	return &requestAuthorityState{
		RequestID:       "req-heartbeat-panic",
		LeaseID:         "L-1",
		LeaseSetID:      setID,
		LeaseGeneration: 1,
		LeaseExpiresAt:  expires,
		RenewBefore:     20 * time.Millisecond,
		LeaseTTL:        time.Minute,
		FailureBehavior: behavior,
		cancelRequest:   cancel,
	}
}

func heartbeatPanicExecutor(conc *leaseHeartbeatPanicConc, descriptor *authority.ProviderDescriptor, now func() time.Time) *Executor {
	return &Executor{
		AccountingRuntime: AccountingRuntime{
			RequestCoordinator: &authoritycoord.RequestCoordinator{
				Concurrency:           conc,
				ConcurrencyDescriptor: descriptor,
				Now:                   now,
				CleanupTimeout:        100 * time.Millisecond,
			},
		},
	}
}

func awaitHeartbeatCancel(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return nil
	case <-time.After(5 * time.Second):
		return errors.New("fail-closed heartbeat did not cancel the request")
	}
}

func awaitHeartbeatDegraded(st *requestAuthorityState) error {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if hb := st.heartbeat; hb != nil && hb.Degraded() {
			return nil
		}
		<-time.After(5 * time.Millisecond)
	}
	return errors.New("heartbeat did not degrade")
}

func stopHeartbeatBounded(ex *Executor, st *requestAuthorityState) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ex.stopLeaseHeartbeat(st)
	}()
	select {
	case <-done:
		return nil
	case <-time.After(5 * time.Second):
		return errors.New("lease heartbeat Stop did not join within the bound")
	}
}

func panicPayloadInErrors(errs ...error) error {
	for _, err := range errs {
		if err != nil && strings.Contains(err.Error(), leaseHeartbeatPanicSecret) {
			return errors.New("panic payload leaked into a safe error")
		}
	}
	return nil
}

func TestLeaseHeartbeat_PanicIsolationProcessSurvives(t *testing.T) {
	if os.Getenv(leaseHeartbeatChildEnv) == "1" {
		os.Exit(runLeaseHeartbeatPanicChild())
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestLeaseHeartbeat_PanicIsolationProcessSurvives$", "-test.count=1")
	cmd.Env = append(os.Environ(), leaseHeartbeatChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("lease heartbeat panic escaped its worker (child exit: %v); output:\n%s", err, out)
	}
	if strings.Contains(string(out), "panic:") {
		t.Fatalf("child logged a panic despite clean exit; output:\n%s", out)
	}
}

func runLeaseHeartbeatPanicChild() int {
	scenarios := []struct {
		mode string
		run  func() error
	}{
		{"fail_closed_describe", leaseHeartbeatFailClosedDescribe},
		{"fail_closed_now", leaseHeartbeatFailClosedNow},
		{"fail_closed_provider_panic", leaseHeartbeatFailClosedProviderPanic},
		{"fail_closed_terminal_panic", leaseHeartbeatFailClosedTerminalPanic},
		{"fail_closed_worker_done_panic", leaseHeartbeatFailClosedWorkerDonePanic},
		{"fail_open_describe", leaseHeartbeatFailOpenDescribe},
	}
	for _, scenario := range scenarios {
		if err := scenario.run(); err != nil {
			println("lease heartbeat scenario " + scenario.mode + " failed: " + err.Error())
			return 3
		}
	}
	return 0
}

func requireSafeRenewPanicError(err error) error {
	if err == nil {
		return errors.New("expected a safe panic error, got nil")
	}
	if strings.Contains(err.Error(), leaseHeartbeatPanicSecret) {
		return errors.New("safe panic error leaked the raw payload")
	}
	return nil
}

func leaseHeartbeatCoordinatorRenewPanic(ex *Executor) error {
	_, err := ex.RequestCoordinator.RenewLease(context.Background(), authority.LeaseRenew{LeaseID: "L-1", ExpectedGeneration: 1})
	return requireSafeRenewPanicError(err)
}

func leaseHeartbeatFailClosedDescribe() error {
	coordConc := &leaseHeartbeatPanicConc{panicDescribe: true}
	if err := leaseHeartbeatCoordinatorRenewPanic(heartbeatPanicExecutor(coordConc, nil, nil)); err != nil {
		return err
	}
	conc := &leaseHeartbeatPanicConc{panicDescribe: true, behavior: authority.FailureFailClosed}
	ex := heartbeatPanicExecutor(conc, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := leaseHeartbeatPanicState("set-1", authority.FailureFailClosed, cancel)
	ex.startLeaseHeartbeat(ctx, st)
	if err := awaitHeartbeatCancel(ctx); err != nil {
		return err
	}
	if err := awaitHeartbeatDegraded(st); err != nil {
		return err
	}
	if conc.uncertainCalls.Load() == 0 {
		return errors.New("fail-closed describe panic did not mark the lease set uncertain")
	}
	if conc.releaseCalls.Load() != 0 {
		return errors.New("fail-closed describe panic released a lease")
	}
	if err := panicPayloadInErrors(st.LeaseSetUncertainErr, st.LeaseSetReleaseAcceptErr); err != nil {
		return err
	}
	if err := stopHeartbeatBounded(ex, st); err != nil {
		return err
	}
	if st.heartbeat != nil {
		return errors.New("heartbeat pointer was not cleared after stop")
	}
	return nil
}

func leaseHeartbeatFailClosedNow() error {
	panickingClock := func() time.Time { panic("clock boom secret=" + leaseHeartbeatPanicSecret) }
	desc := authority.ProviderDescriptor{ID: "concurrency"}
	if err := leaseHeartbeatCoordinatorRenewPanic(heartbeatPanicExecutor(&leaseHeartbeatPanicConc{}, &desc, panickingClock)); err != nil {
		return err
	}
	conc := &leaseHeartbeatPanicConc{behavior: authority.FailureFailClosed}
	ex := heartbeatPanicExecutor(conc, &desc, panickingClock)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := leaseHeartbeatPanicState("set-1", authority.FailureFailClosed, cancel)
	ex.startLeaseHeartbeat(ctx, st)
	if err := awaitHeartbeatCancel(ctx); err != nil {
		return err
	}
	if err := awaitHeartbeatDegraded(st); err != nil {
		return err
	}
	if conc.uncertainCalls.Load() == 0 {
		return errors.New("fail-closed clock panic did not mark the lease set uncertain")
	}
	if conc.releaseCalls.Load() != 0 {
		return errors.New("fail-closed clock panic released a lease")
	}
	return stopHeartbeatBounded(ex, st)
}

func leaseHeartbeatFailClosedProviderPanic() error {
	conc := &leaseHeartbeatPanicConc{behavior: authority.FailureFailClosed, panicRenew: true}
	ex := heartbeatPanicExecutor(conc, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := leaseHeartbeatPanicState("set-1", authority.FailureFailClosed, cancel)
	ex.startLeaseHeartbeat(ctx, st)
	if err := awaitHeartbeatCancel(ctx); err != nil {
		return err
	}
	if err := awaitHeartbeatDegraded(st); err != nil {
		return err
	}
	if conc.uncertainCalls.Load() == 0 {
		return errors.New("provider panic did not mark the lease set uncertain")
	}
	if conc.releaseCalls.Load() != 0 {
		return errors.New("provider panic released a lease")
	}
	if err := panicPayloadInErrors(st.LeaseSetUncertainErr, st.LeaseSetReleaseAcceptErr); err != nil {
		return err
	}
	return stopHeartbeatBounded(ex, st)
}

type panickingIntentStore struct{}

func (panickingIntentStore) AppendIntent(context.Context, terminalwork.WorkRecord) error {
	panic("intent boom secret=" + leaseHeartbeatPanicSecret)
}

func (panickingIntentStore) PromotePending(context.Context, terminalwork.PromotePendingCommand) error {
	return nil
}

func leaseHeartbeatFailClosedTerminalPanic() error {
	conc := &leaseHeartbeatPanicConc{behavior: authority.FailureFailClosed, failRenew: true, panicUncertain: true}
	intents := terminalworkapp.NewIntentService(panickingIntentStore{}, terminalworkapp.IntentServiceConfig{})
	ex := heartbeatPanicExecutor(conc, nil, nil)
	ex.TerminalWork = intents
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := leaseHeartbeatPanicState("set-1", authority.FailureFailClosed, cancel)
	ex.startLeaseHeartbeat(ctx, st)
	if err := awaitHeartbeatCancel(ctx); err != nil {
		return err
	}
	if err := awaitHeartbeatDegraded(st); err != nil {
		return err
	}
	if conc.uncertainCalls.Load() == 0 {
		return errors.New("terminal panic skipped uncertain marking")
	}
	if conc.releaseCalls.Load() != 0 {
		return errors.New("terminal panic released a lease")
	}
	targets, _, _ := st.leaseRenewalSnapshot()
	if len(targets) == 0 {
		return errors.New("terminal panic cleared the last known lease state")
	}
	if err := panicPayloadInErrors(st.LeaseSetUncertainErr, st.LeaseSetReleaseAcceptErr); err != nil {
		return err
	}
	if st.LeaseSetUncertainErr == nil {
		return errors.New("uncertain marking panic was not recorded")
	}
	if st.LeaseSetReleaseAcceptErr == nil {
		return errors.New("intent append panic was not recorded")
	}
	renewed := conc.renewCalls.Load()
	if err := stopHeartbeatBounded(ex, st); err != nil {
		return err
	}
	<-time.After(150 * time.Millisecond)
	if conc.renewCalls.Load() != renewed {
		return errors.New("fail-closed heartbeat kept renewing after terminalization")
	}
	return nil
}

type panicDoneContext struct {
	context.Context
	once, called bool
}

func (c *panicDoneContext) Done() <-chan struct{} {
	if c.once && c.called {
		return c.Context.Done()
	}
	c.called = true
	panic("done boom secret=" + leaseHeartbeatPanicSecret)
}

type panicHeartbeatDiagnosticContext struct{ context.Context }

func (panicHeartbeatDiagnosticContext) Value(any) any {
	panic("diagnostic lookup boom secret=" + leaseHeartbeatPanicSecret)
}

func leaseHeartbeatFailClosedWorkerDonePanic() error {
	conc := &leaseHeartbeatPanicConc{behavior: authority.FailureFailClosed}
	ex := heartbeatPanicExecutor(conc, nil, nil)
	canceled := make(chan struct{})
	st := leaseHeartbeatPanicState("set-1", authority.FailureFailClosed, func() { close(canceled) })
	ex.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	parent := panicHeartbeatDiagnosticContext{Context: context.Background()}
	ex.startLeaseHeartbeat(&panicDoneContext{Context: parent}, st)
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		return errors.New("worker-boundary panic did not fail closed")
	}
	if err := awaitHeartbeatDegraded(st); err != nil {
		return err
	}
	if conc.uncertainCalls.Load() == 0 {
		return errors.New("worker-boundary panic did not mark the lease set uncertain")
	}
	if conc.releaseCalls.Load() != 0 {
		return errors.New("worker-boundary panic released a lease")
	}
	return stopHeartbeatBounded(ex, st)
}

func leaseHeartbeatFailOpenDescribe() error {
	conc := &leaseHeartbeatPanicConc{panicDescribe: true, behavior: authority.FailureFailOpen}
	ex := heartbeatPanicExecutor(conc, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := leaseHeartbeatPanicState("set-1", authority.FailureFailOpen, cancel)
	ex.startLeaseHeartbeat(ctx, st)
	if err := awaitHeartbeatDegraded(st); err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	for conc.describeCalls.Load() < 2 && time.Now().Before(deadline) {
		<-time.After(10 * time.Millisecond)
	}
	if conc.describeCalls.Load() < 2 {
		return errors.New("fail-open panicking renewal did not retry")
	}
	if ctx.Err() != nil {
		return errors.New("fail-open panic canceled the request")
	}
	if conc.releaseCalls.Load() != 0 {
		return errors.New("fail-open panic released a lease")
	}
	return stopHeartbeatBounded(ex, st)
}

func TestLeaseHeartbeat_FailOpenRetriesAfterWorkerPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conc := &leaseHeartbeatPanicConc{renewCh: make(chan struct{}, 1)}
		ex := heartbeatPanicExecutor(conc, nil, nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		st := leaseHeartbeatPanicState("set-1", authority.FailureFailOpen, cancel)
		start := time.Now()
		ex.startLeaseHeartbeat(&panicDoneContext{Context: ctx, once: true}, st)
		hb := st.leaseHeartbeatHandle()
		defer ex.stopLeaseHeartbeat(st)
		select {
		case <-conc.renewCh:
		case <-hb.doneCh:
			t.Fatal("fail-open heartbeat exited without retrying worker panic")
		case <-time.After(5 * time.Second):
			t.Fatal("fail-open heartbeat did not retry worker panic")
		}
		if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
			t.Fatalf("fail-open retry skipped backoff: elapsed=%s", elapsed)
		}
		if !hb.Degraded() || ctx.Err() != nil {
			t.Fatal("fail-open worker panic must degrade the heartbeat and keep the request running")
		}
		cancel()
		select {
		case <-hb.doneCh:
		case <-time.After(5 * time.Second):
			t.Fatal("fail-open heartbeat ignored cancellation after retry")
		}
		if conc.releaseCalls.Load() != 0 {
			t.Fatal("fail-open worker panic released a lease")
		}
	})
}

func TestLeaseHeartbeat_ReportsCoordinatorPanic(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setID string
	}{
		{name: "lease_set", setID: "set-1"},
		{name: "individual_lease"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var output bytes.Buffer
				conc := &leaseHeartbeatPanicConc{panicDescribe: true}
				ex := heartbeatPanicExecutor(conc, nil, nil)
				ex.Log = slog.New(slog.NewTextHandler(&output, nil))
				st := leaseHeartbeatPanicState(tc.setID, authority.FailureFailOpen, nil)
				st.LeaseExpiresAt = time.Now()
				ex.startLeaseHeartbeat(context.Background(), st)
				synctest.Wait()
				ex.stopLeaseHeartbeat(st)

				logged := output.String()
				if !strings.Contains(logged, "panic_boundary=owned_worker") || !strings.Contains(logged, st.RequestID) {
					t.Fatalf("expected a correlated worker panic diagnostic, got %q", logged)
				}
				if strings.Contains(logged, leaseHeartbeatPanicSecret) {
					t.Fatal("renewal diagnostic leaked the panic payload")
				}
			})
		})
	}
}

func TestLeaseHeartbeat_FullRecoveryQueueStillCancelsAndJoins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backing, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "heartbeat-recovery"})
		if err != nil {
			t.Fatal(err)
		}
		unblock := make(chan struct{})
		var heartbeatAppends atomic.Int32
		store := &generationHandoffStore{
			MemoryStore: backing,
			beforeAppend: func(ctx context.Context, rec terminalwork.WorkRecord) error {
				if rec.Lifecycle.RequestID == "queued-request" {
					return waitForHandoffTestGate(ctx, unblock)
				}
				heartbeatAppends.Add(1)
				select {
				case <-unblock:
					return nil
				default:
					panic(leaseHeartbeatPanicSecret)
				}
			},
		}
		pins := terminalworkapp.NewGenerationPinTracker()
		r, err := terminalworkapp.NewAmbiguousAppendReconciler(store, terminalworkapp.AmbiguousAppendReconcilerConfig{
			Capacity: 1, Pins: pins,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			close(unblock)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := r.Shutdown(ctx); err != nil {
				t.Error(err)
			}
		}()
		intents := terminalworkapp.NewIntentService(store, terminalworkapp.IntentServiceConfig{Pins: pins, AmbiguousHandoff: r})
		queueCtx, queueCancel := context.WithCancel(t.Context())
		queueCancel()
		if err := intents.AcceptLeaseSetRelease(queueCtx, terminalworkapp.LeaseSetReleaseInput{
			RequestID: "queued-request", LeaseSetID: "queued-set",
		}); !errors.Is(err, terminalworkapp.ErrDurablePending) {
			t.Fatalf("failed to fill recovery queue: %v", err)
		}

		conc := &leaseHeartbeatPanicConc{panicRenew: true}
		ex := heartbeatPanicExecutor(conc, nil, nil)
		var output bytes.Buffer
		ex.Log = slog.New(slog.NewTextHandler(&output, nil))
		ex.TerminalWork = intents
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		st := leaseHeartbeatPanicState("set-1", authority.FailureFailClosed, cancel)
		st.LeaseExpiresAt = time.Now()
		ex.startLeaseHeartbeat(ctx, st)
		hb := st.leaseHeartbeatHandle()
		joined := make(chan struct{})
		go func() {
			<-ctx.Done()
			hb.Stop()
			close(joined)
		}()
		select {
		case <-joined:
		case <-time.After(ex.RequestCoordinator.CleanupTimeout):
			t.Fatal("full recovery queue blocked fail-closed cancellation or heartbeat join")
		}
		if appendCalls := heartbeatAppends.Load(); appendCalls != 0 || r.Pending() != 1 {
			t.Fatalf("heartbeat appended without recovery capacity or dropped queued work: appends=%d pending=%d", appendCalls, r.Pending())
		}
		if !strings.Contains(output.String(), "recovery queue is full") {
			t.Fatal("skipped heartbeat append must be reported")
		}
	})
}

func TestLeaseHeartbeat_ReportsFailClosedCleanupPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var output bytes.Buffer
		conc := &leaseHeartbeatPanicConc{failRenew: true, panicUncertain: true}
		ex := heartbeatPanicExecutor(conc, nil, nil)
		ex.Log = slog.New(slog.NewTextHandler(&output, nil))
		ex.TerminalWork = terminalworkapp.NewIntentService(panickingIntentStore{}, terminalworkapp.IntentServiceConfig{})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		st := leaseHeartbeatPanicState("set-1", authority.FailureFailClosed, cancel)
		st.LeaseExpiresAt = time.Now()
		ex.startLeaseHeartbeat(ctx, st)
		if err := awaitHeartbeatCancel(ctx); err != nil {
			t.Fatal(err)
		}
		ex.stopLeaseHeartbeat(st)

		for _, op := range []string{"lease_heartbeat_mark_uncertain", "terminal_intent_append"} {
			if !strings.Contains(output.String(), "operation="+op) {
				t.Errorf("missing diagnostic for %s", op)
			}
		}
		if !strings.Contains(output.String(), st.RequestID) || strings.Contains(output.String(), leaseHeartbeatPanicSecret) {
			t.Fatal("cleanup diagnostic must carry request correlation and omit panic payload")
		}
	})
}

func TestLeaseHeartbeat_ConcurrentStopJoinsBeforeTerminalRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		unblockRenew := make(chan struct{})
		finishRenew := sync.OnceFunc(func() { close(unblockRenew) })
		defer finishRenew()

		conc := &leaseHeartbeatPanicConc{renewCh: make(chan struct{}, 1), renewBlock: unblockRenew}
		ex := heartbeatPanicExecutor(conc, nil, nil)
		st := leaseHeartbeatPanicState("set-1", authority.FailureFailClosed, nil)
		ctx := withRequestAuthority(context.Background(), st)
		ex.startLeaseHeartbeat(ctx, st)
		hb := st.leaseHeartbeatHandle()
		select {
		case <-conc.renewCh:
		case <-time.After(5 * time.Second):
			t.Fatal("expected a lease renewal")
		}

		var stoppers sync.WaitGroup
		for range 8 {
			stoppers.Go(func() { ex.stopLeaseHeartbeat(st) })
		}
		<-hb.stopCh
		synctest.Wait()

		released := make(chan error, 1)
		go func() { released <- ex.releaseRequestAuthority(ctx) }()
		synctest.Wait()
		if n := conc.releaseCalls.Load(); n != 0 {
			t.Fatalf("provider release ran during renewal; releases=%d", n)
		}

		finishRenew()
		stoppers.Wait()
		if err := <-released; err != nil {
			t.Fatalf("terminal release failed: %v", err)
		}
		if n := conc.releaseCalls.Load(); n != 1 {
			t.Fatalf("terminal release must happen exactly once; releases=%d", n)
		}
		if st.leaseHeartbeatHandle() != nil {
			t.Fatal("heartbeat pointer was not cleared after concurrent stop")
		}
		targets, generation, _ := st.leaseRenewalSnapshot()
		if len(targets) == 0 || generation != 2 {
			t.Fatalf("in-flight renewal was not published: targets=%+v generation=%d", targets, generation)
		}
	})
}
