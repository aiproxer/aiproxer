package snapshotgen_test

// Publication retention is bounded by the work that can still resolve a
// generation: the active generation, request bindings that hold a live
// reference, and terminal work that still owns a pending WorkID. Everything
// else must leave the lookup registry on the next publication, or an embedder
// that refreshes policy snapshots retains one generation object per refresh for
// the process lifetime.

import (
	"fmt"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/snapshotgen"
)

// TestPublisher_PrunesGenerationsWithoutLiveOrPendingClaims proves the
// unbounded-retention defect is fixed: after repeated publications with no
// live bindings or pending terminal work, only the active generation resolves.
func TestPublisher_PrunesGenerationsWithoutLiveOrPendingClaims(t *testing.T) {
	t.Parallel()
	p := snapshotgen.NewPublisher()
	const publications = 8
	published := make([]*snapshotgen.ExecutableGeneration, 0, publications)
	for i := range publications {
		gen, err := p.PublishExecutable(compileConcurrencyGeneration(t, fmt.Sprintf("g%d", i+1), i+1))
		if err != nil {
			t.Fatalf("publish %d: %v", i+1, err)
		}
		published = append(published, gen)
	}

	active := published[len(published)-1]
	if got := p.CurrentExecutable(); got != active {
		t.Fatalf("active executable = %+v, want generation %d", got, active.ID)
	}
	for _, retired := range published[:len(published)-1] {
		if got := p.LookupExecutable(retired.ID); got != nil {
			t.Fatalf("retired generation %d (%s) still resolves after %d publications; want pruned",
				retired.ID, retired.Version, publications)
		}
	}
	if got := p.LookupExecutable(active.ID); got != active {
		t.Fatalf("active generation %d does not resolve: got %+v", active.ID, got)
	}
}

// TestPublisher_RetainsPinnedGenerationUntilDrained proves a live request
// binding keeps its generation resolvable across publications, and that the
// provider removal check stays truthful while it is pinned and after it drains.
func TestPublisher_RetainsPinnedGenerationUntilDrained(t *testing.T) {
	t.Parallel()
	p := snapshotgen.NewPublisher()
	pinned, err := p.PublishExecutable(compileConcurrencyGeneration(t, "g1", 5))
	if err != nil {
		t.Fatalf("publish g1: %v", err)
	}
	pinned.Retain()

	if _, err := p.PublishExecutable(compileConcurrencyGeneration(t, "g2", 2)); err != nil {
		t.Fatalf("publish g2: %v", err)
	}
	if _, err := p.PublishExecutable(compileConcurrencyGeneration(t, "g3", 3)); err != nil {
		t.Fatalf("publish g3: %v", err)
	}
	if got := p.LookupExecutable(pinned.ID); got != pinned {
		t.Fatalf("pinned generation %d lost from the lookup registry: got %+v", pinned.ID, got)
	}
	if p.CanRemoveProvider("conc-g1") {
		t.Fatal("a provider bound by a live request must not be removable")
	}

	pinned.Release()
	if _, err := p.PublishExecutable(compileConcurrencyGeneration(t, "g4", 4)); err != nil {
		t.Fatalf("publish g4: %v", err)
	}
	if got := p.LookupExecutable(pinned.ID); got != nil {
		t.Fatalf("drained generation %d still resolves after a publication: got %+v", pinned.ID, got)
	}
	if !p.CanRemoveProvider("conc-g1") {
		t.Fatal("a drained generation must stop blocking provider removal")
	}
}

// TestPublisher_RetainsPendingGenerationUntilDrained proves pending WorkID
// ownership keeps a non-active generation resolvable and keeps provider-removal
// accounting truthful until the work drains.
func TestPublisher_RetainsPendingGenerationUntilDrained(t *testing.T) {
	t.Parallel()
	p := snapshotgen.NewPublisher()
	older, err := p.PublishExecutable(compileConcurrencyGeneration(t, "g1", 5))
	if err != nil {
		t.Fatalf("publish g1: %v", err)
	}
	older.Retain()
	if _, err := p.PublishExecutable(compileConcurrencyGeneration(t, "g2", 2)); err != nil {
		t.Fatalf("publish g2: %v", err)
	}
	if !p.AddPendingWork(older.ID, "work-1", "conc-g1") {
		t.Fatal("pending-work registration on the bound generation must be accepted")
	}
	older.Release()

	if _, err := p.PublishExecutable(compileConcurrencyGeneration(t, "g3", 3)); err != nil {
		t.Fatalf("publish g3: %v", err)
	}
	if got := p.LookupExecutable(older.ID); got != older {
		t.Fatalf("generation %d with pending work lost from the lookup registry: got %+v", older.ID, got)
	}
	if p.CanRemoveProvider("conc-g1") {
		t.Fatal("pending terminal work must block provider removal across publications")
	}
	if got := p.UnresolvedProviderIDs(); len(got) != 1 || got[0] != "conc-g1" {
		t.Fatalf("unresolved providers = %v, want [conc-g1]", got)
	}

	p.ClearPendingWork(older.ID, "work-1")
	if _, err := p.PublishExecutable(compileConcurrencyGeneration(t, "g4", 4)); err != nil {
		t.Fatalf("publish g4: %v", err)
	}
	if got := p.LookupExecutable(older.ID); got != nil {
		t.Fatalf("drained generation %d still resolves after a publication: got %+v", older.ID, got)
	}
	if !p.CanRemoveProvider("conc-g1") {
		t.Fatal("cleared pending work must stop blocking provider removal")
	}
	if got := p.UnresolvedProviderIDs(); len(got) != 0 {
		t.Fatalf("unresolved providers after clear = %v, want none", got)
	}
}

// TestPublisher_AcquiredGenerationStaysResolvableAcrossPublish proves the
// binding handshake: a generation acquired for a new request stays resolvable
// until its live reference is released, even while publications prune retired
// generations.
func TestPublisher_AcquiredGenerationStaysResolvableAcrossPublish(t *testing.T) {
	t.Parallel()
	p := snapshotgen.NewPublisher()
	if _, err := p.PublishExecutable(compileConcurrencyGeneration(t, "g0", 1)); err != nil {
		t.Fatalf("publish g0: %v", err)
	}
	const publications = 50
	candidates := make([]*snapshotgen.ExecutableGeneration, 0, publications)
	for i := 1; i <= publications; i++ {
		candidates = append(candidates, compileConcurrencyGeneration(t, fmt.Sprintf("g%d", i), i+1))
	}

	start := make(chan struct{})
	failures := make(chan string, 8)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			<-start
			for range 200 {
				gen := p.AcquireCurrentExecutable()
				if gen == nil {
					failures <- "active executable observed nil"
					return
				}
				if p.LookupExecutable(gen.ID) == nil {
					failures <- fmt.Sprintf("acquired generation %d lost before release", gen.ID)
					gen.Release()
					return
				}
				gen.Release()
			}
		})
	}
	wg.Go(func() {
		<-start
		for _, gen := range candidates {
			if _, err := p.PublishExecutable(gen); err != nil {
				failures <- "publish: " + err.Error()
				return
			}
		}
	})

	close(start)
	wg.Wait()
	close(failures)
	for msg := range failures {
		t.Fatal(msg)
	}
}
