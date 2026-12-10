package observers

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"testing/synctest"
	"time"
)

func TestOptionalUsageQueue_ObserverAndSharedDrain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := task2Setup(t, false)
		adapter := &UsageObserverAdapter{normalizer: f.normalizer, queue: f.q}
		type requestKey struct{}
		request, cancelRequest := context.WithCancel(context.WithValue(t.Context(), requestKey{}, true))
		defer cancelRequest()
		for i := range 2 {
			result := make(chan error, 1)
			go func() { result <- adapter.OnUsage(request, task2Event(i)) }()
			synctest.Wait()
			select {
			case err := <-result:
				if err != nil {
					t.Fatal("async observer returned an error")
				}
			default:
				t.Fatal("async observer waited for the appender")
			}
		}
		cancelRequest()
		synctest.Wait()
		if f.callCount() != 1 || f.callAt(t, 0).ctx.Err() != nil || f.callAt(t, 0).ctx.Value(requestKey{}) != nil {
			t.Fatal("first append is not independent of the request")
		}

		host, cancelHost := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelHost()
		drained := make(chan error, 1)
		go func() { drained <- f.q.drain(host) }()
		synctest.Wait()
		retry, cancelRetry := context.WithCancel(context.Background())
		cancelRetry()
		if err := f.q.drain(retry); !errors.Is(err, errOptionalUsageWorkerUnjoined) {
			t.Fatalf("canceled waiter must not report a join: %v", err)
		}
		if f.callAt(t, 0).ctx.Err() != nil {
			t.Fatal("later waiter canceled the active append")
		}
		f.release()
		if err := <-drained; err != nil {
			t.Fatal(err)
		}
		want := task2Normalize(t, f.normalizer, task2Event(1))
		if f.callCount() != 2 || !reflect.DeepEqual(f.callAt(t, 1).ev, want) {
			t.Fatal("queued observation did not append once with stock normalization")
		}
		dl, ok := f.callAt(t, 1).ctx.Deadline()
		hostDL, _ := host.Deadline()
		if !ok || !dl.Equal(hostDL) || f.callAt(t, 1).ctx.Value(requestKey{}) != nil {
			t.Fatal("drain-time claim did not use the first cutoff and independent context")
		}
		task2WantStats(t, f.q, optionalUsageQueueStats{})
	})
}
