package proxymemorystore_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/plugins/features/proxymemory"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

// repeatClaimFaultLink identifies one candidate a repeatable fault poisons: the
// A-leg of a session candidate, or the project key of a bank candidate.
type repeatClaimFaultLink struct {
	aLegID     string
	projectKey string
}

// repeatClaimFaultHook fires on EVERY claim statement that carries the poisoned
// candidate's identity, which models a dependency that panics every time that row
// is claimed. A plain "fires once" hook cannot show starvation across ticks.
type repeatClaimFaultHook struct {
	statement string
	link      repeatClaimFaultLink

	mu    sync.Mutex
	fires int
}

func (h *repeatClaimFaultHook) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if !strings.Contains(event.Query, h.statement) || !h.carries(event.Query) {
		return ctx
	}
	h.mu.Lock()
	h.fires++
	h.mu.Unlock()
	panic(claimPanicPayload)
}

func (h *repeatClaimFaultHook) AfterQuery(context.Context, *bun.QueryEvent) {}

// carries reports whether the statement addresses the poisoned candidate. Bun
// inlines positional arguments into the rendered query for raw statements, so the
// identity is matched in the statement text rather than in QueryArgs.
func (h *repeatClaimFaultHook) carries(query string) bool {
	if h.link.aLegID != "" && strings.Contains(query, "'"+h.link.aLegID+"'") {
		return true
	}
	if h.link.projectKey != "" && strings.Contains(query, "'"+h.link.projectKey+"'") {
		return true
	}
	return false
}

func (h *repeatClaimFaultHook) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.fires
}

// TestClaimIsolationDeferralOutlivesTheCall proves the durable half of the
// anti-starvation rule: a candidate whose claim panics on every attempt is
// deferred by the store itself, so the NEXT claim call — with no exclusions at
// all — already selects the healthy candidate behind it. A per-call exclusion
// alone would reset and lose the same race on every tick.
func TestClaimIsolationDeferralOutlivesTheCall(t *testing.T) {
	t.Run("session", func(t *testing.T) {
		f := newClaimPanicFixture(t, "defer_session")
		ctx := context.Background()
		poisoned := f.session("poisoned", f.owner("alice", "p"), f.activity(1))
		healthy := f.session("healthy", f.owner("bob", "q"), f.activity(5))

		hook := &repeatClaimFaultHook{
			statement: "attempts = attempts + 1\n\t\t\tWHERE a_leg_id",
			link:      repeatClaimFaultLink{aLegID: poisoned},
		}
		f.db.AddQueryHook(hook)

		first := f.sessionQuery(1)
		first.DeferIsolatedUntilMS = f.band(50_000)
		claimed, err := f.st.ClaimSessions(ctx, first)
		isolation, ok := proxymemory.IsClaimIsolation(err)
		require.True(t, ok, "the poisoned candidate must be reported: %v", err)
		assert.Empty(t, claimed, "a one-row call whose only candidate is poisoned claims nothing")
		assert.Equal(t, []string{poisoned}, isolation.IsolatedALegs())

		poisonedRow := readSession(t, f.db, poisoned)
		assert.Equal(t, f.band(50_000), poisonedRow.NextAttemptMS,
			"the store must defer the poisoned candidate durably")
		assert.Empty(t, poisonedRow.LeaseOwner, "a rolled-back claim holds no lease")

		// The very next call carries NO exclusion: the durable deferral alone
		// must let the healthy candidate through.
		second := f.sessionQuery(1)
		second.NowMS = f.band(1_000)
		second.LeaseUntilMS = f.band(5_000)
		second.LeaseOwner = "claimer-b"
		next, err := f.st.ClaimSessions(ctx, second)
		require.NoError(t, err)
		require.Len(t, next, 1, "the healthy candidate must be claimed by the next tick")
		assert.Equal(t, healthy, next[0].ALegID)
		assert.Equal(t, 1, hook.count(), "the poisoned row must not be attempted again inside the deferral window")
	})

	t.Run("bank", func(t *testing.T) {
		f := newClaimPanicFixture(t, "defer_bank")
		ctx := context.Background()
		poisoned := f.owner("alice", "p")
		healthy := f.owner("bob", "q")
		f.bank(poisoned, bankDirty+1)
		f.bank(healthy, bankDirty)

		hook := &repeatClaimFaultHook{
			statement: "attempts = attempts + 1\n\t\t\tWHERE tenant_id",
			link:      repeatClaimFaultLink{projectKey: poisoned.ProjectKey},
		}
		f.db.AddQueryHook(hook)

		first := f.bankQuery(1)
		first.DeferIsolatedUntilMS = f.band(50_000)
		claimed, err := f.st.ClaimBanks(ctx, first)
		isolation, ok := proxymemory.IsClaimIsolation(err)
		require.True(t, ok, "the poisoned bank must be reported: %v", err)
		assert.Empty(t, claimed)
		assert.Equal(t, []proxymemory.Owner{poisoned}, isolation.IsolatedBankOwners())

		assert.Equal(t, f.band(50_000), mustBank(t, f.db, poisoned).NextAttemptMS,
			"the store must defer the poisoned bank durably")

		second := f.bankQuery(1)
		second.NowMS = f.band(1_000)
		second.LeaseUntilMS = f.band(5_000)
		second.LeaseOwner = "claimer-b"
		next, err := f.st.ClaimBanks(ctx, second)
		require.NoError(t, err)
		require.Len(t, next, 1, "the healthy bank must be claimed by the next tick")
		assert.Equal(t, healthy, next[0].Owner)
		assert.Equal(t, 1, hook.count(), "the poisoned bank must not be attempted again inside the deferral window")
	})
}

// TestClaimIsolationOwnerLookupPanicIsContained proves the selected session's
// owner lookup sits inside the per-candidate boundary too: a repeatable panic
// there isolates only that candidate, so the healthy candidate behind it is still
// claimed and the call still reports the isolation instead of failing.
func TestClaimIsolationOwnerLookupPanicIsContained(t *testing.T) {
	f := newClaimPanicFixture(t, "owner_lookup")
	ctx := context.Background()
	poisoned := f.session("poisoned", f.owner("alice", "p"), f.activity(1))
	healthy := f.session("healthy", f.owner("bob", "q"), f.activity(5))

	hook := &repeatClaimFaultHook{
		statement: "SELECT tenant_id, principal_id, project_key FROM proxy_memory_sessions",
		link:      repeatClaimFaultLink{aLegID: poisoned},
	}
	f.db.AddQueryHook(hook)

	query := f.sessionQuery(2)
	query.DeferIsolatedUntilMS = f.band(50_000)
	claimed, err := f.st.ClaimSessions(ctx, query)
	isolation, ok := proxymemory.IsClaimIsolation(err)
	require.True(t, ok, "the owner-lookup panic must be reported as an isolation: %v", err)
	require.Equal(t, 1, isolation.Count())
	assert.Equal(t, []string{poisoned}, isolation.IsolatedALegs())
	require.NoError(t, isolation.Unwrap())
	assert.NotContains(t, isolation.Error(), claimPanicPayload)

	require.Len(t, claimed, 1, "the healthy candidate must still be claimed")
	assert.Equal(t, healthy, claimed[0].ALegID)

	assert.Equal(t, f.band(50_000), readSession(t, f.db, poisoned).NextAttemptMS,
		"the isolated candidate must be deferred durably")
}

// publishCommitHook panics around the COMMIT of one publication: before the
// underlying SQL commit (the rollback case) or after a successful commit (the
// ambiguous case).
type publishCommitHook struct {
	afterCommit bool
	armed       bool

	mu        sync.Mutex
	fired     bool
	committed bool
}

func (h *publishCommitHook) BeforeQuery(ctx context.Context, event *bun.QueryEvent) context.Context {
	if h.afterCommit || !h.isCommit(event) {
		return ctx
	}
	h.fire()
	return ctx
}

func (h *publishCommitHook) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	if !h.afterCommit || !h.isCommit(event) || event.Err != nil {
		return
	}
	h.mu.Lock()
	h.committed = true
	h.mu.Unlock()
	h.fire()
}

func (h *publishCommitHook) isCommit(event *bun.QueryEvent) bool {
	h.mu.Lock()
	armed := h.armed
	h.mu.Unlock()
	return armed && strings.TrimSpace(event.Query) == "COMMIT"
}

func (h *publishCommitHook) arm() {
	h.mu.Lock()
	h.armed = true
	h.mu.Unlock()
}

func (h *publishCommitHook) fire() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.fired {
		return
	}
	h.fired = true
	panic(claimPanicPayload)
}

func (h *publishCommitHook) didFire() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.fired
}

func (h *publishCommitHook) sawCommit() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.committed
}

// pubErrIsPanic asserts err is the bounded publication panic classification.
func pubErrIsPanic(t *testing.T, err error, wantOperation string) {
	t.Helper()
	require.Error(t, err)
	panicErr, ok := asPanicError(err)
	require.True(t, ok, "PublishBank must report its recovered panic as a typed classification: %v", err)
	assert.Equal(t, safety.BoundaryWorker, panicErr.Boundary())
	assert.Equal(t, wantOperation, panicErr.Operation())
	assert.NotContains(t, err.Error(), claimPanicPayload, "the panic payload must never surface")
}

// asPanicError is the test-side unwrap of one safety.PanicError.
func asPanicError(err error) (*safety.PanicError, bool) {
	return errors.AsType[*safety.PanicError](err)
}

// TestPublishBankCommitPanicRollsBackAndLeavesNoOpenTransaction proves the real
// publication transaction is protected at its commit boundary: a panic raised
// just before the underlying SQL commit rolls the transaction back, and the same
// one-connection pool still serves the next write — an open transaction would
// deadlock it.
func TestPublishBankCommitPanicRollsBackAndLeavesNoOpenTransaction(t *testing.T) {
	f := newClaimPanicFixture(t, "publish_before_commit")
	ctx := context.Background()
	owner := f.owner("alice", "p")
	f.bank(owner, bankDirty)
	noteID := "note_" + f.runID
	seedNote(t, f.db, owner, noteID, "pending note", f.band(0))

	claimed, err := f.st.ClaimBanks(ctx, f.bankQuery(1))
	require.NoError(t, err)
	require.Len(t, claimed, 1)

	hook := &publishCommitHook{}
	f.db.AddQueryHook(hook)
	hook.arm()
	err = f.st.PublishBank(ctx, claimed[0], proxymemory.Publication{
		MemoryMD:        "# publish attempt",
		MemorySummary:   "publish attempt",
		ConsumedNoteIDs: []string{noteID},
		WindowSinceMS:   f.band(0),
		PublishedAtMS:   f.band(4_100),
	})
	pubErrIsPanic(t, err, "proxy_memory_publish_bank_commit")
	require.True(t, hook.didFire(), "the pre-commit fault must have fired")

	rolledBack := mustBank(t, f.db, owner)
	assert.Equal(t, int64(1), rolledBack.Version, "a rolled-back publication must not advance the version")
	assert.Equal(t, "claimer-a", rolledBack.LeaseOwner, "the claimed lease must survive the rollback")
	assert.Len(t, noteIDs(t, f.db, owner), 1, "a rolled-back publication must not delete the consumed note")

	// The pool has exactly one connection: the next write can only succeed if
	// the panicking transaction released it.
	require.NoError(t, f.st.FailBank(ctx, claimed[0], f.band(100)),
		"a write after the panicking publication must not block on a stranded transaction")

	// The publication is still possible and publishes exactly once.
	released, err := f.st.ClaimBanks(ctx, proxymemory.ClaimQuery{
		NowMS:        f.band(200),
		LeaseUntilMS: f.band(5_000),
		LeaseOwner:   "claimer-b",
		Limit:        1,
	})
	require.NoError(t, err)
	require.Len(t, released, 1)
	require.NoError(t, f.st.PublishBank(ctx, released[0], proxymemory.Publication{
		MemoryMD: "# published", MemorySummary: "published", PublishedAtMS: f.band(4_200),
	}))
	assert.Equal(t, int64(2), mustBank(t, f.db, owner).Version,
		"exactly one publication must follow the recovered panic")
}

// TestPublishBankAfterCommitPanicPublishesExactlyOnce proves the ambiguous
// publication: the commit landed and the caller only saw a panic. The published
// version, the released lease and the consumed notes are durable exactly once,
// and a retry of the same claim is refused instead of publishing twice.
func TestPublishBankAfterCommitPanicPublishesExactlyOnce(t *testing.T) {
	f := newClaimPanicFixture(t, "publish_after_commit")
	ctx := context.Background()
	owner := f.owner("alice", "p")
	f.bank(owner, bankDirty)
	noteID := "note_" + f.runID
	seedNote(t, f.db, owner, noteID, "pending note", f.band(0))

	claimed, err := f.st.ClaimBanks(ctx, f.bankQuery(1))
	require.NoError(t, err)
	require.Len(t, claimed, 1)

	hook := &publishCommitHook{afterCommit: true}
	f.db.AddQueryHook(hook)
	hook.arm()
	first := proxymemory.Publication{
		MemoryMD:        "# ambiguous",
		MemorySummary:   "ambiguous",
		ConsumedNoteIDs: []string{noteID},
		WindowSinceMS:   f.band(0),
		PublishedAtMS:   f.band(4_100),
	}
	err = f.st.PublishBank(ctx, claimed[0], first)
	pubErrIsPanic(t, err, "proxy_memory_publish_bank_commit")
	require.True(t, hook.sawCommit(), "the fault must fire after a successful COMMIT")

	committed := mustBank(t, f.db, owner)
	assert.Equal(t, int64(2), committed.Version, "the ambiguous commit's publication is durable")
	assert.Empty(t, committed.LeaseOwner, "the ambiguous commit released the lease")
	assert.Empty(t, noteIDs(t, f.db, owner), "the ambiguous commit consumed the note exactly once")

	// A retry of the same claim must lose its CAS and publish nothing.
	err = f.st.PublishBank(ctx, claimed[0], first)
	require.ErrorIs(t, err, proxymemory.ErrLeaseLost,
		"a retried ambiguous publication must be refused, never applied twice")
	assert.Equal(t, int64(2), mustBank(t, f.db, owner).Version,
		"the retry must not advance the version")
	require.NoError(t, f.st.FailBank(ctx, claimed[0], f.band(100)),
		"a write after the ambiguous publication must not block on a stranded transaction")
}

// TestClaimIsolationPanicClassificationIsBounded pins the store-side
// classification: an isolated claim candidate and a panicking transaction are
// both typed worker-boundary classifications whose text carries no payload, and
// a genuine store error is never reclassified.
func TestClaimIsolationPanicClassificationIsBounded(t *testing.T) {
	f := newClaimPanicFixture(t, "classification")
	ctx := context.Background()
	poisoned := f.session("poisoned", f.owner("alice", "p"), f.activity(1))

	hook := &repeatClaimFaultHook{
		statement: "attempts = attempts + 1\n\t\t\tWHERE a_leg_id",
		link:      repeatClaimFaultLink{aLegID: poisoned},
	}
	f.db.AddQueryHook(hook)
	_, err := f.st.ClaimSessions(ctx, f.sessionQuery(1))
	isolation, ok := proxymemory.IsClaimIsolation(err)
	require.True(t, ok)
	assert.NotContains(t, isolation.Error(), claimPanicPayload)

	// A genuine store error keeps its identity through the same transaction
	// helper, so the boundary never reclassifies it as a panic.
	err = f.st.AddNote(ctx, f.owner("bob", "q"), proxymemory.Note{NoteID: "missing-bank", Text: "x"})
	require.ErrorIs(t, err, proxymemory.ErrNotFound,
		"a genuine error must stay a genuine error, not a panic classification")
	_, isPanic := proxymemory.IsClaimIsolation(err)
	assert.False(t, isPanic, "a genuine error must not be read as an isolation")
}
