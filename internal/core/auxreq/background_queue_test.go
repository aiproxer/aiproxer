package auxreq_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/auxreq"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/genpin"
	"github.com/stretchr/testify/require"
)

func TestBackgroundScheduler_MiddleExpiryPreservesFIFO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		started := make(chan string, 5)
		s := newBackground(t.Context(), t, func() auxreq.ExecutorRunner {
			return backgroundRunner(func(ctx context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
				started <- call.Route.Selector
				if call.Route.Selector == "local:blocker" {
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				return finishedStream(), nil
			})
		}, auxreq.SchedulerConfig{Workers: 1, QueueCapacity: 3})
		submit := func(ctx context.Context, key string, deadline time.Time) auxiliary.JobID {
			t.Helper()
			req := backgroundRequest()
			req.Call.Route.Selector = "local:" + key
			id, err := s.SubmitCollect(ctx, req, auxiliary.SubmitOptions{CoalesceKey: key, Deadline: deadline})
			require.NoError(t, err)
			return id
		}

		submit(t.Context(), "blocker", time.Time{})
		require.Equal(t, "local:blocker", <-started)

		prefix := submit(t.Context(), "prefix", time.Time{})
		retainer := &countingRetainer{pin: &countingPin{}}
		retainer.allow.Store(true)
		pinned := genpin.WithRetainer(t.Context(), retainer)
		deadline := time.Now().Add(time.Second)
		expired := submit(pinned, "expiring", deadline)
		suffix := submit(t.Context(), "suffix", time.Time{})

		_, err := s.SubmitCollect(t.Context(), backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: "over-capacity"})
		require.ErrorIs(t, err, auxiliary.ErrQueueSaturated)
		_, err = s.Await(t.Context(), expired)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, int32(1), retainer.retains.Load())
		require.Equal(t, int32(1), retainer.pin.releases.Load())

		replacement := submit(t.Context(), "replacement", time.Time{})
		close(release)
		for _, id := range []auxiliary.JobID{prefix, suffix, replacement} {
			_, err := s.Await(t.Context(), id)
			require.NoError(t, err)
		}
		require.Len(t, started, 3, "only survivors and the replacement enter the runner")
		require.Equal(t, []string{"local:prefix", "local:suffix", "local:replacement"},
			[]string{<-started, <-started, <-started})
		require.NoError(t, s.Close())
		require.Equal(t, int32(1), retainer.pin.releases.Load())
	})
}
