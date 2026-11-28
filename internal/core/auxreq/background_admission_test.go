package auxreq

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
	"github.com/stretchr/testify/require"
)

func TestBackgroundScheduler_DeadlineCrossesWhileAdmissionLocked(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "distinct"
		if existing {
			name = "coalesced"
		}
		t.Run(name, func(t *testing.T) {
			sampled := make(chan struct{})
			var signal sync.Once
			deadline := time.Now().Add(time.Second)
			s := &BackgroundScheduler{
				root: context.Background(),
				cfg: SchedulerConfig{QueueCapacity: 1, Now: func() time.Time {
					// Deliberately stale bookkeeping time, independent of the real deadline.
					signal.Do(func() { close(sampled) })
					return deadline.Add(-time.Minute)
				}},
				ready: make(chan struct{}, 1),
				jobs:  make(map[auxiliary.JobID]*backgroundJob),
				byKey: make(map[string]auxiliary.JobID),
			}
			if existing {
				s.byKey["key"] = "existing"
			}
			s.mu.Lock()
			done := make(chan error, 1)
			go func() {
				if existing {
					_, err := s.SubmitCollect(context.Background(), auxiliary.Request{Call: &aipapi.Call{}}, auxiliary.SubmitOptions{CoalesceKey: "key", Deadline: deadline})
					done <- err
					return
				}
				_, _, err := s.publishJob(context.Background(), &backgroundJob{key: "key", deadline: deadline})
				done <- err
			}()
			select {
			case <-sampled:
				timer := time.NewTimer(max(time.Until(deadline), 0))
				<-timer.C
			case err := <-done:
				s.mu.Unlock()
				t.Fatalf("admission returned before the locked check: %v", err)
			case <-time.After(3 * time.Second):
				s.mu.Unlock()
				t.Fatal("admission did not sample bookkeeping time")
			}
			s.mu.Unlock()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.DeadlineExceeded)
			case <-time.After(3 * time.Second):
				t.Fatal("admission did not return")
			}
			require.Zero(t, s.queue.size)
		})
	}
}

func TestBackgroundScheduler_QueueExpiryUsesDeadlineClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &BackgroundScheduler{
			root: context.Background(),
			cfg: SchedulerConfig{QueueCapacity: 1, MaxResults: 1, ResultTTL: time.Hour, Now: func() time.Time {
				return time.Now().Add(-time.Hour)
			}},
			ready: make(chan struct{}, 1),
			jobs:  make(map[auxiliary.JobID]*backgroundJob),
			byKey: make(map[string]auxiliary.JobID),
		}
		job := &backgroundJob{key: "queued", deadline: time.Now().Add(time.Second), done: make(chan struct{})}
		id, admitted, err := s.publishJob(t.Context(), job)
		require.NoError(t, err)
		require.True(t, admitted)
		deadlineCtx, cancel := context.WithDeadline(t.Context(), job.deadline)
		defer cancel()
		<-deadlineCtx.Done()
		synctest.Wait()
		poll, err := s.Poll(t.Context(), id)
		require.NoError(t, err)
		require.Equal(t, auxiliary.PollFailed, poll.State)
		require.ErrorIs(t, poll.Err, context.DeadlineExceeded)
		require.Zero(t, s.queue.size)
	})
}

func TestBackgroundScheduler_WakeReachesAllWorkersWithBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const workers = 3
		root, cancel := context.WithCancel(t.Context())
		started, release := make(chan struct{}, workers), make(chan struct{})
		s := &BackgroundScheduler{
			root:   root,
			cancel: cancel,
			cfg:    SchedulerConfig{QueueCapacity: workers, MaxResults: workers, ResultTTL: time.Minute},
			ready:  make(chan struct{}, 1),
			jobs:   make(map[auxiliary.JobID]*backgroundJob),
			byKey:  make(map[string]auxiliary.JobID),
		}
		t.Cleanup(func() { _ = s.Close() })
		runner := observingRunner{observe: func() {
			started <- struct{}{}
			select {
			case <-release:
			case <-root.Done():
			}
		}}
		for _, key := range []string{"one", "two", "three"} {
			_, admitted, err := s.publishJob(t.Context(), &backgroundJob{
				key:     key,
				req:     auxiliary.Request{Call: &aipapi.Call{}},
				runner:  runner,
				timeout: time.Minute,
				done:    make(chan struct{}),
			})
			require.NoError(t, err)
			require.True(t, admitted)
		}
		s.wg.Add(workers)
		for range workers {
			go s.worker()
		}
		synctest.Wait()
		require.Len(t, started, workers)
		close(release)
	})
}
