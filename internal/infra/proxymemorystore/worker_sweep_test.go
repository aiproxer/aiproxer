package proxymemorystore_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/features/proxymemory"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
	"github.com/stretchr/testify/require"
)

func TestWorkerPersistentDeferralFailureStillReachesAnotherOwner(t *testing.T) {
	f := newClaimPanicFixture(t, "worker_sweep")
	poisoned := f.owner("alice", "p")
	healthy := f.owner("bob", "q")
	const poisonedCount = 9
	var claimFaults []*repeatClaimFaultHook
	var deferralFaults []*deferralFaultHook
	for i := range poisonedCount {
		id := f.session(fmt.Sprintf("a_%02d", i), poisoned, f.activity(int64(i)))
		link := repeatClaimFaultLink{aLegID: id}
		claimFault := &repeatClaimFaultHook{statement: "attempts = attempts + 1\n\t\t\tWHERE a_leg_id", link: link}
		deferralFault := &deferralFaultHook{link: link}
		f.db.AddQueryHook(claimFault)
		f.db.AddQueryHook(deferralFault)
		claimFaults = append(claimFaults, claimFault)
		deferralFaults = append(deferralFaults, deferralFault)
	}
	healthyID := f.session("z_healthy", healthy, f.activity(poisonedCount))
	cfg := proxymemory.DefaultConfig()
	cfg.Phase1Batch = 1
	cfg.Phase2Batch = 0
	cfg.ExtractRoute = "test:extract"
	cfg.MinIdle = time.Minute
	// Use an idle window in the live deadline range, not the fixture's
	// synthetic timestamps (which are designed for SQL-only tests).
	now := time.Now().UTC()
	_, err := f.db.NewRaw(`UPDATE proxy_memory_sessions
		SET last_activity_ms = last_activity_ms - ? + ?`, f.activity(0), now.Add(-time.Hour).UnixMilli()).Exec(t.Context())
	require.NoError(t, err)
	aux := &sweepExtractionClient{}
	w := proxymemory.NewWorker(cfg, f.st, aux, proxymemory.NewPrometheusCollector(), func() time.Time { return now }, nil)

	w.Tick(t.Context())
	claims, deferrals := 0, 0
	for i := range claimFaults {
		claims += claimFaults[i].count()
		deferrals += deferralFaults[i].count()
	}
	require.Equal(t, 8, claims, "the first tick must respect its isolated-round cap")
	require.Equal(t, claims, deferrals, "none of the retry deferrals may succeed")
	require.Zero(t, aux.calls)
	for range 2 {
		now = now.Add(cfg.PollInterval)
		w.Tick(t.Context())
	}
	row, found := readExtraction(t, f.db, healthyID)
	require.True(t, found, "the other owner's session must complete while the claims and their deferrals still panic")
	require.Equal(t, healthy.PrincipalID, row.PrincipalID)
	require.Equal(t, 1, aux.calls)
}

func TestWorkerBankSweepPublishesHealthyBankDespiteRepeatedPublishPanics(t *testing.T) {
	f := newClaimPanicFixture(t, "bank_sweep")
	poisoned := f.owner("alice", "p")
	healthy := f.owner("bob", "q")
	f.bank(poisoned, bankDirty+1)
	f.bank(healthy, bankDirty)
	fault := &repeatClaimFaultHook{
		statement: "SET version = version + 1",
		link:      repeatClaimFaultLink{projectKey: poisoned.ProjectKey},
	}
	f.db.AddQueryHook(fault)
	cfg := proxymemory.DefaultConfig()
	cfg.Phase1Batch = 0
	cfg.Phase2Batch = 1
	cfg.ConsolidateRoute = "test:consolidate"
	cfg.RetryBackoff = time.Second
	cfg.PollInterval = time.Minute
	now := time.Now()
	w := proxymemory.NewWorker(cfg, f.st, auxiliary.DisabledBackgroundClient{}, proxymemory.NewPrometheusCollector(), func() time.Time { return now }, nil)

	for range 3 {
		w.Tick(t.Context())
		now = now.Add(cfg.PollInterval)
	}
	require.Equal(t, 2, fault.count(), "the retry gate expired and the leading bank still panicked")
	require.Equal(t, int64(1), mustBank(t, f.db, poisoned).Version, "the poisoned bank must not publish")
	require.Equal(t, int64(2), mustBank(t, f.db, healthy).Version, "the other owner must publish under a batch of one")
}

func TestWorkerExpiredClaimBackoffStillReachesAnotherOwner(t *testing.T) {
	const pollInterval = time.Minute
	for _, tc := range []struct {
		name    string
		backoff time.Duration
	}{
		{name: "shorter_than_poll", backoff: time.Second},
		{name: "equal_to_poll", backoff: pollInterval},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := proxymemory.DefaultConfig()
			cfg.PollInterval = pollInterval
			cfg.RetryBackoff = tc.backoff
			t.Run("session", func(t *testing.T) { testSessionSweepWithExpiredBackoff(t, cfg) })
			t.Run("bank", func(t *testing.T) { testBankSweepWithExpiredBackoff(t, cfg) })
		})
	}
}

const expiredBackoffIsolationRounds = 8

func testSessionSweepWithExpiredBackoff(t *testing.T, cfg proxymemory.Config) {
	t.Helper()
	f := newClaimPanicFixture(t, "session_expired_backoff")
	poisoned := f.owner("alice", "p")
	healthy := f.owner("bob", "q")
	var poisonedIDs [expiredBackoffIsolationRounds + 1]string
	for i := range poisonedIDs {
		id := f.session(fmt.Sprintf("a_%02d", i), poisoned, f.activity(int64(i)))
		poisonedIDs[i] = id
		f.db.AddQueryHook(&repeatClaimFaultHook{
			statement: "attempts = attempts + 1\n\t\t\tWHERE a_leg_id",
			link:      repeatClaimFaultLink{aLegID: id},
		})
	}
	healthyID := f.session("z_healthy", healthy, f.activity(int64(len(poisonedIDs))))
	cfg.Phase1Batch = 1
	cfg.Phase2Batch = 0
	cfg.ExtractRoute = "test:extract"
	cfg.MinIdle = time.Minute
	now := time.Now().UTC()
	_, err := f.db.NewRaw(`UPDATE proxy_memory_sessions
		SET last_activity_ms = last_activity_ms - ? + ?`, f.activity(0), now.Add(-time.Hour).UnixMilli()).Exec(t.Context())
	require.NoError(t, err)
	w := proxymemory.NewWorker(cfg, f.st, &sweepExtractionClient{}, proxymemory.NewPrometheusCollector(), func() time.Time { return now }, nil)
	w.Tick(t.Context())
	retryAt := now.Add(cfg.RetryBackoff).UnixMilli()
	for _, id := range poisonedIDs[:expiredBackoffIsolationRounds] {
		require.Equal(t, retryAt, readSession(t, f.db, id).NextAttemptMS, "session %s must be deferred and eligible by the next poll", id)
	}
	for range 2 {
		now = now.Add(cfg.PollInterval)
		w.Tick(t.Context())
	}

	row, found := readExtraction(t, f.db, healthyID)
	require.True(t, found, "the healthy session must be extracted within three ticks")
	require.Equal(t, healthy.PrincipalID, row.PrincipalID)
}

func testBankSweepWithExpiredBackoff(t *testing.T, cfg proxymemory.Config) {
	t.Helper()
	f := newClaimPanicFixture(t, "bank_expired_backoff")
	healthy := f.owner("bob", "q")
	var poisonedOwners [expiredBackoffIsolationRounds + 1]proxymemory.Owner
	for i := range poisonedOwners {
		poisoned := f.owner("alice", fmt.Sprintf("a_%02d", i))
		poisonedOwners[i] = poisoned
		f.bank(poisoned, bankDirty+1)
		f.db.AddQueryHook(&repeatClaimFaultHook{
			statement: "attempts = attempts + 1\n\t\t\tWHERE tenant_id",
			link:      repeatClaimFaultLink{projectKey: poisoned.ProjectKey},
		})
	}
	f.bank(healthy, bankDirty)
	cfg.Phase1Batch = 0
	cfg.Phase2Batch = 1
	cfg.ConsolidateRoute = "test:consolidate"
	now := time.Now().UTC()
	w := proxymemory.NewWorker(cfg, f.st, auxiliary.DisabledBackgroundClient{}, proxymemory.NewPrometheusCollector(), func() time.Time { return now }, nil)
	w.Tick(t.Context())
	retryAt := now.Add(cfg.RetryBackoff).UnixMilli()
	for _, owner := range poisonedOwners[:expiredBackoffIsolationRounds] {
		require.Equal(t, retryAt, mustBank(t, f.db, owner).NextAttemptMS, "bank %s must be deferred and eligible by the next poll", owner.ProjectKey)
	}
	for range 2 {
		now = now.Add(cfg.PollInterval)
		w.Tick(t.Context())
	}

	require.Equal(t, int64(2), mustBank(t, f.db, healthy).Version, "the healthy bank must publish within three ticks")
}

type sweepExtractionClient struct {
	auxiliary.DisabledBackgroundClient
	calls int
}

func (c *sweepExtractionClient) SubmitCollect(context.Context, auxiliary.Request, auxiliary.SubmitOptions) (auxiliary.JobID, error) {
	c.calls++
	return "extraction", nil
}

func (*sweepExtractionClient) Await(context.Context, auxiliary.JobID) (aipapi.Collected, error) {
	var result aipapi.Collected
	result.Text.WriteString(`{"raw_memory":"raw","rollout_summary":"summary","rollout_slug":"extraction"}`)
	return result, nil
}
