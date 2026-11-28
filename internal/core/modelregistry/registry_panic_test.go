package modelregistry_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/modelregistry"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
)

const inventoryPanicPayload = "private inventory panic payload"

type inventoryProviderFunc func(context.Context) (modelinventory.Snapshot, error)

func (f inventoryProviderFunc) LoadModels(ctx context.Context) (modelinventory.Snapshot, error) {
	return f(ctx)
}

func TestInventoryProviderPanicOmitsOnlyItsBackend(t *testing.T) {
	var captured context.Context
	var logs bytes.Buffer
	built, err := modelregistry.Build(t.Context(), []modelregistry.BackendInventory{
		{BackendID: "bad", Kind: "bad", BackendPrefixes: []string{"bad"}, FetchTimeout: time.Hour, Provider: inventoryProviderFunc(func(ctx context.Context) (modelinventory.Snapshot, error) {
			captured = ctx
			panic(inventoryPanicPayload)
		})},
		{BackendID: "good", Kind: "good", BackendPrefixes: []string{"good"}, Provider: modelinventory.StaticProvider{Models: []modelinventory.Model{
			{CanonicalID: "provider/model", NativeID: "model"},
		}}},
	}, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if got := captured.Err(); got != context.Canceled {
		t.Fatalf("load context error = %v, want canceled", got)
	}
	if rows := built.Registry.All(); len(rows) != 1 || rows[0].BackendID != "good" {
		t.Fatalf("registry rows = %+v, want only good backend", rows)
	}
	if len(built.Discoveries) != 2 || built.Discoveries[0].ErrorCode != modelinventory.ErrorCodeUnavailable ||
		built.Discoveries[1].ErrorCode != modelinventory.ErrorCodeNone {
		t.Fatalf("discoveries = %+v", built.Discoveries)
	}
	if got := logs.String(); !strings.Contains(got, "isolated panic") || strings.Contains(got, inventoryPanicPayload) {
		t.Fatalf("panic diagnostic is missing or unsafe: %q", got)
	}
}

type rejectInventoryOnce struct {
	acceptingInventoryProvider
	reject      bool
	failRestore bool
}

func (p *rejectInventoryOnce) AcceptInventory(models []modelinventory.Model) {
	if p.failRestore && len(models) == 1 && models[0].NativeID == "initial" {
		panic(inventoryPanicPayload)
	}
	p.acceptingInventoryProvider.AcceptInventory(models)
	for _, m := range models {
		if p.reject && m.NativeID == "rejected" {
			panic(inventoryPanicPayload)
		}
	}
}

func TestInventoryRejectedRefreshDoesNotGrowAcceptedUnion(t *testing.T) {
	p := &rejectInventoryOnce{}
	sibling := &acceptingInventoryProvider{}
	model := func(id string) modelinventory.Model {
		return modelinventory.Model{CanonicalID: "provider/" + id, NativeID: id}
	}
	initial, rejected, later := model("initial"), model("rejected"), model("later")
	p.SetModels([]modelinventory.Model{initial})
	sibling.SetModels([]modelinventory.Model{initial})
	rt := modelregistry.NewRuntime(modelregistry.RuntimeConfig{Inventories: []modelregistry.BackendInventory{
		{BackendID: "sibling", Kind: "kind", BackendPrefixes: []string{"sibling"}, Provider: sibling},
		{BackendID: "backend", Kind: "kind", BackendPrefixes: []string{"backend"}, Provider: p},
	}})
	if err := rt.Start(t.Context()); err != nil {
		t.Fatal(err)
	}

	p.reject = true
	p.SetModels([]modelinventory.Model{rejected})
	sibling.SetModels([]modelinventory.Model{rejected})
	active := rt.ActiveRegistry()
	rt.RunRefresh(t.Context())
	if rt.ActiveRegistry() != active {
		t.Fatal("failed acceptance replaced the published registry")
	}

	for name, rows := range map[string][]modelinventory.Model{"panicking": p.Accepted(), "sibling": sibling.Accepted()} {
		if len(rows) != 1 || rows[0].NativeID != initial.NativeID {
			t.Fatalf("%s provider retained rejected rows: %+v", name, rows)
		}
	}

	p.reject = false
	sibling.SetModels([]modelinventory.Model{later})
	p.SetModels([]modelinventory.Model{later})
	rt.RunRefresh(t.Context())
	rows := p.Accepted()
	if len(rows) != 2 || rows[0].NativeID != initial.NativeID || rows[1].NativeID != later.NativeID {
		t.Fatalf("provider received %+v, want only previously published and new rows", rows)
	}
}

func TestInventoryFailedRestoreQuarantinesOnlyAffectedBackend(t *testing.T) {
	p := &rejectInventoryOnce{}
	sibling := &acceptingInventoryProvider{}
	row := func(id string) modelinventory.Model {
		return modelinventory.Model{CanonicalID: "provider/" + id, NativeID: id}
	}
	p.SetModels([]modelinventory.Model{row("initial")})
	sibling.SetModels([]modelinventory.Model{row("sibling")})
	rt := modelregistry.NewRuntime(modelregistry.RuntimeConfig{Inventories: []modelregistry.BackendInventory{
		{BackendID: "sibling", Kind: "kind", BackendPrefixes: []string{"sibling"}, Provider: sibling},
		{BackendID: "backend", Kind: "kind", BackendPrefixes: []string{"backend"}, Provider: p},
	}})
	if err := rt.Start(t.Context()); err != nil {
		t.Fatal(err)
	}

	active := rt.ActiveRegistry()
	p.reject, p.failRestore = true, true
	p.SetModels([]modelinventory.Model{row("rejected")})
	rt.RunRefresh(t.Context())
	if rt.ActiveRegistry() != active || !rt.BackendQuarantined("backend") || rt.BackendQuarantined("sibling") {
		t.Fatal("failed restore must quarantine only the affected backend and retain publication")
	}
	if rows := p.Accepted(); len(rows) != 2 || rows[1].NativeID != "rejected" {
		t.Fatalf("test did not leave the provider in an indeterminate state: %+v", rows)
	}

	p.reject, p.failRestore = false, false
	p.SetModels([]modelinventory.Model{row("initial")})
	rt.RunRefresh(t.Context())
	if rows := p.Accepted(); rt.BackendQuarantined("backend") || len(rows) != 1 || rows[0].NativeID != "initial" {
		t.Fatalf("same-content refresh must repair quarantine, got %+v", rows)
	}
}

type panickingInventoryHandler struct{ slog.Handler }

func (panickingInventoryHandler) Handle(context.Context, slog.Record) error {
	panic(inventoryPanicPayload)
}

func TestInventoryWorkerPanicRejectsCandidate(t *testing.T) {
	unavailable := inventoryProviderFunc(func(context.Context) (modelinventory.Snapshot, error) {
		return modelinventory.Snapshot{}, errors.New("unavailable")
	})
	log := slog.New(panickingInventoryHandler{slog.NewTextHandler(&bytes.Buffer{}, nil)})
	inventories := []modelregistry.BackendInventory{
		{BackendID: "a", Kind: "a", BackendPrefixes: []string{"a"}, Provider: unavailable},
		{BackendID: "b", Kind: "b", BackendPrefixes: []string{"b"}, Provider: unavailable},
	}
	built, err := modelregistry.Build(t.Context(), inventories, log)
	var panicErr *safety.PanicError
	if !errors.As(err, &panicErr) || built.Registry != nil {
		t.Fatalf("result = %+v, error = %v, want candidate rejection with PanicError", built, err)
	}

	cache := &fakeModelRegistryCache{load: modelregistry.Snapshot{
		Generation:  "cached",
		RefreshedAt: time.Now(),
		Models:      []modelregistry.BackendModel{{BackendID: "a", Kind: "a", CanonicalID: "provider/model", NativeID: "model"}},
	}}
	rt := modelregistry.NewRuntime(modelregistry.RuntimeConfig{Inventories: inventories, Cache: cache, Log: log})
	if err := rt.Start(t.Context()); !errors.As(err, &panicErr) {
		t.Fatalf("start with valid cache = %v, want candidate rejection with PanicError", err)
	}
	if got := rt.Diagnostics().Generation; got != "cached" {
		t.Fatalf("test did not exercise a valid cache: generation=%q", got)
	}
}
