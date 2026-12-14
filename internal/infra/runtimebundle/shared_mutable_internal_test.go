package runtimebundle

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/affinity"
)

func TestAffinityRegistry_BoundEvictsOldestBindings(t *testing.T) {
	t.Parallel()
	reg := newAffinityRegistry()
	reg.maxBindings = 3
	active := map[string]BackendStateIdentity{
		"be1": {InstanceID: "i1", FactoryKind: "f1", ConfigDigest: "d1"},
	}
	view := newAffinityView(reg, active)
	ctx := context.Background()
	base := time.Now()
	for i := range 5 {
		key := affinity.Key{Scope: affinity.ScopeSession, ID: fmt.Sprintf("s%d", i)}
		err := view.Set(ctx, affinity.Binding{
			Key: key, BackendID: "be1", CandidateKey: "be1:m",
			UpdatedAt: base.Add(time.Duration(i) * time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := reg.store.Len(); got != 3 {
		t.Fatalf("store bindings = %d, want bound 3", got)
	}
	if got := len(reg.bindingIdentity); got != 3 {
		t.Fatalf("twin identity entries = %d, want bound 3", got)
	}
	oldest := affinity.Key{Scope: affinity.ScopeSession, ID: "s0"}
	if _, ok, err := view.Get(ctx, oldest); err != nil || ok {
		t.Fatalf("oldest binding ok=%v err=%v, want evicted miss", ok, err)
	}
	newest := affinity.Key{Scope: affinity.ScopeSession, ID: "s4"}
	if _, ok, err := view.Get(ctx, newest); err != nil || !ok {
		t.Fatalf("newest binding ok=%v err=%v, want hit", ok, err)
	}
}
