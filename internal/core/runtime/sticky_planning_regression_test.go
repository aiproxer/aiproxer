package runtime_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/affinity"
	"github.com/aiproxer/aiproxer/internal/core/affinity/memorystore"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/policy"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type recordedBackendOpens struct {
	mu     sync.Mutex
	ids    []string
	counts map[string]int
	models []string
}

func newRecordedBackendOpens(ids ...string) *recordedBackendOpens {
	counts := make(map[string]int, len(ids))
	for _, id := range ids {
		counts[id] = 0
	}
	return &recordedBackendOpens{ids: ids, counts: counts}
}

func (r *recordedBackendOpens) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range r.ids {
		r.counts[id] = 0
	}
	r.models = nil
}

func (r *recordedBackendOpens) snapshot() (map[string]int, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.counts), slices.Clone(r.models)
}

func (r *recordedBackendOpens) backends(failures map[string]error) map[string]execbackend.Backend {
	out := make(map[string]execbackend.Backend, len(r.ids))
	for _, id := range r.ids {
		out[id] = execbackend.Backend{
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(_ context.Context, _ aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				r.mu.Lock()
				r.counts[id]++
				r.models = append(r.models, cand.Primary.Backend+":"+cand.Primary.Model)
				r.mu.Unlock()
				if err := failures[id]; err != nil {
					return nil, err
				}
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventMessageStarted},
					{Kind: aipapi.EventTextDelta, Delta: id},
					{Kind: aipapi.EventResponseFinished},
				}), nil
			},
		}
	}
	return out
}

type countingRng struct {
	mu    sync.Mutex
	calls int
}

func (r *countingRng) Intn(n int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return 0
}

func (r *countingRng) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func (r *countingRng) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = 0
}

func TestExecutorStickyParallelFailureDoesNotRetryFailedLeg(t *testing.T) {
	t.Parallel()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	affStore := memorystore.New()
	opens := newRecordedBackendOpens("a", "b", "c")
	ex := runtime.TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(0)
	ex.AffinityStore = affStore
	ex.Backends = opens.backends(map[string]error{
		"b": aipapi.RecoverablePreOutputError(errors.New("backend b down")),
	})
	clientID := uniqueSessionID(t)
	resume := prepareSessionResume(t, ex, clientID)
	opens.reset()
	key := affinity.Key{Scope: affinity.ScopeSession, ID: resume.authoritativeID}
	if err := affStore.Set(context.Background(), affinity.Binding{Key: key, BackendID: "b", CandidateKey: "b:m2"}); err != nil {
		t.Fatal(err)
	}
	call := affinityTestCall("{session_sticky}a:m1!b:m2|c:m3", clientID)
	call.Session.AuthoritativeSessionID = key.ID
	call.Session.ResumeToken = resume.token
	stream, err := ex.Execute(context.Background(), call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatal(err)
	}
	counts, _ := opens.snapshot()
	if counts["a"] != 1 || counts["b"] != 1 || counts["c"] != 0 {
		t.Fatalf("opens = %+v, want a=1 b=1 c=0 without retrying failed sticky leg", counts)
	}
}

func TestExecutorIneligibleBoundStickyCandidatePreservesFirstRequestSteering(t *testing.T) {
	t.Parallel()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	affStore := memorystore.New()
	opens := newRecordedBackendOpens("a")
	ex := runtime.TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.AffinityStore = affStore
	ex.Rand = &sequenceRng{vals: []int{50}}
	ex.CandidateHealth = policy.StaticUnhealthy{"a:m2": {}}
	ex.Backends = opens.backends(nil)
	clientID := uniqueSessionID(t)
	resume := prepareSessionResume(t, ex, clientID)
	opens.reset()
	key := affinity.Key{Scope: affinity.ScopeSession, ID: resume.authoritativeID}
	if err := affStore.Set(context.Background(), affinity.Binding{Key: key, BackendID: "a", CandidateKey: "a:m2"}); err != nil {
		t.Fatal(err)
	}
	call := affinityTestCall("{session_sticky}[first]a:m1^[weight=1]a:m2^[weight=100]a:m3", clientID)
	call.Session.AuthoritativeSessionID = key.ID
	call.Session.ResumeToken = resume.token
	stream, err := ex.Execute(context.Background(), call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatal(err)
	}
	_, models := opens.snapshot()
	if !slices.Equal(models, []string{"a:m1"}) {
		t.Fatalf("opened candidates = %v, want [a:m1] from first-request steering", models)
	}
}

func TestExecutorStickyWeightedHitDoesNotConsumeWeightedRNG(t *testing.T) {
	t.Parallel()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	affStore := memorystore.New()
	opens := newRecordedBackendOpens("a")
	rng := &countingRng{}
	ex := runtime.TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.AffinityStore = affStore
	ex.Rand = rng
	ex.Backends = opens.backends(nil)
	clientID := uniqueSessionID(t)
	resume := prepareSessionResume(t, ex, clientID)
	opens.reset()
	rng.reset()
	key := affinity.Key{Scope: affinity.ScopeSession, ID: resume.authoritativeID}
	if err := affStore.Set(context.Background(), affinity.Binding{Key: key, BackendID: "a", CandidateKey: "a:m2"}); err != nil {
		t.Fatal(err)
	}
	call := affinityTestCall("{session_sticky}[weight=100]a:m1^[weight=1]a:m2", clientID)
	call.Session.AuthoritativeSessionID = key.ID
	call.Session.ResumeToken = resume.token
	stream, err := ex.Execute(context.Background(), call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatal(err)
	}
	if got := rng.count(); got != 0 {
		t.Fatalf("sticky hit consumed weighted RNG %d time(s), want 0", got)
	}
	_, models := opens.snapshot()
	if !slices.Equal(models, []string{"a:m2"}) {
		t.Fatalf("opened candidates = %v, want [a:m2]", models)
	}
}
