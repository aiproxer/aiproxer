package proxymemorystore_test

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/infra/proxymemorystore"
	"github.com/aiproxer/aiproxer/internal/plugins/features/proxymemory"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

// claimPanicPayload rides every injected claim fault. It must never surface in an
// error, a log or a durable artifact.
const claimPanicPayload = "proxy-memory-claim-panic-secret-NEVER-REPORTED"

// claimFaultHook injects exactly one panic into one claim call, at one of the two
// durable boundaries a claim has:
//
//   - beforeCommit: before the identified statement runs, so the claim
//     transaction rolls back and the row keeps the lease and retry state it had;
//   - afterCommit: after a successful COMMIT, which is the ambiguous commit — the
//     claim's lease IS durable while the caller only sees a panic instead of a
//     claim snapshot.
//
// It fires once, so the healthy candidates walking behind the poisoned one still
// reach their own claim statements.
type claimFaultHook struct {
	match       string
	afterCommit bool

	mu        sync.Mutex
	fired     bool
	committed bool
}

func (h *claimFaultHook) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if h.afterCommit || !strings.Contains(event.Query, h.match) {
		return ctx
	}
	h.fire()
	return ctx
}

func (h *claimFaultHook) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	if !h.afterCommit || strings.TrimSpace(event.Query) != "COMMIT" || event.Err != nil {
		return
	}
	h.mu.Lock()
	h.committed = true
	h.mu.Unlock()
	h.fire()
}

func (h *claimFaultHook) fire() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.fired {
		return
	}
	h.fired = true
	panic(claimPanicPayload)
}

// didFire reports whether this hook injected its panic.
func (h *claimFaultHook) didFire() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.fired
}

// sawCommit reports whether a COMMIT succeeded before the fault fired.
func (h *claimFaultHook) sawCommit() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.committed
}

// claimPanicFixture is one isolated proxy-memory store over a fresh database.
// Every fixture gets its own run band, so a shared database can never offer
// residue of another run as this case's candidate.
type claimPanicFixture struct {
	t     *testing.T
	db    *bun.DB
	st    *proxymemorystore.Store
	runID string
	base  int64
}

func newClaimPanicFixture(t *testing.T, name string) *claimPanicFixture {
	t.Helper()
	stamp := strconv.FormatInt(time.Now().UTC().UnixNano(), 36)
	base, err := strconv.ParseInt(stamp, 36, 64)
	require.NoError(t, err)
	db := openSQLite(t)
	// The store may discard its only connection after a transaction fault.
	// Keep the shared-cache fixture alive independently of that pool.
	keeper := openSecondSQLite(t, db)
	require.NoError(t, keeper.PingContext(t.Context()))
	ensureALegTable(t, db)
	return &claimPanicFixture{
		t:     t,
		db:    db,
		st:    proxymemorystore.New(db, proxymemorystore.NewALegReader(db)),
		runID: stamp + "_" + name,
		base:  base,
	}
}

// activity and band mirror the contract suite's run-token bands.
func (f *claimPanicFixture) activity(offset int64) int64 { return f.base + offset }
func (f *claimPanicFixture) band(offset int64) int64     { return -f.base + offset }

// owner is one probe owner of this fixture's namespace.
func (f *claimPanicFixture) owner(principalID, projectKey string) proxymemory.Owner {
	return proxymemory.Owner{TenantID: "tenant-claim-panic", PrincipalID: principalID, ProjectKey: "project-" + projectKey + "-" + f.runID}
}

// session seeds one claimable session row for owner and returns its A-leg.
func (f *claimPanicFixture) session(name string, owner proxymemory.Owner, activityMS int64) string {
	f.t.Helper()
	aLegID := "a_leg_claim_panic_" + name + "_" + f.runID
	seedActiveALeg(f.t, f.db, aLegID, 0)
	seedSessionRow(f.t, f.db, owner, aLegID, "/work/one", 1, activityMS)
	scheduleSessionClaim(f.t, f.db, aLegID, f.band(0))
	return aLegID
}

// bank seeds one dirty claimable bank for owner. dirtySeq orders it among the
// fixture's own banks; the cleanup removes exactly this owner's rows.
func (f *claimPanicFixture) bank(owner proxymemory.Owner, dirtySeq int64) {
	f.t.Helper()
	seedBankRow(f.t, f.db, owner, bankSeed{
		ProjectLabel: "/work/one", Version: 1, DirtySeq: dirtySeq, ConsolidatedSeq: 0,
		NextAttemptMS: f.band(0),
	})
	f.t.Cleanup(func() { cleanupFixtureOwner(f.t, f.db, owner) })
}

// sessionQuery is one session-claim window inside this fixture's band.
func (f *claimPanicFixture) sessionQuery(limit int) proxymemory.ClaimQuery {
	return proxymemory.ClaimQuery{
		NowMS: f.band(0), IdleBeforeMS: f.activity(16), NotBeforeMS: 0,
		LeaseUntilMS: f.band(4_000), LeaseOwner: "claimer-a", Limit: limit,
	}
}

// bankQuery is one bank-claim window inside this fixture's band.
func (f *claimPanicFixture) bankQuery(limit int) proxymemory.ClaimQuery {
	return proxymemory.ClaimQuery{
		NowMS: f.band(0), LeaseUntilMS: f.band(4_000), LeaseOwner: "claimer-a", Limit: limit,
	}
}

// TestClaimIsolationBeforeCommitRollsBackAndKeepsClaiming proves the poisoned
// session candidate's claim transaction is isolated BEFORE its commit: the
// transaction rolls back (the row keeps its truthful lease and retry state), the
// isolated candidate is reported by identity, and the healthy candidate behind it
// is still claimed by the same call — so one poisoned row cannot starve the
// others. That rolled-back row is then genuinely retryable.
func TestClaimIsolationBeforeCommitRollsBackAndKeepsClaiming(t *testing.T) {
	f := newClaimPanicFixture(t, "before")
	ctx := context.Background()
	poisoned := f.session("poisoned", f.owner("alice", "p"), f.activity(1))
	healthy := f.session("healthy", f.owner("bob", "q"), f.activity(5))

	fault := &claimFaultHook{match: "UPDATE proxy_memory_sessions"}
	f.db.AddQueryHook(fault)

	claimed, err := f.st.ClaimSessions(ctx, f.sessionQuery(2))
	isolation, ok := proxymemory.IsClaimIsolation(err)
	require.True(t, ok, "one poisoned claim candidate must be reported as an isolation: %v", err)
	require.Equal(t, proxymemory.ClaimOperationSession, isolation.OperationName())
	require.Equal(t, 1, isolation.Count())
	assert.Equal(t, []string{poisoned}, isolation.IsolatedALegs(),
		"the isolation must name the poisoned candidate by its A-leg")
	require.NoError(t, isolation.Unwrap(), "a call that only isolated candidates has no failure of its own")
	require.True(t, fault.didFire(), "the injected fault must have fired")
	require.NotContains(t, isolation.Error(), claimPanicPayload, "the payload must never surface")

	require.Len(t, claimed, 1, "the healthy candidate behind the poisoned one must still be claimed")
	assert.Equal(t, healthy, claimed[0].ALegID)
	assert.Equal(t, "claimer-a", claimed[0].LeaseOwner)

	rolledBack := readSession(t, f.db, poisoned)
	assert.Empty(t, rolledBack.LeaseOwner, "a rolled-back claim holds no lease")
	assert.Equal(t, int64(0), rolledBack.LeaseUntilMS)
	assert.Equal(t, int64(0), rolledBack.Attempts, "a rolled-back claim counts no attempt")
	assert.Equal(t, f.band(0), rolledBack.NextAttemptMS, "the candidate's retry gate is untouched")

	// The poisoned candidate is genuinely retryable: the rollback left it
	// claimable, so a later claim reclaims it under its own lease owner.
	reclaimed, err := f.st.ClaimSessions(ctx, proxymemory.ClaimQuery{
		NowMS: f.band(1_000), IdleBeforeMS: f.activity(16), NotBeforeMS: 0,
		LeaseUntilMS: f.band(5_000), LeaseOwner: "claimer-b", Limit: 1,
		ExcludeSessionALegs: []string{healthy},
	})
	require.NoError(t, err)
	require.Len(t, reclaimed, 1, "the rolled-back candidate must stay claimable")
	assert.Equal(t, poisoned, reclaimed[0].ALegID)
	assert.Equal(t, "claimer-b", reclaimed[0].LeaseOwner)
}

// TestClaimIsolationWithoutExclusionWouldStarve is the control case: without the
// exclusion the store's own candidate order is unchanged, so the poisoned row
// still comes first. It pins that the anti-starvation order comes from the
// exclusion list, not from an accident of the fixture.
func TestClaimIsolationWithoutExclusionWouldStarve(t *testing.T) {
	f := newClaimPanicFixture(t, "starve")
	ctx := context.Background()
	poisoned := f.session("poisoned", f.owner("alice", "p"), f.activity(1))
	_ = f.session("healthy", f.owner("bob", "q"), f.activity(5))

	fault := &claimFaultHook{match: "UPDATE proxy_memory_sessions"}
	f.db.AddQueryHook(fault)

	claimed, err := f.st.ClaimSessions(ctx, proxymemory.ClaimQuery{
		NowMS: f.band(0), IdleBeforeMS: f.activity(16), NotBeforeMS: 0,
		LeaseUntilMS: f.band(4_000), LeaseOwner: "claimer-a", Limit: 1,
	})
	isolation, ok := proxymemory.IsClaimIsolation(err)
	require.True(t, ok)
	assert.Empty(t, claimed, "the poisoned first candidate is isolated, not claimed")
	assert.Equal(t, []string{poisoned}, isolation.IsolatedALegs())

	fault2 := &claimFaultHook{match: "UPDATE proxy_memory_sessions"}
	f.db.AddQueryHook(fault2)
	again, err2 := f.st.ClaimSessions(ctx, proxymemory.ClaimQuery{
		NowMS: f.band(1_000), IdleBeforeMS: f.activity(16), NotBeforeMS: 0,
		LeaseUntilMS: f.band(5_000), LeaseOwner: "claimer-b", Limit: 2,
	})
	// The exclusion list of the worker is what moves past the poisoned row; a
	// plain claim still selects it first and isolates it again.
	isolation2, ok2 := proxymemory.IsClaimIsolation(err2)
	require.True(t, ok2)
	assert.Equal(t, []string{poisoned}, isolation2.IsolatedALegs(),
		"a claim without the exclusion still meets the poisoned first candidate")
	require.Len(t, again, 1, "the healthy candidate behind it is reached within the call")
}

// TestClaimIsolationBeforeCommitExcludesThePoisonedBank proves the same boundary
// for a bank: the poisoned bank is skipped for the rest of the call, the healthy
// bank of another owner is claimed, and the poisoned bank keeps its truthful
// scheduling state and stays claimable afterwards.
func TestClaimIsolationBeforeCommitExcludesThePoisonedBank(t *testing.T) {
	f := newClaimPanicFixture(t, "bank_before")
	ctx := context.Background()
	poisoned := f.owner("alice", "p")
	healthy := f.owner("bob", "q")
	f.bank(poisoned, bankDirty+1)
	f.bank(healthy, bankDirty)

	// The fault must fire INSIDE the claim transaction (the conditional lease
	// UPDATE), never in the candidate SELECT that runs before it: only then is
	// the isolated transaction a real rollback of the claim.
	fault := &claimFaultHook{match: "UPDATE proxy_memory_banks"}
	f.db.AddQueryHook(fault)

	claimed, err := f.st.ClaimBanks(ctx, f.bankQuery(2))
	isolation, ok := proxymemory.IsClaimIsolation(err)
	require.True(t, ok, "one poisoned bank must be reported as an isolation: %v", err)
	require.Equal(t, proxymemory.ClaimOperationBanks, isolation.OperationName())
	require.Equal(t, 1, isolation.Count())
	assert.Equal(t, []proxymemory.Owner{poisoned}, isolation.IsolatedBankOwners())
	require.NoError(t, isolation.Unwrap())
	require.True(t, fault.didFire())
	require.NotContains(t, isolation.Error(), claimPanicPayload)

	require.Len(t, claimed, 1, "the healthy bank behind the poisoned one must still be claimed")
	assert.Equal(t, healthy, claimed[0].Owner)

	rolledBack := mustBank(t, f.db, poisoned)
	assert.Empty(t, rolledBack.LeaseOwner)
	assert.Equal(t, int64(0), rolledBack.LeaseUntilMS)
	assert.Equal(t, int64(0), rolledBack.Attempts, "a rolled-back claim counts no attempt")
	assert.Equal(t, f.band(0), rolledBack.NextAttemptMS)

	reclaimed, err := f.st.ClaimBanks(ctx, proxymemory.ClaimQuery{
		NowMS: f.band(1_000), LeaseUntilMS: f.band(5_000), LeaseOwner: "claimer-b", Limit: 1,
		ExcludeBankOwners: []proxymemory.Owner{healthy},
	})
	require.NoError(t, err)
	require.Len(t, reclaimed, 1, "the rolled-back bank must stay claimable")
	assert.Equal(t, poisoned, reclaimed[0].Owner)
	assert.Equal(t, "claimer-b", reclaimed[0].LeaseOwner)
}

// TestClaimIsolationAfterCommitHoldsAnExpiringLeaseAndPublishesOnce proves the
// ambiguous commit: the claim's lease IS durable while the caller only sees a
// panic. Nothing publishes for it on the panicking call, a rival is fenced until
// that lease expires, and after expiry the rival reclaims the bank and publishes
// exactly once — so an ambiguous outcome never duplicates a publication and never
// strands a non-expiring claim.
func TestClaimIsolationAfterCommitHoldsAnExpiringLeaseAndPublishesOnce(t *testing.T) {
	f := newClaimPanicFixture(t, "bank_after")
	ctx := context.Background()
	poisoned := f.owner("alice", "p")
	healthy := f.owner("bob", "q")
	f.bank(poisoned, bankDirty+1)
	f.bank(healthy, bankDirty)

	fault := &claimFaultHook{afterCommit: true}
	f.db.AddQueryHook(fault)

	claimed, err := f.st.ClaimBanks(ctx, f.bankQuery(2))
	isolation, ok := proxymemory.IsClaimIsolation(err)
	require.True(t, ok, "the ambiguous claim must be reported as an isolation: %v", err)
	require.Equal(t, 1, isolation.Count())
	assert.Equal(t, []proxymemory.Owner{poisoned}, isolation.IsolatedBankOwners())
	require.True(t, fault.didFire())
	require.True(t, fault.sawCommit(), "the fault must fire after a successful COMMIT")
	require.NotContains(t, isolation.Error(), claimPanicPayload)

	require.Len(t, claimed, 1, "the healthy bank is claimed in the same call")
	assert.Equal(t, healthy, claimed[0].Owner)

	committed := mustBank(t, f.db, poisoned)
	assert.Equal(t, "claimer-a", committed.LeaseOwner, "the ambiguous commit's lease is durable")
	assert.Equal(t, f.band(4_000), committed.LeaseUntilMS, "the lease carries the claim's deadline")
	assert.Equal(t, int64(1), committed.Version, "nothing published the poisoned bank on the panicking call")
	assert.Equal(t, bankDirty+1, committed.DirtySeq)

	fenced, err := f.st.ClaimBanks(ctx, proxymemory.ClaimQuery{
		NowMS: f.band(3_999), LeaseUntilMS: f.band(8_000), LeaseOwner: "claimer-b", Limit: 1,
		ExcludeBankOwners: []proxymemory.Owner{healthy},
	})
	require.NoError(t, err)
	assert.Empty(t, fenced, "a rival must not claim a bank whose committed lease is still live")

	reclaimed, err := f.st.ClaimBanks(ctx, proxymemory.ClaimQuery{
		NowMS: f.band(4_001), LeaseUntilMS: f.band(9_000), LeaseOwner: "claimer-b", Limit: 1,
		ExcludeBankOwners: []proxymemory.Owner{healthy},
	})
	require.NoError(t, err)
	require.Len(t, reclaimed, 1, "the expired lease must be reclaimable")
	require.Equal(t, "claimer-b", reclaimed[0].LeaseOwner)
	require.NoError(t, f.st.PublishBank(ctx, reclaimed[0], proxymemory.Publication{
		MemoryMD: "# rival", MemorySummary: "rival summary", PublishedAtMS: f.band(4_100),
	}))
	assert.Equal(t, int64(2), mustBank(t, f.db, poisoned).Version,
		"exactly one publication must follow the ambiguous claim")
}

// TestClaimIsolationAfterCommitExpiresForSessions is the session half of the
// ambiguous-commit proof: the committed lease fences a rival until its deadline
// and is reclaimable afterwards, so no session claim is stranded without expiry.
func TestClaimIsolationAfterCommitExpiresForSessions(t *testing.T) {
	f := newClaimPanicFixture(t, "session_after")
	ctx := context.Background()
	poisoned := f.session("poisoned", f.owner("alice", "p"), f.activity(1))
	healthy := f.session("healthy", f.owner("bob", "q"), f.activity(5))

	fault := &claimFaultHook{afterCommit: true}
	f.db.AddQueryHook(fault)

	claimed, err := f.st.ClaimSessions(ctx, f.sessionQuery(2))
	isolation, ok := proxymemory.IsClaimIsolation(err)
	require.True(t, ok, "the ambiguous claim must be reported as an isolation: %v", err)
	require.Equal(t, 1, isolation.Count())
	assert.Equal(t, []string{poisoned}, isolation.IsolatedALegs())
	require.True(t, fault.sawCommit())
	require.Len(t, claimed, 1)
	assert.Equal(t, healthy, claimed[0].ALegID)

	committed := readSession(t, f.db, poisoned)
	assert.Equal(t, "claimer-a", committed.LeaseOwner)
	assert.Equal(t, f.band(4_000), committed.LeaseUntilMS)

	fenced, err := f.st.ClaimSessions(ctx, proxymemory.ClaimQuery{
		NowMS: f.band(3_999), IdleBeforeMS: f.activity(16), NotBeforeMS: 0,
		LeaseUntilMS: f.band(8_000), LeaseOwner: "claimer-b", Limit: 1,
		ExcludeSessionALegs: []string{healthy},
	})
	require.NoError(t, err)
	assert.Empty(t, fenced, "a rival must not claim a session whose committed lease is still live")

	reclaimed, err := f.st.ClaimSessions(ctx, proxymemory.ClaimQuery{
		NowMS: f.band(4_001), IdleBeforeMS: f.activity(16), NotBeforeMS: 0,
		LeaseUntilMS: f.band(9_000), LeaseOwner: "claimer-b", Limit: 1,
		ExcludeSessionALegs: []string{healthy},
	})
	require.NoError(t, err)
	require.Len(t, reclaimed, 1, "the expired lease must be reclaimable")
	assert.Equal(t, poisoned, reclaimed[0].ALegID)
	assert.Equal(t, "claimer-b", reclaimed[0].LeaseOwner)
}
