package snapshotgen_test

// Publication and retirement are the shared-state owner behind hot reload: a
// request that already bound an executable generation must keep admitting on
// that generation while a new one is published, and the older generation must
// stay resolvable until its live bindings and pending terminal work drain.
// These tests pin those invariants without sleeps: readers run behind one
// start gate while the publish happens, and the reload-safety question (may a
// provider be removed yet?) is answered from the retained generations.

import (
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/snapshotgen"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/runtimegen"
)

func compileConcurrencyGeneration(t *testing.T, version string, maxActive int) *snapshotgen.ExecutableGeneration {
	t.Helper()
	providerID := "conc-" + version
	gen, err := snapshotgen.CompileExecutable(runtimegen.GenerationContribution{
		SourceID:                "static",
		Version:                 version,
		State:                   economics.SnapshotReady,
		ConcurrencyRegistration: concReg(providerID, stubConcurrencyProvider{id: providerID}),
		MaxActiveRequests:       maxActive,
	})
	if err != nil {
		t.Fatalf("compile %s: %v", version, err)
	}
	return gen
}

// TestPublisher_ConcurrentPublishKeepsPinnedGenerationUsable proves that a
// publication racing an in-flight request neither loses the pinned generation
// nor mutates it: the request keeps reading its own admission budget while the
// active pointer moves to the new generation, and the generation stays
// resolvable for retirement drain until the binding is released.
func TestPublisher_ConcurrentPublishKeepsPinnedGenerationUsable(t *testing.T) {
	t.Parallel()
	p := snapshotgen.NewPublisher()
	pinned, err := p.PublishExecutable(compileConcurrencyGeneration(t, "g1", 5))
	if err != nil {
		t.Fatalf("publish g1: %v", err)
	}
	pinned.Retain()
	next := compileConcurrencyGeneration(t, "g2", 2)

	start := make(chan struct{})
	var wg sync.WaitGroup
	failures := make(chan string, 8)
	for range 4 {
		wg.Go(func() {
			<-start
			for range 200 {
				if p.CurrentExecutable() == nil {
					failures <- "active executable observed nil during publication"
					return
				}
				held := p.LookupExecutable(pinned.ID)
				if held == nil {
					failures <- "pinned generation lost from the retained registry"
					return
				}
				if held.Version != "g1" || held.EnforcementMaxActive() != 5 {
					failures <- "pinned generation mutated by a later publication"
					return
				}
				if held.LiveRefs() != 1 {
					failures <- "pinned generation live-ref count drifted during publication"
					return
				}
			}
		})
	}
	wg.Go(func() {
		<-start
		if _, err := p.PublishExecutable(next); err != nil {
			failures <- "publish g2: " + err.Error()
		}
	})

	close(start)
	wg.Wait()
	close(failures)
	for msg := range failures {
		t.Fatal(msg)
	}

	if got := p.CurrentExecutable(); got == nil || got.ID != next.ID || got.Version != "g2" {
		t.Fatalf("active executable after publish = %+v, want g2 (id %d)", got, next.ID)
	}
	held := p.LookupExecutable(pinned.ID)
	if held == nil || held.ID != pinned.ID {
		t.Fatal("retired generation must stay resolvable while its binding is live")
	}
	if pinned.CanRemoveProvider("conc-g1") {
		t.Fatal("a provider bound by a live request must not be removable")
	}

	pinned.Release()
	if got := pinned.LiveRefs(); got != 0 {
		t.Fatalf("live refs after release = %d, want 0", got)
	}
	if !pinned.CanRemoveProvider("conc-g1") {
		t.Fatal("a drained generation must stop blocking provider removal")
	}
}

// TestPublisher_PendingWorkBlocksProviderRemovalUntilClearedOnce proves the
// reload-safety accounting for pending terminal work on a generation that is
// no longer active: idempotent WorkID ownership keeps the provider pinned, and
// concurrent duplicate clears release it exactly once instead of leaking the
// pin or admitting a removal that stranded durable work.
func TestPublisher_PendingWorkBlocksProviderRemovalUntilClearedOnce(t *testing.T) {
	t.Parallel()
	p := snapshotgen.NewPublisher()
	older, err := p.PublishExecutable(compileConcurrencyGeneration(t, "g1", 5))
	if err != nil {
		t.Fatalf("publish g1: %v", err)
	}
	if !p.AddPendingWork(older.ID, "work-1", "conc-g1") {
		t.Fatal("first pending-work registration must be accepted")
	}
	if p.AddPendingWork(older.ID, "work-1", "conc-g1") {
		t.Fatal("duplicate pending-work registration must be idempotent")
	}
	if _, err := p.PublishExecutable(compileConcurrencyGeneration(t, "g2", 2)); err != nil {
		t.Fatalf("publish g2: %v", err)
	}
	if p.LookupExecutable(older.ID) == nil {
		t.Fatal("generation with pending work must resolve after a newer publication")
	}
	if p.CanRemoveProvider("conc-g1") {
		t.Fatal("pending terminal work must block provider removal")
	}
	if got := p.UnresolvedProviderIDs(); len(got) != 1 || got[0] != "conc-g1" {
		t.Fatalf("unresolved providers = %v, want [conc-g1]", got)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			<-start
			p.ClearPendingWork(older.ID, "work-1")
		})
	}
	close(start)
	wg.Wait()

	if got := older.PendingWorkCount(); got != 0 {
		t.Fatalf("pending work count after clear = %d, want 0", got)
	}
	if got := p.UnresolvedProviderIDs(); len(got) != 0 {
		t.Fatalf("unresolved providers after clear = %v, want none", got)
	}
	if !p.CanRemoveProvider("conc-g1") {
		t.Fatal("cleared pending work must stop blocking provider removal")
	}
}
