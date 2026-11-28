package runtimebundle

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/largebody"
	"github.com/aiproxer/aiproxer/internal/core/modelregistry"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
)

type rollbackPanicInventory struct {
	model         string
	reject        bool
	staged        chan struct{}
	release       <-chan struct{}
	accepted      []modelinventory.Model
	restoring     chan struct{}
	finishRestore <-chan struct{}
	accepts       int
}

func (p *rollbackPanicInventory) LoadModels(context.Context) (modelinventory.Snapshot, error) {
	return modelinventory.Snapshot{Models: []modelinventory.Model{{CanonicalID: "provider/" + p.model, NativeID: p.model}}}, nil
}

func (p *rollbackPanicInventory) AcceptInventory(rows []modelinventory.Model) {
	p.accepts++
	p.accepted = slices.Clone(rows)
	if p.staged != nil {
		for _, row := range rows {
			if row.NativeID == "rejected" {
				close(p.staged)
				<-p.release
				panic("test acceptance failed after staging")
			}
		}
	}
	if p.restoring != nil {
		close(p.restoring)
		<-p.finishRestore
	}
	if p.reject {
		panic("test inventory callback")
	}
}

func TestInventoryRefreshPublishesAfterActiveOpenDrains(t *testing.T) {
	for _, cancelRefresh := range []bool{false, true} {
		name := "publish"
		if cancelRefresh {
			name = "cancel"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				provider := &rollbackPanicInventory{model: "initial"}
				rt := modelregistry.NewRuntime(modelregistry.RuntimeConfig{Inventories: []modelregistry.BackendInventory{
					{BackendID: "backend", Kind: "test", BackendPrefixes: []string{"backend"}, Provider: provider},
				}})
				if err := rt.Start(ctx); err != nil {
					t.Fatal(err)
				}
				release, err := rt.AcquireBackendAdmission(ctx, "backend", "initial")
				if err != nil {
					t.Fatal("initial admission refused")
				}
				drain := sync.OnceFunc(release)
				defer drain()
				active := rt.ActiveRegistry()
				provider.model = "next"
				refreshCtx, stopRefresh := context.WithCancel(ctx)
				done := make(chan struct{})
				go func() {
					defer close(done)
					rt.RunRefresh(refreshCtx)
				}()
				defer func() { stopRefresh(); drain(); <-done }()

				synctest.Wait()
				select {
				case <-done:
					t.Fatal("refresh was discarded instead of waiting for the admitted open")
				default:
				}
				reached := errors.New("adapter reached")
				be := execbackend.Backend{
					Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
						return nil, reached
					},
					OpenWire: func(context.Context, largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
						return nil, reached
					},
				}
				backends := map[string]execbackend.Backend{"backend": be}
				rt.GuardBackendOpens(backends)
				candidate := routing.AttemptCandidate{Primary: routing.Primary{Backend: "backend", Model: "initial"}}
				opens := make(chan error, 2)
				go func() {
					_, err := backends["backend"].Open(ctx, aipapi.Call{}, candidate)
					opens <- err
				}()
				go func() {
					_, err := backends["backend"].OpenWire(ctx, largebody.WireOpenRequest{Candidate: candidate})
					opens <- err
				}()
				synctest.Wait()
				select {
				case err := <-opens:
					t.Fatalf("committed open did not wait for refresh: %v", err)
				default:
				}
				if _, err := rt.AcquireBackendAdmission(ctx, "backend", "next"); !errors.Is(err, modelregistry.ErrBackendInventorySuspended) {
					t.Fatalf("uncommitted model admission: %v", err)
				}
				if rt.ActiveRegistry() != active {
					t.Fatal("refresh published before the admitted open completed")
				}
				if cancelRefresh {
					stopRefresh() // Cancellation must settle even before the open drains.
				} else {
					drain()
				}
				select {
				case <-done:
				case <-ctx.Done():
					t.Fatal("queued refresh did not settle")
				}
				if _, found := rt.Lookup("provider/next"); found == cancelRefresh {
					t.Fatalf("new model published=%t, canceled=%t", found, cancelRefresh)
				}
				for range 2 {
					if err := <-opens; !errors.Is(err, reached) {
						t.Fatalf("committed open failed after refresh settled: %v", err)
					}
				}
			})
		})
	}
}

func TestInventoryQuarantineBlocksNewCanonicalAndWireOpens(t *testing.T) {
	t.Run("failing-first", func(t *testing.T) { testInventoryAdmissionOrder(t, false, false) })
	t.Run("healthy-first", func(t *testing.T) { testInventoryAdmissionOrder(t, true, false) })
	t.Run("healthy-first-canceled", func(t *testing.T) { testInventoryAdmissionOrder(t, true, true) })
}

func testInventoryAdmissionOrder(t *testing.T, healthyFirst, cancelRefresh bool) {
	errInventoryQuarantined := modelregistry.ErrBackendInventorySuspended
	ctx := t.Context()
	provider := &rollbackPanicInventory{model: "initial"}
	sibling := &rollbackPanicInventory{model: "healthy"}
	inventories := []modelregistry.BackendInventory{
		{BackendID: "affected", Kind: "test", BackendPrefixes: []string{"affected"}, Provider: provider},
		{BackendID: "healthy", Kind: "test", BackendPrefixes: []string{"healthy"}, Provider: sibling},
	}
	if healthyFirst {
		inventories[0], inventories[1] = inventories[1], inventories[0]
	}
	rt := modelregistry.NewRuntime(modelregistry.RuntimeConfig{Inventories: inventories})
	if err := rt.Start(ctx); err != nil {
		t.Fatal(err)
	}
	reached := errors.New("reached adapter")
	backend := execbackend.Backend{
		Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			return nil, reached
		},
		OpenWire: func(context.Context, largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
			return nil, reached
		},
	}
	backends := map[string]execbackend.Backend{"affected": backend, "healthy": backend}
	rt.GuardBackendOpens(backends)
	check := func(id string, want error) {
		t.Helper()
		backendID, model, _ := strings.Cut(id, ":")
		be := backends[backendID]
		if model == "" {
			model = "rejected"
			if id == "healthy" {
				model = "healthy"
			}
		}
		candidate := routing.AttemptCandidate{Primary: routing.Primary{Backend: backendID, Model: model}}
		_, canonicalErr := be.Open(ctx, aipapi.Call{}, candidate)
		_, wireErr := execbackend.EffectiveWireOpen(ctx, be, largebody.WireOpenRequest{Candidate: candidate})
		if !errors.Is(canonicalErr, want) || !errors.Is(wireErr, want) {
			t.Fatalf("%s canonical=%v wire=%v, want %v", id, canonicalErr, wireErr, want)
		}
	}
	staged, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	provider.model = "rejected"
	sibling.model = "healthy-next"
	active := rt.ActiveRegistry()
	restoring, finishRestore := make(chan struct{}), make(chan struct{})
	provider.staged, provider.release = staged, release
	provider.restoring, provider.finishRestore = restoring, finishRestore
	releaseSibling := func() {}
	if !healthyFirst {
		release, err := rt.AcquireBackendAdmission(ctx, "healthy", "healthy")
		if err != nil {
			t.Fatal("healthy sibling admission was refused")
		}
		releaseSibling = sync.OnceFunc(release)
		defer releaseSibling()
	}
	refreshCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		defer close(done)
		rt.RunRefresh(refreshCtx)
	}()
	unblock := sync.OnceFunc(func() { close(release) })
	unblockRestore := sync.OnceFunc(func() { close(finishRestore) })
	t.Cleanup(func() { unblock(); unblockRestore(); <-done })
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	select {
	case <-staged:
	case <-done:
		t.Fatal("refresh returned before staging")
	case <-deadline.C:
		t.Fatal("refresh did not reach acceptance")
	}
	if !slices.ContainsFunc(provider.accepted, func(row modelinventory.Model) bool { return row.NativeID == "rejected" }) {
		t.Fatal("provider must have installed rejected model before testing admission")
	}
	check("affected", errInventoryQuarantined)
	check("healthy", reached)
	if healthyFirst {
		check("healthy:healthy-next", errInventoryQuarantined)
	}
	if cancelRefresh {
		hold, err := rt.AcquireBackendAdmission(ctx, "healthy", "healthy")
		if err != nil {
			t.Fatal("could not admit healthy open before cancellation")
		}
		releaseSibling = sync.OnceFunc(hold)
		defer releaseSibling()
		cancel()
	}
	unblock()
	select {
	case <-restoring:
	case <-done:
		t.Fatal("refresh returned before restoring")
	case <-deadline.C:
		t.Fatal("refresh did not reach rollback")
	}
	check("affected", errInventoryQuarantined)
	check("healthy", reached)
	unblockRestore()
	<-done
	if cancelRefresh {
		check("healthy:healthy-next", errInventoryQuarantined)
		if rt.BackendQuarantined("healthy") || rt.ActiveRegistry() != active {
			t.Fatal("canceled restoration quarantined healthy backend or replaced publication")
		}
		check("healthy", reached)
		releaseSibling()
		provider.staged, provider.restoring = nil, nil
		provider.model, sibling.model = "initial", "healthy"
		rt.RunRefresh(ctx)
		if rt.BackendQuarantined("healthy") || len(sibling.accepted) != 1 || sibling.accepted[0].NativeID != "healthy" {
			t.Fatalf("same-content refresh did not restore healthy allowlist: %+v", sibling.accepted)
		}
		check("healthy:healthy-next", reached) // Normal raw-model passthrough after restore.
		return
	}
	wantCalls := 1
	if healthyFirst {
		wantCalls = 3 // initial, staged, restored
	}
	if sibling.accepts != wantCalls || len(sibling.accepted) != 1 || sibling.accepted[0].NativeID != "healthy" {
		t.Fatalf("sibling callbacks=%d, want %d; accepted rows=%+v", sibling.accepts, wantCalls, sibling.accepted)
	}
	if rt.ActiveRegistry() != active {
		t.Fatal("rejected inventory was published")
	}
	check("affected", reached)
	check("healthy", reached)

	provider.staged, provider.restoring = nil, nil
	provider.model, provider.reject = "rejected", true
	rt.RunRefresh(ctx)
	check("affected", errInventoryQuarantined)
	check("healthy", reached)

	releaseSibling()
	provider.model, provider.reject = "initial", false
	rt.RunRefresh(ctx)
	check("affected", reached)
}
