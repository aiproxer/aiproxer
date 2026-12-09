package auxreq

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
	"github.com/stretchr/testify/require"
)

func TestBackgroundScheduler_ResultRetentionOrdersByTimestampThenCompletion(t *testing.T) {
	t.Parallel()

	now := time.Now()
	s := retentionTestScheduler(2, time.Hour, func() time.Time { return now })
	base := now.Add(-time.Minute)
	completeRetentionTestJob(s, "later-timestamp", base.Add(time.Second))
	completeRetentionTestJob(s, "first-tie", base.Round(0))
	completeRetentionTestJob(s, "second-tie", base)

	assertRetentionTestState(t, s, "first-tie", auxiliary.PollNotFound)
	assertRetentionTestState(t, s, "later-timestamp", auxiliary.PollFailed)
	assertRetentionTestState(t, s, "second-tie", auxiliary.PollFailed)
}

func TestBackgroundScheduler_ResultRetentionMixedClocksAndForget(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name       string
		wallCaller bool
	}{
		{name: "monotonic caller"},
		{name: "wall caller", wallCaller: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := time.Now()
			now := base
			ttl := time.Minute
			s := retentionTestScheduler(5, ttl, func() time.Time { return now })
			completeRetentionTestJob(s, "unset-completion-time", time.Time{})
			completeRetentionTestJob(s, "wall-due", base.Round(0))
			completeRetentionTestJob(s, "mono-due", base)
			completeRetentionTestJob(s, "wall-future", base.Round(0).Add(time.Second))
			completeRetentionTestJob(s, "mono-future", base.Add(time.Second))
			s.Forget("wall-future")
			s.Forget("wall-future")

			now = base.Add(ttl - time.Nanosecond)
			if test.wallCaller {
				now = now.Round(0)
			}
			assertRetentionTestState(t, s, "wall-due", auxiliary.PollFailed)
			assertRetentionTestState(t, s, "mono-due", auxiliary.PollFailed)

			now = now.Add(time.Nanosecond)
			assertRetentionTestState(t, s, "wall-due", auxiliary.PollNotFound)
			assertRetentionTestState(t, s, "mono-due", auxiliary.PollNotFound)
			assertRetentionTestState(t, s, "wall-future", auxiliary.PollNotFound)
			assertRetentionTestState(t, s, "mono-future", auxiliary.PollFailed)
			assertRetentionTestState(t, s, "unset-completion-time", auxiliary.PollFailed)

			completeRetentionTestJob(s, "wall-future", now)
			assertRetentionTestState(t, s, "wall-future", auxiliary.PollFailed)
			now = now.Add(time.Second)
			assertRetentionTestState(t, s, "mono-future", auxiliary.PollNotFound)
			assertRetentionTestState(t, s, "wall-future", auxiliary.PollFailed)
			require.Len(t, s.jobs, 2)
			require.Len(t, s.byKey, 2)
		})
	}
}

func TestBackgroundScheduler_ResultRetentionEvictsUnsetCompletion(t *testing.T) {
	t.Parallel()

	now := time.Now()
	s := retentionTestScheduler(2, time.Hour, func() time.Time { return now })
	completeRetentionTestJob(s, "first", now.Add(-time.Second))
	completeRetentionTestJob(s, "unset-completion-time", time.Time{})
	completeRetentionTestJob(s, "second", now)

	assertRetentionTestState(t, s, "unset-completion-time", auxiliary.PollNotFound)
	assertRetentionTestState(t, s, "first", auxiliary.PollFailed)
	assertRetentionTestState(t, s, "second", auxiliary.PollFailed)
}

func retentionTestScheduler(maxResults int, ttl time.Duration, now func() time.Time) *BackgroundScheduler {
	return &BackgroundScheduler{
		root:  context.Background(),
		cfg:   SchedulerConfig{MaxResults: maxResults, ResultTTL: ttl, Now: now},
		jobs:  make(map[auxiliary.JobID]*backgroundJob),
		byKey: make(map[string]auxiliary.JobID),
	}
}

func completeRetentionTestJob(s *BackgroundScheduler, key string, at time.Time) {
	job := &backgroundJob{id: auxiliary.JobID(key), key: key}
	s.storeTerminal(job, nil, execctx.ExecutionReceipt{}, at, errors.New("test failure"))
}

func assertRetentionTestState(t *testing.T, s *BackgroundScheduler, id auxiliary.JobID, state auxiliary.PollState) {
	t.Helper()
	poll, err := s.Poll(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, state, poll.State, id)
}
