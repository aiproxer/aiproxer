package runtime_test

import (
	"context"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestExecutorThinkerSelectorWithInterleavedDisabledRacesEmbeddedParallelLegs(t *testing.T) {
	t.Parallel()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu     sync.Mutex
		opens  = map[string]int{}
		bothCh = make(chan struct{})
		once   sync.Once
	)
	open := func(id string) func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
		return func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			mu.Lock()
			opens[id]++
			if opens["b"]+opens["c"] == 2 {
				once.Do(func() { close(bothCh) })
			}
			mu.Unlock()
			if id != "a" {
				select {
				case <-bothCh:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return aipapi.NewFixedEventStream([]aipapi.Event{
				{Kind: aipapi.EventResponseStarted},
				{Kind: aipapi.EventMessageStarted},
				{Kind: aipapi.EventTextDelta, Delta: id},
				{Kind: aipapi.EventResponseFinished},
			}), nil
		}
	}
	backends := make(map[string]execbackend.Backend, 3)
	for _, id := range []string{"a", "b", "c"} {
		backends[id] = execbackend.Backend{
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: open(id),
		}
	}
	ex := runtime.TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = &sequenceRng{vals: []int{1}}
	ex.Backends = backends
	call := affinityTestCall("[thinker]a:m1^b:m2!c:m3", uniqueSessionID(t))
	stream, err := ex.Execute(context.Background(), call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := map[string]int{"a": opens["a"], "b": opens["b"], "c": opens["c"]}
	mu.Unlock()
	if got["a"] != 0 || got["b"] != 1 || got["c"] != 1 {
		t.Fatalf("opens = %+v, want embedded parallel legs b and c raced without opening thinker a", got)
	}
}
