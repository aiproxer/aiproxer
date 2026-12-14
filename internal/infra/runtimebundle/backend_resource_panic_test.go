package runtimebundle

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/processhost"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/trust"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	sessionhost "github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin/host"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"gopkg.in/yaml.v3"
)

const backendPanicTestTimeout = 10 * time.Second

const backendBuildPanicPayload = "private backend panic payload"

type panicBuildSession struct {
	ExecuteSession
	negotiate func()
	close     func()
}

func (s panicBuildSession) Negotiation() backendplugin.Negotiation {
	if s.negotiate != nil {
		s.negotiate()
	}
	return backendplugin.Negotiation{
		Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2,
		PluginMajor: backendplugin.ProtocolMajorV2, EnabledFeatures: []string{backendplugin.FeatureOrderedItems},
	}
}

func (s panicBuildSession) Close(context.Context) error {
	s.close()
	return nil
}

func TestBackendResourcePoolContainsConstructionPanics(t *testing.T) {
	for _, mode := range []string{"builder", "owned factory", "shutdown", "partial cleanup"} {
		t.Run(mode, func(t *testing.T) {
			testBackendResourceConstructionPanic(t, mode)
		})
	}
}

func testBackendResourceConstructionPanic(t *testing.T, mode string) {
	pool := newBackendResourcePool()
	id := backendResourcePoolTestIdentity(t, "panicking")
	otherID := backendResourcePoolTestIdentity(t, "unrelated")
	var probe backendResourcePoolProbe
	unrelated, err := pool.Acquire(t.Context(), otherID, probe.build)
	if err != nil {
		t.Fatal(err)
	}

	var attempts, cleanups, reaps atomic.Int32
	host := processhost.NewHost(processhost.Config{
		Launcher: &processhost.TestLauncher{OnReap: func() { reaps.Add(1) }},
		Channel:  &processhost.TestChannel{},
	})
	defer func() { _ = host.Close() }()
	var activationSeq atomic.Uint64
	export := ValidatedExport{Model: processhost.ProcessModelPerInstance, Artifact: &trust.VerifiedArtifact{DigestHex: "panic-test"}}
	input := testBackendResourcePhysicalInput()
	entered, release := make(chan struct{}), make(chan struct{})
	buildErr := errors.New("partial build")
	build := func(ctx context.Context, incarnation uint64) (execbackend.Backend, func() error, error) {
		if attempts.Add(1) != 1 {
			if mode != "owned factory" {
				return probe.build(ctx, incarnation)
			}
			return buildDiscoveredPhysical(ctx, host, export, input, func(context.Context, DialSessionRequest) (ExecuteSession, backendplugin.ResolvedProfile, error) {
				return panicBuildSession{close: func() { cleanups.Add(1) }}, backendplugin.ResolvedProfile{}, nil
			}, &activationSeq, nil)
		}
		trigger := func() {
			close(entered)
			<-release
			if mode == "shutdown" {
				<-ctx.Done()
			}
			panic(backendBuildPanicPayload)
		}
		switch mode {
		case "builder":
			trigger()
		case "partial cleanup":
			close(entered)
			<-release
			return execbackend.Backend{}, func() error {
				cleanups.Add(1)
				panic(backendBuildPanicPayload)
			}, buildErr
		}
		return buildDiscoveredPhysical(ctx, host, export, input, func(context.Context, DialSessionRequest) (ExecuteSession, backendplugin.ResolvedProfile, error) {
			return panicBuildSession{negotiate: trigger, close: func() {
				cleanups.Add(1)
				panic(backendBuildPanicPayload)
			}}, backendplugin.ResolvedProfile{}, nil
		}, &activationSeq, nil)
	}

	const waiters = 3
	results := make(chan error, waiters)
	waiterCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for i := range waiters {
		ctx := t.Context()
		if mode == "shutdown" && i == 0 {
			ctx = waiterCtx
		}
		go func() {
			result, err := pool.Acquire(ctx, id, build)
			if result.Cleanup != nil {
				_ = result.Cleanup()
			}
			results <- err
		}()
	}
	backendResourcePoolWaitSignal(t, entered, "panicking callback")
	backendResourcePoolWaitForClaims(t, pool, id, waiters)
	entry, _, _ := backendResourcePoolSnapshot(t, pool, id)

	var closeDone chan struct{}
	if mode == "shutdown" {
		cancel()
		if err := receiveBackendBuildError(t, results); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled waiter = %v", err)
		}
		closeDone = make(chan struct{})
		go func() { _ = pool.Close(); close(closeDone) }()
		backendResourcePoolWaitForClosing(t, pool, id)
	}
	close(release)
	remaining := waiters
	if mode == "shutdown" {
		remaining--
	}
	for range remaining {
		err := receiveBackendBuildError(t, results)
		var panicErr *safety.PanicError
		if !errors.As(err, &panicErr) || strings.Contains(err.Error(), backendBuildPanicPayload) {
			t.Fatalf("waiter error = %v, want a sanitized PanicError", err)
		}
		if mode == "partial cleanup" && !errors.Is(err, buildErr) {
			t.Fatalf("partial build error was lost: %v", err)
		}
	}
	if closeDone != nil {
		backendResourcePoolWaitSignal(t, closeDone, "pool shutdown")
	}
	if current, claims, owned := backendResourcePoolEntryOwnershipSnapshot(t, pool, id, entry); current || owned || claims != 0 {
		t.Fatalf("failed entry retained: current=%t claims=%d owned=%t", current, claims, owned)
	}
	wantCleanups, wantReaps := int32(1), int32(1)
	if mode == "builder" {
		wantCleanups = 0
	}
	if mode == "builder" || mode == "partial cleanup" {
		wantReaps = 0
	}
	if cleanups.Load() != wantCleanups || reaps.Load() != wantReaps {
		t.Fatalf("failed build cleanups/reaps = %d/%d, want %d/%d", cleanups.Load(), reaps.Load(), wantCleanups, wantReaps)
	}
	if mode != "shutdown" {
		_, _, owned := backendResourcePoolSnapshot(t, pool, otherID)
		if owned != 1 || probe.cleanups.Load() != 0 {
			t.Fatal("unrelated backend was changed by the failed build")
		}
		retry, err := pool.Acquire(t.Context(), id, build)
		if err != nil {
			t.Fatalf("retry failed: %v", err)
		}
		if err := retry.Cleanup(); err != nil {
			t.Fatal(err)
		}
		if mode == "owned factory" {
			wantCleanups++
			wantReaps++
		}
	}
	if err := unrelated.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if err := pool.Close(); err != nil {
		t.Fatal(err)
	}
	if cleanups.Load() != wantCleanups || reaps.Load() != wantReaps {
		t.Fatal("failed build was cleaned again")
	}
}

func TestBackendResourcePoolClosesRejectedBackend(t *testing.T) {
	for _, mode := range []string{"build error", "incompatible lifecycle", "close panic with separate cleanup"} {
		t.Run(mode, func(t *testing.T) {
			pool := newBackendResourcePool()
			id := backendResourcePoolTestIdentity(t, "partial-close")
			ctx, cancel := context.WithTimeout(t.Context(), backendPanicTestTimeout)
			defer cancel()
			entered, release := make(chan struct{}), make(chan struct{})
			var builds, closes, cleanups, starts, stops, idleCleanups atomic.Int32
			buildErr := errors.New("configuration failed")
			want := buildErr
			if mode == "incompatible lifecycle" {
				want = errBackendResourceLifecycle
			}
			build := func(ctx context.Context, _ uint64) (execbackend.Backend, func() error, error) {
				if builds.Add(1) > 1 {
					return execbackend.Backend{}, nil, nil
				}
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return execbackend.Backend{}, nil, ctx.Err()
				}
				be := execbackend.Backend{Close: func() error {
					closes.Add(1)
					if mode == "close panic with separate cleanup" {
						panic(backendBuildPanicPayload)
					}
					return nil
				}}
				if mode == "incompatible lifecycle" {
					return be, nil, nil
				}
				be.Start = func(context.Context) error { starts.Add(1); return nil }
				be.Stop = func(context.Context) error { stops.Add(1); return nil }
				be.CleanupIdleTransports = func(context.Context) error { idleCleanups.Add(1); return nil }
				if mode == "close panic with separate cleanup" {
					return be, func() error { cleanups.Add(1); return nil }, buildErr
				}
				return be, nil, buildErr
			}

			const waiters = 3
			results := make(chan error, waiters)
			for range waiters {
				go func() {
					_, err := pool.Acquire(ctx, id, build)
					results <- err
				}()
			}
			backendResourcePoolWaitSignal(t, entered, "partial build")
			backendResourcePoolWaitForClaims(t, pool, id, waiters)
			close(release)
			for range waiters {
				err := receiveBackendBuildError(t, results)
				if !errors.Is(err, want) {
					t.Fatalf("waiter error = %v, want %v", err, want)
				}
				if mode == "close panic with separate cleanup" {
					var panicErr *safety.PanicError
					if !errors.As(err, &panicErr) || strings.Contains(err.Error(), backendBuildPanicPayload) {
						t.Fatalf("waiter error = %v, want sanitized Close panic", err)
					}
				}
			}
			if got := closes.Load(); got != 1 {
				t.Fatalf("rejected backend Close called %d times, want 1", got)
			}
			if starts.Load() != 0 || stops.Load() != 0 {
				t.Fatal("rejected backend entered its Start/Stop lifecycle")
			}
			if mode != "incompatible lifecycle" && idleCleanups.Load() != 1 {
				t.Fatal("rejected backend idle transports were not cleaned")
			}
			if mode == "close panic with separate cleanup" && cleanups.Load() != 1 {
				t.Fatal("Close panic skipped separate cleanup")
			}
			retry, err := pool.Acquire(ctx, id, build)
			if err != nil {
				t.Fatalf("same-key retry: %v", err)
			}
			if err := retry.Cleanup(); err != nil {
				t.Fatal(err)
			}
			if err := pool.Close(); err != nil {
				t.Fatal(err)
			}
			if builds.Load() != 2 || closes.Load() != 1 || cleanups.Load() > 1 {
				t.Fatal("retry or shutdown reran rejected backend teardown")
			}
		})
	}
}

type rollbackCloseClient struct {
	backendpluginv1.BackendPluginClient
	describeErr, closeErr error
	closes                int
}

func (c *rollbackCloseClient) Describe(context.Context, *backendpluginv1.DescribeRequest, ...grpc.CallOption) (*backendpluginv1.DescribeResponse, error) {
	return nil, c.describeErr
}

func (c *rollbackCloseClient) CloseInstance(ctx context.Context, _ *backendpluginv1.CloseInstanceRequest, _ ...grpc.CallOption) (*backendpluginv1.CloseInstanceResponse, error) {
	c.closes++
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, c.closeErr
}

func TestDiscoveredBackendRollbackClosesTransportAfterCloseRPCError(t *testing.T) {
	conn, err := grpc.NewClient("passthrough:///unused", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	client := &rollbackCloseClient{describeErr: errors.New("describe failed"), closeErr: errors.New("close instance failed")}
	var reaps atomic.Int32
	host := processhost.NewHost(processhost.Config{
		Launcher: &processhost.TestLauncher{OnReap: func() { reaps.Add(1) }},
		Channel:  &processhost.TestChannel{},
	})
	defer func() { _ = host.Close() }()
	export := ValidatedExport{Model: processhost.ProcessModelPerInstance, Artifact: &trust.VerifiedArtifact{DigestHex: "rollback-close"}}
	_, cleanup, err := buildDiscoveredPhysical(t.Context(), host, export, testBackendResourcePhysicalInput(),
		func(context.Context, DialSessionRequest) (ExecuteSession, backendplugin.ResolvedProfile, error) {
			return sessionhost.NewSessionForTesting(client, conn, "rollback", backendplugin.Negotiation{}), backendplugin.ResolvedProfile{}, nil
		}, &atomic.Uint64{}, nil)
	if cleanup != nil || !errors.Is(err, client.describeErr) || !errors.Is(err, client.closeErr) {
		t.Fatalf("rollback did not preserve descriptor and close failures: %v", err)
	}
	if client.closes != 1 || reaps.Load() != 1 {
		t.Fatalf("close RPCs/reaps = %d/%d, want 1/1", client.closes, reaps.Load())
	}
	if state := conn.GetState(); state != connectivity.Shutdown {
		t.Fatalf("transport state = %v, want Shutdown", state)
	}
}

func TestDiscoveredFactoryCancellationLeavesPoolOwnedCleanup(t *testing.T) {
	pool := newBackendResourcePool()
	var reaps atomic.Int32
	host := processhost.NewHost(processhost.Config{
		Launcher: &processhost.TestLauncher{OnReap: func() { reaps.Add(1) }},
		Channel:  &processhost.TestChannel{},
	})
	defer func() { _ = host.Close() }()
	defer func() { _ = pool.Close() }()

	reg := pluginreg.NewRegistry()
	const id = "canceled-discovered"
	dialEntered := make(chan struct{})
	var dials atomic.Int32
	if err := installDiscoveredExportsWithPool(reg, host, []ValidatedExport{{
		Kind:     id,
		Model:    processhost.ProcessModelPerInstance,
		Artifact: &trust.VerifiedArtifact{DigestHex: "cancel-discovered-fixture"},
		Profile:  pluginreg.BackendSecurityProfile{CredentialMode: pluginreg.CredentialNone, AccessScope: pluginreg.BackendAccessLocalOnly},
	}}, DiscoveredInstallOptions{DialSession: func(ctx context.Context, _ DialSessionRequest) (ExecuteSession, backendplugin.ResolvedProfile, error) {
		if dials.Add(1) == 1 {
			close(dialEntered)
			<-ctx.Done()
			panic(backendBuildPanicPayload)
		}
		return panicBuildSession{close: func() {}}, backendplugin.ResolvedProfile{}, nil
	}}, pool); err != nil {
		t.Fatal(err)
	}

	buildCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	results := make(chan error, 1)
	go func() {
		_, err := reg.BuildBackendWithLifecycleContext(buildCtx, id, id, yaml.Node{}, nil, pluginreg.BackendFactoryDeps{})
		results <- err
	}()
	backendResourcePoolWaitSignal(t, dialEntered, "connector configure")
	entry, _, _ := backendResourceSingleEntrySnapshot(t, pool)
	cancel()
	if err := receiveBackendBuildError(t, results); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled construction wait = %v", err)
	}
	select {
	case <-entry.ready:
	case <-time.After(backendPanicTestTimeout):
		t.Fatal("canceled candidate left the builder running in the live pool")
	}
	if reaps.Load() != 1 {
		t.Fatalf("connector was reaped %d times before shutdown, want 1", reaps.Load())
	}
	if current, claims, owned := backendResourcePoolEntryOwnershipSnapshot(t, pool, entry.identity, entry); current || owned || claims != 0 {
		t.Fatalf("canceled entry retained: current=%t claims=%d owned=%t", current, claims, owned)
	}

	retryCtx, retryCancel := context.WithTimeout(t.Context(), backendPanicTestTimeout)
	defer retryCancel()
	res, err := reg.BuildBackendWithLifecycleContext(retryCtx, id, id, yaml.Node{}, nil, pluginreg.BackendFactoryDeps{})
	if err != nil {
		t.Fatalf("same identity retry failed: %v", err)
	}
	if err := res.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if dials.Load() != 2 || reaps.Load() != 2 {
		t.Fatalf("dials/reaps = %d/%d, want 2/2", dials.Load(), reaps.Load())
	}
}

func receiveBackendBuildError(t *testing.T, results <-chan error) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), backendPanicTestTimeout)
	defer cancel()
	select {
	case err := <-results:
		return err
	case <-ctx.Done():
		t.Fatal("timed out waiting for backend acquisition")
		return nil
	}
}
